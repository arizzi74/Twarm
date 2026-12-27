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

func TestBrowserProxySettingsValidation(t *testing.T) {
	for _, address := range []string{"socks5://127.0.0.1:1080", "socks5://proxy.test:9000", "socks5://[::1]:1080"} {
		p, _ := json.Marshal(BrowserRequest{Action: "configure", Limit: 2, Options: &BrowserOptions{Managed: true, Proxy: address}})
		if got, err := DecodeBrowserRequest(p); err != nil || got.Options.Proxy != address {
			t.Fatalf("valid proxy rejected: %v", err)
		}
	}
	for _, address := range []string{"http://proxy.test:1080", "socks5://user:pass@proxy.test:1080", "socks5://proxy.test:0", "socks5://proxy.test:65536", "socks5://proxy.test", "socks5://proxy.test:1080/path", "socks5://proxy.test:1080?option=x", "socks5://proxy.test:1080#fragment"} {
		p, _ := json.Marshal(BrowserRequest{Action: "configure", Limit: 2, Options: &BrowserOptions{Managed: true, Proxy: address}})
		if _, err := DecodeBrowserRequest(p); err == nil {
			t.Fatalf("invalid proxy accepted: %s", address)
		}
	}
	for _, raw := range []string{
		`{"action":"configure","limit":2}`,
		`{"action":"configure","limit":2,"options":{"managed":false,"proxy":"socks5://localhost:1080"}}`,
		`{"action":"start","limit":2,"options":{"managed":true}}`,
		`{"action":"configure","limit":2,"options":{"managed":true,"cookies":[]}}`,
	} {
		if _, err := DecodeBrowserRequest(json.RawMessage(raw)); err == nil {
			t.Fatal("invalid options accepted", raw)
		}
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

func TestBrowserClipboardFrame(t *testing.T) {
	boundary := strings.Repeat("é", BrowserClipboardLimit/2)
	for _, tc := range []struct {
		data               string
		controller, worker bool
	}{
		{"copy", true, false},
		{"paste\n \n\t漢🔑 ", true, false},
		{"paste\n" + boundary, true, false},
		{"copied\n" + boundary, false, true},
		{"pasted", false, true},
		{"empty", false, true},
		{"too-large", false, true},
		{"unavailable", false, true},
		{"paste\n" + boundary + "X", false, false},
		{"copied\n" + boundary + "X", false, false},
		{"paste\n", false, false},
		{"paste\nabc\x00", false, false},
		{"paste\n\xff", false, false},
		{"copied\n", false, false},
		{"copied\n\xff", false, false},
		{"copy\nextra", false, false},
		{"paste", false, false},
		{"pasted\nextra", false, false},
		{"", false, false},
	} {
		data := []byte(tc.data)
		if ValidBrowserClipboardFrame(data, true) != tc.controller || ValidBrowserClipboardFrame(data, false) != tc.worker {
			t.Errorf("unexpected clipboard frame validation for %d bytes", len(data))
		}
	}
}
