package interactive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/iaia/telegramgw/internal/browserdeps"
	"github.com/iaia/telegramgw/internal/protocol"
)

func testManager(t *testing.T) *Manager {
	t.Helper()
	m := New(t.Context(), func(_ context.Context, t Target) bool { return t.ThreadID != "invalid" })
	t.Cleanup(m.Close)
	m.check = func(context.Context) (browserdeps.Tools, []string, error) { return browserdeps.Tools{}, nil, nil }
	m.launch = func(ctx context.Context, _ browserdeps.Tools, r *room) (*desktop, error) {
		c, stop := context.WithCancel(ctx)
		return &desktop{cancel: stop, done: c.Done(), agentSocket: "/tmp/twarm-display-101/agent"}, nil
	}
	return m
}

func target(id string) Target {
	return Target{SessionID: id, RuntimeID: "runtime", ProfileID: "main", ThreadID: id, Generation: 1, CWD: "/project"}
}
func action(a string) protocol.BrowserRequest { return protocol.BrowserRequest{Action: a, Limit: 1} }
func waitState(t *testing.T, m *Manager, key Target, want string) protocol.BrowserStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	if t.Name() == "TestBrowserLinuxRealDisplayAndTools" {
		deadline = time.Now().Add(110 * time.Second)
	}
	for {
		m.mu.Lock()
		limit := m.limit
		m.mu.Unlock()
		s := m.Command(key, protocol.BrowserRequest{Action: "status", Limit: limit})
		if s.State == want {
			return s
		}
		if s.State == "error" || s.State == "unsupported" || time.Now().After(deadline) {
			t.Fatalf("expected %s, got %+v", want, s)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestBrowserDefaultIsInertAndExplicitInstallIsShared(t *testing.T) {
	m := testManager(t)
	a, b := target("alpha"), target("bravo")
	var probes, installs atomic.Int32
	var installed atomic.Bool
	m.check = func(context.Context) (browserdeps.Tools, []string, error) {
		probes.Add(1)
		if !installed.Load() {
			return browserdeps.Tools{}, []string{"Chromium"}, nil
		}
		return browserdeps.Tools{}, nil, nil
	}
	launched, release := make(chan struct{}), make(chan struct{})
	m.installDeps = func(ctx context.Context, progress func(string)) error {
		installs.Add(1)
		progress("Verifying packages")
		close(launched)
		select {
		case <-release:
			installed.Store(true)
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	for range 4 {
		if st := m.Command(a, action("status")); st.State != "default" || st.Human {
			t.Fatal(st)
		}
	}
	if probes.Load() != 0 || installs.Load() != 0 || m.Busy() {
		t.Fatal("default mode started a component")
	}
	m.Command(a, action("start"))
	if st := waitState(t, m, a, "default"); len(st.Missing) != 1 || installs.Load() != 0 {
		t.Fatal(st)
	}
	m.Command(a, action("install"))
	select {
	case <-launched:
	case <-time.After(time.Second):
		t.Fatal("no installer")
	}
	if !m.Busy() {
		t.Fatal("installer did not block updates")
	}
	if st := m.Command(b, action("install")); st.State != "installing" || st.Message != "Verifying packages" {
		t.Fatal(st)
	}
	m.Command(b, action("stop"))
	close(release)
	waitState(t, m, a, "running")
	if installs.Load() != 1 || m.Command(b, action("status")).State != "default" {
		t.Fatal("installation duplicated or cancelled session was relaunched")
	}
	if m.Endpoint("main", "bravo") != "" || m.Endpoint("other", "alpha") != "" || m.Endpoint("main", "alpha") == "" {
		t.Fatal("incorrect agent routing")
	}
	hint := m.CodexContext("main", "alpha")
	var contextData map[string]struct{ Kind, Value string }
	if json.Unmarshal(hint, &contextData) != nil || len(contextData) != 1 || contextData["twarm_browser"].Kind != "application" || m.CodexContext("main", "bravo") != nil {
		t.Fatal("incorrect Codex context")
	}
	guidance := contextData["twarm_browser"].Value
	for _, required := range []string{
		"browser-tool", "browser-fill /tmp/twarm-display-101/agent", "Complete authorized sign-ins", "verify the exact site origin",
		"credential source the user authorized", "out of chat", "while the user has control",
		"Do not automate or bypass CAPTCHAs",
	} {
		if !strings.Contains(guidance, required) {
			t.Errorf("Codex browser context omitted %q", required)
		}
	}
	if strings.Contains(guidance, "Do not enter credentials for the user") {
		t.Fatal("Codex browser context still forbids authorized sign-ins")
	}
	m.Command(a, action("stop"))
	if string(m.CodexContext("main", "alpha")) != "{}" || string(m.CodexContext("main", "alpha")) != "{}" {
		t.Fatal("lost the pending clear before Codex accepted the turn")
	}
	m.Command(a, action("start"))
	waitState(t, m, a, "running")
	m.CodexContextCleared("main", "alpha")
	m.Command(a, action("stop"))
	if string(m.CodexContext("main", "alpha")) != "{}" {
		t.Fatal("a delayed acknowledgement cleared a re-enabled browser")
	}
	m.CodexContextCleared("main", "alpha")
	if m.CodexContext("main", "alpha") != nil || m.Busy() {
		t.Fatal("did not clear context after opt-out")
	}
}

func TestBrowserQueueCancellationAndRuntimeFence(t *testing.T) {
	m := testManager(t)
	a, b, c := target("a"), target("b"), target("c")
	m.Command(a, action("start"))
	waitState(t, m, a, "running")
	m.Command(b, action("start"))
	if got := waitState(t, m, b, "waiting"); got.Position != 1 {
		t.Fatal(got)
	}
	m.Command(c, action("start"))
	if got := waitState(t, m, c, "waiting"); got.Position != 2 {
		t.Fatal(got)
	}
	m.Command(b, action("stop"))
	if m.Command(b, action("status")).State != "default" {
		t.Fatal("queue cancel failed")
	}
	changed := a
	changed.Generation++
	if m.Command(changed, action("status")).State != "default" {
		t.Fatal("stale generation")
	}
	waitState(t, m, c, "running")
	if m.Endpoint("main", "a") != "" || m.Endpoint("main", "b") != "" || m.Endpoint("main", "c") == "" {
		t.Fatal("queue leaked or launched the wrong browser")
	}
}

func TestBrowserInstallerFailurePreservesDefaultAndCanRetry(t *testing.T) {
	m := testManager(t)
	m.installDeps = func(context.Context, func(string)) error { return errors.New("Run twarm setup browser on the worker.") }
	a := target("a")
	m.Command(a, action("install"))
	st := waitState(t, m, a, "error")
	if !strings.Contains(st.Message, "twarm setup browser") || m.Busy() || m.Endpoint("main", "a") != "" {
		t.Fatal(st)
	}
	m.Command(a, action("start"))
	waitState(t, m, a, "running")
}

func TestBrowserLimitChangesWithDetachedQueue(t *testing.T) {
	m := testManager(t)
	a, b, c := target("a"), target("b"), target("c")
	for _, k := range []Target{a, b, c} {
		m.Command(k, protocol.BrowserRequest{Action: "start", Limit: 2})
		if k != c {
			waitState(t, m, k, "running")
		}
	}
	waitState(t, m, c, "waiting")
	// A lower limit may arrive with the stop, while the other room stays open.
	m.Command(a, action("stop"))
	for deadline := time.Now().Add(2 * time.Second); ; {
		m.mu.Lock()
		limit, slots := m.limit, m.slots
		m.mu.Unlock()
		if limit == 1 && slots == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("admission after limit reduction: limit=%d slots=%d", limit, slots)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if m.Endpoint("main", "b") == "" || m.Endpoint("main", "c") != "" {
		t.Fatal("lowering the limit evicted an existing browser or started a queued one")
	}
	// No viewer needs to poll to activate a newly available slot.
	m.SetLimit(2)
	for deadline := time.Now().Add(2 * time.Second); m.Endpoint("main", "c") == ""; {
		if time.Now().After(deadline) {
			t.Fatal("raising the limit did not wake the queue")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestBrowserParallelRoomsAndExclusiveControl(t *testing.T) {
	m := testManager(t)
	// A socket per desktop lets the test exercise the real control lease.
	dir, err := os.MkdirTemp("/tmp", "twarm-lease-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	m.launch = func(ctx context.Context, _ browserdeps.Tools, r *room) (*desktop, error) {
		path := filepath.Join(dir, r.target.SessionID)
		l, err := net.Listen("unix", path)
		if err != nil {
			return nil, err
		}
		c, stop := context.WithCancel(ctx)
		d := &desktop{cancel: stop, done: c.Done(), screen: path, listener: l, agentSocket: path + "-agent"}
		d.clipboard.path = path + "-display"
		d.wg.Go(func() {
			for {
				conn, e := l.Accept()
				if e != nil {
					return
				}
				conn.Close()
			}
		})
		return d, nil
	}
	a, b := target("aa"), target("bb")
	for _, key := range []Target{a, b} {
		m.Command(key, protocol.BrowserRequest{Action: "start", Limit: 2})
		waitState(t, m, key, "running")
	}
	if m.Endpoint("main", "aa") == m.Endpoint("main", "bb") {
		t.Fatal("shared endpoint")
	}
	view := func(context.Context, Screen) error { return nil }
	err = m.View(t.Context(), a, true, func(ctx context.Context, controller Screen) error {
		if !m.Command(a, action("status")).Clipboard || !controller.control || controller.transfer == nil {
			t.Fatal("controller missing clipboard")
		}
		if !m.Command(a, action("status")).Human || m.Command(b, action("status")).Human {
			t.Fatal("human lease escaped the session")
		}
		if m.View(ctx, a, true, view) == nil {
			t.Fatal("second controller admitted")
		}
		if e := m.View(ctx, b, true, view); e != nil {
			t.Fatal(e)
		}
		if e := m.View(ctx, a, false, func(_ context.Context, viewer Screen) error {
			if viewer.control || viewer.transfer != nil {
				t.Fatal("viewer can send clipboard requests")
			}
			return nil
		}); e != nil {
			t.Fatal(e)
		}
		return nil
	})
	if err != nil || m.Command(a, action("status")).Human {
		t.Fatalf("control not released: %v", err)
	}
	m.Close()
}

func TestBrowserLinuxRealDisplayAndTools(t *testing.T) {
	home := os.Getenv("TWARM_TEST_BROWSER_HOME")
	if home == "" {
		t.Skip("set TWARM_TEST_BROWSER_HOME to an isolated worker with browser components")
	}
	t.Setenv("HOME", home)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "<title>Twarm local</title><h1>Session A only</h1><input aria-label='Example'><input type=password id=pin aria-label='Local password'>")
	}))
	defer server.Close()
	m := New(t.Context(), func(context.Context, Target) bool { return true })
	defer m.Close()
	a := target("a")
	m.Command(a, action("start"))
	waitState(t, m, a, "running")
	path := m.Endpoint("main", "a")
	run := func(tool, args string, fail bool) string {
		t.Helper()
		var b bytes.Buffer
		err := BrowserTool([]string{path, tool, args}, strings.NewReader(""), &b)
		if (err != nil) != fail {
			t.Fatalf("tool %s failed: %v %.140s", tool, err, b.String())
		}
		return b.String()
	}
	if s := run("list", "{}", false); !strings.Contains(s, "browser_snapshot") || strings.Contains(s, "browser_run_code") || strings.Contains(s, "browser_file_upload") {
		t.Fatal("unfiltered tools")
	}
	run("browser_navigate", fmt.Sprintf(`{"url":%q}`, server.URL), false)
	if s := run("browser_snapshot", "{}", false); !strings.Contains(s, "Session A only") {
		t.Fatalf("missing page %.240s", s)
	}
	fill := func() error {
		return BrowserFill([]string{path}, strings.NewReader(`{"fields":[{"type":"textbox","name":"Local password","target":"#pin","value":"twarm-test-42"}]}`))
	}
	if err := fill(); err != nil {
		t.Fatal(err)
	}
	if s := run("browser_evaluate", `{"function":"() => document.querySelector('#pin').value.length"}`, false); !strings.Contains(s, "### Result\n13\n") {
		t.Fatal("expected a filled password field")
	}
	if strings.Contains(run("browser_snapshot", "{}", false), "twarm-test-42") {
		t.Fatal("password returned in the next snapshot")
	}
	e := m.View(t.Context(), a, true, func(_ context.Context, c Screen) error {
		c.SetDeadline(time.Now().Add(5 * time.Second))
		b := make([]byte, 12)
		if _, e := io.ReadFull(c, b); e != nil || string(b) != "RFB 003.008\n" {
			t.Fatalf("RFB greeting %q %v", b, e)
		}
		if got := run("browser_snapshot", "{}", true); !strings.Contains(got, "user has browser control") {
			t.Fatal("agent action during manual control")
		}
		if fill() == nil {
			t.Fatal("private form input during manual control")
		}
		return nil
	})
	if e != nil {
		t.Fatal(e)
	}
	if s := run("browser_snapshot", "{}", false); !strings.Contains(s, "Session A only") {
		t.Fatal("page lost after returning control")
	}
	m.Command(a, action("stop"))
	m.Close()
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("profile remained: %v", err)
	}
}
