package worker

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/iaia/telegramgw/internal/codexadapter"
	"github.com/iaia/telegramgw/internal/protocol"
	"github.com/iaia/telegramgw/internal/workerdb"
)

// Retain only a bounded, redacted recent transcript. Full tool data remains
// in the native history source and is retrieved only on demand.
const (
	recentHistoryRows  = 40
	recentHistoryBytes = 3 << 20
)

var bucketRecentHistory = []byte("webui_recent_history")

type recentHistoryTurn struct {
	ID          string          `json:"id"`
	Status      string          `json:"status"`
	StartedAt   *int64          `json:"startedAt,omitempty"`
	CompletedAt *int64          `json:"completedAt,omitempty"`
	Error       *protocol.Error `json:"error,omitempty"`
}
type recentHistoryRecord struct {
	SessionID  string              `json:"session"`
	Generation uint64              `json:"generation"`
	Latest     recentHistoryTurn   `json:"latest"`
	Rows       []webUIHistoryEntry `json:"rows"`
	// Complete indicates that the recent head is reconciled, even when older entries have been evicted.
	Complete bool `json:"complete"`
}
type recentHistoryWarmResult struct {
	scope    webUIHistoryScope
	revision uint64
	record   *recentHistoryRecord
}

func (s *Store) loadRecentHistory(session protocol.Session) *recentHistoryRecord {
	var record *recentHistoryRecord
	_ = s.db.View(func(tx *workerdb.Tx) error {
		if bucket := tx.Bucket(bucketRecentHistory); bucket != nil {
			raw := bucket.Get(sessionKey(session.RuntimeID, session.ThreadID))
			if len(raw) > 0 && len(raw) <= recentHistoryBytes+(64<<10) {
				var saved recentHistoryRecord
				if json.Unmarshal(raw, &saved) == nil && saved.SessionID == session.ID && len(saved.Rows) <= recentHistoryRows {
					record = &saved
				}
			}
		}
		return nil
	})
	return record
}

func (s *Store) saveRecentHistory(session protocol.Session, record *recentHistoryRecord) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	if len(raw) > recentHistoryBytes+(64<<10) {
		return errors.New("recent transcript exceeds its bound")
	}
	return s.db.Update(func(tx *workerdb.Tx) error {
		key := sessionKey(session.RuntimeID, session.ThreadID)
		var current protocol.Session
		if json.Unmarshal(tx.Bucket(bucketSessions).Get(key), &current) != nil || current.ID != session.ID || current.Deleted || current.Archived {
			return nil
		}
		bucket, err := tx.CreateBucketIfNotExists(bucketRecentHistory)
		if err != nil {
			return err
		}
		return bucket.Put(key, raw)
	})
}

func purgeRecentHistory(tx *workerdb.Tx, runtimeID, threadID string) error {
	if bucket := tx.Bucket(bucketRecentHistory); bucket != nil {
		return bucket.Delete(sessionKey(runtimeID, threadID))
	}
	return nil
}

func (s *sessionActor) recentHistoryRecord() *recentHistoryRecord {
	if !s.recentLoaded {
		s.recentLoaded = true
		s.recent = s.agent.store.loadRecentHistory(s.session)
	}
	if s.recent == nil {
		s.recent = &recentHistoryRecord{SessionID: s.session.ID, Generation: s.runtime.Generation}
	}
	return s.recent
}

func (s *sessionActor) invalidateRecentHistory() {
	s.recent = nil
	s.recentLoaded = true
	s.recentRevision++
	_ = s.agent.store.db.Update(func(tx *workerdb.Tx) error { return purgeRecentHistory(tx, s.runtime.ID, s.session.ThreadID) })
}

func (s *sessionActor) saveRecentHistory() {
	s.recentRevision++
	if err := s.agent.store.saveRecentHistory(s.session, s.recent); err != nil && s.agent.log != nil {
		s.agent.log.Warn("Could not persist recent transcript", "session_id", s.session.ID)
	}
}

func recentItemID(raw json.RawMessage) string {
	var identity webUIToolIdentity
	_ = json.Unmarshal(raw, &identity)
	return identity.ID
}

func (r *recentHistoryRecord) add(entry webUIHistoryEntry) {
	id := recentItemID(entry.Item)
	if id == "" {
		return
	}
	for i := range r.Rows {
		if r.Rows[i].TurnID == entry.TurnID && recentItemID(r.Rows[i].Item) == id {
			old := r.Rows[i]
			var previous, next struct {
				Complete bool `json:"_complete"`
			}
			_ = json.Unmarshal(old.Item, &previous)
			_ = json.Unmarshal(entry.Item, &next)
			if previous.Complete && !next.Complete {
				return
			}
			entry.Item = webUIMergeActiveItem(old.Item, entry.Item)
			if entry.StartedAtMS == nil {
				entry.StartedAtMS = old.StartedAtMS
			}
			r.Rows[i] = entry
			r.trim()
			return
		}
	}
	r.Rows = append(r.Rows, entry)
	r.trim()
}

func (r *recentHistoryRecord) trim() {
	bytes := 0
	start := len(r.Rows)
	for start > 0 && len(r.Rows)-start < recentHistoryRows {
		bytes += len(r.Rows[start-1].Item) + 512
		if bytes > recentHistoryBytes {
			break
		}
		start--
	}
	if start > 0 {
		r.Rows = append([]webUIHistoryEntry(nil), r.Rows[start:]...)
	}
}

func (s *sessionActor) recentItem(record *recentHistoryRecord, turn string, item webUIObservedItem, complete bool) {
	projected, err := webUIProjectTranscript(s.agent.redactor, nil, false)(item.Item)
	if err != nil {
		return
	}
	visible, err := webUISanitizeHistoryItems(s.agent.redactor, []json.RawMessage{projected})
	if err != nil {
		return
	}
	raw := visible[0]
	if complete {
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) == nil {
			fields["_complete"] = json.RawMessage("true")
			if encoded, err := json.Marshal(fields); err == nil && len(encoded) <= webUIHistoryItemBytes {
				raw = encoded
			}
		}
	}
	entry := webUIHistoryEntry{TurnID: turn, Item: raw, StartedAtMS: webUIHistoryMilliseconds(item.StartedAtMS), CompletedAtMS: webUIHistoryMilliseconds(item.CompletedAtMS), TurnStartedAt: record.Latest.StartedAt, TurnStatus: record.Latest.Status}
	webUIHistoryNativeItemTiming(&entry)
	if started := webUIHistoryMilliseconds(item.StartedAtMS); started != nil {
		entry.StartedAtMS = started
	}
	if ended := webUIHistoryMilliseconds(item.CompletedAtMS); ended != nil {
		entry.CompletedAtMS = ended
	}
	record.add(entry)
}

func (s *sessionActor) observeRecentHistory(event codexadapter.Event) {
	if s.agent.cfg.AgentKind == "claude" || event.ThreadID != s.session.ThreadID || s.session.Archived || s.session.Deleted {
		return
	}
	if event.Kind == "thread_closed" {
		if r := s.recentHistoryRecord(); r.Latest.ID != "" {
			r.Complete = false
			r.Generation = 0 // Subscription continuity was lost.
			s.saveRecentHistory()
		}
		return
	}
	if event.Kind == "thread_deleted" || event.Method == "thread/reverted" || event.Method == "thread/archived" || event.Method == "thread/history/recovered" {
		s.invalidateRecentHistory()
		return
	}
	if event.Kind != "turn_started" && event.Kind != "turn_completed" && event.Kind != "turn_failed" && event.Kind != "turn_interrupted" && event.Method != "item/started" && event.Method != "item/completed" {
		return
	}
	if event.TurnID == "" || len(event.TurnID) > 512 {
		return
	}
	if event.Kind != "turn_started" && event.TurnID != s.session.ActiveTurnID {
		return
	}
	r := s.recentHistoryRecord()
	if r.Generation != s.runtime.Generation {
		// A native restart can leave an unobserved gap in the previous tail.
		r = &recentHistoryRecord{SessionID: s.session.ID, Generation: s.runtime.Generation}
		s.recent = r
	}
	if r.Latest.ID != event.TurnID {
		r.Latest = recentHistoryTurn{ID: event.TurnID, Status: "inProgress"}
		r.Complete = event.Kind == "turn_started" && (len(r.Rows) == 0 || r.Complete)
	}
	switch event.Kind {
	case "turn_started":
		var p struct {
			Turn struct {
				StartedAt *int64
				Items     []json.RawMessage
			}
		}
		if json.Unmarshal(event.Params, &p) != nil {
			return
		}
		r.Latest.StartedAt = webUIHistoryTimestamp(p.Turn.StartedAt)
		for _, raw := range p.Turn.Items {
			s.recentItem(r, event.TurnID, webUIObservedItem{Item: raw}, false)
		}
	case "turn_completed", "turn_failed", "turn_interrupted":
		status := "completed"
		if event.Kind == "turn_failed" || event.State == "failed" {
			status = "failed"
		}
		if event.Kind == "turn_interrupted" || event.State == "interrupted" {
			status = "interrupted"
		}
		r.Latest.Status = status
		var p struct{ Turn struct{ CompletedAt *int64 } }
		_ = json.Unmarshal(event.Params, &p)
		r.Latest.CompletedAt = webUIHistoryTimestamp(p.Turn.CompletedAt)
		if status == "failed" {
			message := publicTurnErrorMessage(s.agent.redactor, event.PublicErrorMessage)
			if message == "" {
				message = s.turnErrorMessage
			}
			if message != "" {
				r.Latest.Error = &protocol.Error{Message: message}
			}
		}
		for i := range r.Rows {
			if r.Rows[i].TurnID == event.TurnID {
				r.Rows[i].TurnStatus = status
				r.Rows[i].TurnCompletedAt = r.Latest.CompletedAt
			}
		}
	default:
		var p webUIObservedItem
		if json.Unmarshal(event.Params, &p) != nil {
			return
		}
		s.recentItem(r, event.TurnID, p, event.Method == "item/completed")
	}
	s.saveRecentHistory()
}

// A disposable background reader does not occupy the actor or browser lane.
func (s *sessionActor) warmRecentHistory(client *codexadapter.Client) {
	if s.recentWarming || time.Since(s.recentAttempt) < 10*time.Second || (client.LocalSocket() == "" && s.agent.historySource == nil) || s.agent.webHistoryWarm == nil {
		return
	}
	select {
	case s.agent.webHistoryWarm <- struct{}{}:
	default:
		return
	}
	s.recentWarming = true
	s.recentAttempt = time.Now()
	if s.recentResults == nil {
		s.recentResults = make(chan recentHistoryWarmResult, 1)
	}
	results, scope, revision, sessionID, socket := s.recentResults, s.historyScope(), s.recentRevision, s.session.ID, client.LocalSocket()
	a := s.agent
	a.group.Go(func() {
		defer func() { <-a.webHistoryWarm }()
		ctx, cancel := context.WithTimeout(a.ctx, 60*time.Second)
		defer cancel()
		record := readRecentHistory(ctx, a, socket, scope, sessionID)
		select {
		case results <- recentHistoryWarmResult{scope: scope, revision: revision, record: record}:
		case <-a.ctx.Done():
		}
	})
}

func readRecentHistory(ctx context.Context, a *Agent, socket string, scope webUIHistoryScope, sessionID string) *recentHistoryRecord {
	var source webUIHistorySource
	var err error
	if a.historySource != nil {
		source, err = a.historySource(ctx, socket)
	} else {
		source, err = codexadapter.OpenProjectedTranscriptSource(ctx, socket, webUIProjectTranscript(a.redactor, nil, false))
	}
	if err != nil {
		return nil
	}
	defer source.Close()
	page, err := source.ReadPage(ctx, scope.Thread, "", "desc")
	if err != nil {
		return nil
	}
	r := &recentHistoryRecord{SessionID: sessionID, Generation: scope.Generation, Complete: true}
	if len(page.Data) == 0 {
		return r
	}
	turn := page.Data[0]
	r.Latest = recentHistoryTurn{ID: turn.ID, Status: turn.Status, StartedAt: turn.StartedAt, CompletedAt: turn.CompletedAt}
	if turn.Error != nil {
		if message := publicTurnErrorMessage(a.redactor, turn.Error.Message); message != "" {
			r.Latest.Error = &protocol.Error{Message: message}
		}
	}
	for scanned := 0; ; scanned++ {
		start := max(0, len(turn.Items)-recentHistoryRows)
		var entries []webUIHistoryEntry
		// Native projection strips large tool bodies; test/legacy sources use
		// the same projection before any bytes enter the persistent index.
		for _, raw := range turn.Items[start:] {
			projected := raw
			var identity struct{ ToolPreview bool }
			if json.Unmarshal(raw, &identity) != nil {
				return nil
			}
			if !identity.ToolPreview {
				var err error
				projected, err = webUIProjectTranscript(a.redactor, nil, false)(raw)
				if err != nil {
					return nil
				}
			}
			rows, err := webUISanitizeHistoryItems(a.redactor, []json.RawMessage{projected})
			if err != nil {
				return nil
			}
			entry := webUIHistoryEntry{TurnID: turn.ID, Item: rows[0], TurnStatus: turn.Status, TurnStartedAt: turn.StartedAt, TurnCompletedAt: turn.CompletedAt}
			webUIHistoryNativeItemTiming(&entry)
			entries = append(entries, entry)
		}
		r.Rows = append(entries, r.Rows...)
		r.trim()
		if len(r.Rows) >= 20 || page.NextCursor == "" || scanned >= 2 {
			break
		}
		older, err := source.ReadPage(ctx, scope.Thread, page.NextCursor, "desc")
		if err != nil || len(older.Data) == 0 || older.Data[0].ID == turn.ID || older.NextCursor == page.NextCursor {
			break
		}
		page = older
		turn = page.Data[0]
	}
	return r
}

func (s *sessionActor) acceptRecentHistory(result recentHistoryWarmResult) {
	s.recentWarming = false
	s.recentAttempt = time.Now()
	if result.record == nil || result.scope != s.historyScope() || s.session.Archived || s.session.Deleted {
		return
	}
	if s.session.ActiveTurnID != "" && (result.record.Latest.ID != s.session.ActiveTurnID || result.record.Latest.Status != "inProgress") {
		return
	}
	if result.revision != s.recentRevision {
		// A live notification could have arrived while the native source was
		// reading. Extend its prefix only at a proven shared item identity;
		// live content and status always win at and after that boundary.
		current := s.recent
		if current == nil || current.Generation != result.scope.Generation || current.Latest.ID != result.record.Latest.ID || len(current.Rows) == 0 || len(current.Rows) >= 20 {
			return
		}
		first := current.Rows[0]
		matched := -1
		for i, entry := range result.record.Rows {
			if entry.TurnID == first.TurnID && recentItemID(entry.Item) == recentItemID(first.Item) {
				matched = i
				break
			}
		}
		if matched < 0 {
			return
		}
		current.Rows = append(append([]webUIHistoryEntry(nil), result.record.Rows[:matched]...), current.Rows...)
		current.Complete = true
		current.trim()
		s.saveRecentHistory()
		return
	}
	// Give queued observer events priority over a read whose native message
	// identities may have been synthesized from the journal.
	if len(s.eventQueue) > 0 {
		return
	}
	s.recent = result.record
	s.recentLoaded = true
	s.saveRecentHistory()
}

// The browser has already verified the live native session on resume.
func (s *sessionActor) recentHistoryPage(request webUIActorCommand, client *codexadapter.Client) (json.RawMessage, error) {
	if s.agent.cfg.AgentKind == "claude" {
		return nil, nil
	}
	ready, _ := s.agent.manager.webUIObserverState(s.runtime, client, s.session.ThreadID)
	if !ready {
		return nil, nil
	}
	r := s.recentHistoryRecord()
	active := s.session.ActiveTurnID
	valid := r.Latest.ID != "" && ((active != "" && r.Latest.ID == active && r.Latest.Status == "inProgress") || (active == "" && s.session.State != "running" && webUIHistoryTerminal(r.Latest.Status)))
	empty := r.Complete && r.Generation == s.runtime.Generation && r.Latest.ID == "" && active == "" && s.session.State != "running"
	stale := !empty && (r.Generation != s.runtime.Generation || !valid || (!r.Complete && len(r.Rows) < 20))
	if stale {
		s.warmRecentHistory(client)
	}
	if !valid && !empty && client.LocalSocket() == "" && s.agent.historySource == nil {
		return nil, nil
	}
	if active == "" && s.session.State == "running" {
		return nil, nil
	}
	if request.history.metadata {
		if active != "" && !valid {
			return json.Marshal(map[string]any{"data": []recentHistoryTurn{{ID: active, Status: "inProgress"}}})
		}
		if valid {
			return json.Marshal(map[string]any{"data": []recentHistoryTurn{r.Latest}})
		}
		return json.Marshal(map[string]any{"data": []recentHistoryTurn{}})
	}
	page := webUIHistoryPage{Data: []webUIHistoryEntry{}, RefreshPending: stale}
	if !valid {
		if page.RefreshPending {
			// A user can explicitly try the native source while a cold index
			// is being prepared; automatic polling never expands this cursor.
			page.NextCursor = s.agent.webHistory.continuation(webUIHistoryPosition{scope: s.historyScope(), direction: "desc"})
		}
		return json.Marshal(page)
	}
	for i := len(r.Rows) - 1; i >= 0 && len(page.Data) < request.history.Limit; i-- {
		entry := r.Rows[i]
		if request.history.tools != nil {
			var err error
			entry.Item, err = request.history.tools.attachPreview(entry.Item, webUIToolTarget{turn: entry.TurnID, direction: "desc"}, s.agent.redactor, true)
			if err != nil {
				return nil, err
			}
		}
		page.Data = append(page.Data, entry)
	}
	if len(page.Data) > 0 {
		oldest := page.Data[len(page.Data)-1]
		position := webUIHistoryPosition{scope: s.historyScope(), direction: "desc", anchorTurn: oldest.TurnID, anchorQuery: webUIHistoryTimestampQuery(oldest.TurnID, oldest.Item)}
		for i := len(page.Data) - 2; i >= 0 && page.Data[i].TurnID == oldest.TurnID; i-- {
			position.anchorCandidates = append(position.anchorCandidates, webUIHistoryTimestampQuery(oldest.TurnID, page.Data[i].Item))
		}
		page.NextCursor = s.agent.webHistory.continuation(position)
	}
	return json.Marshal(page)
}

func recentHistoryAnchorIndex(items []json.RawMessage, position webUIHistoryPosition) int {
	// Older Codex versions can replace a live message UUID with a synthetic
	// ID on replay. Prefer the oldest exact or uniquely matching boundary,
	// then another visible item in the same turn if the oldest has no match.
	queries := append([]rolloutTimestampQuery{position.anchorQuery}, position.anchorCandidates...)
	for _, anchor := range queries {
		match := -1
		for i, raw := range items {
			if recentItemID(raw) == anchor.ItemID && anchor.ItemID != "" {
				return i
			}
			if anchor.Digest == "" {
				continue
			}
			query := webUIHistoryTimestampQuery(position.anchorTurn, raw)
			if query.Digest == anchor.Digest && query.Role == anchor.Role && query.Phase == anchor.Phase {
				if match >= 0 {
					match = -2
				} else if match != -2 {
					match = i
				}
			}
		}
		if match >= 0 {
			return match
		}
	}
	return -1
}
