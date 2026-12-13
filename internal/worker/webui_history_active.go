package worker

import (
	"encoding/json"
	"time"

	"github.com/iaia/telegramgw/internal/codexadapter"
)

// The durable observer follows turns even with no browser attached. Keep a
// separate bounded working set so ordinary pagination cannot evict a long
// running turn just because its last immutable page expired.
const (
	webUIActiveBytes     = 16 << 20
	webUIActiveTurnBytes = 8 << 20
	webUIActiveTurns     = 32
)

type webUIActiveRow struct {
	item     json.RawMessage
	query    rolloutTimestampQuery
	kind     string
	complete bool
}

func (r webUIActiveRow) size() int {
	// Account for the item index, slice and timestamp metadata as well as JSON.
	return len(r.item) + len(r.kind) + len(r.query.ItemID) + len(r.query.Phase) + len(r.query.Digest) + len(r.query.ExpectedSequenceDigest) + 384
}

// The session actor serializes updates and reads of a turn. Cache membership,
// byte accounting and eviction are shared across actors and protected by mu.
// An evicted or invalidated preview cannot put itself back after a slow read.
type webUIActivePreview struct {
	turn     string
	ready    bool
	rows     []webUIActiveRow
	byID     map[string]int
	snapshot string
	bytes    int
	used     time.Time
}

func (c *webUIHistoryCache) dropActiveLocked(scope webUIHistoryScope) {
	if p := c.active[scope]; p != nil {
		c.activeBytes -= p.bytes
		delete(c.active, scope)
	}
}

func (c *webUIHistoryCache) dropActive(scope webUIHistoryScope, turn string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.active[scope]; p != nil && (turn == "" || p.turn == turn) {
		c.dropActiveLocked(scope)
	}
}

// On completion only paging cursors issued to existing viewers can still
// need an in-progress snapshot. A fresh open must use the final source.
func (c *webUIHistoryCache) finishActive(scope webUIHistoryScope, turn string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.active[scope]; p != nil && p.turn == turn {
		c.dropActiveLocked(scope)
	}
snapshots:
	for id, snapshot := range c.snapshots {
		if snapshot.scope != scope || snapshot.turn.ID != turn || snapshot.turn.Status != "inProgress" {
			continue
		}
		for _, cursor := range c.cursors {
			if cursor.snapshot == id {
				continue snapshots
			}
		}
		c.bytes -= snapshot.bytes
		delete(c.snapshots, id)
	}
}

func (c *webUIHistoryCache) trimActiveLocked(keep webUIHistoryScope) {
	for len(c.active) > webUIActiveTurns || c.activeBytes > webUIActiveBytes {
		var oldest webUIHistoryScope
		var used time.Time
		for scope, p := range c.active {
			if scope != keep && (used.IsZero() || p.used.Before(used)) {
				oldest, used = scope, p.used
			}
		}
		c.dropActiveLocked(oldest)
	}
}

func (c *webUIHistoryCache) activePreview(scope webUIHistoryScope, turn string, create bool) *webUIActivePreview {
	c.mu.Lock()
	defer c.mu.Unlock()
	if p := c.active[scope]; p != nil && p.turn == turn {
		p.used = time.Now()
		return p
	}
	if !create {
		return nil
	}
	if c.active == nil {
		c.active = make(map[webUIHistoryScope]*webUIActivePreview)
	}
	c.dropActiveLocked(scope)
	p := &webUIActivePreview{turn: turn, byID: make(map[string]int), used: time.Now()}
	c.active[scope] = p
	c.trimActiveLocked(scope)
	return p
}

// freeze creates an immutable view for paging. Rows are replaced, never
// edited in place, so existing cursors can safely share their redacted bytes.
func (p *webUIActivePreview) freeze(c *webUIHistoryCache, scope webUIHistoryScope, turn codexadapter.TranscriptTurn, target webUIToolTarget) (*webUIHistorySnapshot, error) {
	if !p.ready || len(p.rows) == 0 {
		return nil, nil
	}
	if p.snapshot != "" {
		if snapshot, err := c.snapshot(p.snapshot); err == nil {
			return snapshot, nil
		}
	}
	turn.Items = make([]json.RawMessage, len(p.rows))
	queries := make([]rolloutTimestampQuery, len(p.rows))
	for i, row := range p.rows {
		turn.Items[i], queries[i] = row.item, row.query
	}
	webUIHistoryTimestampSequence(queries)
	snapshot, err := c.insertFrom(scope, turn, queries, target)
	if err == nil {
		p.snapshot = snapshot.id
	}
	return snapshot, err
}

// Joining halfway through a turn needs one projected read for the missing
// prefix. Never start a cache from an arbitrary item notification alone.
func (c *webUIHistoryCache) seedActive(scope webUIHistoryScope, p *webUIActivePreview, snapshot *webUIHistorySnapshot) {
	if snapshot.turn.Status != "inProgress" || snapshot.bytes > webUIActiveTurnBytes {
		c.dropActive(scope, p.turn)
		return
	}
	for i, item := range snapshot.turn.Items {
		var identity struct {
			ID, Type    string
			Status      json.RawMessage
			ToolPreview bool
		}
		if json.Unmarshal(item, &identity) != nil || snapshot.timestampQueries[i].ItemID != identity.ID || (webUIToolType(identity.Type) && !identity.ToolPreview) {
			c.dropActive(scope, p.turn)
			return
		}
		var status string
		_ = json.Unmarshal(identity.Status, &status)
		query := snapshot.timestampQueries[i]
		row := webUIActiveRow{item: item, query: query, kind: identity.Type, complete: webUIHistoryTerminal(status) || query.Digest != ""}
		if !c.putActive(scope, p, row) {
			return
		}
	}
	p.ready, p.snapshot = true, snapshot.id
}

func (c *webUIHistoryCache) putActive(scope webUIHistoryScope, p *webUIActivePreview, row webUIActiveRow) bool {
	index, exists := p.byID[row.query.ItemID]
	size := row.size()
	if exists {
		old := p.rows[index]
		if old.kind != row.kind {
			c.dropActive(scope, p.turn)
			return false
		}
		if old.complete && !row.complete {
			return true
		}
		row.item = webUIMergeActiveItem(old.item, row.item)
		size = row.size() - old.size()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.active[scope] != p {
		return false
	}
	if p.bytes+size > webUIActiveTurnBytes {
		// A partial prefix would silently lose messages on reconnect.
		c.dropActiveLocked(scope)
		return false
	}
	if exists {
		p.rows[index] = row
	} else {
		p.byID[row.query.ItemID] = len(p.rows)
		p.rows = append(p.rows, row)
	}
	p.snapshot = ""
	p.bytes += size
	c.activeBytes += size
	c.trimActiveLocked(scope)
	return true
}

// A completion can omit the command or name from its start. Only carry over
// preview fields, never earlier outcomes, raw input, output or tool references.
func webUIMergeActiveItem(previous, current json.RawMessage) json.RawMessage {
	var before, after map[string]json.RawMessage
	if json.Unmarshal(previous, &before) != nil || json.Unmarshal(current, &after) != nil {
		return current
	}
	for _, k := range []string{"command", "server", "namespace", "tool", "toolName", "name", "query", "action", "changes", "startedAtMs", "createdAt"} {
		if len(before[k]) > 0 && len(after[k]) == 0 {
			after[k] = before[k]
		}
	}
	if merged, err := json.Marshal(after); err == nil && len(merged) <= webUIHistoryItemBytes {
		return merged
	}
	return current
}

func (s *sessionActor) historyScope() webUIHistoryScope {
	return webUIHistoryScope{Runtime: s.runtime.ID, Generation: s.runtime.Generation, Thread: s.session.ThreadID}
}

type webUIObservedItem struct {
	Item, StartedAtMS, CompletedAtMS json.RawMessage
}

func (s *sessionActor) observeWebUIHistory(event codexadapter.Event) {
	if event.ThreadID != s.session.ThreadID || s.agent.cfg.AgentKind == "claude" {
		return
	}
	c, scope := &s.agent.webHistory, s.historyScope()
	switch event.Kind {
	case "thread_closed", "thread_deleted":
		c.dropActive(scope, "")
		return
	case "turn_completed", "turn_failed", "turn_interrupted":
		if event.TurnID != "" {
			c.finishActive(scope, event.TurnID)
		}
		return
	}
	if s.session.Archived {
		return
	}
	switch event.Method {
	case "thread/archived", "thread/reverted":
		c.dropActive(scope, "")
	case "turn/started":
		if event.TurnID == "" || len(event.TurnID) > 512 {
			c.dropActive(scope, "")
			return
		}
		p := c.activePreview(scope, event.TurnID, true)
		if p.ready {
			return
		}
		var params struct {
			Turn struct{ Items []json.RawMessage }
		}
		if json.Unmarshal(event.Params, &params) != nil {
			c.dropActive(scope, p.turn)
			return
		}
		for _, raw := range params.Turn.Items {
			if !s.observeActiveItem(p, webUIObservedItem{Item: raw}, false) {
				return
			}
		}
		p.ready = true
	case "item/started", "item/completed":
		if event.TurnID == "" {
			c.dropActive(scope, "")
			return
		}
		p := c.activePreview(scope, event.TurnID, false)
		if p == nil || !p.ready {
			return
		}
		var params webUIObservedItem
		if json.Unmarshal(event.Params, &params) != nil {
			c.dropActive(scope, p.turn)
			return
		}
		s.observeActiveItem(p, params, event.Method == "item/completed")
	}
}

func (s *sessionActor) observeActiveItem(p *webUIActivePreview, params webUIObservedItem, complete bool) bool {
	c, scope, redactor := &s.agent.webHistory, s.historyScope(), s.agent.redactor
	// Apply the same projection as a disposable transcript read. In particular
	// only the outcome of an image generation or tool result is retained.
	projected, err := webUIProjectTranscript(redactor, nil, false)(params.Item)
	if err != nil {
		c.dropActive(scope, p.turn)
		return false
	}
	items, err := webUISanitizeHistoryItems(redactor, []json.RawMessage{projected})
	if err != nil {
		c.dropActive(scope, p.turn)
		return false
	}
	var identity webUIToolIdentity
	_ = json.Unmarshal(items[0], &identity)
	row := webUIActiveRow{item: items[0], kind: identity.Type, query: webUIHistoryTimestampQuery(p.turn, projected), complete: complete}
	if row.query.ItemID == "" {
		c.dropActive(scope, p.turn)
		return false
	}
	// Legacy history can assign item-N to a message whose live ID is a
	// UUID. If the seed already includes a matching message queued during
	// its read, neither appending nor deduplicating by text is reliable.
	// Fall back to the source once. Later identical messages are legitimate.
	if s.historySeedBacklog > 0 && row.query.Digest != "" {
		for _, prior := range p.rows {
			if prior.query.Synthetic && prior.query.ItemID != identity.ID && prior.query.Digest == row.query.Digest && prior.query.Phase == row.query.Phase {
				c.dropActive(scope, p.turn)
				return false
			}
		}
	}
	started, ended := params.StartedAtMS, params.CompletedAtMS
	if complete || len(started)+len(ended) > 0 {
		var fields map[string]json.RawMessage
		_ = json.Unmarshal(row.item, &fields)
		if complete && len(fields["status"]) == 0 {
			fields["_complete"] = json.RawMessage("true")
		}
		if webUIHistoryMilliseconds(started) != nil {
			fields["startedAtMs"] = started
		}
		if webUIHistoryMilliseconds(ended) != nil {
			fields["completedAtMs"] = ended
		}
		if encoded, err := json.Marshal(fields); err == nil && len(encoded) <= webUIHistoryItemBytes {
			row.item = encoded
		}
	}
	return c.putActive(scope, p, row)
}
