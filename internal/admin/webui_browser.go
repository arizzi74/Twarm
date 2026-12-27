package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/gateway"
	"github.com/iaia/telegramgw/internal/protocol"
	"github.com/iaia/telegramgw/internal/registry"
)

func browserAllowed(access registry.WebAccess, id, action string) bool {
	if !access.AllowsSession(id) {
		return false
	}
	switch action {
	case "status", "view":
		return access.CanViewBrowser
	case "start", "stop", "control", "configure", "save_state", "clear_state":
		return access.CanControlBrowser
	case "install":
		return access.IsAdmin
	}
	return false
}

func (s *Server) browserTarget(w http.ResponseWriter, r *http.Request, access registry.WebAccess, id, action string) (registry.AdminSession, protocol.BrowserRequest, bool) {
	var session registry.AdminSession
	req := protocol.BrowserRequest{Action: action}
	parsed, err := uuid.Parse(id)
	if err != nil || parsed == uuid.Nil || parsed.String() != id {
		bad(w)
		return session, req, false
	}
	if !browserAllowed(access, id, action) {
		forbidden(w)
		return session, req, false
	}
	if s.webui == nil {
		browserFailure(w, 503, "The worker connection is unavailable.")
		return session, req, false
	}
	session, worker, err := s.store.WebUIBrowserTarget(r.Context(), parsed)
	if errors.Is(err, registry.ErrWebUISessionActionNotFound) {
		browserFailure(w, 404, "This session is no longer available.")
		return session, req, false
	}
	if err != nil {
		fail(w, err)
		return session, req, false
	}
	if !worker.SupportsInteractiveBrowser {
		browserFailure(w, 409, gateway.ErrBrowserUnsupported.Error())
		return session, req, false
	}
	req.Limit = worker.BrowserLimit
	return session, req, true
}

func browserFailure(w http.ResponseWriter, code int, message string) {
	writeJSON(w, code, map[string]string{"message": message})
}

func (s *Server) webuiBrowser(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		method(w)
		return
	}
	credential, ok := s.requireUser(w, r, true)
	if !ok {
		return
	}
	var input struct {
		SessionID string                   `json:"session_id"`
		Action    string                   `json:"action"`
		Options   *protocol.BrowserOptions `json:"options,omitempty"`
	}
	if !decode(w, r, &input) {
		return
	}
	switch input.Action {
	case "status", "start", "stop", "save_state", "clear_state":
	case "configure":
		if input.Options == nil || !input.Options.Valid() {
			bad(w)
			return
		}
	case "install":
		if credential, ok = s.requireFreshAuth(w, r); !ok {
			return
		}
	default:
		bad(w)
		return
	}
	if input.Action != "configure" && input.Options != nil {
		bad(w)
		return
	}
	access := credential.Access
	session, request, ok := s.browserTarget(w, r, access, input.SessionID, input.Action)
	if !ok {
		return
	}
	request.Options = input.Options
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	stream, err := s.webui.OpenBrowser(ctx, session, request)
	if err != nil {
		if errors.Is(err, gateway.ErrBrowserUnsupported) || errors.Is(err, gateway.ErrWebUILimit) {
			browserFailure(w, 409, err.Error())
			return
		}
		browserFailure(w, 503, "The worker is offline. Reconnect and try again.")
		return
	}
	defer stream.Close()
	select {
	case <-ctx.Done():
		browserFailure(w, 504, "Browser status timed out. Check the worker and retry.")
	case <-stream.Done():
		browserFailure(w, 503, "Worker connection lost.")
	case f := <-stream.Frames():
		stream.Consumed(f)
		var status protocol.BrowserStatus
		if f.Action != "ready" || json.Unmarshal(f.Data, &status) != nil || !status.Valid() {
			browserFailure(w, 409, "Browser unavailable. Refresh the session and check worker status.")
			return
		}
		if s.redactor != nil {
			status.Message = s.redactor.Redact(status.Message)
			for i, name := range status.Missing {
				status.Missing[i] = s.redactor.Redact(name)
			}
		}
		if !access.CanControlBrowser {
			status.Preferences = nil
		}
		writeJSON(w, 200, struct {
			protocol.BrowserStatus
			CanInstall bool `json:"can_install"`
			CanControl bool `json:"can_control"`
		}{status, access.IsAdmin, access.CanControlBrowser})
	}
}

func (s *Server) webuiBrowserView(w http.ResponseWriter, r *http.Request, credential registry.AdminCredential, changes <-chan struct{}) {
	query := r.URL.Query()
	mode := query.Get("browser")
	if len(query["browser"]) != 1 || len(query["session_id"]) != 1 || (mode != "view" && mode != "control") {
		bad(w)
		return
	}
	session, request, ok := s.browserTarget(w, r, credential.Access, query.Get("session_id"), mode)
	if !ok {
		return
	}
	auth, _ := r.Cookie(adminCookie)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	viewer, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	viewer.SetReadLimit(64 << 10)
	// Only the controller can exchange explicit clipboard text frames. They
	// stay on the same transient socket as the binary screen, outside chat,
	// worker commands, the event store and logs.
	var screen *websocket.Conn
	paired := make(chan struct{})
	var group sync.WaitGroup
	relay := func(from, to *websocket.Conn) {
		defer cancel()
		for {
			kind, b, err := from.Read(ctx)
			if err != nil || len(b) == 0 {
				return
			}
			if kind != websocket.MessageBinary && (mode != "control" || kind != websocket.MessageText ||
				!protocol.ValidBrowserClipboardFrame(b, from == viewer)) {
				return
			}
			if to == nil {
				// Only the screen can start the RFB handshake. An early
				// client frame must never cross an authorization boundary.
				select {
				case <-paired:
					to = screen
				default:
					return
				}
			}
			deadline, done := context.WithTimeout(ctx, 10*time.Second)
			err = to.Write(deadline, kind, b)
			done()
			if kind == websocket.MessageText {
				clear(b)
			}
			if err != nil {
				return
			}
		}
	}
	group.Go(func() { relay(viewer, nil) })

	// Read as soon as the viewer upgrades so closing the panel cancels
	// pending control acquisition even before the worker opens its socket.
	defer func() {
		cancel()
		viewer.CloseNow()
		if screen != nil {
			screen.CloseNow()
		}
		group.Wait()
	}()
	stream, err := s.webui.OpenBrowser(ctx, session, request)
	if err != nil {
		_ = viewer.Close(websocket.StatusTryAgainLater, "Browser unavailable")
		return
	}
	defer stream.Close()
	valid := func() bool {
		check, done := context.WithTimeout(ctx, 3*time.Second)
		defer done()
		current, err := s.store.ValidateAdminSession(check, auth.Value)
		return err == nil && current.Access.ID == credential.Access.ID && browserAllowed(current.Access, session.ID, mode) &&
			stream.Check(check) == nil && s.store.CheckWebUIFileTarget(check, session) == nil
	}
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for screen == nil {
		select {
		case <-ctx.Done():
			return
		case <-stream.Done():
			return
		case <-timer.C:
			return
		case <-changes:
			changes = s.store.WebAccessChanges()
			if !valid() {
				return
			}
		case f := <-stream.Frames():
			stream.Consumed(f)
			_ = viewer.Close(websocket.StatusPolicyViolation, "Browser not running or already controlled")
			return
		case screen = <-stream.BrowserChannel():
		}
	}
	if !valid() {
		return
	}

	close(paired)
	group.Go(func() { relay(screen, viewer) })
	// A static page may produce no RFB traffic. Detect a lost device promptly
	// so it cannot retain control and keep an otherwise idle browser alive.
	group.Go(func() {
		defer cancel()
		ping := time.NewTicker(20 * time.Second)
		defer ping.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ping.C:
				check, done := context.WithTimeout(ctx, 8*time.Second)
				ok := viewer.Ping(check) == nil && screen.Ping(check) == nil
				done()
				if !ok {
					return
				}
			}
		}
	})
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stream.Done():
			return
		case <-ticker.C:
		case <-changes:
			changes = s.store.WebAccessChanges()
		}
		if !valid() {
			return
		}
	}
}
