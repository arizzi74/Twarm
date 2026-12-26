package worker

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/iaia/telegramgw/internal/auth"
	"github.com/iaia/telegramgw/internal/codexadapter"
	"github.com/iaia/telegramgw/internal/protocol"
)

// Only allow-listed lifecycle metadata travels with a preview or a progress
// card. In particular never copy a delegate's prompt, output or state message.
type subagentUpdate struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Status      string `json:"status"`
	Task        bool   `json:"task,omitempty"` // Claude's background task owns the outcome, not the launch tool.
	StartedAt   int64  `json:"startedAtMs,omitempty"`
	CompletedAt int64  `json:"completedAtMs,omitempty"`
	source      string // Used to link a late Claude tool ID and ignore duplicate starts.
}

const maxSubagents = 128

func subagentLabel(text string, redactor *auth.Redactor, limit int) string {
	if redactor != nil {
		text = redactor.Redact(text)
	}
	var b strings.Builder
	space := false
	n := 0
	for _, r := range text {
		if unicode.IsSpace(r) {
			space = b.Len() > 0
			continue
		}
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			continue
		}
		if n >= limit {
			b.WriteRune('…')
			break
		}
		if space {
			b.WriteByte(' ')
			space = false
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
}

func claudeSubagentTool(tool string) bool {
	return tool == "Agent" || tool == "Task" || tool == "backgroundTask"
}

func subagentStatus(status string) string {
	switch status {
	case "inProgress", "pendingInit", "running", "started":
		return "running"
	case "completed", "interrupted", "failed":
		return status
	case "errored", "notFound":
		return "failed"
	case "shutdown", "killed", "stopped":
		return "interrupted"
	}
	return ""
}

// Decode only fields owned by the relevant native item variant. Tool success
// alone is not evidence that a spawned agent has finished.
func subagentUpdates(raw json.RawMessage, redactor *auth.Redactor) []subagentUpdate {
	var item struct {
		Type, ID, Kind, AgentThreadID, AgentPath, Tool, Namespace, Status string
		ReceiverThreadIDs                                                 []string
		AgentsStates                                                      map[string]struct{ Status string }
		Arguments                                                         json.RawMessage
	}
	if json.Unmarshal(raw, &item) != nil || item.ID == "" || len(item.ID) > 512 {
		return nil
	}
	makeUpdate := func(id, name, status string, task bool) []subagentUpdate {
		if id == "" || len(id) > 512 || status == "" {
			return nil
		}
		return []subagentUpdate{{ID: redactor.Redact(id), Name: subagentLabel(name, redactor, 96), Status: status, Task: task, source: item.ID}}
	}
	switch item.Type {
	case "subAgentActivity":
		status := subagentStatus(item.Kind)
		if item.Kind == "interacted" {
			status = "interacted"
		}
		id := item.AgentThreadID
		if id == "" {
			id = item.AgentPath
		}
		return makeUpdate(id, item.AgentPath, status, false)
	case "collabAgentToolCall":
		var updates []subagentUpdate
		for _, id := range item.ReceiverThreadIDs {
			status := subagentStatus(item.AgentsStates[id].Status)
			if status == "" && item.Status == "completed" {
				switch item.Tool {
				case "spawnAgent", "resumeAgent", "followupTask":
					status = "running"
				case "interruptAgent":
					status = "interrupted"
				}
			}
			updates = append(updates, makeUpdate(id, "", status, false)...)
			if len(updates) == maxSubagents {
				break
			}
		}
		return updates
	case "dynamicToolCall":
		if item.Namespace != "claude" || !claudeSubagentTool(item.Tool) {
			return nil
		}
		var args struct {
			TaskType, ToolUseID, Name, Description string
			SubagentType                           string `json:"subagent_type"`
		}
		_ = json.Unmarshal(item.Arguments, &args)
		task := item.Tool == "backgroundTask"
		id, label := item.ID, args.Name
		if task {
			if args.TaskType != "local_agent" && args.TaskType != "remote_agent" {
				return nil
			}
			if args.ToolUseID != "" {
				id = args.ToolUseID
			}
		}
		if label == "" {
			label = args.Description
		}
		if label == "" {
			label = args.SubagentType
		}
		if label == "" {
			label = "Claude agent"
		}
		return makeUpdate(id, label, subagentStatus(item.Status), task)
	}
	return nil
}

// Published snapshots are immutable. A newly authorized Web UI can recover a
// long-running turn even when its start is outside the first native item page.
type subagentSnapshot struct {
	TurnID     string           `json:"turnId"`
	Agents     []subagentUpdate `json:"agents"`
	generation uint64
}

type subagentProgress struct {
	current atomic.Pointer[subagentSnapshot]
	seen    map[string]bool // Actor-only, reset with the parent turn.
}

func (a *Agent) webUISubagents(runtime protocol.Runtime, session protocol.Session) *subagentSnapshot {
	a.mu.RLock()
	actor := a.sessions[session.ID]
	a.mu.RUnlock()
	if actor == nil || actor.identityRuntime != runtime.ID || actor.identityThread != session.ThreadID {
		return nil
	}
	snapshot := actor.subagents.current.Load()
	if snapshot == nil || snapshot.generation != runtime.Generation {
		return nil
	}
	return snapshot
}

func (p *subagentSnapshot) running() bool {
	return p != nil && slices.ContainsFunc(p.Agents, func(a subagentUpdate) bool { return a.Status == "running" })
}

func (p *subagentSnapshot) apply(update subagentUpdate, at int64) {
	// An interaction can be a notification, not necessarily another turn.
	if update.Status == "interacted" {
		return
	}
	if update.Task && update.source != "" && update.source != update.ID {
		// A level snapshot can arrive before Claude reports the launch ID.
		// Replace its temporary entry when that association becomes known.
		p.Agents = slices.DeleteFunc(p.Agents, func(a subagentUpdate) bool { return a.ID == update.source })
	}
	index := slices.IndexFunc(p.Agents, func(a subagentUpdate) bool { return a.ID == update.ID })
	if index == -1 {
		if len(p.Agents) >= maxSubagents {
			return
		}
		index = len(p.Agents)
		p.Agents = append(p.Agents, subagentUpdate{})
	}
	old := p.Agents[index]
	if old.Task && !update.Task {
		return
	}
	if update.Status == "running" && old.Status != "" && old.Status != "running" && old.source == update.source && update.source != "" {
		return
	}
	if old.Name != "" && (update.Name == "" || update.Task) {
		update.Name = old.Name
	}
	update.StartedAt = old.StartedAt
	if update.Status == "running" {
		if old.Status == "running" {
			update.source = old.source
		} else {
			update.StartedAt = at
		}
	} else if old.Status == update.Status {
		update.CompletedAt = old.CompletedAt
	} else {
		update.CompletedAt = at
	}
	if update.Status != "running" && old.source != "" {
		update.source = old.source
	}
	p.Agents[index] = update
}

// The session actor is the only writer. The two native item bookends often
// repeat the same lifecycle update, so publish only a changed roster.
func (s *sessionActor) observeSubagent(event codexadapter.Event) bool {
	if (event.Method != "item/started" && event.Method != "item/completed") || event.ItemID == "" ||
		event.TurnID == "" || event.TurnID != s.session.ActiveTurnID || event.ThreadID != s.session.ThreadID {
		return false
	}
	switch event.ItemType {
	case "subAgentActivity", "collabAgentToolCall":
	case "dynamicToolCall":
		if s.agent.cfg.AgentKind != "claude" {
			return false
		}
	default:
		return false
	}
	var params webUIObservedItem
	if json.Unmarshal(event.Params, &params) != nil {
		return false
	}
	updates := subagentUpdates(params.Item, s.agent.redactor)
	if len(updates) == 0 {
		return false
	}
	if event.ItemType == "subAgentActivity" {
		// Native lifecycle markers are instantaneous. In particular a replay
		// of the previous completion must not end a newer follow-up.
		id := updates[0].source
		if s.subagents.seen[id] {
			return true
		}
		if s.subagents.seen == nil || len(s.subagents.seen) >= 8*maxSubagents {
			s.subagents.seen = make(map[string]bool)
		}
		if updates[0].Status == "interacted" {
			if !s.agent.subagentFollowup(s.runtime, event.ThreadID, id) {
				// Let completion retry a start that preceded the journal write.
				return true
			}
			updates[0].Status = "running"
		}
		s.subagents.seen[id] = true
	}
	previous := s.subagents.current.Load()
	next := &subagentSnapshot{TurnID: event.TurnID, generation: s.runtime.Generation}
	if previous != nil && previous.TurnID == next.TurnID {
		next.Agents = slices.Clone(previous.Agents)
	}
	at := time.Now().UnixMilli()
	if value := webUIHistoryMilliseconds(params.CompletedAtMS); value != nil && event.Method == "item/completed" {
		at = *value
	} else if value := webUIHistoryMilliseconds(params.StartedAtMS); value != nil {
		at = *value
	}
	for _, update := range updates {
		next.apply(update, at)
	}
	if len(next.Agents) == 0 || (previous != nil && slices.Equal(previous.Agents, next.Agents)) {
		return true
	}
	s.subagents.current.Store(next)
	s.emitToolProgress(event.TurnID, next.card(s.agent.redactor), "subagents")
	return true
}

// Use the existing replaceable tool slot so steering, answers, bot changes,
// durable replay and turn cleanup continue to apply to exactly one message.
func (p *subagentSnapshot) card(redactor *auth.Redactor) string {
	var counts, rows []string
	for _, state := range []struct{ status, label, mark string }{
		{"running", "running", "🟢"}, {"failed", "failed", "❌"},
		{"interrupted", "stopped", "⏹"}, {"completed", "done", "✓"},
	} {
		n := 0
		for _, a := range p.Agents {
			if a.Status != state.status {
				continue
			}
			n++
			if len(rows) < 5 {
				name := a.Name
				if name == "" {
					name = redactor.Redact(a.ID)
				}
				name = subagentLabel(strings.TrimPrefix(name, "/root/"), nil, 32)
				rows = append(rows, state.mark+" "+name)
			}
		}
		if n > 0 {
			counts = append(counts, fmt.Sprintf("%d %s", n, state.label))
		}
	}
	if extra := len(p.Agents) - len(rows); extra > 0 {
		rows = append(rows, fmt.Sprintf("+%d more", extra))
	}
	return "Subagents · " + strings.Join(counts, " · ") + "\n" + strings.Join(rows, "\n")
}

func (s *sessionActor) emitToolProgress(turnID, text, state string) {
	result := protocol.Result{TurnID: turnID, Text: text, State: state}
	if s.activeCommand != nil {
		result.CommandID = s.activeCommand.ID
	}
	s.agent.report(s.agent.emit(s.runtime, s.session.ID, "tool_progress_message", result))
}
