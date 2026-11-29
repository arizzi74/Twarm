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
	if !request.conversation {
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
	if len(raw) > webUIHistoryPageBytes {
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
	ctx, cancel := context.WithTimeout(r.ctx, 15*time.Second)
	defer cancel()
	result, err := r.pool.c.historyWebUI(ctx, r.runtime, r.session, request)
	reply := webUIRPC{ID: id, Result: result}
	if err != nil {
		message := "Conversation could not be loaded. Reconnect to refresh it."
		var validation *CodexCommandValidationError
		if errors.As(err, &validation) {
			message = safeErrorMessage(r.pool.c.store.redactor.Load(), validation.Message, message)
		}
		reply.Result = nil
		reply.Error, _ = json.Marshal(map[string]any{"code": -32000, "message": message})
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
		var redactor *auth.Redactor
		if len(redactors) > 0 {
			redactor = redactors[0]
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
