package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/auth"
	"github.com/iaia/telegramgw/internal/codexadapter"
)

const (
	webUIToolMethod       = "gateway/tool/read"
	webUIToolDetailBytes  = 8 << 20
	webUILiveToolBytes    = 16 << 20
	webUIToolRefs         = 4096
	webUIToolPreviewRunes = 600
)

// A reference is issued only for a tool this connection has seen. It cannot
// select a thread, a path or a native cursor. Saved turns need only a locator.
// Live events and native paginated items may not yet be readable from history,
// so keep a small bounded window of already-redacted items for those.
type webUIToolTarget struct {
	turn, id, kind    string
	cursor, direction string
	body              json.RawMessage
}

type webUITools struct {
	mu      sync.Mutex
	entries map[string]webUIToolTarget
	order   []string
	bytes   int
}

func (c *webUITools) remember(target webUIToolTarget) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]webUIToolTarget)
	}
	for len(c.order) >= webUIToolRefs {
		old := c.order[0]
		c.order = c.order[1:]
		c.bytes -= len(c.entries[old].body)
		delete(c.entries, old)
	}
	// A burst of live output must not invalidate unrelated preview links.
	// Evict just the bytes and keep the locator for a saved-history retry.
	if c.bytes+len(target.body) > webUILiveToolBytes {
		for _, key := range c.order {
			old := c.entries[key]
			if len(old.body) == 0 {
				continue
			}
			c.bytes -= len(old.body)
			old.body = nil
			c.entries[key] = old
			if c.bytes+len(target.body) <= webUILiveToolBytes {
				break
			}
		}
	}
	key := uuid.NewString()
	c.entries[key] = target
	c.order = append(c.order, key)
	c.bytes += len(target.body)
	return key
}

func (c *webUITools) lookup(ref string) (webUIToolTarget, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	target, ok := c.entries[ref]
	return target, ok
}

func webUIToolType(kind string) bool {
	switch kind {
	case "commandExecution", "fileChange", "mcpToolCall", "dynamicToolCall", "webSearch", "imageGeneration", "imageView", "collabAgentToolCall":
		return true
	}
	return false
}

// Only read the outcome flags in a result. In particular do not materialize
// command output, images, tool arguments, patches, or arbitrary nested JSON.
type webUIToolOutcome struct {
	Status  string `json:"status,omitempty"`
	Success *bool  `json:"success,omitempty"`
	IsError *bool  `json:"isError,omitempty"`
	Error   bool   `json:"error,omitempty"`
}

type toolFailure bool

func (e *toolFailure) UnmarshalJSON(b []byte) error {
	*e = toolFailure(!bytes.Equal(b, []byte("null")) && !bytes.Equal(b, []byte("false")) && !bytes.Equal(b, []byte(`""`)))
	return nil
}

func (o *webUIToolOutcome) UnmarshalJSON(b []byte) error {
	if len(b) == 0 || b[0] != '{' {
		return nil
	}
	var flags struct {
		Status           string
		Success, IsError *bool
		Error            toolFailure
	}
	// The contents of a tool result are free form. Malformed outcome
	// metadata must not make an otherwise valid tool unreadable.
	_ = json.Unmarshal(b, &flags)
	switch strings.ToLower(flags.Status) {
	case "failed", "error", "errored", "succeeded", "success":
		o.Status = flags.Status
	}
	o.Success, o.IsError, o.Error = flags.Success, flags.IsError, bool(flags.Error)
	return nil
}

func webUIToolPreview(raw json.RawMessage, redactor *auth.Redactor) (json.RawMessage, error) {
	var item struct {
		ID, Type, Command, Server, Namespace, Tool, ToolName, Name, Query string
		Status                                                            json.RawMessage
		ExitCode                                                          *int
		IsError, Success                                                  *bool
		Error                                                             toolFailure
		Result                                                            webUIToolOutcome
		Changes                                                           []struct{ Path string }
		Action                                                            struct {
			Type, URL, Query, Pattern string
			Queries                   []string
		}
		CreatedAt, StartedAtMS, CompletedAtMS, RecordedAtMS json.RawMessage
	}
	if err := json.Unmarshal(raw, &item); err != nil {
		return nil, err
	}
	if !webUIToolType(item.Type) || item.ID == "" || len(item.ID) > 512 {
		return nil, errors.New("invalid tool identity")
	}
	clean := func(s string) string {
		if redactor != nil {
			s = redactor.Redact(s)
		}
		for i, n := 0, 0; i < len(s); n++ {
			if n == webUIToolPreviewRunes {
				return s[:i] + "…"
			}
			_, size := utf8.DecodeRuneInString(s[i:])
			i += size
		}
		return s
	}
	preview := map[string]any{"id": item.ID, "type": item.Type, "toolPreview": true}
	if item.Type == "collabAgentToolCall" || item.Type == "dynamicToolCall" && item.Namespace == "claude" && claudeSubagentTool(item.Tool) {
		if updates := subagentUpdates(raw, redactor); len(updates) > 0 {
			preview["subagentUpdates"] = updates
		}
	}
	for k, v := range map[string]json.RawMessage{"createdAt": item.CreatedAt, "startedAtMs": item.StartedAtMS, "completedAtMs": item.CompletedAtMS, "recordedAtMs": item.RecordedAtMS} {
		if len(v) > 0 && len(v) <= 64 {
			preview[k] = v
		}
	}
	var status string
	if json.Unmarshal(item.Status, &status) != nil {
		var wrapped struct{ Type string }
		_ = json.Unmarshal(item.Status, &wrapped)
		status = wrapped.Type
	}
	if status != "" && len(status) <= 64 {
		preview["status"] = status
	}
	if item.ExitCode != nil {
		preview["exitCode"] = *item.ExitCode
	}
	if item.IsError != nil {
		preview["isError"] = *item.IsError
	}
	if item.Success != nil {
		preview["success"] = *item.Success
	}
	if item.Error {
		preview["isError"] = true
	}
	if item.Result != (webUIToolOutcome{}) {
		preview["result"] = item.Result
	}
	switch item.Type {
	case "commandExecution":
		if item.Command != "" {
			preview["command"] = clean(item.Command)
		}
	case "mcpToolCall", "dynamicToolCall":
		for k, v := range map[string]string{"server": item.Server, "namespace": item.Namespace, "tool": item.Tool, "toolName": item.ToolName, "name": item.Name} {
			if v != "" {
				preview[k] = clean(v)
			}
		}
	case "fileChange":
		if n := len(item.Changes); n > 0 {
			label := clean(item.Changes[0].Path)
			if n > 1 {
				label += " …"
			}
			preview["changes"] = []map[string]string{{"path": label}}
		}
	case "webSearch":
		query := item.Query
		if query == "" {
			query = item.Action.Query
		}
		if query == "" && len(item.Action.Queries) > 0 {
			query = item.Action.Queries[0]
		}
		preview["query"] = clean(query)
		if item.Action.Type == "openPage" || item.Action.Type == "findInPage" {
			preview["action"] = map[string]string{"type": item.Action.Type, "url": clean(item.Action.URL), "pattern": clean(item.Action.Pattern)}
		}
	}
	return json.Marshal(preview)
}

type webUIToolIdentity struct{ ID, Type string }

// Filter before the native response enters the ordinary 32 MiB RPC reader.
// Expansion retains exactly one item. The actor also verifies the enclosing
// turn identity before returning any content.
func webUIProjectTranscript(redactor *auth.Redactor, target *webUIToolTarget, conversation bool) codexadapter.TranscriptProjection {
	return func(raw json.RawMessage) (json.RawMessage, error) {
		var item webUIToolIdentity
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		if target != nil {
			if item.ID == target.id && item.Type == target.kind && webUIToolType(item.Type) {
				return webUIToolBody(raw, redactor)
			}
			return nil, nil
		}
		if conversation && item.Type != "userMessage" && item.Type != "agentMessage" {
			return nil, nil
		}
		if webUIToolType(item.Type) {
			return webUIToolPreview(raw, redactor)
		}
		if len(raw) > webUIHistoryItemBytes {
			// Remove inline attachments before assembling a turn. Preserve the
			// existing notice for a single genuinely oversized text entry.
			items, err := webUISanitizeHistoryItems(redactor, []json.RawMessage{raw})
			if err != nil {
				return nil, err
			}
			return items[0], nil
		}
		return raw, nil
	}
}

func webUIToolBody(raw json.RawMessage, redactor *auth.Redactor) (json.RawMessage, error) {
	visible, err := redactWebUIJSON(redactor, raw)
	if err != nil {
		return nil, err
	}
	if len(visible) > webUIToolDetailBytes {
		var item webUIToolIdentity
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		return json.Marshal(map[string]string{"id": item.ID, "type": item.Type, "displayNotice": "This tool exceeds the 8 MiB Web UI detail limit. Open it in the agent terminal."})
	}
	return visible, nil
}

func (c *webUITools) attachPreview(raw json.RawMessage, target webUIToolTarget, redactor *auth.Redactor, saved bool) (json.RawMessage, error) {
	var item webUIToolIdentity
	if err := json.Unmarshal(raw, &item); err != nil {
		return nil, err
	}
	if !webUIToolType(item.Type) {
		return raw, nil
	}
	target.id, target.kind = item.ID, item.Type
	if !saved {
		body, err := webUIToolBody(raw, redactor)
		if err != nil {
			return nil, err
		}
		target.direction = "desc"
		target.body = body
		raw, err = webUIToolPreview(raw, redactor)
		if err != nil {
			return nil, err
		}
	}
	var preview map[string]json.RawMessage
	if json.Unmarshal(raw, &preview) != nil || string(preview["toolPreview"]) != "true" {
		return nil, errors.New("missing tool preview")
	}
	preview["toolRef"], _ = json.Marshal(c.remember(target))
	return json.Marshal(preview)
}

// Some runtimes only send the result on completion. Retain the original
// input of the same call without ever copying a previous result or outcome.
func (c *webUITools) completedInput(turn string, raw json.RawMessage) json.RawMessage {
	var item struct {
		ID, Type                          string
		Command, Arguments, Input, Params json.RawMessage
	}
	if json.Unmarshal(raw, &item) != nil || item.ID == "" {
		return raw
	}
	switch item.Type {
	case "commandExecution":
		if len(item.Command) != 0 {
			return raw
		}
	case "dynamicToolCall", "mcpToolCall":
		if len(item.Arguments)+len(item.Input)+len(item.Params) != 0 {
			return raw
		}
	default:
		return raw
	}
	var prior json.RawMessage
	c.mu.Lock()
	for i := len(c.order) - 1; i >= 0; i-- {
		old := c.entries[c.order[i]]
		if old.turn == turn && old.id == item.ID && old.kind == item.Type && len(old.body) > 0 {
			prior = old.body
			break
		}
	}
	c.mu.Unlock()
	if prior == nil {
		return raw
	}
	var from, into map[string]json.RawMessage
	if json.Unmarshal(prior, &from) != nil || json.Unmarshal(raw, &into) != nil {
		return raw
	}
	for _, k := range []string{"command", "arguments", "input", "params", "server", "tool", "namespace", "toolName", "name"} {
		if into[k] == nil && from[k] != nil {
			into[k] = from[k]
		}
	}
	merged, err := json.Marshal(into)
	if err != nil {
		return raw
	}
	return merged
}

// Open only a fresh read-only attachment to the runtime owned by this
// generation. Actor admission already holds the worker update/archive fence.
// The normal attachment proxy is for interactive clients and must never
// receive a whole image-heavy turn before it has been projected.
func (s *sessionActor) openWebUITranscript(ctx context.Context, client *codexadapter.Client, socket string, target *webUIToolTarget, conversation bool) (webUIHistorySource, error) {
	if open := s.agent.historySource; open != nil {
		return open(ctx, socket)
	}
	if owned := client.LocalSocket(); owned != "" {
		socket = owned
	}
	return codexadapter.OpenProjectedTranscriptSource(ctx, socket, webUIProjectTranscript(s.agent.redactor, target, conversation))
}

// A newer turn can have displaced the head since the preview was made. Walk
// only bounded metadata, never expand a different turn at an old cursor.
func (s *sessionActor) webUIToolDetail(ctx context.Context, client *codexadapter.Client, socket string, target webUIToolTarget) (json.RawMessage, error) {
	if target.id == "" || target.turn == "" || !webUIToolType(target.kind) {
		return nil, validationError("Tool details are unavailable.")
	}
	reply := func(body json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(struct {
			TurnID string          `json:"turnId"`
			Item   json.RawMessage `json:"item"`
		}{target.turn, body})
	}
	if len(target.body) != 0 {
		return reply(target.body)
	}
	cursor := target.cursor
	for attempt := 0; attempt < 12; attempt++ {
		meta, err := client.ReadTranscriptTurnPage(ctx, s.session.ThreadID, cursor, target.direction, false)
		if err != nil {
			return nil, err
		}
		if len(meta.Data) == 0 {
			break
		}
		if meta.Data[0].ID != target.turn {
			if meta.NextCursor == "" {
				break
			}
			cursor = meta.NextCursor
			continue
		}
		source, err := s.openWebUITranscript(ctx, client, socket, &target, false)
		if err != nil {
			return nil, err
		}
		defer source.Close()
		page, err := source.ReadPage(ctx, s.session.ThreadID, cursor, target.direction)
		if err != nil {
			return nil, err
		}
		if len(page.Data) != 1 || page.Data[0].ID != target.turn {
			break
		}
		var match json.RawMessage
		for _, raw := range page.Data[0].Items {
			var identity webUIToolIdentity
			if json.Unmarshal(raw, &identity) != nil || identity.ID != target.id || identity.Type != target.kind {
				continue
			}
			if match != nil {
				return nil, validationError("Conflicting tool identities. Refresh the conversation.")
			}
			match = raw
		}
		if match != nil {
			return reply(match)
		}
		break
	}
	return nil, validationError("This tool has changed or is no longer available. Refresh the conversation.")
}

func (r *webUIRelay) previewToolEvent(rpc webUIRPC, data []byte) ([]byte, error) {
	var redactor *auth.Redactor
	if r.pool != nil && r.pool.c != nil && r.pool.c.store != nil {
		redactor = r.pool.c.store.redactor.Load()
	}
	var turn string
	_ = json.Unmarshal(rpc.Params["turnId"], &turn)
	switch rpc.Method {
	case "item/started", "item/completed":
		raw := rpc.Params["item"]
		if len(raw) == 0 || turn == "" {
			return data, nil
		}
		if len(raw) <= 64<<10 && bytes.Contains(raw, []byte(`"interacted"`)) && r.pool != nil && r.pool.c != nil && r.pool.c.followupWebUI != nil {
			var activity struct{ Type, Kind, ID string }
			if json.Unmarshal(raw, &activity) == nil && activity.Type == "subAgentActivity" && activity.Kind == "interacted" &&
				r.pool.c.followupWebUI(r.runtime, r.session.ThreadID, activity.ID) {
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(raw, &fields); err != nil {
					return nil, err
				}
				fields["subagentFollowup"] = json.RawMessage("true")
				rpc.Params["item"], _ = json.Marshal(fields)
				return json.Marshal(rpc)
			}
		}
		if rpc.Method == "item/completed" {
			raw = r.tools.completedInput(turn, raw)
		}
		item, err := r.tools.attachPreview(raw, webUIToolTarget{turn: turn}, redactor, false)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(raw, item) {
			return data, nil
		}
		rpc.Params["item"] = item
	case "turn/started", "turn/completed":
		var t map[string]json.RawMessage
		if json.Unmarshal(rpc.Params["turn"], &t) != nil {
			return data, nil
		}
		_ = json.Unmarshal(t["id"], &turn)
		var items []json.RawMessage
		if turn == "" || json.Unmarshal(t["items"], &items) != nil || len(items) == 0 {
			return data, nil
		}
		for i, raw := range items {
			if rpc.Method == "turn/completed" {
				raw = r.tools.completedInput(turn, raw)
			}
			item, err := r.tools.attachPreview(raw, webUIToolTarget{turn: turn}, redactor, false)
			if err != nil {
				return nil, err
			}
			items[i] = item
		}
		t["items"], _ = json.Marshal(items)
		rpc.Params["turn"], _ = json.Marshal(t)
	case "turn/diff/updated":
		diff := rpc.Params["diff"]
		if turn == "" || len(diff) == 0 {
			return data, nil
		}
		raw, err := json.Marshal(map[string]any{"id": "diff-" + turn, "type": "fileChange", "changes": []map[string]any{{"path": "Turn diff", "diff": diff}}})
		if err != nil {
			return nil, err
		}
		item, err := r.tools.attachPreview(raw, webUIToolTarget{turn: turn}, redactor, false)
		if err != nil {
			return nil, err
		}
		delete(rpc.Params, "diff")
		rpc.Params["item"] = item
	default:
		return data, nil
	}
	return json.Marshal(rpc)
}
