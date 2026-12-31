package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/auth"
	"github.com/iaia/telegramgw/internal/codexadapter"
	"github.com/iaia/telegramgw/internal/protocol"
)

const (
	webUIHistoryTTL       = 10 * time.Minute
	webUIHistoryBytes     = 64 << 20
	webUIHistorySnapshots = 32
	webUIHistoryCursors   = 512
	webUIHistoryItemBytes = 128 << 10
	webUIHistoryPageBytes = 3 << 20
	webUIHistoryPageTurns = 3
)

// The interface makes the source lifetime explicit. Production attaches a
// disposable socket client; no full legacy turn is read on the observer.
type webUIHistorySource interface {
	ReadPage(context.Context, string, string, string) (codexadapter.TranscriptTurnPage, error)
	Close() error
}

type webUIHistoryRequest struct {
	Cursor, Direction   string
	Limit               int
	conversation        bool
	indexOnly, metadata bool
	tools               *webUITools
	tool                *webUIToolTarget
	timestamps          chan<- *webUIHistoryTimestampWork
}
type webUIHistoryEntry struct {
	TurnID          string          `json:"turnId"`
	Item            json.RawMessage `json:"item"`
	StartedAtMS     *int64          `json:"startedAtMs,omitempty"`
	CompletedAtMS   *int64          `json:"completedAtMs,omitempty"`
	RecordedAtMS    *int64          `json:"recordedAtMs,omitempty"`
	TurnStartedAt   *int64          `json:"turnStartedAt,omitempty"`
	TurnCompletedAt *int64          `json:"turnCompletedAt,omitempty"`
	TurnStatus      string          `json:"turnStatus,omitempty"`
}

// Item lifecycle and recorded dates use milliseconds; legacy turn dates above
// remain seconds. Optional invalid dates are omitted without losing the item.
func (entry *webUIHistoryEntry) UnmarshalJSON(raw []byte) error {
	type historyEntry webUIHistoryEntry
	decoded := struct {
		*historyEntry
		StartedAtMS   json.RawMessage `json:"startedAtMs"`
		CompletedAtMS json.RawMessage `json:"completedAtMs"`
		RecordedAtMS  json.RawMessage `json:"recordedAtMs"`
	}{historyEntry: (*historyEntry)(entry)}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	entry.StartedAtMS = webUIHistoryMilliseconds(decoded.StartedAtMS)
	entry.CompletedAtMS = webUIHistoryMilliseconds(decoded.CompletedAtMS)
	entry.RecordedAtMS = webUIHistoryMilliseconds(decoded.RecordedAtMS)
	return nil
}

func webUIHistoryMilliseconds(raw json.RawMessage) *int64 {
	var value int64
	if len(raw) == 0 || json.Unmarshal(raw, &value) != nil || value <= 0 || value > 253402300799999 {
		return nil
	}
	return &value
}

type webUIHistoryPage struct {
	Data           []webUIHistoryEntry `json:"data"`
	NextCursor     string              `json:"nextCursor,omitempty"`
	RefreshPending bool                `json:"refreshPending,omitempty"`
}
type webUIHistoryScope struct {
	Runtime, Thread string
	Generation      uint64
}
type webUIHistorySnapshot struct {
	id     string
	scope  webUIHistoryScope
	turn   codexadapter.TranscriptTurn
	source webUIToolTarget
	// Only fingerprints and ordering metadata survive sanitization. Keeping
	// them with the snapshot permits later pages to recover timestamps after
	// incremental index backfill without retaining the original message text.
	timestampQueries []rolloutTimestampQuery
	recordedTimes    []*int64
	bytes            int
	created, used    time.Time
}
type webUIHistoryPosition struct {
	scope            webUIHistoryScope
	direction        string
	snapshot         string
	index            int
	nativeCursor     string
	anchorTurn       string
	anchorQuery      rolloutTimestampQuery
	anchorCandidates []rolloutTimestampQuery
	done             bool
	created          time.Time
}
type webUIHistoryCache struct {
	mu          sync.Mutex
	snapshots   map[string]*webUIHistorySnapshot
	cursors     map[string]webUIHistoryPosition
	bytes       int
	active      map[webUIHistoryScope]*webUIActivePreview
	activeBytes int
}

func (c *webUIHistoryCache) forgetSession(runtimeID, threadID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for scope := range c.active {
		if scope.Runtime == runtimeID && scope.Thread == threadID {
			c.dropActiveLocked(scope)
		}
	}
	for id, snapshot := range c.snapshots {
		if snapshot.scope.Runtime == runtimeID && snapshot.scope.Thread == threadID {
			c.bytes -= snapshot.bytes
			delete(c.snapshots, id)
		}
	}
	for id, cursor := range c.cursors {
		if cursor.scope.Runtime == runtimeID && cursor.scope.Thread == threadID {
			delete(c.cursors, id)
		}
	}
}

type webUIHistoryTimestampTarget struct {
	snapshot *webUIHistorySnapshot
	index    int
}

func (c *webUIHistoryCache) recordedAt(snapshot *webUIHistorySnapshot, index int) *int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return snapshot.recordedTimes[index]
}

func (c *webUIHistoryCache) rememberRecorded(targets []webUIHistoryTimestampTarget, entries []webUIHistoryEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, target := range targets {
		if entries[i].RecordedAtMS != nil && target.snapshot.recordedTimes[target.index] == nil {
			// Snapshots pin both item identity and its first verified saved
			// record time, including when an active turn subsequently grows.
			target.snapshot.recordedTimes[target.index] = entries[i].RecordedAtMS
		}
	}
}

func (c *webUIHistoryCache) prune(now time.Time) {
	if c.snapshots == nil {
		c.snapshots = make(map[string]*webUIHistorySnapshot)
		c.cursors = make(map[string]webUIHistoryPosition)
	}
	for id, snapshot := range c.snapshots {
		if now.Sub(snapshot.created) >= webUIHistoryTTL {
			c.bytes -= snapshot.bytes
			delete(c.snapshots, id)
		}
	}
	for id, cursor := range c.cursors {
		if now.Sub(cursor.created) >= webUIHistoryTTL || (cursor.snapshot != "" && c.snapshots[cursor.snapshot] == nil) {
			delete(c.cursors, id)
		}
	}
}
func (c *webUIHistoryCache) position(scope webUIHistoryScope, request webUIHistoryRequest) (webUIHistoryPosition, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune(time.Now())
	if request.Cursor == "" {
		return webUIHistoryPosition{scope: scope, direction: request.Direction}, nil
	}
	position, ok := c.cursors[request.Cursor]
	if !ok || position.scope != scope || position.direction != request.Direction {
		return webUIHistoryPosition{}, validationError("Conversation page expired or belongs to another session. Refresh the conversation.")
	}
	return position, nil
}
func (c *webUIHistoryCache) continuation(position webUIHistoryPosition) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune(time.Now())
	if len(c.cursors) >= webUIHistoryCursors {
		var oldest string
		var age time.Time
		for id, value := range c.cursors {
			if oldest == "" || value.created.Before(age) {
				oldest, age = id, value.created
			}
		}
		delete(c.cursors, oldest)
	}
	id := "worker:" + uuid.NewString()
	position.created = time.Now()
	c.cursors[id] = position
	return id
}
func (c *webUIHistoryCache) snapshot(id string) (*webUIHistorySnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune(time.Now())
	snapshot := c.snapshots[id]
	if snapshot == nil {
		return nil, validationError("Conversation page expired. Refresh the conversation.")
	}
	snapshot.used = time.Now()
	return snapshot, nil
}
func (c *webUIHistoryCache) completed(scope webUIHistoryScope, turnID string) *webUIHistorySnapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune(time.Now())
	for _, snapshot := range c.snapshots {
		if snapshot.scope == scope && snapshot.turn.ID == turnID && webUIHistoryTerminal(snapshot.turn.Status) {
			snapshot.used = time.Now()
			return snapshot
		}
	}
	return nil
}
func (c *webUIHistoryCache) insert(scope webUIHistoryScope, turn codexadapter.TranscriptTurn, queries []rolloutTimestampQuery) (*webUIHistorySnapshot, error) {
	return c.insertFrom(scope, turn, queries, webUIToolTarget{})
}

func (c *webUIHistoryCache) insertFrom(scope webUIHistoryScope, turn codexadapter.TranscriptTurn, queries []rolloutTimestampQuery, source webUIToolTarget) (*webUIHistorySnapshot, error) {
	bytes := len(source.cursor)
	for _, item := range turn.Items {
		bytes += len(item) + 32
	}
	for _, query := range queries {
		bytes += len(query.TurnID) + len(query.ItemID) + len(query.Role) + len(query.Phase) + len(query.Digest) + len(query.ExpectedSequenceDigest) + 128
	}
	if bytes > webUIHistoryBytes {
		return nil, validationError("This source turn exceeds the bounded history cache. Use the Codex terminal to inspect it.")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prune(time.Now())
	for len(c.snapshots) >= webUIHistorySnapshots || c.bytes+bytes > webUIHistoryBytes {
		var oldest *webUIHistorySnapshot
		for _, snapshot := range c.snapshots {
			if oldest == nil || snapshot.used.Before(oldest.used) {
				oldest = snapshot
			}
		}
		if oldest == nil {
			break
		}
		c.bytes -= oldest.bytes
		delete(c.snapshots, oldest.id)
	}
	snapshot := &webUIHistorySnapshot{id: uuid.NewString(), scope: scope, turn: turn, source: source, timestampQueries: queries, recordedTimes: make([]*int64, len(turn.Items)), bytes: bytes, created: time.Now(), used: time.Now()}
	c.snapshots[snapshot.id] = snapshot
	c.bytes += bytes
	return snapshot, nil
}

func (a *Agent) webUIHistory(ctx context.Context, runtime protocol.Runtime, session protocol.Session, history webUIHistoryRequest) (json.RawMessage, error) {
	reply, err := a.dispatchWebUIActor(webUIActorCommand{ctx: ctx, runtime: runtime, session: session, history: &history})
	return reply.history, err
}
func (s *sessionActor) webUIHistory(request webUIActorCommand) (json.RawMessage, error) {
	ctx := request.ctx
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if request.runtime.ID != s.runtime.ID || request.runtime.Generation != s.runtime.Generation || request.session.ID != s.session.ID || request.session.ThreadID != s.session.ThreadID || request.session.WorkerID != s.agent.cfg.WorkerID || request.session.RuntimeID != s.runtime.ID || s.session.Archived || s.session.Deleted {
		return nil, validationError("The conversation target changed. Reconnect to refresh it.")
	}
	client, runtime, ok := s.agent.manager.Client(s.runtime.ID)
	if !ok || runtime.Generation != request.runtime.Generation || runtime.State != "running" {
		return nil, validationError("The conversation runtime is unavailable.")
	}
	if _, err := auth.CanonicalWorkspace(s.session.CWD, s.agent.cfg.AllowedWorkspaceRoots); err != nil {
		return nil, validationError("The conversation workspace is no longer allowed.")
	}
	if request.history.indexOnly {
		if request.history.Limit < 1 || request.history.Limit > 20 || request.history.Direction != "desc" || request.history.Cursor != "" {
			return nil, validationError("Invalid recent history request.")
		}
		return s.recentHistoryPage(request, client)
	}
	// Recheck source identity and the persisted workspace even for cache hits.
	// The browser separately validates authoritative live cwd on resume.
	thread, err := client.ReadThread(ctx, s.session.ThreadID, false)
	if err != nil {
		return nil, err
	}
	if thread.ID != s.session.ThreadID || !thread.UserSession() {
		return nil, validationError("The conversation is not a user session.")
	}
	if _, err := auth.CanonicalWorkspace(thread.CWD, s.agent.cfg.AllowedWorkspaceRoots); err != nil {
		return nil, validationError("The conversation workspace is no longer allowed.")
	}
	history := *request.history
	if history.tool != nil {
		return s.webUIToolDetail(ctx, client, runtime.LocalSocket, *history.tool)
	}
	if history.Limit < 1 || history.Limit > 20 || (history.Direction != "asc" && history.Direction != "desc") || len(history.Cursor) > 4096 {
		return nil, validationError("Invalid bounded conversation request.")
	}
	scope := s.historyScope()
	cache := &s.agent.webHistory
	if history.conversation {
		cache = &s.agent.webConversation
	}
	position, err := cache.position(scope, history)
	if err != nil {
		return nil, err
	}
	page := webUIHistoryPage{Data: make([]webUIHistoryEntry, 0, history.Limit)}
	queries := make([]rolloutTimestampQuery, 0, history.Limit)
	timestampTargets := make([]webUIHistoryTimestampTarget, 0, history.Limit)
	seenCursors := make(map[string]bool)
	var source webUIHistorySource
	defer func() {
		if source != nil {
			_ = source.Close()
		}
	}()
	for traversed := 0; len(page.Data) < history.Limit && !position.done; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var snapshot *webUIHistorySnapshot
		if position.snapshot != "" {
			snapshot, err = cache.snapshot(position.snapshot)
			if err != nil {
				return nil, err
			}
		} else {
			if traversed >= webUIHistoryPageTurns {
				break
			}
			traversed++
			if seenCursors[position.nativeCursor] {
				return nil, errors.New("Codex repeated a conversation cursor")
			}
			seenCursors[position.nativeCursor] = true
			metadata, readErr := client.ReadTranscriptTurnPage(ctx, s.session.ThreadID, position.nativeCursor, history.Direction, false)
			if readErr != nil {
				return nil, readErr
			}
			if len(metadata.Data) == 0 {
				if position.anchorTurn != "" {
					return nil, validationError("Conversation changed while it was loading. Refresh the conversation.")
				}
				position.done = true
				break
			}
			turn := metadata.Data[0]
			if position.anchorTurn != "" && turn.ID != position.anchorTurn {
				position.nativeCursor = metadata.NextCursor
				if position.nativeCursor == "" {
					return nil, validationError("Conversation changed while it was loading. Refresh the conversation.")
				}
				continue
			}
			target := webUIToolTarget{turn: turn.ID, cursor: position.nativeCursor, direction: history.Direction}
			var preview *webUIActivePreview
			if webUIHistoryTerminal(turn.Status) {
				cache.finishActive(scope, turn.ID)
				snapshot = cache.completed(scope, turn.ID)
			} else if !history.conversation && s.agent.cfg.AgentKind != "claude" && s.session.ActiveTurnID == turn.ID {
				if ready, _ := s.agent.manager.webUIObserverState(runtime, client, scope.Thread); ready {
					preview = cache.activePreview(scope, turn.ID, true)
					snapshot, err = preview.freeze(cache, scope, turn, target)
					if err != nil {
						return nil, err
					}
				}
			}
			if snapshot == nil {
				if source == nil {
					source, err = s.openWebUITranscript(ctx, client, runtime.LocalSocket, nil, history.conversation)
					if err != nil {
						return nil, err
					}
				}
				full, readErr := source.ReadPage(ctx, s.session.ThreadID, position.nativeCursor, history.Direction)
				if readErr != nil {
					return nil, errors.Join(errWebUIHistorySource, readErr)
				}
				if len(full.Data) != 1 || full.Data[0].ID != turn.ID {
					return nil, validationError("Conversation changed while it was loading. Refresh the conversation.")
				}
				turn = full.Data[0]
				var fingerprints []rolloutTimestampQuery
				if history.conversation {
					turn.Items, err = webUIConversationItems(turn.Items, s.agent.redactor)
				} else {
					fingerprints = webUIHistoryTimestampQueries(turn)
					turn.Items, err = webUISanitizeHistoryItems(s.agent.redactor, turn.Items)
				}
				if err != nil {
					return nil, err
				}
				snapshot, err = cache.insertFrom(scope, turn, fingerprints, target)
				if err != nil {
					return nil, err
				}
				if preview != nil {
					cache.seedActive(scope, preview, snapshot)
					s.historySeedBacklog = len(s.eventQueue)
				}
			}
			position.snapshot = snapshot.id
			position.nativeCursor = metadata.NextCursor
			position.index = 0
			if history.Direction == "desc" {
				position.index = len(snapshot.turn.Items) - 1
			}
			if position.anchorTurn != "" {
				// Find the exact native item, or a uniquely matching redacted
				// message when old Codex versions synthesize IDs on replay.
				if index := recentHistoryAnchorIndex(snapshot.turn.Items, position); index >= 0 {
					position.index = index - 1
				}
				position.anchorTurn = ""
				position.anchorCandidates = nil
			}
		}
		for position.index >= 0 && position.index < len(snapshot.turn.Items) && len(page.Data) < history.Limit {
			entry := webUIHistoryEntry{TurnID: snapshot.turn.ID, Item: snapshot.turn.Items[position.index]}
			if !history.conversation {
				if history.tools != nil {
					entry.Item, err = history.tools.attachPreview(entry.Item, snapshot.source, s.agent.redactor, true)
					if err != nil {
						return nil, err
					}
				}
				entry.RecordedAtMS = cache.recordedAt(snapshot, position.index)
				entry.TurnStartedAt = webUIHistoryTimestamp(snapshot.turn.StartedAt)
				entry.TurnCompletedAt = webUIHistoryTimestamp(snapshot.turn.CompletedAt)
				entry.TurnStatus = snapshot.turn.Status
				webUIHistoryNativeItemTiming(&entry)
				queries = append(queries, snapshot.timestampQueries[position.index])
				timestampTargets = append(timestampTargets, webUIHistoryTimestampTarget{snapshot, position.index})
			}
			page.Data = append(page.Data, entry)
			if history.Direction == "desc" {
				position.index--
			} else {
				position.index++
			}
		}
		if position.index < 0 || position.index >= len(snapshot.turn.Items) {
			position.snapshot = ""
			position.done = position.nativeCursor == ""
		}
	}
	if !position.done {
		page.NextCursor = cache.continuation(position)
	}
	if !history.conversation && history.timestamps != nil {
		if work := s.deferredWebUIHistoryTimestamps(client, thread, page.Data, queries, timestampTargets); work != nil {
			select {
			case history.timestamps <- work:
			default: // Optional timing work must never hold up the transcript.
			}
		}
	} else if !history.conversation {
		s.enrichWebUIHistoryTimestamps(client, thread, page.Data, queries)
	}
	if !history.conversation {
		cache.rememberRecorded(timestampTargets, page.Data)
	}
	raw, err := json.Marshal(page)
	if err != nil {
		return nil, err
	}
	if len(raw) > webUIHistoryPageBytes {
		return nil, validationError("Conversation page exceeds the display limit.")
	}
	return raw, nil
}

func webUIHistoryTerminal(status string) bool {
	return status == "completed" || status == "interrupted" || status == "failed"
}

func webUIHistoryTimestamp(value *int64) *int64 {
	if value == nil || *value <= 0 || *value > 253402300799 {
		return nil
	}
	return value
}

func webUIHistoryNativeItemTiming(entry *webUIHistoryEntry) {
	var item struct {
		StartedAtMS   json.RawMessage `json:"startedAtMs"`
		CompletedAtMS json.RawMessage `json:"completedAtMs"`
		RecordedAtMS  json.RawMessage `json:"recordedAtMs"`
	}
	if json.Unmarshal(entry.Item, &item) != nil {
		return
	}
	entry.StartedAtMS = webUIHistoryMilliseconds(item.StartedAtMS)
	entry.CompletedAtMS = webUIHistoryMilliseconds(item.CompletedAtMS)
	if entry.RecordedAtMS == nil {
		entry.RecordedAtMS = webUIHistoryMilliseconds(item.RecordedAtMS)
	}
}

func webUISanitizeHistoryItems(redactor *auth.Redactor, items []json.RawMessage) ([]json.RawMessage, error) {
	result := make([]json.RawMessage, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, raw := range items {
		var item struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		}
		if json.Unmarshal(raw, &item) != nil || item.ID == "" || len(item.ID) > 512 || item.Type == "" || len(item.Type) > 128 || seen[item.ID] {
			return nil, errors.New("Codex returned invalid transcript item identity")
		}
		seen[item.ID] = true
		visible, err := redactWebUIJSON(redactor, raw)
		if err != nil {
			return nil, err
		}
		if len(visible) > webUIHistoryItemBytes {
			// Never retain attachments or giant tool buffers just to render a
			// bounded transcript page. Preserve identity without exposing a
			// partial credential caused by truncating before redaction.
			notice := fmt.Sprintf("This %s entry exceeds the Web UI display limit. View it in the Codex terminal.", item.Type)
			placeholder := map[string]any{"id": item.ID, "type": item.Type, "text": notice, "displayNotice": notice}
			var source map[string]json.RawMessage
			_ = json.Unmarshal(visible, &source)
			for _, key := range []string{"status", "createdAt", "phase", "role"} {
				if len(source[key]) <= 256 && len(source[key]) > 0 {
					placeholder[key] = source[key]
				}
			}
			for _, key := range []string{"startedAtMs", "completedAtMs", "recordedAtMs"} {
				if value := webUIHistoryMilliseconds(source[key]); value != nil {
					placeholder[key] = *value
				}
			}
			if item.Type == "reasoning" {
				placeholder["summary"] = []string{notice}
			}
			visible, err = json.Marshal(placeholder)
			if err != nil {
				return nil, err
			}
		}
		result = append(result, visible)
	}
	return result, nil
}
