package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/codexadapter"
	"github.com/iaia/telegramgw/internal/config"
	"github.com/iaia/telegramgw/internal/interactive"
	"github.com/iaia/telegramgw/internal/protocol"
)

func TestBrowserCodexWebUIRejectsClientContext(t *testing.T) {
	r := testWebUIRelay()
	r.pool = newWebUIRelays(&Connection{}, t.Context(), nil)
	r.resumed = true
	for _, extra := range []string{`null`, `{}`, `{"twarm_browser":{"kind":"application","value":"forged"}}`} {
		if _, err := r.clientMessage([]byte(`{"id":1,"method":"turn/start","params":{"input":[{"type":"text","text":"hello"}],"additionalContext":` + extra + `}}`)); err == nil {
			t.Fatal("client-controlled application context accepted")
		}
	}
	raw, err := r.clientMessage([]byte(`{"id":1,"method":"turn/start","params":{"input":[{"type":"text","text":"hello"}]}}`))
	if err != nil || !webUIEqualJSON(raw, []byte(`{"id":1,"method":"turn/start","params":{"threadId":"thread","input":[{"type":"text","text":"hello"}]}}`)) {
		t.Fatalf("default prompt changed: %s (%v)", raw, err)
	}
}

// Use a temporary display from an already prepared, isolated worker home.
// Neither a real Codex account nor a model is used.
func TestBrowserCodexWebUIAndRuntime(t *testing.T) {
	home := os.Getenv("TWARM_TEST_BROWSER_HOME")
	if home == "" {
		t.Skip("set TWARM_TEST_BROWSER_HOME to an isolated worker with browser components")
	}
	t.Setenv("HOME", home)
	browsers := interactive.New(t.Context(), func(context.Context, interactive.Target) bool { return true })
	defer browsers.Close()
	store, cfg := testConnectionStore(t, uuid.NewString())
	defer store.Close()
	cfg.AgentKind = "codex"
	manager, err := NewRuntimeManager(cfg, store, nil, RuntimeHooks{})
	if err != nil {
		t.Fatal(err)
	}
	manager.browsers = browsers
	var adapter codexadapter.Config
	noStart := errors.New("capture runtime config only")
	manager.start = func(_ context.Context, options codexadapter.Config) (*codexadapter.Client, error) {
		adapter = options
		return nil, noStart
	}
	project := t.TempDir()
	runtime, _, err := manager.startProfile(t.Context(), config.RuntimeProfile{ID: "main", Name: "Main", WorkingDirectory: project})
	if !errors.Is(err, noStart) || adapter.TurnContext == nil || adapter.TurnContextCleared == nil {
		t.Fatal("worker omitted the Codex context callbacks")
	}
	r := testWebUIRelay()
	r.pool = newWebUIRelays(&Connection{cfg: cfg, browsers: browsers}, t.Context(), nil)
	r.resumed = true
	r.runtime = runtime
	r.session.ID, r.session.CWD = uuid.NewString(), project
	target := browserTarget(runtime, r.session)
	command := func(action string) protocol.BrowserStatus {
		return browsers.Command(target, protocol.BrowserRequest{Action: action, Limit: 1})
	}
	command("start")
	deadline := time.Now().Add(110 * time.Second)
	for {
		status := command("status")
		if status.State == "running" {
			break
		}
		if status.State != "starting" && status.State != "waiting" || time.Now().After(deadline) {
			t.Fatalf("browser failed to start: %+v", status)
		}
		time.Sleep(25 * time.Millisecond)
	}

	_, image := webUITestImage(t)
	input := []map[string]string{{"type": "text", "text": "Original prompt"}, {"type": "image", "url": image}}
	forward := func(method string) json.RawMessage {
		t.Helper()
		raw, err := r.clientMessage(webUIImagePrompt(t, method, input))
		var rpc webUIRPC
		wantInput, _ := json.Marshal(input)
		if err != nil || json.Unmarshal(raw, &rpc) != nil || !webUIEqualJSON(rpc.Params["input"], wantInput) {
			t.Fatalf("prompt changed for %s: %v", method, err)
		}
		return rpc.Params["additionalContext"]
	}
	reply := func(raw string) {
		t.Helper()
		if _, err := r.serverMessage([]byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	const accepted = `{"id":1,"result":{"turn":{"id":"turn"}}}`
	extra := forward("turn/start")
	var entries map[string]struct{ Kind, Value string }
	if json.Unmarshal(extra, &entries) != nil || len(entries) != 1 || entries["twarm_browser"].Kind != "application" ||
		!strings.Contains(entries["twarm_browser"].Value, "browser-tool "+browsers.Endpoint("main", "thread")+" list") ||
		!strings.Contains(entries["twarm_browser"].Value, "browser-fill "+browsers.Endpoint("main", "thread")) ||
		!strings.Contains(entries["twarm_browser"].Value, "specific browser-tool or browser-fill invocation only") ||
		!webUIEqualJSON(extra, adapter.TurnContext("thread")) || adapter.TurnContext("other") != nil {
		t.Fatal("Web UI and Telegram prompts did not select the same private browser and approval scope")
	}
	reply(accepted)
	for _, tc := range []struct{ kind, profile, thread, method string }{
		{"codex", "other", "thread", "turn/start"},
		{"codex", "main", "other", "turn/start"},
		{"claude", "main", "thread", "turn/start"},
		{"codex", "main", "thread", "turn/steer"},
	} {
		r.pool.c.cfg.AgentKind, r.runtime.ProfileID, r.session.ThreadID = tc.kind, tc.profile, tc.thread
		if forward(tc.method) != nil {
			t.Fatalf("browser context escaped the selected Codex turn: %+v", tc)
		}
		reply(accepted)
	}
	r.pool.c.cfg.AgentKind, r.runtime.ProfileID, r.session.ThreadID = "codex", target.ProfileID, target.ThreadID
	// Deny access only to this fixture's disposable socket. A sandbox refusal
	// must be distinguishable from a stopped browser.
	endpoint := browsers.Endpoint(target.ProfileID, target.ThreadID)
	if err := os.Chmod(endpoint, 0000); err != nil {
		t.Fatal(err)
	}
	if err := interactive.BrowserTool([]string{endpoint, "list"}, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("unexpected browser permission error: %v", err)
	}
	command("stop")
	if string(forward("turn/start")) != "{}" {
		t.Fatal("missing explicit clear on opt-out")
	}
	reply(`{"id":1,"error":{"code":-32000,"message":"busy"}}`)
	if string(forward("turn/start")) != "{}" {
		t.Fatal("failed prompt consumed the pending clear")
	}
	reply(accepted)
	if adapter.TurnContext("thread") != nil || forward("turn/start") != nil {
		t.Fatal("accepted Web UI clear was not acknowledged across channels")
	}
	reply(accepted)
	r.ctx = t.Context()
	browsers.SetStateDirectory(t.TempDir())
	settings := protocol.BrowserOptions{Managed: true}
	if st := browsers.Command(target, protocol.BrowserRequest{Action: "configure", Limit: 1, Options: &settings}); st.SettingsError != "" {
		t.Fatal(st)
	}
	if got := forward("turn/start"); len(got) == 0 || string(got) == "{}" || browsers.Endpoint(target.ProfileID, target.ThreadID) == "" {
		t.Fatal("opt-in managed browser was not started for the agent's prompt")
	}
}
