package worker

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"time"

	"github.com/iaia/telegramgw/internal/protocol"
)

// Codex reports both followup_task and send_message as "interacted". Only
// followup_task wakes an idle agent. The activity ID is the original call ID
// in the parent's rollout. Never open the child or return call arguments.
func (a *Agent) subagentFollowup(runtime protocol.Runtime, thread, call string) bool {
	if a.manager == nil || a.cfg.AgentKind == "claude" || thread == "" || call == "" || len(call) > 512 {
		return false
	}
	client, current, ok := a.manager.Client(runtime.ID)
	if !ok || current.Generation != runtime.Generation {
		return false
	}
	info, ok := client.InitializeInfo()
	if !ok || info.CodexHome == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(a.ctx, 500*time.Millisecond)
	defer cancel()
	path := a.manager.stats.historyRolloutPathContext(ctx, info.CodexHome, thread)
	if path == "" {
		// A new parent may not have been through discovery yet.
		parent, err := client.ReadThread(ctx, thread, false)
		var wire struct{ Path string }
		if err != nil || parent.ID != thread || json.Unmarshal(parent.Raw, &wire) != nil {
			return false
		}
		path = wire.Path
	}
	return recordedSubagentFollowup(ctx, info.CodexHome, path, thread, call)
}

func recordedSubagentFollowup(ctx context.Context, home, path, thread, call string) bool {
	rel, ok := rolloutTimestampRelativePath(home, path)
	if !ok || ctx.Err() != nil || thread == "" || call == "" {
		return false
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return false
	}
	defer root.Close()
	info, err := root.Stat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := root.Open(rel)
	if err != nil {
		return false
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return false
	}
	var meta struct {
		Type    string
		Payload struct{ ID string }
	}
	header, err := bufio.NewReader(io.LimitReader(file, statsLineBytes)).ReadBytes('\n')
	if err != nil || json.Unmarshal(header, &meta) != nil || meta.Type != "session_meta" || meta.Payload.ID != thread {
		return false
	}

	// A live event can reach the worker just before the journal append.
	// Read one bounded tail, then only newly appended bytes. Unconfirmed
	// interactions stay notifications, even on a partial or unavailable log.
	const tail = 256 << 10
	offset := max(int64(0), opened.Size()-tail-1)
	reader := bufio.NewReader(io.NewSectionReader(file, offset, 2*tail+1))
	if offset > 0 {
		_, _ = reader.ReadBytes('\n')
	}
	key := []byte(call)
	var partial []byte
	for _, delay := range []time.Duration{0, 20 * time.Millisecond, 60 * time.Millisecond, 160 * time.Millisecond} {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return false
			case <-time.After(delay):
			}
		}
		for ctx.Err() == nil {
			line, err := reader.ReadBytes('\n')
			if err == io.EOF {
				partial = append(partial, line...)
				break
			}
			if err != nil {
				return false
			}
			if len(partial) != 0 {
				line = append(partial, line...)
				partial = nil
			}
			if !bytes.Contains(line, key) {
				continue
			}
			var record struct {
				Type    string
				Payload struct {
					Type, Namespace, Name string
					CallID                string `json:"call_id"`
				}
			}
			if json.Unmarshal(line, &record) == nil && record.Type == "response_item" && record.Payload.Type == "function_call" && record.Payload.CallID == call {
				return record.Payload.Namespace == "collaboration" && record.Payload.Name == "followup_task"
			}
		}
	}
	return false
}
