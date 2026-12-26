package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/protocol"
)

// Runs the actual embedded UI against an isolated HTTPS registry. Chromium
// creates different resident passkeys for each browser, with no external API.
func TestWebUsersBrowser(t *testing.T) {
	if os.Getenv("TWARM_BROWSER_TEST") != "1" {
		t.Skip("set TWARM_BROWSER_TEST=1 with Playwright and Chromium installed")
	}
	f := newWebUITelegramBotFixture(t)
	hello := protocol.Hello{
		WorkerID: f.worker.String(), WorkerName: "Worker", OS: "linux", Arch: "arm64", ProtocolMin: 1, ProtocolMax: 1,
		SupportsWebUISessionCreation: true, SupportsSessionWorkspaces: true, SupportsSessionArchives: true,
		SupportsInteractiveBrowser: true,
		Runtimes:                   []protocol.Runtime{{ID: f.runtime.String(), WorkerID: f.worker.String(), ProfileID: "main", Name: "Runtime", State: "running", Generation: 1}},
	}
	if _, err := f.store.RegisterConnection(t.Context(), "private-selector-worker-token", uuid.New(), hello); err != nil {
		t.Fatal(err)
	}
	bootstrap, err := f.store.BootstrapAdmin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	origin := "https://localhost:" + port
	server.Config.Handler, err = New(f.store, Config{Origin: origin})
	if err != nil {
		t.Fatal(err)
	}
	server.StartTLS()
	fixture, err := json.Marshal(map[string]any{"bootstrap": bootstrap, "origin": origin, "sessions": f.sessions})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "../../scripts/test-web-users.cjs")
	cmd.Stdin = bytes.NewReader(fixture)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("browser test: %v\n%s", err, out)
	}
}
