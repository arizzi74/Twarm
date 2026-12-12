package codexadapter

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

var errTurnCompletion = errors.New("worker update: disconnected turn completion could not be verified")

// VerifyTurnCompletions checks the exact turns a disconnected client could no
// longer observe. An idle thread, or even a different completed turn on that
// thread, is insufficient. Read lifecycle metadata only, newest first. Bound
// the search even if the server keeps returning new continuation cursors.
func (c *Client) VerifyTurnCompletions(ctx context.Context, threadID string, turnIDs []string) error {
	const pageSize, maxPages = 32, 64
	if strings.TrimSpace(threadID) == "" || len(turnIDs) == 0 || len(turnIDs) > pageSize*maxPages {
		return errTurnCompletion
	}
	pending := make(map[string]bool, len(turnIDs))
	for _, id := range turnIDs {
		if strings.TrimSpace(id) == "" {
			return errTurnCompletion
		}
		pending[id] = true
	}
	seen := make(map[string]bool)
	cursors := make(map[string]bool)
	params := map[string]any{"threadId": threadID, "limit": pageSize, "sortDirection": "desc", "itemsView": "notLoaded"}
	for range maxPages {
		var raw json.RawMessage
		if err := c.request(ctx, "thread/turns/list", params, &raw, false); err != nil {
			return errTurnCompletion
		}
		page, ok := uniqueJSONObject(raw)
		var data []json.RawMessage
		if !ok || json.Unmarshal(page["data"], &data) != nil || len(data) == 0 || len(data) > pageSize {
			return errTurnCompletion
		}
		for _, entry := range data {
			var turn ThreadTurnState
			if _, ok := uniqueJSONObject(entry); !ok || json.Unmarshal(entry, &turn) != nil ||
				strings.TrimSpace(turn.ID) == "" || len(turn.ID) > 512 || seen[turn.ID] {
				return errTurnCompletion
			}
			seen[turn.ID] = true
			switch turn.Status {
			case "completed", "failed", "interrupted":
			default:
				return errTurnCompletion
			}
			if pending[turn.ID] {
				if turn.StartedAt == nil || turn.CompletedAt == nil || *turn.StartedAt <= 0 ||
					*turn.CompletedAt < *turn.StartedAt || *turn.CompletedAt > time.Now().Unix() {
					return errTurnCompletion
				}
				delete(pending, turn.ID)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		var cursor string
		if json.Unmarshal(page["nextCursor"], &cursor) != nil || cursor == "" || len(cursor) > 4096 || cursors[cursor] {
			return errTurnCompletion
		}
		cursors[cursor] = true
		params["cursor"] = cursor
	}
	return errTurnCompletion
}
