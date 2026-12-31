package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func toolTestRef(t *testing.T, item json.RawMessage) string {
	t.Helper()
	var result struct {
		ToolRef     string
		ToolPreview bool
	}
	if json.Unmarshal(item, &result) != nil || !result.ToolPreview || result.ToolRef == "" {
		t.Fatal("missing tool reference")
	}
	return result.ToolRef
}

func toolTestRead(t *testing.T, r *webUIRelay, ref string) webUIHistoryRequest {
	t.Helper()
	if _, err := r.clientMessage([]byte(fmt.Sprintf(`{"id":3,"method":"gateway/tool/read","params":{"threadId":"%s","ref":"%s"}}`, r.session.ThreadID, ref))); err != nil {
		t.Fatal(err)
	}
	req := r.itemRequests["n:3"]
	delete(r.itemRequests, "n:3")
	delete(r.pending, "n:3")
	if req.tool == nil {
		t.Fatal("missing lookup")
	}
	return req
}

func TestWebUIToolPreviewCrossesLargeActiveTurnWithoutLoadingBodies(t *testing.T) {
	a, runtime, observer, cleanup := testAgent(t, "private-secret")
	defer cleanup()
	client := mustClient(t, a, runtime)
	listener, err := net.Listen("unix", filepath.Join(attachmentTestDir(t), "large.sock"))
	if err != nil {
		t.Fatal(err)
	}
	var reads atomic.Int32
	// Larger than the native 32 MiB RPC limit, delivered as a single frame
	// without actually constructing a 34 MiB fixture in the test process.
	chunk := strings.Repeat("x", 1<<20)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		ws, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		for {
			_, data, err := ws.Read(req.Context())
			if err != nil {
				return
			}
			var rpc webUIRPC
			if json.Unmarshal(data, &rpc) != nil {
				return
			}
			switch rpc.Method {
			case "initialize":
				if ws.Write(req.Context(), websocket.MessageText, []byte(`{"id":`+string(rpc.ID)+`,"result":{}}`)) != nil {
					return
				}
			case "initialized":
			case "thread/turns/list":
				if string(rpc.Params["limit"]) != "1" || string(rpc.Params["itemsView"]) != `"full"` || string(rpc.Params["threadId"]) != `"heavy"` {
					return
				}
				reads.Add(1)
				writer, err := ws.Writer(req.Context(), websocket.MessageText)
				if err != nil {
					return
				}
				_, _ = io.WriteString(writer, `{"id":`+string(rpc.ID)+`,"result":{"data":[{"id":"one","itemsView":"full","status":"inProgress","items":[{"id":"asked","type":"userMessage","content":[{"type":"text","text":"visible prompt"}]}`)
				for i := 0; i < 34; i++ {
					_, _ = fmt.Fprintf(writer, `,{"id":"tool-%d","type":"commandExecution","status":"completed","exitCode":0,"command":"run %d private-secret","aggregatedOutput":"body-%d private-secret `, i, i, i)
					if _, err := io.WriteString(writer, chunk); err != nil {
						return
					}
					_, _ = io.WriteString(writer, `"}`)
				}
				_, _ = io.WriteString(writer, `,{"id":"progress","type":"agentMessage","phase":"commentary","text":"visible progress"}]}]}}`)
				if writer.Close() != nil {
					return
				}
			default:
				return
			}
		}
	})}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()
	runtime.LocalSocket = listener.Addr().String()
	a.manager.install(runtime, client)
	session := installSession(a, runtime, "heavy", "one")
	observer.SetThreads([]map[string]any{{"id": session.ThreadID, "cwd": session.CWD, "source": "cli", "turns": []map[string]any{webUITestTurn("one", "inProgress", 0)}}}, []string{session.ThreadID})
	if err := a.observeWebUISession(t.Context(), runtime, session); err != nil {
		t.Fatal(err)
	}
	r := testWebUIRelay()
	r.session, r.runtime, r.ctx, r.resumed = session, runtime, t.Context(), true
	r.pool = newWebUIRelays(&Connection{cfg: a.cfg, store: a.store, historyWebUI: a.webUIHistory}, t.Context(), nil)
	started := time.Now()
	// The cold native read now normally runs in the background. Give this
	// large synthetic fixture the on-demand read budget even under -race.
	coldCtx, cancelCold := context.WithTimeout(t.Context(), 45*time.Second)
	raw, err := a.webUIHistory(coldCtx, runtime, session, webUIHistoryRequest{Limit: 20, Direction: "desc", tools: &r.tools})
	cancelCold()
	cold := time.Since(started)
	if err != nil {
		t.Fatal(err)
	}
	page := webUITestPage(t, raw)
	if len(raw) > 16000 || bytes.Contains(raw, []byte("body-")) || bytes.Contains(raw, []byte("private-secret")) || !bytes.Contains(raw, []byte("visible progress")) || !bytes.Contains(raw, []byte("[REDACTED]")) || len(page.Data) != 20 || page.NextCursor == "" {
		t.Fatalf("unexpected projected page: %d bytes, %d items", len(raw), len(page.Data))
	}
	if a.webHistory.bytes > 64000 || r.tools.bytes != 0 {
		t.Fatal("tool bodies were cached on initial load")
	}
	ref := toolTestRef(t, page.Data[1].Item)
	// A new viewer reuses the active turn but gets independent detail handles.
	var reopened webUITools
	started = time.Now()
	warm, err := a.webUIHistory(t.Context(), runtime, session, webUIHistoryRequest{Limit: 20, Direction: "desc", tools: &reopened})
	t.Logf("34 MiB active turn, first load %v, reopen %v", cold, time.Since(started))
	if err != nil || reads.Load() != 1 || reopened.bytes != 0 || bytes.Contains(warm, []byte("body-")) || bytes.Contains(warm, []byte("private-secret")) {
		t.Fatalf("reopened active preview: reads=%d err=%v", reads.Load(), err)
	}
	warmPage := webUITestPage(t, warm)
	if len(warmPage.Data) != 20 || webUIItemID(warmPage.Data[1].Item) != "tool-33" {
		t.Fatal("reopen lost the latest items")
	}
	fresh := toolTestRef(t, warmPage.Data[1].Item)
	if _, ok := reopened.lookup(ref); ok || fresh == ref {
		t.Fatal("a tool reference was shared across viewers")
	}
	older, err := a.webUIHistory(t.Context(), runtime, session, webUIHistoryRequest{Limit: 20, Direction: "desc", Cursor: page.NextCursor, tools: &r.tools})
	if err != nil || !bytes.Contains(older, []byte("visible prompt")) || reads.Load() != 1 {
		t.Fatalf("cached continuation: reads=%d err=%v", reads.Load(), err)
	}
	// Simulate a new head after the original preview. The detail read must
	// relocate the original turn and never take an item from the new turn.
	observer.SetThreads([]map[string]any{{"id": session.ThreadID, "cwd": session.CWD, "source": "cli", "turns": []map[string]any{webUITestTurn("one", "completed", 0), webUITestTurn("two", "inProgress", 0)}}}, []string{session.ThreadID})
	request := toolTestRead(t, r, ref)
	detailCtx, cancelDetail := context.WithTimeout(t.Context(), 45*time.Second)
	detail, err := a.webUIHistory(detailCtx, runtime, session, request)
	cancelDetail()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(detail, []byte("body-33 [REDACTED]")) || bytes.Contains(detail, []byte("body-32")) || bytes.Contains(detail, []byte("private-secret")) || len(detail) < 1<<20 || reads.Load() != 2 {
		t.Fatalf("selected tool detail: %d bytes, %d reads", len(detail), reads.Load())
	}
	if fullWebUIHistoryReads(observer) != 0 || !client.UpdateQuiescent() {
		t.Fatal("history disturbed the durable observer")
	}
	current := runtime
	current.Generation++
	if _, err := a.webUIHistory(t.Context(), current, session, request); err == nil {
		t.Fatal("stale generation could read a tool")
	}
}

func TestWebUIToolPreviewLiveNativeAndScopedReads(t *testing.T) {
	r := testWebUIRelay()
	r.resumed = true
	for _, raw := range []string{
		`{"method":"item/started","params":{"threadId":"thread","turnId":"t","item":{"id":"a","type":"dynamicToolCall","namespace":"claude","tool":"Bash","status":"inProgress","arguments":{"command":"detail-only"}}}}`,
		`{"method":"item/completed","params":{"threadId":"thread","turnId":"t","item":{"id":"b","type":"mcpToolCall","server":"fixture","tool":"find","status":"completed","arguments":"detail-only","result":{"isError":true,"content":["detail-only"]}}}}`,
		`{"method":"turn/completed","params":{"threadId":"thread","turn":{"id":"t","status":"completed","items":[{"id":"c","type":"webSearch","query":"words","results":["detail-only"]}]}}}`,
		`{"method":"turn/diff/updated","params":{"threadId":"thread","turnId":"t","diff":"detail-only"}}`,
		`{"id":2,"result":{"data":[{"turnId":"t","item":{"id":"d","type":"commandExecution","status":"completed","command":"echo preview","exitCode":1,"aggregatedOutput":"detail-only"}}]}}`,
	} {
		if strings.HasPrefix(raw, `{"id":2`) {
			if _, err := r.clientMessage([]byte(`{"id":2,"method":"thread/items/list","params":{}}`)); err != nil {
				t.Fatal(err)
			}
		}
		preview, err := r.serverMessage([]byte(raw))
		if err != nil || bytes.Contains(preview, []byte("detail-only")) || !bytes.Contains(preview, []byte("toolRef")) {
			t.Fatalf("unexpected preview: %s %v", preview, err)
		}
		if strings.Contains(raw, "isError") && !bytes.Contains(preview, []byte(`"isError":true`)) {
			t.Fatal("lost tool failure outcome")
		}
		ref := r.tools.order[len(r.tools.order)-1]
		request := toolTestRead(t, r, ref)
		if request.tool.turn != "t" || !bytes.Contains(request.tool.body, []byte("detail-only")) {
			t.Fatal("missing detail")
		}
		other := testWebUIRelay()
		for _, params := range []string{fmt.Sprintf(`{"ref":"%s"}`, ref), `{}`, `{"ref":"not-a-reference"}`} {
			other.resumed = true
			if _, err := other.clientMessage([]byte(fmt.Sprintf(`{"id":4,"method":"gateway/tool/read","params":%s}`, params))); err == nil {
				t.Fatal("foreign tool reference accepted")
			}
		}
		for _, params := range []string{`{"ref":"%s","threadId":"other"}`, `{"ref":"%s","itemId":"another"}`, `{"ref":"%s","cursor":"native"}`} {
			if _, err := r.clientMessage([]byte(fmt.Sprintf(`{"id":4,"method":"gateway/tool/read","params":`+params+`}`, ref))); err == nil {
				t.Fatal("caller could redirect a tool read")
			}
		}
	}
	r.resumed = false
	if _, err := r.clientMessage([]byte(fmt.Sprintf(`{"id":5,"method":"gateway/tool/read","params":{"ref":"%s"}}`, r.tools.order[0]))); err == nil {
		t.Fatal("read without resume")
	}
}

func TestWebUIToolCacheBounded(t *testing.T) {
	var tools webUITools
	oldest := tools.remember(webUIToolTarget{body: json.RawMessage(`{}`)})
	for range webUIToolRefs {
		tools.remember(webUIToolTarget{})
	}
	if _, ok := tools.lookup(oldest); ok || len(tools.entries) != webUIToolRefs || tools.bytes != 0 {
		t.Fatal("entry bounds")
	}
	body := make(json.RawMessage, webUIToolDetailBytes)
	first := tools.remember(webUIToolTarget{turn: "preserved", body: body})
	for range 2 {
		tools.remember(webUIToolTarget{body: body})
	}
	if old, ok := tools.lookup(first); !ok || old.turn != "preserved" || old.body != nil || tools.bytes > webUILiveToolBytes {
		t.Fatal("expected to discard old live bytes but retain the saved-history lookup")
	}
}

func TestWebUIToolSparseCompletionKeepsOnlyMatchingInput(t *testing.T) {
	r := testWebUIRelay()
	r.resumed = true
	event := func(method, turn, fields string) string {
		t.Helper()
		data, err := r.serverMessage([]byte(fmt.Sprintf(`{"method":"item/%s","params":{"threadId":"thread","turnId":"%s","item":{"id":"call","type":"dynamicToolCall",%s}}}`, method, turn, fields)))
		if err != nil || bytes.Contains(data, []byte("private-")) {
			t.Fatalf("bad preview: %v", err)
		}
		entry, _ := r.tools.lookup(r.tools.order[len(r.tools.order)-1])
		return string(entry.body)
	}
	event("started", "a", `"tool":"Bash","arguments":{"command":"private-input"},"output":"private-old"`)
	other := event("completed", "b", `"output":"private-other"`)
	if strings.Contains(other, "private-input") {
		t.Fatal("input from a different turn")
	}
	result := event("completed", "a", `"output":"private-current","success":true`)
	if !strings.Contains(result, "private-input") || !strings.Contains(result, "private-current") || strings.Contains(result, "private-old") || strings.Contains(result, "private-other") {
		t.Fatal("sparse completion lost the input or mixed output")
	}
}

func TestWebUIToolOversizedDetailStaysLocalToTheItem(t *testing.T) {
	raw := json.RawMessage(`{"type":"commandExecution","id":"large","command":"example","aggregatedOutput":"` + strings.Repeat("x", webUIToolDetailBytes) + `"}`)
	preview, err := webUIProjectTranscript(nil, nil, false)(raw)
	if err != nil || len(preview) > 256 || !bytes.Contains(preview, []byte("example")) {
		t.Fatal("missing bounded preview", err)
	}
	detail, err := webUIProjectTranscript(nil, &webUIToolTarget{id: "large", kind: "commandExecution"}, false)(raw)
	if err != nil || len(detail) > 512 || !bytes.Contains(detail, []byte("displayNotice")) || webUIItemID(detail) != "large" {
		t.Fatal("expected an item-scoped notice", err)
	}
}
