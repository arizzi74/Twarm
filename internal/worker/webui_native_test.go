//go:build linux

package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/codexadapter"
	"github.com/iaia/telegramgw/internal/protocol"
)

// This optional compatibility test starts only an isolated official app-server.
// It never launches a TUI, sends a model turn, or accesses a real Codex home.
// CODEX_WEBUI_NATIVE_TEST=1 go test ./internal/worker -run '^TestWebUINativeAppServer$' -count=1
func TestWebUINativeAppServer(t *testing.T) {
	if os.Getenv("CODEX_WEBUI_NATIVE_TEST") != "1" {
		t.Skip("set CODEX_WEBUI_NATIVE_TEST=1 to test the installed official app-server")
	}
	binary, err := exec.LookPath("codex")
	if err != nil {
		t.Fatal(err)
	}
	dir := attachmentTestDir(t)
	config := fmt.Sprintf("model_provider = \"isolated\"\nmodel = \"webui-test\"\ncheck_for_update_on_startup = false\n[model_providers.isolated]\nname = \"Isolated web UI test\"\nbase_url = \"http://127.0.0.1:1\"\nwire_api = \"responses\"\nrequires_openai_auth = false\n[projects.%q]\ntrust_level = \"trusted\"\n", dir)
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	thread := nativeSavedFixture(t, dir)
	materializeRecentFixtureTurn(t, dir, thread)
	socket := filepath.Join(dir, "backend.sock")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	shared, err := codexadapter.StartShared(ctx, codexadapter.Config{Command: binary, Args: []string{"app-server"}, WorkingDirectory: dir,
		Env: []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "CODEX_HOME=" + dir, "TERM=xterm-256color"}, Stderr: io.Discard}, socket)
	if err != nil {
		t.Fatal(err)
	}
	defer shared.Close()
	guarded := filepath.Join(dir, "guard.sock")
	proxy, err := newAttachmentProxy(guarded, socket)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.close()
	workerID := uuid.NewString()
	store, cfg := testConnectionStore(t, workerID)
	defer store.Close()
	cfg.AllowedWorkspaceRoots = []string{dir}
	runtime := protocol.Runtime{ID: uuid.NewString(), WorkerID: workerID, Generation: 1, State: "running", LocalSocket: guarded, DefaultCWD: dir}
	session, err := store.UpsertSession(protocol.Session{RuntimeID: runtime.ID, ThreadID: thread, CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	c := &Connection{cfg: cfg, store: store, snapshot: func() []protocol.Runtime { return []protocol.Runtime{runtime} }}
	a, err := NewAgent(cfg, store, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	a.ctx = ctx
	defer func() { cancel(); a.group.Wait() }()
	a.manager.install(runtime, shared.Client)
	a.onSession(runtime, session)
	c.observeWebUI = a.observeWebUISession
	c.historyWebUI = a.webUIHistory
	writes := make(chan outbound, 32)
	frames := make(chan protocol.WebUIFrame, 128)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case output := <-writes:
				frame, err := protocol.Payload[protocol.WebUIFrame](output.envelope)
				output.done <- err
				if err == nil {
					select {
					case frames <- frame:
					case <-ctx.Done():
						return
					}
				}
			}
		}
	}()
	pool := newWebUIRelays(c, ctx, writes)
	defer pool.close()
	for attempt := 0; attempt < 2; attempt++ {
		id := uuid.NewString()
		pool.receive(protocol.WebUIFrame{ID: id, Action: "open", RuntimeID: runtime.ID, RuntimeGeneration: runtime.Generation, SessionID: session.ID})
		if frame := nextWebUIFrame(t, frames); frame.Action != "ready" {
			t.Fatalf("open failed: %#v", frame)
		}
		for i, method := range []string{"thread/resume", "account/rateLimits/read", "thread/turns/list", "thread/items/list"} {
			payload, _ := json.Marshal(map[string]any{"id": i + 1, "method": method, "params": map[string]any{}})
			pool.receive(protocol.WebUIFrame{ID: id, Action: "input", Data: payload})
			for {
				frame := nextWebUIFrame(t, frames)
				if frame.Action == "error" {
					t.Fatalf("%s relay failed: %s", method, frame.Error)
				}
				var reply struct {
					ID     int             `json:"id"`
					Result json.RawMessage `json:"result"`
					Error  json.RawMessage `json:"error"`
				}
				if json.Unmarshal(frame.Data, &reply) != nil || reply.ID != i+1 {
					continue
				}
				if method == "account/rateLimits/read" {
					// The isolated provider has no real account. A native account
					// authentication error proves the method/options were accepted;
					// it must not leak account error details or close the relay.
					var failure struct {
						Code    int    `json:"code"`
						Message string `json:"message"`
					}
					if json.Unmarshal(reply.Error, &failure) != nil || failure.Code == 0 || failure.Code == -32601 || failure.Code == -32602 || failure.Message != "Codex usage limits are unavailable." {
						t.Fatalf("official quota read did not reach account authentication: %s", frame.Data)
					}
					break
				}
				if len(reply.Error) > 0 {
					t.Fatalf("official %s rejected web UI request: %s", method, reply.Error)
				}
				if len(reply.Result) == 0 {
					t.Fatalf("official %s omitted result", method)
				}
				if method == "thread/resume" && !strings.Contains(string(reply.Result), thread) {
					t.Fatalf("resume returned another thread: %s", reply.Result)
				}
				if method == "thread/items/list" {
					if _, err := webUIItemPage(reply.Result); err != nil {
						t.Fatalf("official item pagination shape is incompatible: %s, %v", reply.Result, err)
					}
				}
				break
			}
		}
		pool.receive(protocol.WebUIFrame{ID: id, Action: "close"})
		pool.wg.Wait()
	}
	// Exercise the actual relay's indexed fast path on the same isolated
	// native runtime. A cold read may return while the background source warms.
	c.recentHistoryWebUI = a.webUIHistory
	indexID := uuid.NewString()
	pool.receive(protocol.WebUIFrame{ID: indexID, Action: "open", RuntimeID: runtime.ID, RuntimeGeneration: runtime.Generation, SessionID: session.ID})
	if frame := nextWebUIFrame(t, frames); frame.Action != "ready" {
		t.Fatalf("indexed open: %v", frame.Action)
	}
	readIndexed := func(requestID int, method string, params map[string]any) json.RawMessage {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{"id": requestID, "method": method, "params": params})
		pool.receive(protocol.WebUIFrame{ID: indexID, Action: "input", Data: payload})
		for {
			frame := nextWebUIFrame(t, frames)
			if frame.Action == "error" {
				t.Fatalf("indexed relay failed: %s", frame.Error)
			}
			var reply struct {
				ID     int
				Result json.RawMessage
				Error  json.RawMessage
			}
			if json.Unmarshal(frame.Data, &reply) != nil || reply.ID != requestID {
				continue
			}
			if len(reply.Error) > 0 || len(reply.Result) == 0 {
				t.Fatalf("indexed %s failed: %s", method, reply.Error)
			}
			return reply.Result
		}
	}
	readIndexed(101, "thread/resume", map[string]any{})
	readIndexed(102, "thread/turns/list", map[string]any{"limit": 1, "itemsView": "notLoaded"})
	var recent webUIHistoryPage
	for attempt := 0; attempt < 30; attempt++ {
		raw := readIndexed(103+attempt, "thread/items/list", map[string]any{"limit": 20})
		recent = webUIHistoryPage{}
		if err := json.Unmarshal(raw, &recent); err != nil {
			t.Fatal(err)
		}
		if !recent.RefreshPending {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if recent.RefreshPending || len(recent.Data) == 0 || a.store.loadRecentHistory(session) == nil {
		t.Fatalf("native recent-history warmup did not persist the saved fixture: pending=%v visible=%d saved=%+v", recent.RefreshPending, len(recent.Data), a.store.loadRecentHistory(session))
	}
	pool.receive(protocol.WebUIFrame{ID: indexID, Action: "close"})
	pool.wg.Wait()
	// A guaranteed absent thread exercises the official input decoder without
	// starting model work. The native error must reach thread lookup, not reject
	// the image input schema or inline data URL.
	imageData, _ := webUITestImage(t)
	_, imageErr := shared.StartTurnWithImages(ctx, "00000000-0000-7000-8000-000000000001", "", []protocol.Image{{MIMEType: "image/png", Data: imageData}})
	var imageRPC *codexadapter.RPCError
	if !errors.As(imageErr, &imageRPC) || imageRPC.Code == -32602 || !strings.Contains(strings.ToLower(imageRPC.Message), "thread") {
		t.Fatalf("official runtime rejected inline image schema before thread lookup: %v", imageErr)
	}
	if err := syscall.Kill(shared.PID(), 0); err != nil {
		t.Fatal("browser detach stopped the app-server")
	}
	waitFor(t, func() bool { return proxy.checkIdle() == nil })
	t.Log("Official app-server resume, restricted quota read, bounded history, detach and reconnect succeeded without any CLI process or model turn.")
}

// The original offline fixture stores only raw messages. Give the history
// test a complete native turn, including the user-visible event records.
func materializeRecentFixtureTurn(t *testing.T, home, thread string) {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(home, "sessions", "*", "*", "*", "*-"+thread+".jsonl"))
	if err != nil || len(paths) != 1 {
		t.Fatal("missing offline rollout fixture")
	}
	raw, err := os.ReadFile(paths[0])
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 3 {
		t.Fatal("unexpected offline fixture layout")
	}
	now := time.Now().UTC()
	turn := uuid.NewString()
	event := func(payload map[string]any) string {
		b, err := json.Marshal(map[string]any{"timestamp": now.Format(time.RFC3339Nano), "type": "event_msg", "payload": payload})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	lines = []string{
		lines[0],
		event(map[string]any{"type": "task_started", "turn_id": turn, "root_turn_id": turn, "started_at": now.Unix(), "model_context_window": 128000}),
		lines[1],
		event(map[string]any{"type": "user_message", "message": "Saved offline reconnect-test fixture.", "images": []string{}, "text_elements": []any{}}),
		lines[2],
		event(map[string]any{"type": "agent_message", "phase": "final_answer", "message": "Recorded offline."}),
		event(map[string]any{"type": "task_complete", "turn_id": turn, "root_turn_id": turn, "last_agent_message": "Recorded offline.", "started_at": now.Unix(), "completed_at": now.Unix(), "duration_ms": 0}),
	}
	if err := os.WriteFile(paths[0], []byte(strings.Join(lines, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
}
