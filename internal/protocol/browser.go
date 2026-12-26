package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"unicode/utf8"
)

// Every screen socket is paired once with an authenticated worker request.
// This ID is never passed to the public Web UI or persisted for replay.
const BrowserChannelHeader = "X-Twarm-Browser-Channel"

const BrowserClipboardLimit = 16 << 10

// Clipboard commands use text frames only on a live controller's screen
// socket. The first newline separates the verb from unmodified UTF-8 text.
func ValidBrowserClipboardFrame(data []byte, fromController bool) bool {
	verb, text, hasText := bytes.Cut(data, []byte{'\n'})
	if hasText {
		want := "copied"
		if fromController {
			want = "paste"
		}
		return string(verb) == want && len(text) > 0 && len(text) <= BrowserClipboardLimit &&
			utf8.Valid(text) && bytes.IndexByte(text, 0) < 0
	}
	if fromController {
		return string(data) == "copy"
	}
	switch string(data) {
	case "pasted", "empty", "unavailable", "too-large":
		return true
	}
	return false
}

// BrowserRequest is assembled on the gateway, never forwarded from a viewer.
// Executables, install commands, paths and network addresses are not inputs.
type BrowserRequest struct {
	Action string `json:"action"`
	Limit  int    `json:"limit"`
}

func (r BrowserRequest) Screen() bool { return r.Action == "view" || r.Action == "control" }

func DecodeBrowserRequest(raw json.RawMessage) (BrowserRequest, error) {
	var req BrowserRequest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if len(raw) <= 512 && dec.Decode(&req) == nil && dec.Decode(new(any)) == io.EOF && req.Limit >= 1 && req.Limit <= 8 {
		switch req.Action {
		case "status", "start", "install", "stop", "view", "control":
			return req, nil
		}
	}
	return BrowserRequest{}, errors.New("invalid interactive browser request")
}

// BrowserStatus contains no credentials, screenshots, command output or host paths.
type BrowserStatus struct {
	State     string   `json:"state"`
	Missing   []string `json:"missing,omitempty"`
	Message   string   `json:"message,omitempty"`
	Position  int      `json:"position,omitempty"`
	Human     bool     `json:"human,omitempty"`
	Clipboard bool     `json:"clipboard,omitempty"` // worker supports explicit controller-only transfers
}

func (s BrowserStatus) Valid() bool {
	if len(s.Message) > 1000 || s.Position < 0 || s.Position > 64 || len(s.Missing) > 24 {
		return false
	}
	for _, name := range s.Missing {
		if len(name) > 160 {
			return false
		}
	}
	switch s.State {
	case "default", "waiting", "starting", "installing", "running", "error", "unsupported":
		return true
	}
	return false
}

// WorkerBrowserLimit also applies to sessions that are waiting without a viewer.
type WorkerBrowserLimit struct {
	WorkerID string `json:"worker_id"`
	Limit    int    `json:"limit"`
}
