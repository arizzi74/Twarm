package worker

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/iaia/telegramgw/internal/codexadapter"
	"github.com/iaia/telegramgw/internal/codexadapter/codextest"
	"github.com/iaia/telegramgw/internal/protocol"
)

func disconnectedTurnFixture(t *testing.T) (*Agent, *codextest.Server, *attachmentProxy) {
	t.Helper()
	a, server, proxy, client, backend, requests := newUpdateRecoveryTest(t)
	updateFailedSubAgentEmptyQueues(t, server)
	nativeWrite(t, client, `{"id":2,"method":"turn/start","params":{"threadId":"native"}}`)
	_ = nextNativeRequest(t, requests)
	nativeWrite(t, backend, `{"id":2,"result":{"turn":{"id":"lost","status":"inProgress"}}}`)
	nativeRecoveryRead(t, proxy, client)
	nativeWrite(t, backend, `{"method":"thread/status/changed","params":{"threadId":"native","status":"active"}}`)
	nativeRecoveryRead(t, proxy, client)
	_ = backend.CloseNow()
	waitFor(t, func() bool { proxy.mu.Lock(); defer proxy.mu.Unlock(); return len(proxy.sessions) == 0 })
	if len(proxy.disconnectedToVerify()) != 2 || proxy.checkIdle() == nil {
		t.Fatal("disconnect did not retain the thread and turn identities")
	}
	return a, server, proxy
}

func finishedNativeTurn(id, status string) map[string]any {
	return map[string]any{"id": id, "status": status, "startedAt": 1700000000, "completedAt": 1700000010}
}

func expectDisconnectBlocked(t *testing.T, a *Agent, proxy *attachmentProxy, reason string) {
	t.Helper()
	if lease, err := a.prepareUpdate(t.Context(), time.Minute); err == nil {
		_ = a.abortUpdate(lease.Token)
		t.Fatal("unverified work allowed a restart")
	} else if !strings.Contains(err.Error(), reason) || strings.Contains(err.Error(), "PRIVATE") {
		t.Fatalf("unexpected refusal: %v, want %q", err, reason)
	}
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	if proxy.paused || len(proxy.disconnected) == 0 {
		t.Fatal("failed verification lost evidence or left admission fenced")
	}
}

// Exercise real proxy and management sockets. A later successful turn is not
// evidence that the one lost at disconnect ever finished.
func TestUpdateDisconnectedTurnRequiresItsOwnCompletion(t *testing.T) {
	for _, status := range []string{"completed", "failed", "interrupted"} {
		t.Run(status, func(t *testing.T) {
			a, server, proxy := disconnectedTurnFixture(t)
			set := func(turns ...map[string]any) {
				server.SetThreads([]map[string]any{{"id": "native", "status": "idle", "turns": turns}}, []string{"native"})
			}
			set(map[string]any{"id": "lost", "status": "inProgress"})
			expectDisconnectBlocked(t, a, proxy, "thread is active")
			other := finishedNativeTurn("newer", "completed")
			set(other)
			expectDisconnectBlocked(t, a, proxy, "disconnected turn completion")
			set(map[string]any{"id": "lost", "status": status}, other)
			expectDisconnectBlocked(t, a, proxy, "disconnected turn completion")
			set(finishedNativeTurn("lost", status), other)
			prepareRecoveredUpdate(t, a, proxy)
			if len(proxy.disconnectedToVerify()) != 0 || proxy.checkIdle() != nil {
				t.Fatal("successful proof left a permanent blocker")
			}
			before := countCall(server.Calls(), "thread/backgroundTerminals/list")
			prepareRecoveredUpdate(t, a, proxy)
			if before == 0 || countCall(server.Calls(), "thread/backgroundTerminals/list") != before {
				t.Fatal("recovery skipped background checks or kept doing them after success")
			}
		})
	}
}

func TestUpdateDisconnectedObserverDrainsWithoutSubscription(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		a, server, proxy, client, backend, requests := newUpdateRecoveryTest(t)
		updateFailedSubAgentEmptyQueues(t, server)
		nativeWrite(t, client, `{"id":2,"method":"thread/read","params":{"threadId":"native"}}`)
		_ = nextNativeRequest(t, requests)
		thread := map[string]any{"id": "native", "status": "active"}
		if snapshot {
			thread["turns"] = []map[string]any{{"id": "observed", "status": "inProgress"}}
		}
		b, _ := json.Marshal(map[string]any{"id": 2, "result": map[string]any{"thread": thread}})
		nativeWrite(t, backend, string(b))
		nativeRecoveryRead(t, proxy, client)
		_ = client.CloseNow() // no idle notification will come on this connection
		waitFor(t, func() bool { return len(proxy.disconnectedToVerify()) > 0 })
		server.SetThreads([]map[string]any{thread}, []string{"native"})
		expectDisconnectBlocked(t, a, proxy, "thread is active")
		// Codex rejects terminal listings for cold threads. Only fresh cold
		// metadata AND absence from the loaded inventory permit skipping it.
		server.SetMethodUnavailable("thread/backgroundTerminals/list", true)
		cold := map[string]any{"id": "native", "status": "notLoaded", "turns": []map[string]any{finishedNativeTurn("observed", "completed")}}
		server.SetThreads([]map[string]any{cold}, []string{"native"})
		expectDisconnectBlocked(t, a, proxy, "load state changed")
		server.SetThreads([]map[string]any{cold}, nil)
		prepareRecoveredUpdate(t, a, proxy)
	}
}

func TestUpdateDisconnectedTurnChecksOtherWorkBeforeClearing(t *testing.T) {
	for _, state := range []string{"queue", "terminal", "rpc-failed", "approval", "unacked", "queued-command", "other-active"} {
		t.Run(state, func(t *testing.T) {
			a, server, proxy := disconnectedTurnFixture(t)
			runtime := a.manager.Snapshot()[0]
			lost := map[string]any{"id": "native", "status": "idle", "turns": []map[string]any{finishedNativeTurn("lost", "completed")}}
			other := map[string]any{"id": "other", "status": "idle"}
			if state == "other-active" {
				other["status"] = "active"
			}
			server.SetThreads([]map[string]any{lost, other}, []string{"native", "other"})
			var reason string
			switch state {
			case "queue", "terminal":
				method := "thread/queue/list"
				reason = "queued work"
				if state == "terminal" {
					method, reason = "thread/backgroundTerminals/list", "background terminals"
				}
				if err := server.SetThreadMethodResult(method, "other", map[string]any{"data": []any{"PRIVATE_COMMAND"}}); err != nil {
					t.Fatal(err)
				}
			case "rpc-failed":
				server.SetRPCError("thread/backgroundTerminals/list", -32000, "PRIVATE_SERVER_ERROR")
				reason = "background terminals"
			case "approval":
				if err := server.Request("item/commandExecution/requestApproval", "approval", map[string]any{"threadId": "other"}); err != nil {
					t.Fatal(err)
				}
				waitFor(t, func() bool { return mustClient(t, a, runtime).UpdateSafety().PendingApprovals == 1 })
				reason = "approvals"
			case "unacked":
				if _, err := a.store.AppendEvent(protocol.Event{Kind: "runtime_started", RuntimeID: runtime.ID, RuntimeGeneration: runtime.Generation, Data: json.RawMessage(`{}`)}); err != nil {
					t.Fatal(err)
				}
				reason = "acknowledgement"
			case "queued-command":
				session, err := a.store.UpsertSession(protocol.Session{RuntimeID: runtime.ID, ThreadID: "other", State: "idle", CWD: runtime.DefaultCWD})
				if err != nil {
					t.Fatal(err)
				}
				if _, err = a.store.Receive(agentCommand(runtime, session, protocol.StartTurn)); err != nil {
					t.Fatal(err)
				}
				reason = "commands are queued"
			case "other-active":
				reason = "thread is active"
			}
			expectDisconnectBlocked(t, a, proxy, reason)
		})
	}
}

func TestUpdateDisconnectedTurnDoesNotHideUnknownWork(t *testing.T) {
	for _, message := range []string{
		`{"method":"future/operation"}`,
		`{"method":"hook/started","params":{"threadId":"native","run":{"id":"hook"}}}`,
		`{"id":3,"method":"item/tool/requestUserInput","params":{"threadId":"native","turnId":"lost"}}`,
		`{"method":"turn/started","params":{"threadId":"native","turn":{}}}`,
	} {
		a, server, proxy, client, backend, _ := newUpdateRecoveryTest(t)
		nativeWrite(t, backend, `{"method":"turn/started","params":{"threadId":"native","turn":{"id":"lost"}}}`)
		nativeRecoveryRead(t, proxy, client)
		nativeWrite(t, backend, message)
		nativeRecoveryRead(t, proxy, client)
		_ = backend.CloseNow()
		waitFor(t, func() bool { proxy.mu.Lock(); defer proxy.mu.Unlock(); return len(proxy.sessions) == 0 })
		before := len(server.Calls())
		if lease, err := a.prepareUpdate(t.Context(), time.Minute); err == nil {
			_ = a.abortUpdate(lease.Token)
			t.Fatal("unknown work was treated as a recoverable disconnect")
		}
		if len(server.Calls()) != before || len(proxy.disconnectedToVerify()) != 0 {
			t.Fatal("hard blocker admitted snapshot verification")
		}
	}
}

func TestUpdateDisconnectedProofIsScopedAndExpiresOnActivity(t *testing.T) {
	proxy := terminalRecoveryProxy()
	first := nativeTurn{"thread", "turn1"}
	second := nativeTurn{"thread", "turn2"}
	proxy.rememberDisconnectedLocked(first)
	proxy.rememberDisconnectedLocked(second)
	if err := proxy.pause(); err == nil {
		t.Fatal("ordinary idle check bypassed disconnected work")
	}
	if _, err := proxy.pauseForTerminalSubagentRecovery(); err != nil {
		t.Fatal(err)
	}
	if err := proxy.confirmIdleWithProofs(nativeUpdateProof{disconnected: map[nativeTurn]struct{}{second: {}}}, true); err == nil {
		t.Fatal("a partial proof cleared both turns")
	}
	proof := nativeUpdateProof{disconnected: proxy.disconnectedToVerify()}
	proxy.observationEpoch++
	if err := proxy.confirmIdleWithProofs(proof, true); err == nil || len(proxy.disconnectedToVerify()) != 2 {
		t.Fatal("late activity did not invalidate verification")
	}
	proxy.resume()
}

func TestClaudeUpdateDisconnectedTurnUsesBridgeForBackgroundChecks(t *testing.T) {
	a, bridge := claudeSettingsAgent(t)
	a.manager.install(protocol.Runtime{ID: "runtime", ProfileID: "primary", State: "running"}, bridge.Client)
	thread, err := bridge.StartThread(t.Context(), codexadapter.ThreadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	turn, err := bridge.StartTurn(t.Context(), thread.ID, "block")
	if err != nil {
		t.Fatal(err)
	}
	checks := map[string]nativeUpdateCheck{"runtime": {disconnected: map[nativeTurn]struct{}{{thread.ID, turn.ID}: {}}}}
	if _, err := a.manager.verifyUpdateIdleWithRecovery(t.Context(), checks); err == nil || !strings.Contains(err.Error(), "active turn") {
		t.Fatalf("active Claude work was not protected: %v", err)
	}
	if err := bridge.Interrupt(t.Context(), thread.ID, turn.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return bridge.CheckUpdateIdle() == nil })
	proof, err := a.manager.verifyUpdateIdleWithRecovery(t.Context(), checks)
	if err != nil || len(proof["runtime"].disconnected) != 1 {
		t.Fatalf("verified Claude turn did not recover: %v", err)
	}
}

func TestArchiveDisconnectedTurnRequiresMatchingCompletion(t *testing.T) {
	a, runtime, server, session, _ := archiveJobFixture(t)
	proxy, _, _ := newNativeProxyTest(t)
	key := nativeTurn{session.ThreadID, "lost"}
	other := nativeTurn{"other", "unrelated"}
	proxy.rememberDisconnectedLocked(key)
	proxy.rememberDisconnectedLocked(other)
	a.manager.mu.Lock()
	a.manager.attachments[runtime.ID] = proxy
	a.manager.mu.Unlock()
	c := agentCommand(runtime, session, protocol.ArchiveSession)
	job := sessionArchiveJob{Session: session, ProjectPath: session.CWD}
	set := func(turn string) {
		server.SetThreads([]map[string]any{
			{"id": session.ThreadID, "cwd": session.CWD, "status": "notLoaded", "turns": []map[string]any{finishedNativeTurn(turn, "completed")}},
			{"id": "other", "cwd": runtime.DefaultCWD + "/another-project", "status": "idle"},
		}, nil)
	}
	set("different")
	if cleanup, err := a.projectArchiveGuard(t.Context(), c, job, false); err == nil {
		cleanup()
		t.Fatal("archive bypassed missing turn evidence")
	}
	if len(proxy.disconnectedToVerify()) != 2 {
		t.Fatal("unsuccessful project check lost evidence")
	}
	set("lost")
	cleanup, err := a.projectArchiveGuard(t.Context(), c, job, false)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	pending := proxy.disconnectedToVerify()
	if _, ok := pending[other]; !ok || len(pending) != 1 {
		t.Fatal("archive cleared unrelated disconnected work or left a stale project marker")
	}
}

func TestUpdateDisconnectedTurnWaitsForOutstandingAsyncQuestion(t *testing.T) {
	a, server, proxy := disconnectedTurnFixture(t)
	runtime := a.manager.Snapshot()[0]
	s := installSession(a, runtime, "other", "")
	waitUpdateSessionReady(t, a, runtime, s)
	server.SetThreads([]map[string]any{
		{"id": "native", "status": "idle", "turns": []map[string]any{finishedNativeTurn("lost", "completed")}},
		{"id": s.ThreadID, "status": "idle"},
	}, []string{"native", s.ThreadID})
	approval := emitTestAsyncQuestion(t, a, runtime, s, "older")
	ack := func() {
		events, err := a.store.OutboxAfter(0)
		if err != nil || len(events) == 0 {
			t.Fatalf("question events unavailable: %v", err)
		}
		if err := a.store.AckThrough(events[len(events)-1].Seq); err != nil {
			t.Fatal(err)
		}
	}
	ack()
	expectDisconnectBlocked(t, a, proxy, "active or queued work")
	command := asyncAnswerCommand(runtime, s, approval)
	command.Arguments.Answers, command.Arguments.Decision = nil, "dismiss"
	waitAsyncCommand(t, a, command, CommandCompleted)
	ack()
	prepareRecoveredUpdate(t, a, proxy)
}

func TestUpdateDisconnectedTurnRejectsInvalidInventory(t *testing.T) {
	a, server, proxy := disconnectedTurnFixture(t)
	server.SetThreads([]map[string]any{
		{"id": "native", "status": "idle", "turns": []map[string]any{finishedNativeTurn("lost", "completed")}},
	}, []string{"native"})
	for _, reply := range []any{map[string]any{}, map[string]any{"data": nil}, map[string]any{"data": []string{""}}} {
		if err := server.SetMethodResult("thread/loaded/list", reply); err != nil {
			t.Fatal(err)
		}
		expectDisconnectBlocked(t, a, proxy, "cannot verify loaded threads")
	}
}
