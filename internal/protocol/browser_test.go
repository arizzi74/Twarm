package protocol

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
)

func TestInteractiveBrowserRequestValidation(t *testing.T) {
	f := WebUIFrame{ID: uuid.NewString(), Action: "browser_open", SessionID: uuid.NewString(), RuntimeID: uuid.NewString(), RuntimeGeneration: 1}
	for _, action := range []string{"status", "start", "install", "stop", "view", "control"} {
		f.Data, _ = json.Marshal(BrowserRequest{Action: action, Limit: 2})
		req, err := DecodeBrowserRequest(f.Data)
		if err != nil || f.Validate() != nil || req.Screen() != (action == "view" || action == "control") {
			t.Fatalf("invalid action handling %q: %v", action, err)
		}
	}
	for _, raw := range []string{
		`{"action":"control","limit":0}`,
		`{"action":"status","limit":9}`,
		`{"action":"start","limit":1,"url":"http://example.test/"}`,
		`{"action":"install","limit":2,"command":"other"}`,
		`{"action":"view","limit":1,"control":true}`,
		`{"action":"view","limit":1}{}`,
		`{"action":"unknown","limit":1}`,
		strings.Repeat(" ", 512) + `{"action":"view","limit":1}`,
	} {
		f.Data = json.RawMessage(raw)
		if f.Validate() == nil {
			t.Fatalf("unexpected browser input accepted: %s", raw)
		}
	}
	f.Data = json.RawMessage(`{"action":"control","limit":2}`)
	f.RuntimeGeneration = 0
	if f.Validate() == nil {
		t.Fatal("missing generation accepted")
	}
}

func TestBrowserStatusValidation(t *testing.T) {
	for _, s := range []BrowserStatus{
		{State: "waiting", Position: -1}, {State: "running", Message: strings.Repeat("m", 1001)},
		{State: "unsupported", Missing: []string{strings.Repeat("x", 161)}}, {State: "unknown"},
	} {
		if s.Valid() {
			t.Errorf("accepted out-of-contract status %q", s.State)
		}
	}
}
