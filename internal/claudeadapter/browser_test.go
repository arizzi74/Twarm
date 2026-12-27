package claudeadapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/iaia/telegramgw/internal/codexadapter"
	"github.com/iaia/telegramgw/internal/interactive"
	"github.com/iaia/telegramgw/internal/protocol"
)

func browserTestConfig(t *testing.T) (Config, *sync.Map) {
	t.Helper()
	cfg := testConfig(t)
	endpoints := new(sync.Map)
	cfg.BrowserEndpoint = func(thread string) string {
		value, _ := endpoints.Load(thread)
		endpoint, _ := value.(string)
		return endpoint
	}
	return cfg, endpoints
}

func checkBrowserLaunch(t *testing.T, r *Runtime, id, endpoint string, resume bool) *process {
	t.Helper()
	r.server.mu.Lock()
	p := r.server.runners[id]
	r.server.mu.Unlock()
	if p == nil || p.browserEndpoint != endpoint {
		t.Fatalf("no matching native process for %s", id)
	}
	args := p.cmd.Args
	if slices.Contains(args, "--resume="+id) != resume || slices.Contains(args, "--session-id="+id) == resume {
		t.Fatalf("wrong native session arguments for %s: %v", id, args)
	}
	var configs, prompts []string
	for _, arg := range args {
		if raw, ok := strings.CutPrefix(arg, "--mcp-config="); ok {
			configs = append(configs, raw)
		}
		if prompt, ok := strings.CutPrefix(arg, "--append-system-prompt="); ok {
			prompts = append(prompts, prompt)
		}
	}
	if len(prompts) != 1 || !strings.HasPrefix(prompts[0], artifactInstructions) {
		t.Fatal("lost Twarm delivery instructions")
	}
	if endpoint == "" {
		if len(configs) != 0 || prompts[0] != artifactInstructions || environmentValue(p.cmd.Env, "TWARM_BROWSER_ENDPOINT") != "" {
			t.Fatal("a default session received interactive browser configuration")
		}
		return p
	}
	var config struct {
		MCPServers map[string]struct {
			Command string
			Args    []string
		}
	}
	if len(configs) != 1 || json.Unmarshal([]byte(configs[0]), &config) != nil || len(config.MCPServers) != 1 {
		t.Fatalf("invalid session MCP configuration: %q", configs)
	}
	worker, err := os.Executable()
	bridge := config.MCPServers["twarm_browser"]
	if err != nil || bridge.Command != worker || !slices.Equal(bridge.Args, []string{"browser-mcp", endpoint}) {
		t.Fatalf("incorrect native browser bridge: %+v", bridge)
	}
	if !strings.Contains(prompts[0], "twarm_browser") || !strings.Contains(prompts[0], "control") || strings.Contains(prompts[0], endpoint) {
		t.Fatal("browser guidance missing or exposed a private socket")
	}
	if !strings.Contains(prompts[0], interactive.AgentGuidance) ||
		!strings.Contains(prompts[0], `browser-fill "$TWARM_BROWSER_ENDPOINT"`) ||
		environmentValue(p.cmd.Env, "TWARM_BROWSER_ENDPOINT") != endpoint ||
		strings.Contains(prompts[0], "take control for authentication") ||
		strings.Contains(prompts[0], "Do not enter credentials for the user") {
		t.Fatal("Claude browser prompt must allow authorized sign-ins under the shared browser guidance")
	}
	return p
}

func TestClaudeBrowserLaunchAndResume(t *testing.T) {
	cfg, endpoints := browserTestConfig(t)
	cfg.Env = append(cfg.Env, "TWARM_BROWSER_ENDPOINT=/tmp/twarm-display-888/agent")
	r := startTest(t, cfg)
	a, b := startThread(t, r).ID, startThread(t, r).ID
	const first, second = "/tmp/twarm-display-101/agent", "/tmp/twarm-display-202/agent"
	endpoints.Store(a, first)
	runTurn(t, r, a, "first")
	original := checkBrowserLaunch(t, r, a, first, false)
	runTurn(t, r, b, "normal")
	other := checkBrowserLaunch(t, r, b, "", false)
	runTurn(t, r, a, "second")
	if checkBrowserLaunch(t, r, a, first, false) != original {
		t.Fatal("unchanged browser restarted Claude")
	}

	endpoints.Store(a, second)
	runTurn(t, r, a, "rotated")
	checkBrowserLaunch(t, r, a, second, true)
	endpoints.Delete(a)
	runTurn(t, r, a, "opt out")
	checkBrowserLaunch(t, r, a, "", true)
	if checkBrowserLaunch(t, r, b, "", false) != other {
		t.Fatal("changing the browser restarted an unrelated session")
	}
	endpoints.Store(a, first)
	runTurn(t, r, a, "opt in again")
	checkBrowserLaunch(t, r, a, first, true)
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(cfg.StateDirectory, a+".json"))
	if err != nil || bytes.Contains(data, []byte("twarm-display-")) || bytes.Contains(data, []byte("twarm_browser")) {
		t.Fatalf("browser configuration leaked into saved history or could not read it: %v", err)
	}

	endpoints.Delete(a)
	r = startTest(t, cfg)
	if _, err := r.ResumeThread(t.Context(), a, codexadapter.ThreadOptions{}); err != nil {
		t.Fatal(err)
	}
	runTurn(t, r, a, "after worker restart")
	checkBrowserLaunch(t, r, a, "", true)
}

func TestClaudeBrowserQueuedTurnAndMCP(t *testing.T) {
	cfg, endpoints := browserTestConfig(t)
	r := startTest(t, cfg)
	id := startThread(t, r).ID
	checkMCP := func(want bool) {
		t.Helper()
		status, err := r.ClaudeMCP(t.Context(), id, protocol.ClaudeMCPRequest{Action: "status"})
		if err != nil || (want && (len(status.Servers) != 1 || status.Servers[0].Name != "twarm_browser")) || (!want && len(status.Servers) != 0) {
			t.Fatalf("native MCP status = %+v, %v", status, err)
		}
	}
	turn, err := r.StartTurn(t.Context(), id, "approval")
	if err != nil {
		t.Fatal(err)
	}
	request := awaitRequest(t, r)
	if _, err := r.Steer(t.Context(), id, turn.ID, "queued"); err != nil {
		t.Fatal(err)
	}
	const endpoint = "/tmp/twarm-display-303/agent"
	endpoints.Store(id, endpoint)
	checkMCP(false)
	checkBrowserLaunch(t, r, id, "", false)
	if err := r.ReplyApproval(t.Context(), request.RequestID, codexadapter.ApprovalResponse{Decision: "accept"}); err != nil {
		t.Fatal(err)
	}
	if a, b := awaitEvent(t, r, "turn_completed"), awaitEvent(t, r, "turn_completed"); a.TurnID != turn.ID || b.TurnID == turn.ID {
		t.Fatalf("incorrect successor: %s %s", a.TurnID, b.TurnID)
	}
	checkBrowserLaunch(t, r, id, endpoint, true)
	checkMCP(true)
	endpoints.Delete(id)
	checkMCP(false)
	checkBrowserLaunch(t, r, id, "", true)
}

func TestClaudeBrowserQueuedSkillRechecksNewProcess(t *testing.T) {
	cfg, endpoints := browserTestConfig(t)
	var removed atomic.Bool
	cfg.LoadSettings = func() (LaunchSettings, error) {
		skills := testSkills
		if removed.Load() {
			skills = "[]"
		}
		return LaunchSettings{Env: map[string]string{"MACT_CLAUDE_HELPER_SKILLS": skills}}, nil
	}
	r := startTest(t, cfg)
	id := startThread(t, r).ID
	if _, err := r.StartTurn(t.Context(), id, "approval"); err != nil {
		t.Fatal(err)
	}
	request := awaitRequest(t, r)
	if _, queued, err := r.StartClaudeSkill(t.Context(), id, "project:inspect", "later", true); err != nil || !queued {
		t.Fatalf("queue skill: %v %v", queued, err)
	}
	removed.Store(true)
	endpoints.Store(id, "/tmp/twarm-display-404/agent")
	if err := r.ReplyApproval(t.Context(), request.RequestID, codexadapter.ApprovalResponse{Decision: "accept"}); err != nil {
		t.Fatal(err)
	}
	awaitEvent(t, r, "turn_completed")
	if event := awaitEvent(t, r, "turn_failed"); !strings.Contains(event.PublicErrorMessage, "skill") {
		t.Fatalf("missing skill failure: %s", event.PublicErrorMessage)
	}
	runTurn(t, r, id, "retry")
	actions, err := os.ReadFile(filepath.Join(cfg.WorkingDirectory, "actions.jsonl"))
	if err != nil || bytes.Contains(actions, []byte("/project:inspect")) {
		t.Fatalf("unavailable skill reached replacement process or could not check actions: %v", err)
	}
}

func TestClaudeBrowserResultOnlyResume(t *testing.T) {
	// Model an immediate result that beats submit's post-write metadata save.
	f := newLifecycleFixture(t)
	f.result("done", "", 0)
	f.completed(t)
	if !f.thread.NativeStarted {
		t.Fatal("a browser restart after a result-only turn would create a new native session")
	}
}

func TestClaudeBrowserPreparesBeforeStartingNativeTurn(t *testing.T) {
	cfg, endpoints := browserTestConfig(t)
	var unavailable atomic.Bool
	unavailable.Store(true)
	cfg.PrepareBrowser = func(_ context.Context, thread string) error {
		if unavailable.Load() {
			return fmt.Errorf("Configured SOCKS5 proxy unavailable")
		}
		endpoints.Store(thread, "/tmp/twarm-display-909/agent")
		return nil
	}
	r := startTest(t, cfg)
	id := startThread(t, r).ID
	if _, err := r.StartTurn(t.Context(), id, "blocked"); err == nil || !strings.Contains(err.Error(), "SOCKS5") {
		t.Fatalf("missing proxy error: %v", err)
	}
	unavailable.Store(false)
	runTurn(t, r, id, "retry")
	checkBrowserLaunch(t, r, id, "/tmp/twarm-display-909/agent", false)
}

func TestClaudeBrowserFailedRelaunchCancelsQueue(t *testing.T) {
	cfg, endpoints := browserTestConfig(t)
	var unavailable atomic.Bool
	cfg.LoadSettings = func() (LaunchSettings, error) {
		if unavailable.Load() {
			return LaunchSettings{}, os.ErrNotExist
		}
		return LaunchSettings{}, nil
	}
	r := startTest(t, cfg)
	id := startThread(t, r).ID
	endpoints.Store(id, "/tmp/twarm-display-505/agent")
	turn, err := r.StartTurn(t.Context(), id, "approval")
	if err != nil {
		t.Fatal(err)
	}
	request := awaitRequest(t, r)
	for _, prompt := range []string{"queued one", "queued two"} {
		if _, err := r.Steer(t.Context(), id, turn.ID, prompt); err != nil {
			t.Fatal(err)
		}
	}
	endpoints.Delete(id)
	unavailable.Store(true)
	if err := r.ReplyApproval(t.Context(), request.RequestID, codexadapter.ApprovalResponse{Decision: "accept"}); err != nil {
		t.Fatal(err)
	}
	awaitEvent(t, r, "turn_completed")
	if err := r.VerifyThreadQueueIdle(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	unavailable.Store(false)
	runTurn(t, r, id, "retry")
	checkBrowserLaunch(t, r, id, "", true)
	actions, err := os.ReadFile(filepath.Join(cfg.WorkingDirectory, "actions.jsonl"))
	if err != nil || bytes.Contains(actions, []byte(`"user":"queued`)) || bytes.Count(actions, []byte(`"user":"retry"`)) != 1 {
		t.Fatalf("failed relaunch lost or replayed input: %v\n%s", err, actions)
	}
}
