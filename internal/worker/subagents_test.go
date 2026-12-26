package worker

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/iaia/telegramgw/internal/auth"
	"github.com/iaia/telegramgw/internal/codexadapter"
	"github.com/iaia/telegramgw/internal/protocol"
)

// Drive the real native decoder, the worker and its durable Telegram outbox.
// The Web UI observer receives the same snapshot independently of Telegram.
func TestSubagentProgressSharesToolSlotAndResumesOnlyItsParent(t *testing.T) {
	a, runtime, server, cleanup := testAgent(t, "private-label")
	defer cleanup()
	session, err := a.store.UpsertSession(protocol.Session{RuntimeID: runtime.ID, ThreadID: "thread", CWD: runtime.DefaultCWD, State: "running", Loaded: true, ActiveTurnID: "turn"})
	if err != nil {
		t.Fatal(err)
	}
	command := agentCommand(runtime, session, protocol.StartTurn)
	actor := &sessionActor{agent: a, runtime: runtime, session: session, activeCommand: &command, identityRuntime: runtime.ID, identityThread: session.ThreadID}
	a.sessions[session.ID] = actor
	client, _, _ := a.manager.Client(runtime.ID)
	emit := func(method, turn, raw string) {
		t.Helper()
		if err := server.Emit(method, map[string]any{"threadId": session.ThreadID, "turnId": turn, "item": json.RawMessage(raw)}); err != nil {
			t.Fatal(err)
		}
		select {
		case e := <-client.Events():
			actor.event(e)
		case <-time.After(3 * time.Second):
			t.Fatal("event was not delivered")
		}
	}
	start := `{"type":"subAgentActivity","id":"start","agentPath":"/root/reviewer private-label","agentThreadId":"child","kind":"started","text":"HIDDEN"}`
	emit("item/started", "turn", `{"type":"commandExecution","id":"tool-1","command":"ls"}`)
	emit("item/started", "turn", start)
	emit("item/completed", "turn", start)
	emit("item/completed", "turn", `{"type":"subAgentActivity","id":"interact","agentThreadId":"child","kind":"interacted"}`)
	emit("item/completed", "old", `{"type":"subAgentActivity","id":"late","agentThreadId":"child","kind":"completed"}`)
	emit("item/started", "turn", `{"type":"commandExecution","id":"tool-2","command":"HIDDEN"}`)
	saved := a.webUISubagents(runtime, session)
	if saved == nil || !saved.running() || len(saved.Agents) != 1 || saved.Agents[0].StartedAt == 0 || !strings.Contains(saved.Agents[0].Name, "[REDACTED]") {
		t.Fatalf("wrong snapshot: %+v", saved)
	}
	wrongRuntime, wrongSession := runtime, session
	wrongRuntime.Generation++
	wrongSession.ThreadID = "another"
	if a.webUISubagents(wrongRuntime, session) != nil || a.webUISubagents(runtime, wrongSession) != nil {
		t.Fatal("snapshot escaped the parent generation")
	}
	r := testWebUIRelay()
	r.session, r.runtime = session, runtime
	r.pool = &webUIRelays{c: &Connection{cfg: a.cfg, subagentsWebUI: a.webUISubagents}}
	if _, err := r.clientMessage([]byte(`{"id":1,"method":"thread/resume","params":{}}`)); err != nil {
		t.Fatal(err)
	}
	response, _ := json.Marshal(map[string]any{"id": 1, "result": map[string]any{"model": "kept", "thread": map[string]string{"id": "thread", "cwd": session.CWD}}})
	resume, err := r.serverMessage(response)
	if err != nil || !strings.Contains(string(resume), `"subagentSnapshot":{"turnId":"turn"`) || !strings.Contains(string(resume), `"model":"kept"`) || strings.Contains(string(resume), "private-label") || strings.Contains(string(resume), "HIDDEN") {
		t.Fatalf("resume metadata: %s (%v)", resume, err)
	}
	emit("item/completed", "turn", `{"type":"subAgentActivity","id":"started2","agentThreadId":"second","agentPath":"/root/mobile","kind":"started"}`)
	emit("item/completed", "turn", `{"type":"subAgentActivity","id":"done","agentThreadId":"child","kind":"completed"}`)
	emit("item/completed", "turn", `{"type":"subAgentActivity","id":"interrupted","agentThreadId":"second","kind":"interrupted"}`)
	emit("item/started", "turn", `{"type":"commandExecution","id":"tool-3","command":"go test"}`)
	actor.event(codexadapter.Event{Kind: "turn_completed", TurnID: "turn"})
	emit("item/completed", "turn", start)
	if a.webUISubagents(runtime, session) != nil || !saved.running() || len(saved.Agents) != 1 {
		t.Fatal("turn reset failed or changed a published snapshot")
	}
	events, err := a.store.OutboxAfter(0)
	want := []string{"ls", "1 running", "2 running", "1 running · 1 done", "1 stopped · 1 done", "go test", ""}
	if err != nil || len(events) != len(want) {
		t.Fatalf("got %d events, want %d: %v", len(events), len(want), err)
	}
	for i, event := range events {
		var result protocol.Result
		_ = json.Unmarshal(event.Data, &result)
		if i == len(want)-1 {
			if event.Kind != "turn_completed" || result.Text != "" {
				t.Fatal("roster became a final answer")
			}
			continue
		}
		if event.Kind != "tool_progress_message" || result.CommandID != command.ID || result.TurnID != "turn" || !strings.Contains(result.Text, want[i]) || strings.Contains(result.Text, "HIDDEN") || strings.Contains(result.Text, "private-label") || (result.State == "subagents") != (i >= 1 && i <= 4) {
			t.Fatalf("event %d: %s %s", i, event.Kind, event.Data)
		}
	}
}

func TestSubagentPreviewAndTaskHandoff(t *testing.T) {
	redactor, err := auth.NewRedactor([]string{"private-label"}, "[redacted]")
	if err != nil {
		t.Fatal(err)
	}
	var snapshot subagentSnapshot
	for i, tc := range []struct{ raw, id, status string }{
		{`{"id":"launch","type":"dynamicToolCall","namespace":"claude","tool":"Agent","arguments":{"name":"reviewer private-label","prompt":"HIDDEN"},"status":"inProgress"}`, "launch", "running"},
		{`{"id":"task","type":"dynamicToolCall","namespace":"claude","tool":"backgroundTask","arguments":{"taskType":"local_agent","toolUseId":"launch","description":"Review","taskId":"HIDDEN"},"status":"inProgress"}`, "launch", "running"},
		{`{"id":"launch","type":"dynamicToolCall","namespace":"claude","tool":"Agent","arguments":{"name":"reviewer","prompt":"HIDDEN"},"status":"completed"}`, "launch", "running"},
		{`{"id":"task","type":"dynamicToolCall","namespace":"claude","tool":"backgroundTask","arguments":{"taskType":"local_agent","toolUseId":"launch"},"status":"failed"}`, "launch", "failed"},
		{`{"id":"remote","type":"dynamicToolCall","namespace":"claude","tool":"backgroundTask","arguments":{"taskType":"remote_agent","description":"Remote"},"status":"completed"}`, "remote", "completed"},
		{`{"id":"call","type":"collabAgentToolCall","receiverThreadIds":["thread"],"tool":"spawnAgent","status":"completed","prompt":"HIDDEN","agentsStates":{"thread":{"status":"pendingInit","message":"HIDDEN"}}}`, "thread", "running"},
		{`{"id":"wait","type":"collabAgentToolCall","receiverThreadIds":["thread"],"tool":"wait","status":"completed","agentsStates":{"thread":{"status":"errored","message":"HIDDEN"}}}`, "thread", "failed"},
		{`{"id":"bash","type":"dynamicToolCall","namespace":"claude","tool":"backgroundTask","arguments":{"taskType":"local_bash","description":"HIDDEN"},"status":"inProgress"}`, "", ""},
		{`{"id":"wf","type":"dynamicToolCall","namespace":"claude","tool":"backgroundTask","arguments":{"taskType":"local_workflow","description":"HIDDEN"},"status":"inProgress"}`, "", ""},
		{`{"id":"agent","type":"dynamicToolCall","namespace":"other","tool":"Agent","arguments":{"name":"HIDDEN"},"status":"inProgress"}`, "", ""},
	} {
		raw, err := webUIToolPreview(json.RawMessage(tc.raw), redactor)
		if err != nil || strings.Contains(string(raw), "HIDDEN") || strings.Contains(string(raw), "private-label") {
			t.Fatalf("unsafe preview %d: %s %v", i, raw, err)
		}
		var preview struct{ SubagentUpdates []subagentUpdate }
		if err := json.Unmarshal(raw, &preview); err != nil {
			t.Fatal(err)
		}
		if tc.id == "" {
			if len(preview.SubagentUpdates) != 0 {
				t.Fatalf("unrelated task appeared: %s", raw)
			}
			continue
		}
		if len(preview.SubagentUpdates) != 1 || preview.SubagentUpdates[0].ID != tc.id {
			t.Fatalf("wrong projection %d: %s", i, raw)
		}
		snapshot.apply(preview.SubagentUpdates[0], int64(i+1))
		if snapshot.Agents[len(snapshot.Agents)-1].Status != tc.status {
			t.Fatalf("incorrect agent lifecycle %d: %+v", i, snapshot.Agents)
		}
	}
	if len(snapshot.Agents) != 3 || snapshot.Agents[0].Name != "reviewer [redacted]" || snapshot.Agents[0].StartedAt != 1 || snapshot.Agents[0].CompletedAt != 4 {
		t.Fatalf("wrong lifecycle: %+v", snapshot.Agents)
	}
}

func TestSubagentCardBoundsListAndPrioritizesRunning(t *testing.T) {
	var snapshot subagentSnapshot
	for i := range 8 {
		status := "completed"
		if i == 7 {
			status = "running"
		}
		snapshot.apply(subagentUpdate{ID: fmt.Sprint(i), Name: fmt.Sprintf("/root/agent-%d\n\u202e  safe", i), Status: status}, 100)
	}
	card := snapshot.card(nil)
	if !strings.HasPrefix(card, "Subagents · 1 running · 7 done\n🟢 agent-7 safe\n") || !strings.HasSuffix(card, "+3 more") || strings.Count(card, "\n") != 6 {
		t.Fatalf("bad card: %q", card)
	}
}

func TestSubagentClaudeLateTaskLinkAndReplay(t *testing.T) {
	a, runtime, _, cleanup := testAgent(t)
	defer cleanup()
	a.cfg.AgentKind = "claude"
	session, err := a.store.UpsertSession(protocol.Session{RuntimeID: runtime.ID, ThreadID: "parent", CWD: runtime.DefaultCWD, State: "running", Loaded: true, ActiveTurnID: "turn"})
	if err != nil {
		t.Fatal(err)
	}
	actor := &sessionActor{agent: a, runtime: runtime, session: session}
	tool := func(id, tool, status, args string) {
		method, kind := "item/started", "tool_call_started"
		if status != "inProgress" {
			method, kind = "item/completed", "item_completed"
		}
		raw := fmt.Sprintf(`{"item":{"id":%q,"type":"dynamicToolCall","namespace":"claude","tool":%q,"status":%q,"arguments":%s}}`, id, tool, status, args)
		actor.event(codexadapter.Event{Kind: kind, Method: method, TurnID: "turn", ThreadID: "parent", ItemID: id, ItemType: "dynamicToolCall", Params: json.RawMessage(raw), Text: "HIDDEN"})
	}
	launch := `{"name":"reviewer","prompt":"HIDDEN"}`
	task := `{"taskType":"local_agent","toolUseId":"launch"}`
	tool("launch", "Agent", "inProgress", launch)
	tool("task", "backgroundTask", "inProgress", `{"taskType":"local_agent"}`)
	tool("task", "backgroundTask", "inProgress", task)
	tool("launch", "Agent", "completed", launch)
	tool("other", "Bash", "inProgress", `{"command":"HIDDEN"}`)
	current := actor.subagents.current.Load()
	if !current.running() || len(current.Agents) != 1 || current.Agents[0].Name != "reviewer" {
		t.Fatalf("duplicate task or early completion: %+v", current)
	}
	tool("task", "backgroundTask", "completed", task)
	tool("launch", "Agent", "inProgress", launch)
	if actor.subagents.current.Load().running() {
		t.Fatal("late start resurrected agent")
	}
	events, err := a.store.OutboxAfter(0)
	if err != nil || len(events) == 0 {
		t.Fatalf("missing progress: %v", err)
	}
	for _, event := range events {
		if event.Kind != "tool_progress_message" || strings.Contains(string(event.Data), "HIDDEN") {
			t.Fatalf("wrong projection: %s", event.Data)
		}
	}
}
