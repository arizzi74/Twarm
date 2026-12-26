package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iaia/telegramgw/internal/admin"
	"github.com/iaia/telegramgw/internal/interactive"
	"github.com/iaia/telegramgw/internal/registry"
)

func browserFixtureLogin(t *testing.T, store *registry.Store) string {
	t.Helper()
	ctx := context.Background()
	bootstrap, err := store.BootstrapAdmin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	handle := []byte("webui-test-user-handle-32-bytes!!!")
	ceremony, err := store.NewAdminCeremony(ctx, "registration", handle, []byte(`{"challenge":"dGVzdC13ZWJ1aS1jaGFsbGVuZ2U"}`))
	if err != nil {
		t.Fatal(err)
	}
	cred := registry.AdminCredential{ID: []byte("webui-test-passkey"), UserHandle: handle, CredentialJSON: []byte(`{"authenticator":{"signCount":1}}`)}
	if err := store.CompleteBootstrapCredential(ctx, ceremony.ID, ceremony.Binding, bootstrap, cred); err != nil {
		t.Fatal(err)
	}
	token, err := store.CreateAdminSession(ctx, cred.ID)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// TestInteractiveBrowserLoopback uses a real Twarm Web UI, gateway, worker,
// TigerVNC, Chromium and Playwright MCP. Only the model CLI is a local stub.
// This opt-in test never installs system packages or contacts a model.
func TestInteractiveBrowserLoopback(t *testing.T) {
	home := os.Getenv("TWARM_TEST_BROWSER_HOME")
	if home == "" {
		t.Skip("set TWARM_TEST_BROWSER_HOME to a prepared, isolated worker home")
	}
	if !filepath.IsAbs(home) {
		t.Fatal("TWARM_TEST_BROWSER_HOME must be absolute")
	}
	env := os.Environ()
	f := startClaudeWorkerFixture(t, home, 3*time.Minute)
	auth := browserFixtureLogin(t, f.registryStore)
	mux := http.NewServeMux()
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	origin := "https://" + strings.Replace(srv.Listener.Addr().String(), "127.0.0.1", "localhost", 1)
	console, err := admin.New(f.registryStore, admin.Config{Origin: origin, WebUI: f.gw.hub})
	if err != nil {
		t.Fatal(err)
	}
	mux.Handle("/", console)
	demo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<title>Twarm test</title><body style="padding:40px;font:30px sans-serif"><h1>Browser on the worker</h1>
   <button style="width:550px;height:340px;font:40px sans-serif;background:#84c090" onclick="this.innerText='Verified by human'">Click to verify</button>
   <p><input aria-label="Source" value="Twarm café 🎉">
   <input type="password" aria-label="Destination" autocomplete="off"></p>
   <div id="result"></div><div id="clipboard"></div>
   <script>
     let received = 0, unexpected = false;
     const field = document.querySelector('[type=password]');
     field.onpaste = function (event) {
       document.getElementById('clipboard').textContent = event.clipboardData.getData('text/plain') ? 'Clipboard has text' : 'Clipboard empty';
     };
     field.oninput = function () {
       if (!this.value) return; // Chromium also fires input for an empty paste.
       if (this.value === " Tw'armée&=+漢🙌! ") received++;
       else unexpected = true;
       document.getElementById('result').textContent = unexpected ? 'Unexpected input' : 'Exact password received ' + received;
       this.value = '';
     };
   </script></body>`)
	}))
	defer demo.Close()
	// Exercise the agent socket with a fixed fixture page, read-only snapshot
	// and a single Ctrl+V to verify clipboard cleanup after handoff.
	mux.HandleFunc("GET /test/browser", func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("__Host-telegramgw-admin")
		if err != nil || cookie.Value != auth {
			http.NotFound(w, r)
			return
		}
		thread := f.a.ThreadID
		if r.URL.Query().Get("session") == f.b.ID {
			thread = f.b.ThreadID
		}
		endpoint := f.agent.manager.browsers.Endpoint("claude", thread)
		if endpoint == "" {
			http.NotFound(w, r)
			return
		}
		var buf bytes.Buffer
		args := []string{endpoint, "browser_snapshot", "{}"}
		if r.URL.Query().Has("nav") {
			args = []string{endpoint, "browser_navigate", fmt.Sprintf(`{"url":%q}`, demo.URL)}
		} else if r.URL.Query().Has("checkCleared") {
			args = []string{endpoint, "browser_press_key", `{"key":"Control+v"}`}
		}
		w.Header().Set("Content-Type", "text/plain")
		if err := interactive.BrowserTool(args, strings.NewReader(""), &buf); err != nil {
			http.Error(w, buf.String()+err.Error(), http.StatusConflict)
			return
		}
		_, _ = w.Write(buf.Bytes())
	})
	srv.StartTLS()
	defer srv.Close()

	input, _ := json.Marshal([]string{origin, auth, f.a.ID, f.b.ID})
	proc := exec.CommandContext(f.ctx, "node", "../../scripts/test-interactive-loopback.cjs")
	proc.Env = env
	proc.Stdin = bytes.NewReader(input)
	out, err := proc.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("Interactive browser loopback passed")) {
		t.Fatalf("Web UI loopback did not finish (%v)\n%s", err, out)
	}
	t.Log(strings.TrimSpace(string(out)))
}
