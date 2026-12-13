package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/iaia/telegramgw/internal/codexadapter/codextest"
	"github.com/iaia/telegramgw/internal/protocol"
)

// Exercise the adapter's real event decoding and the worker's durable observer.
// No web relay needs to be attached while the turn is producing items.
func activePreviewEmitter(t *testing.T, a *Agent, runtime protocol.Runtime, server *codextest.Server, session protocol.Session) func(string, string) {
	t.Helper()
	client := mustClient(t, a, runtime)
	actor := a.actorForThread(runtime.ID, session.ThreadID)
	return func(method, params string) {
		t.Helper()
		if err := server.Emit(method, json.RawMessage(params)); err != nil {
			t.Fatal(err)
		}
		select {
		case event := <-client.Events():
			if event.Method != method || event.ThreadID != session.ThreadID {
				t.Fatalf("unexpected event %s for %q", event.Method, event.ThreadID)
			}
			a.onEvent(runtime, event)
		case <-time.After(2 * time.Second):
			t.Fatal("missing observer notification")
		}
		// Once dequeued the actor must finish this event before the next RPC.
		waitFor(t, func() bool { return len(actor.eventQueue) == 0 })
	}
}

func TestWebUIActivePreviewFromStartSurvivesDisconnect(t *testing.T) {
	a, runtime, server, cleanup := testAgent(t, "private-secret")
	defer cleanup()
	client := mustClient(t, a, runtime)
	useWebUIHistoryFixture(a, client)
	session := installSession(a, runtime, "observed", "")
	server.SetThreads([]map[string]any{{"id": session.ThreadID, "cwd": session.CWD, "source": "cli", "status": "idle"}}, []string{session.ThreadID})
	if err := a.observeWebUISession(t.Context(), runtime, session); err != nil {
		t.Fatal(err)
	}
	server.SetThreads([]map[string]any{{"id": session.ThreadID, "cwd": session.CWD, "status": "active", "turns": []map[string]any{webUITestTurn("active", "inProgress", 0)}}}, []string{session.ThreadID})
	emit := activePreviewEmitter(t, a, runtime, server, session)
	emit("turn/started", `{"threadId":"observed","turn":{"id":"active","status":"inProgress","items":[{"id":"u","type":"userMessage","content":[{"type":"text","text":"draw"},{"type":"image","url":"omit-image"}]}]}}`)
	emit("item/started", `{"threadId":"observed","turnId":"active","startedAtMs":1700000001000,"item":{"id":"call","type":"commandExecution","command":"run private-secret","status":"inProgress"}}`)
	emit("item/completed", `{"threadId":"observed","turnId":"active","item":{"id":"r","type":"reasoning","summary":["public"],"content":["omit-private"]}}`)

	read := func(limit int, cursor string) webUIHistoryPage {
		t.Helper()
		raw, err := a.webUIHistory(t.Context(), runtime, session, webUIHistoryRequest{Limit: limit, Direction: "desc", Cursor: cursor, tools: &webUITools{}})
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "omit-") || strings.Contains(string(raw), "private-secret") || fullWebUIHistoryReads(server) != 0 {
			t.Fatal("exposed a body or fetched full history while observing the turn")
		}
		return webUITestPage(t, raw)
	}
	first := read(1, "")
	if len(first.Data) != 1 || first.NextCursor == "" || !strings.Contains(string(first.Data[0].Item), "public") {
		t.Fatalf("first page %+v", first)
	}

	// No connected browser. The completion is sparse, its command is only on
	// the original start. Replays must not duplicate rows or undo an outcome.
	emit("item/commandExecution/outputDelta", `{"threadId":"observed","turnId":"active","itemId":"call","delta":"omit-output"}`)
	emit("item/completed", `{"threadId":"observed","turnId":"active","completedAtMs":1700000002000,"item":{"id":"call","type":"commandExecution","exitCode":1,"status":"failed","aggregatedOutput":"omit-result"}}`)
	emit("item/started", `{"threadId":"observed","turnId":"active","item":{"id":"call","type":"commandExecution","command":"omit-replay","status":"inProgress"}}`)
	emit("item/completed", `{"threadId":"observed","turnId":"active","item":{"id":"generated","type":"imageGeneration","status":"completed","result":"omit-pixels"}}`)
	emit("item/completed", `{"threadId":"observed","turnId":"active","item":{"id":"progress","type":"agentMessage","phase":"commentary","text":"latest private-secret"}}`)
	emit("item/completed", `{"threadId":"observed","turnId":"stale","item":{"id":"stale","type":"agentMessage","text":"omit-wrong-turn"}}`)
	page := read(20, "")
	if len(page.Data) != 5 || webUIItemID(page.Data[0].Item) != "progress" || !strings.Contains(string(page.Data[0].Item), "latest [REDACTED]") || !strings.Contains(string(page.Data[4].Item), "[Image]") {
		t.Fatalf("current page %+v", page)
	}
	toolTestRef(t, page.Data[1].Item)
	call := page.Data[3]
	if !strings.Contains(string(call.Item), "run [REDACTED]") || !strings.Contains(string(call.Item), "failed") || call.StartedAtMS == nil || *call.StartedAtMS != 1700000001000 || call.CompletedAtMS == nil || *call.CompletedAtMS != 1700000002000 {
		t.Fatalf("lost tool preview or lifecycle: %s", call.Item)
	}
	old := read(20, first.NextCursor)
	if len(old.Data) != 2 || !strings.Contains(string(old.Data[0].Item), "inProgress") || old.Data[0].CompletedAtMS != nil {
		t.Fatal("new activity shifted or edited a previously issued cursor")
	}
	// The lifetime of the live preview is independent of cursor expiry.
	a.webHistory.mu.Lock()
	for _, snapshot := range a.webHistory.snapshots {
		snapshot.created = time.Now().Add(-2 * webUIHistoryTTL)
	}
	a.webHistory.mu.Unlock()
	if after := read(20, ""); len(after.Data) != 5 {
		t.Fatal("running turn disappeared when a paging snapshot expired")
	}
	emit("turn/completed", `{"threadId":"observed","turn":{"id":"active","status":"completed"}}`)
	waitFor(t, func() bool { return sessionTurn(a.store, session.ID) == "" })
	a.webHistory.mu.Lock()
	defer a.webHistory.mu.Unlock()
	if len(a.webHistory.snapshots) != 0 || a.webHistory.bytes != 0 {
		t.Fatal("ended turn retained unused active snapshots")
	}
}

func TestWebUIActivePreviewSeedsOnceAndDropsOnTerminal(t *testing.T) {
	for _, status := range []string{"completed", "failed", "interrupted"} {
		t.Run(status, func(t *testing.T) {
			a, runtime, server, cleanup := testAgent(t)
			defer cleanup()
			client := mustClient(t, a, runtime)
			useWebUIHistoryFixture(a, client)
			session := installSession(a, runtime, "joined", "active")
			set := func(status string, count int) {
				server.SetThreads([]map[string]any{{"id": session.ThreadID, "cwd": session.CWD, "source": "cli", "status": "active", "turns": []map[string]any{webUITestTurn("active", status, count)}}}, []string{session.ThreadID})
			}
			set("inProgress", 25)
			if err := a.observeWebUISession(t.Context(), runtime, session); err != nil {
				t.Fatal(err)
			}
			emit := activePreviewEmitter(t, a, runtime, server, session)
			emit("item/completed", `{"threadId":"joined","turnId":"active","item":{"id":"active-024","type":"agentMessage","text":"message 24"}}`)
			check := func(wantID, wantStatus string, reads int) string {
				t.Helper()
				raw, err := a.webUIHistory(t.Context(), runtime, session, webUIHistoryRequest{Limit: 20, Direction: "desc"})
				if err != nil {
					t.Fatal(err)
				}
				page := webUITestPage(t, raw)
				if len(page.Data) != 20 || webUIItemID(page.Data[0].Item) != wantID || page.Data[0].TurnStatus != wantStatus || fullWebUIHistoryReads(server) != reads {
					t.Fatalf("unexpected state, %d full reads, %s", fullWebUIHistoryReads(server), raw)
				}
				return page.NextCursor
			}
			cursor := check("active-024", "inProgress", 1)
			emit("item/completed", `{"threadId":"joined","turnId":"active","item":{"id":"active-025","type":"agentMessage","text":"message 25"}}`)
			check("active-025", "inProgress", 1)
			check("active-025", "inProgress", 1)
			set(status, 27)
			emit("turn/completed", fmt.Sprintf(`{"threadId":"joined","turn":{"id":"active","status":%q,"items":[]}}`, status))
			waitFor(t, func() bool { return sessionTurn(a.store, session.ID) == "" })
			a.webHistory.mu.Lock()
			count, size := len(a.webHistory.active), a.webHistory.activeBytes
			a.webHistory.mu.Unlock()
			if count != 0 || size != 0 {
				t.Fatalf("%s left a running preview (%d, %d bytes)", status, count, size)
			}
			check("active-026", status, 2)
			check("active-026", status, 2)
			older, err := a.webUIHistory(t.Context(), runtime, session, webUIHistoryRequest{Limit: 20, Direction: "desc", Cursor: cursor})
			if err != nil || len(webUITestPage(t, older).Data) != 5 || fullWebUIHistoryReads(server) != 2 {
				t.Fatalf("ending the turn disrupted a previous page: %v %s", err, older)
			}
		})
	}
}

func TestWebUIActivePreviewHandlesEventsOverlappingColdRead(t *testing.T) {
	a, runtime, server, cleanup := testAgent(t)
	defer cleanup()
	client := mustClient(t, a, runtime)
	session := installSession(a, runtime, "overlap", "active")
	turn := webUITestTurn("active", "inProgress", 0)
	turn["items"] = []map[string]any{{"id": "item-1", "type": "agentMessage", "text": "same text", "phase": "commentary"}}
	server.SetThreads([]map[string]any{{"id": session.ThreadID, "cwd": session.CWD, "status": "active", "turns": []map[string]any{turn}}}, []string{session.ThreadID})
	if err := a.observeWebUISession(t.Context(), runtime, session); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	a.historySource = func(context.Context, string) (webUIHistorySource, error) {
		return webUIBlockingHistorySource{webUIFixtureHistorySource{client}, session.ThreadID, entered, release}, nil
	}
	req := webUIHistoryRequest{Limit: 20, Direction: "desc"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := a.webUIHistory(ctx, runtime, session, req)
		done <- err
	}()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// The same message arrived over the observer under its live ID. The
	// legacy read has no way to prove whether this is an intentional repeat.
	const params = `{"threadId":"overlap","turnId":"active","item":{"id":"%s","type":"agentMessage","phase":"commentary","text":"same text"}}`
	if err := server.Emit("item/completed", json.RawMessage(fmt.Sprintf(params, "live-1"))); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-client.Events():
		a.onEvent(runtime, event)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	useWebUIHistoryFixture(a, client)
	check := func(count int) {
		t.Helper()
		raw, err := a.webUIHistory(ctx, runtime, session, req)
		if err != nil || len(webUITestPage(t, raw).Data) != count || fullWebUIHistoryReads(server) != 2 {
			t.Fatalf("overlapping history: %s (%v, %d reads)", raw, err, fullWebUIHistoryReads(server))
		}
	}
	check(1)
	// Identical text arriving after that read is a new message.
	emit := activePreviewEmitter(t, a, runtime, server, session)
	emit("item/completed", fmt.Sprintf(params, "live-2"))
	check(2)
}

func TestWebUIActivePreviewInvalidation(t *testing.T) {
	a, runtime, server, cleanup := testAgent(t)
	defer cleanup()
	client := mustClient(t, a, runtime)
	useWebUIHistoryFixture(a, client)
	session := installSession(a, runtime, "invalidate", "active")
	scope := webUIHistoryScope{Runtime: runtime.ID, Thread: session.ThreadID, Generation: runtime.Generation}
	set := func(n int) {
		server.SetThreads([]map[string]any{{"id": session.ThreadID, "cwd": session.CWD, "status": "active", "turns": []map[string]any{webUITestTurn("active", "inProgress", n)}}}, []string{session.ThreadID})
	}
	read := func(n, reads int) {
		t.Helper()
		raw, err := a.webUIHistory(t.Context(), runtime, session, webUIHistoryRequest{Limit: 20, Direction: "desc"})
		if err != nil || len(webUITestPage(t, raw).Data) != n || fullWebUIHistoryReads(server) != reads {
			t.Fatalf("unexpected refreshed history: %s (%v, %d reads)", raw, err, fullWebUIHistoryReads(server))
		}
	}
	set(1)
	if err := a.observeWebUISession(t.Context(), runtime, session); err != nil {
		t.Fatal(err)
	}
	read(1, 1)
	read(1, 1)
	emit := activePreviewEmitter(t, a, runtime, server, session)
	emit("thread/history/recovered", `{"threadId":"invalidate"}`)
	set(2)
	read(2, 2)
	emit("item/completed", `{"threadId":"invalidate","turnId":"active","item":{"type":"agentMessage","text":"missing identity"}}`)
	set(3)
	read(3, 3)
	emit("thread/closed", `{"threadId":"invalidate"}`)
	set(4)
	read(4, 4)
	if a.webHistory.activePreview(scope, "active", false) != nil {
		t.Fatal("an unobserved thread retained an active preview")
	}
	if err := a.observeWebUISession(t.Context(), runtime, session); err != nil {
		t.Fatal(err)
	}
	read(4, 5)
	read(4, 5)
	runtime.Generation++
	a.onSession(runtime, session)
	if a.webHistory.activePreview(scope, "active", false) != nil {
		t.Fatal("retained a preview across runtime restart")
	}
}

func TestWebUIActivePreviewScopedAndBounded(t *testing.T) {
	var cache webUIHistoryCache
	scope := webUIHistoryScope{Runtime: "r", Thread: "t", Generation: 1}
	p := cache.activePreview(scope, "running", true)
	for _, other := range []webUIHistoryScope{{Runtime: "other", Thread: "t", Generation: 1}, {Runtime: "r", Thread: "other", Generation: 1}, {Runtime: "r", Thread: "t", Generation: 2}} {
		if cache.activePreview(other, "running", false) != nil {
			t.Fatal("cross-session hit")
		}
	}
	if cache.activePreview(scope, "other-turn", false) != nil {
		t.Fatal("cross-turn hit")
	}
	for i := range webUIActiveTurns {
		cache.activePreview(webUIHistoryScope{Runtime: "r", Thread: fmt.Sprint(i), Generation: 1}, "running", true)
	}
	if len(cache.active) != webUIActiveTurns || cache.activePreview(scope, "running", false) != nil {
		t.Fatal("oldest turn was not evicted")
	}
	row := webUIActiveRow{kind: "agentMessage", item: json.RawMessage(strings.Repeat("x", webUIHistoryItemBytes))}
	if cache.putActive(scope, p, row) {
		t.Fatal("an evicted preview was reinstalled")
	}
	for j := range 3 {
		scope.Thread = fmt.Sprint(j)
		p = cache.activePreview(scope, "running", true)
		for i := range 48 {
			row.query.ItemID = fmt.Sprint(i)
			if !cache.putActive(scope, p, row) || cache.activeBytes > webUIActiveBytes {
				t.Fatal("shared budget not enforced")
			}
		}
	}
	if len(cache.active) != 2 {
		t.Fatalf("budget eviction left %d active turns", len(cache.active))
	}
	for i := 48; i < 100; i++ {
		row.query.ItemID = fmt.Sprint(i)
		if !cache.putActive(scope, p, row) {
			break
		}
	}
	if cache.activePreview(scope, "running", false) != nil || cache.activeBytes > webUIActiveTurnBytes {
		t.Fatal("oversized turn left a partial preview")
	}
}
