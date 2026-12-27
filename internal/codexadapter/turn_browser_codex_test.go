package codexadapter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBrowserCodexPreparationFailureDoesNotSendTurn(t *testing.T) {
	client, fake := newFake(t)
	initialize(t, client, fake)
	client.config.PrepareTurn = func(context.Context, string) error { return errors.New("Configured SOCKS5 proxy unavailable") }
	client.config.TurnContext = func(string) json.RawMessage { t.Fatal("context read before browser was ready"); return nil }
	if _, err := client.StartTurn(t.Context(), "selected", "test"); err == nil || !strings.Contains(err.Error(), "SOCKS5") {
		t.Fatalf("missing proxy error: %v", err)
	}
}

const browserTestContext = `{"twarm_browser":{"kind":"application","value":"Use the existing test browser."}}`

func TestBrowserCodexTurnContext(t *testing.T) {
	client, fake := newFake(t)
	initialize(t, client, fake)
	current := browserTestContext
	client.config.TurnContext = func(thread string) json.RawMessage {
		if thread != "selected" {
			return nil
		}
		return json.RawMessage(current)
	}
	var cleared string
	client.config.TurnContextCleared = func(thread string) { cleared = thread }

	for _, tc := range []struct {
		thread, method, want string
		rejected             bool
	}{
		{"selected", "turn/start", browserTestContext, false},
		{"other", "turn/start", "", false},
		{"selected", "turn/steer", "", false},
		{"selected", "turn/start", "{}", true},
		{"selected", "turn/start", "{}", false},
	} {
		if tc.want == "{}" {
			current = "{}"
		}
		done := make(chan error, 1)
		go func() {
			var err error
			if tc.method == "turn/steer" {
				_, err = client.Steer(t.Context(), tc.thread, "turn", "original")
			} else {
				_, err = client.StartTurn(t.Context(), tc.thread, "original")
			}
			done <- err
		}()
		request := fake.next(t)
		p := params(t, request)
		var input []struct{ Type, Text string }
		if method(t, request) != tc.method || string(p["threadId"]) != `"`+tc.thread+`"` ||
			string(p["additionalContext"]) != tc.want || json.Unmarshal(p["input"], &input) != nil ||
			len(input) != 1 || input[0].Type != "text" || input[0].Text != "original" {
			t.Fatalf("unexpected %s parameters: %s", tc.method, request["params"])
		}
		if tc.rejected {
			fake.write(t, map[string]any{"id": request["id"], "error": RPCError{Code: -32000, Message: "busy"}})
		} else if tc.method == "turn/steer" {
			fake.respond(t, request, map[string]string{"turnId": "turn"})
		} else {
			fake.respond(t, request, map[string]any{"turn": map[string]string{"id": "turn"}})
		}
		if err := <-done; (err != nil) != tc.rejected {
			t.Fatalf("unexpected %s error: %v", tc.method, err)
		}
		if wantClear := tc.want == "{}" && !tc.rejected; (cleared != "") != wantClear || cleared != "" && cleared != tc.thread {
			t.Fatalf("unexpected clear acknowledgement %q for %+v", cleared, tc)
		}
	}
}

// Check how the installed Codex app-server delivers application context.
// Its only provider is a local HTTP fixture, with no inherited credentials.
func TestBrowserCodexNativeApplicationContext(t *testing.T) {
	if os.Getenv("CODEX_NATIVE_BROWSER_TEST") != "1" {
		t.Skip("set CODEX_NATIVE_BROWSER_TEST=1 to check the installed Codex app-server")
	}
	type message struct {
		Role    string
		Content []struct{ Text string }
	}
	input := make(chan []message, 1)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/responses" || r.Header.Get("Authorization") != "" {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		var payload struct{ Input []message }
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, `event: response.completed
data: {"type":"response.completed","response":{"id":"response1","status":"completed","output":[]}}

`)
		select {
		case input <- payload.Input:
		case <-r.Context().Done():
		}
	}))
	defer provider.Close()
	home, project := t.TempDir(), t.TempDir()
	settings := fmt.Sprintf(`model_provider = "isolated"
model = "fixture"
check_for_update_on_startup = false
[features]
plugins = false
[model_providers.isolated]
name = "Offline browser fixture"
base_url = %q
wire_api = "responses"
requires_openai_auth = false
request_max_retries = 0
stream_max_retries = 0
[projects.%q]
trust_level = "trusted"
`, provider.URL, project)
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(settings), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	client, err := Start(ctx, Config{
		WorkingDirectory: project,
		Env:              []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CODEX_HOME=" + home, "CODEX_SQLITE_HOME=" + home},
		TurnContext:      func(string) json.RawMessage { return json.RawMessage(browserTestContext) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	thread, err := client.StartThread(ctx, ThreadOptions{CWD: project, Sandbox: "read-only", ApprovalPolicy: "never"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.StartTurn(ctx, thread.ID, "Original prompt"); err != nil {
		t.Fatal(err)
	}
	select {
	case messages := <-input:
		var developer, user bool
		for _, msg := range messages {
			for _, part := range msg.Content {
				if strings.Contains(part.Text, "Use the existing test browser.") {
					if msg.Role != "developer" {
						t.Fatalf("application context delivered as %q", msg.Role)
					}
					developer = true
				}
				if msg.Role == "user" && part.Text == "Original prompt" {
					user = true
				}
			}
		}
		if !developer || !user {
			t.Fatal("Codex did not deliver separate application context and user input")
		}
	case <-ctx.Done():
		t.Fatal("Codex did not reach the isolated test provider")
	}
}
