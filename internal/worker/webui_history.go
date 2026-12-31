package worker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/iaia/telegramgw/internal/auth"
	"github.com/iaia/telegramgw/internal/codexadapter"
	"github.com/iaia/telegramgw/internal/protocol"
)

const webUIConversationMethod = "gateway/history/messages"

// A disposable transcript reader can fail independently of the observer.
// Never report a target, workspace, resume or metadata error as recoverable.
var errWebUIHistorySource = errors.New("saved history source unavailable")

func (r *webUIRelay) history(rpc webUIRPC) error {
	r.mu.Lock()
	request, ok := r.itemRequests[webUIID(rpc.ID)]
	delete(r.itemRequests, webUIID(rpc.ID))
	delete(r.pending, webUIID(rpc.ID))
	r.mu.Unlock()
	if !ok {
		return errors.New("missing conversation request")
	}
	var timestamps chan *webUIHistoryTimestampWork
	if !request.conversation && request.tool == nil {
		timestamps = make(chan *webUIHistoryTimestampWork, 1)
		request.timestamps = timestamps
	}
	raw, err := r.historyResult(rpc.ID, request)
	if err != nil {
		return err
	}
	raw, err = redactWebUIJSON(r.pool.c.store.redactor.Load(), raw)
	if err != nil {
		return err
	}
	limit := webUIHistoryPageBytes
	if request.tool != nil {
		limit = webUIToolDetailBytes + 4096
	}
	if len(raw) > limit {
		return errors.New("conversation frame exceeds display limit")
	}
	if err := r.pool.send(r.ctx, protocol.WebUIFrame{ID: r.id, Action: "output", Data: raw}); err != nil {
		return err
	}
	select {
	case work := <-timestamps:
		r.scheduleHistoryTimestamps(work)
	default:
	}
	return nil
}

func (r *webUIRelay) historyResult(id json.RawMessage, request webUIHistoryRequest) ([]byte, error) {
	timeout := 15 * time.Second
	if strings.HasPrefix(request.Cursor, "worker:") || request.tool != nil {
		timeout = 45 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.ctx, timeout)
	defer cancel()
	request.tools = &r.tools
	var result json.RawMessage
	var err error
	if read := r.pool.c.historyWebUI; read != nil {
		result, err = read(ctx, r.runtime, r.session, request)
	} else {
		err = errors.New("history reader unavailable")
	}
	reply := webUIRPC{ID: id, Result: result}
	if err != nil {
		code := -32000
		message := "Conversation could not be loaded. Reconnect to refresh it."
		if request.tool != nil {
			message = "Tool details could not be loaded. Try again."
		}
		var validation *CodexCommandValidationError
		if errors.As(err, &validation) {
			message = safeErrorMessage(r.pool.c.store.redactor.Load(), validation.Message, message)
		} else if request.tool == nil && !request.conversation && errors.Is(err, errWebUIHistorySource) {
			code = -32091
		}
		reply.Result = nil
		reply.Error, _ = json.Marshal(map[string]any{"code": code, "message": message})
	}
	return json.Marshal(reply)
}

// The voice lookup pages over actual conversation text. Project it before the
// cache so output, reasoning and attachment bytes never occupy those pages.
func webUIConversationItems(items []json.RawMessage, redactor *auth.Redactor) ([]json.RawMessage, error) {
	var messages []json.RawMessage
	for _, raw := range items {
		var item struct {
			ID, Type, Phase, Delivery, DisplayNotice string
			Text, Content                            json.RawMessage
		}
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, err
		}
		if item.ID == "" || len(item.ID) > 512 || item.DisplayNotice != "" {
			continue
		}
		var text string
		switch item.Type {
		case "userMessage":
			var content []struct{ Type, Text string }
			if len(item.Content) > 0 {
				if err := json.Unmarshal(item.Content, &content); err != nil {
					continue
				}
			}
			if content != nil {
				var parts []string
				for _, part := range content {
					if part.Type == "text" {
						parts = append(parts, codexadapter.ConversationPromptText(part.Text))
					}
				}
				text = strings.Join(parts, "\n")
			} else {
				_ = json.Unmarshal(item.Text, &text)
			}
			text = codexadapter.ConversationPromptText(text)
		case "agentMessage":
			if item.Delivery == "async" || (item.Phase != "" && item.Phase != "final_answer") {
				continue
			}
			_ = json.Unmarshal(item.Text, &text)
		default:
			continue
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if redactor != nil {
			text = redactor.Redact(text)
		}
		runes := []rune(text)
		truncated := len(runes) > historyPromptRunes
		if truncated {
			text = string(runes[:historyPromptRunes])
		}
		message, err := json.Marshal(struct {
			ID        string `json:"id"`
			Type      string `json:"type"`
			Text      string `json:"text"`
			Truncated bool   `json:"truncated,omitempty"`
		}{ID: item.ID, Type: item.Type, Text: text, Truncated: truncated})
		if err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	return messages, nil
}

// Native item pages count individual transcript entries across all turns. A
// twenty-turn page can contain thousands of tool/reasoning/message entries.
// Keep the native cursor contract and item timestamps without synthesizing any
// dates or loading complete turns to attach this lightweight browser view.
func webUIItemPage(raw json.RawMessage, redactors ...*auth.Redactor) (json.RawMessage, error) {
	var redactor *auth.Redactor
	if len(redactors) > 0 {
		redactor = redactors[0]
	}
	return webUIProjectedItemPage(raw, redactor, nil)
}

func webUIProjectedItemPage(raw json.RawMessage, redactor *auth.Redactor, tools *webUITools) (json.RawMessage, error) {
	var page struct {
		Data            []webUIHistoryEntry `json:"data"`
		NextCursor      *string             `json:"nextCursor,omitempty"`
		BackwardsCursor *string             `json:"backwardsCursor,omitempty"`
	}
	if json.Unmarshal(raw, &page) != nil || page.Data == nil || len(page.Data) > 20 {
		return nil, errors.New("Codex returned an invalid or oversized conversation page.")
	}
	for _, cursor := range []*string{page.NextCursor, page.BackwardsCursor} {
		if cursor != nil && len(*cursor) > 4096 {
			return nil, errors.New("Codex returned an invalid conversation cursor.")
		}
	}
	seen := make(map[string]bool, len(page.Data))
	for i, entry := range page.Data {
		var item struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		}
		if json.Unmarshal(entry.Item, &item) != nil || item.ID == "" || len(item.ID) > 512 || item.Type == "" || len(item.Type) > 128 || entry.TurnID == "" || len(entry.TurnID) > 512 || seen[item.ID] {
			return nil, errors.New("Codex returned an invalid conversation item.")
		}
		seen[item.ID] = true
		if tools != nil && webUIToolType(item.Type) {
			preview, err := tools.attachPreview(entry.Item, webUIToolTarget{turn: entry.TurnID}, redactor, false)
			if err != nil {
				return nil, err
			}
			page.Data[i].Item = preview
			continue
		}
		items, err := webUISanitizeHistoryItems(redactor, []json.RawMessage{entry.Item})
		if err != nil {
			return nil, err
		}
		page.Data[i].Item = items[0]
	}
	result, err := json.Marshal(page)
	if len(result) > webUIHistoryPageBytes {
		return nil, errors.New("Codex returned an oversized conversation page.")
	}
	return result, err
}

// A nil result is a cache miss, so old or unindexed sessions still use their
// native history contract. The normal history cursor is always worker-scoped.
func (r *webUIRelay) sendRecentHistory(rpc webUIRPC) (bool, error) {
	read := r.pool.c.recentHistoryWebUI
	if read == nil || (rpc.Method != "thread/items/list" && rpc.Method != "thread/turns/list") {
		return false, nil
	}
	var request webUIHistoryRequest
	_ = json.Unmarshal(rpc.Params["limit"], &request.Limit)
	_ = json.Unmarshal(rpc.Params["cursor"], &request.Cursor)
	_ = json.Unmarshal(rpc.Params["sortDirection"], &request.Direction)
	if request.Cursor != "" || request.Direction != "desc" || request.Limit < 1 || request.Limit > 20 {
		return false, nil
	}
	request.metadata = rpc.Method == "thread/turns/list"
	if request.metadata {
		var view string
		_ = json.Unmarshal(rpc.Params["itemsView"], &view)
		if view != "notLoaded" || request.Limit != 1 {
			return false, nil
		}
	}
	request.indexOnly = true
	request.tools = &r.tools
	ctx, cancel := context.WithTimeout(r.ctx, 3*time.Second)
	defer cancel()
	result, err := read(ctx, r.runtime, r.session, request)
	if err != nil || len(result) == 0 {
		return false, nil
	}
	data, err := json.Marshal(webUIRPC{ID: rpc.ID, Result: result})
	if err != nil {
		return true, err
	}
	data, err = redactWebUIJSON(r.pool.c.store.redactor.Load(), data)
	if err != nil {
		return true, err
	}
	if len(data) > webUIHistoryPageBytes {
		return false, nil
	}
	r.mu.Lock()
	delete(r.pending, webUIID(rpc.ID))
	delete(r.itemRequests, webUIID(rpc.ID))
	if !request.metadata {
		r.historyFallback = true
	}
	r.mu.Unlock()
	return true, r.pool.send(r.ctx, protocol.WebUIFrame{ID: r.id, Action: "output", Data: data})
}
