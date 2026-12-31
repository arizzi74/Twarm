package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/protocol"
)

func TestWebUIRecentHistoryFastPathAndBoundedDurability(t *testing.T) {
	a, runtime, server, cleanup := testAgent(t, "private-secret")
	defer cleanup()
	client := mustClient(t, a, runtime)
	useWebUIHistoryFixture(a, client)
	session := installSession(a, runtime, "recent", "")
	server.SetThreads([]map[string]any{{"id": session.ThreadID, "cwd": session.CWD, "source": "cli", "status": "idle"}}, []string{session.ThreadID})
	if err := a.observeWebUISession(t.Context(), runtime, session); err != nil {
		t.Fatal(err)
	}
	emit := activePreviewEmitter(t, a, runtime, server, session)
	emit("turn/started", `{"threadId":"recent","turn":{"id":"active","status":"inProgress","items":[]}}`)
	for i := 0; i < 45; i++ {
		emit("item/completed", fmt.Sprintf(`{"threadId":"recent","turnId":"active","completedAtMs":1700000000000,"item":{"id":"call-%d","type":"commandExecution","command":"run private-secret","status":"completed","aggregatedOutput":"omit-result"}}`, i))
	}
	before := len(server.Calls())
	request := webUIHistoryRequest{Limit: 20, Direction: "desc", indexOnly: true, tools: &webUITools{}}
	raw, err := a.webUIHistory(t.Context(), runtime, session, request)
	if err != nil {
		t.Fatal(err)
	}
	page := webUITestPage(t, raw)
	if len(page.Data) != 20 || recentItemID(page.Data[0].Item) != "call-44" || recentItemID(page.Data[19].Item) != "call-25" || page.NextCursor == "" || page.RefreshPending {
		t.Fatalf("recent page did not return newest 20: %+v", page)
	}
	if strings.Contains(string(raw), "private-secret") || strings.Contains(string(raw), "omit-result") {
		t.Fatal("unprojected tool data")
	}
	if page.Data[0].CompletedAtMS == nil || *page.Data[0].CompletedAtMS != 1700000000000 {
		t.Fatal("lost native completion time")
	}
	toolTestRef(t, page.Data[0].Item)
	metadata, err := a.webUIHistory(t.Context(), runtime, session, webUIHistoryRequest{Limit: 1, Direction: "desc", indexOnly: true, metadata: true})
	if err != nil || !strings.Contains(string(metadata), `"status":"inProgress"`) {
		t.Fatalf("cached metadata: %s %v", metadata, err)
	}
	if len(server.Calls()) != before {
		t.Fatal("cached read called the native runtime")
	}
	// An older page hands off at the cached boundary, not the turn head.
	items := make([]map[string]any, 45)
	for i := range items {
		items[i] = map[string]any{"id": fmt.Sprintf("call-%d", i), "type": "commandExecution", "command": "run", "status": "completed", "aggregatedOutput": "native-detail"}
	}
	server.SetThreads([]map[string]any{{"id": session.ThreadID, "cwd": session.CWD, "source": "cli", "status": "active", "turns": []map[string]any{{"id": "active", "status": "inProgress", "items": items}}}}, []string{session.ThreadID})
	older, err := a.webUIHistory(t.Context(), runtime, session, webUIHistoryRequest{Limit: 20, Direction: "desc", Cursor: page.NextCursor, tools: &webUITools{}})
	if err != nil {
		t.Fatal(err)
	}
	olderPage := webUITestPage(t, older)
	if len(olderPage.Data) != 20 || recentItemID(olderPage.Data[0].Item) != "call-24" || recentItemID(olderPage.Data[19].Item) != "call-5" {
		t.Fatalf("older page crossed the recent boundary: %+v", olderPage)
	}
	saved := a.store.loadRecentHistory(session)
	if saved == nil || len(saved.Rows) != recentHistoryRows || recentItemID(saved.Rows[0].Item) != "call-5" {
		t.Fatal("recent tail was not durably bounded")
	}
	encoded, _ := json.Marshal(saved)
	if strings.Contains(string(encoded), "omit-result") || strings.Contains(string(encoded), "private-secret") {
		t.Fatal("secret or raw tool output persisted")
	}
	emit("turn/completed", `{"threadId":"recent","turn":{"id":"active","status":"completed","items":[]}}`)
	metadata, err = a.webUIHistory(t.Context(), runtime, session, webUIHistoryRequest{Limit: 1, Direction: "desc", indexOnly: true, metadata: true})
	if err != nil || !strings.Contains(string(metadata), `"status":"completed"`) {
		t.Fatalf("terminal metadata: %s %v", metadata, err)
	}
	if a.store.loadRecentHistory(session).Latest.Status != "completed" {
		t.Fatal("completion did not persist")
	}
}

func TestWebUIRecentHistoryReopensAndPurges(t *testing.T) {
	path, workerID := filepath.Join(t.TempDir(), "state.db"), uuid.NewString()
	store, err := OpenStore(path, workerID)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := store.BeginRuntime("primary", "Primary", "/work")
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.UpsertSession(protocol.Session{RuntimeID: runtime.ID, ThreadID: "head", CWD: "/work", State: "idle"})
	if err != nil {
		t.Fatal(err)
	}
	record := &recentHistoryRecord{SessionID: session.ID, Generation: runtime.Generation, Complete: true, Latest: recentHistoryTurn{ID: "turn", Status: "completed"}}
	record.add(webUIHistoryEntry{TurnID: "turn", Item: json.RawMessage(`{"id":"message","type":"agentMessage","text":"read me"}`)})
	if err = store.saveRecentHistory(session, record); err != nil {
		t.Fatal(err)
	}
	if err = store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenStore(path, workerID)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if saved := store.loadRecentHistory(session); saved == nil || len(saved.Rows) != 1 || recentItemID(saved.Rows[0].Item) != "message" {
		t.Fatal("lost recent history on reopen")
	}
	changed := session
	changed.ID = uuid.NewString()
	if store.loadRecentHistory(changed) != nil {
		t.Fatal("another session could read the index")
	}
	if _, err = store.DeleteSession(runtime, session); err != nil {
		t.Fatal(err)
	}
	if store.loadRecentHistory(session) != nil {
		t.Fatal("deleted session index retained")
	}
}

func TestWebUIRecentHistoryColdWarmDoesNotBlockActor(t *testing.T) {
	a, runtime, server, cleanup := testAgent(t)
	defer cleanup()
	session := installSession(a, runtime, "cold", "turn")
	client := mustClient(t, a, runtime)
	server.SetThreads([]map[string]any{{"id": session.ThreadID, "cwd": session.CWD, "source": "cli", "status": "active", "turns": []map[string]any{webUITestTurn("turn", "inProgress", 2)}}}, []string{session.ThreadID})
	if err := a.observeWebUISession(t.Context(), runtime, session); err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	a.historySource = func(context.Context, string) (webUIHistorySource, error) {
		return webUIBlockingHistorySource{webUIFixtureHistorySource{client}, session.ThreadID, entered, release}, nil
	}
	req := webUIHistoryRequest{Limit: 20, Direction: "desc", indexOnly: true}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	raw, err := a.webUIHistory(ctx, runtime, session, req)
	if err != nil {
		t.Fatal(err)
	}
	if page := webUITestPage(t, raw); !page.RefreshPending || len(page.Data) != 0 {
		t.Fatalf("cold cache response: %+v", page)
	}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("warmup did not start")
	}
	metadata, err := a.webUIHistory(ctx, runtime, session, webUIHistoryRequest{Limit: 1, Direction: "desc", indexOnly: true, metadata: true})
	if err != nil || !strings.Contains(string(metadata), `"inProgress"`) {
		t.Fatalf("blocked active metadata %s %v", metadata, err)
	}
	close(release)
	waitFor(t, func() bool { r := a.store.loadRecentHistory(session); return r != nil && len(r.Rows) == 2 })
	raw, err = a.webUIHistory(t.Context(), runtime, session, req)
	if err != nil {
		t.Fatal(err)
	}
	if page := webUITestPage(t, raw); len(page.Data) != 2 || page.RefreshPending {
		t.Fatalf("warm cache response: %+v", page)
	}
}

func TestWebUIRecentHistoryKeepsTwentyWhenLargeTailRollsOver(t *testing.T) {
	record := recentHistoryRecord{}
	text := strings.Repeat("x", 120<<10)
	for i := 0; i < 100; i++ {
		raw, _ := json.Marshal(map[string]string{"id": fmt.Sprintf("item-%d", i), "type": "agentMessage", "text": text})
		record.Rows = append(record.Rows, webUIHistoryEntry{TurnID: "turn", Item: raw})
	}
	record.trim()
	if len(record.Rows) < 20 || len(record.Rows) >= recentHistoryRows || recentItemID(record.Rows[len(record.Rows)-1].Item) != "item-99" || recentItemID(record.Rows[len(record.Rows)-20].Item) != "item-80" {
		t.Fatalf("large tail lost latest twenty: %d rows", len(record.Rows))
	}
}
