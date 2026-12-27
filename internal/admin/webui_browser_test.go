package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/auth"
	"github.com/iaia/telegramgw/internal/protocol"
	"github.com/iaia/telegramgw/internal/registry"
)

const browserAPI = webAPI + "browser"

func browserBody(session, action string) string {
	body, _ := json.Marshal(map[string]string{"session_id": session, "action": action})
	return string(body)
}

func TestWebUIBrowserAuthenticationAndStepUp(t *testing.T) {
	s, _, db, owner := enrollmentHTTPServer(t, passkeyTestOrigin)
	id := uuid.NewString()
	body := browserBody(id, "install")
	for _, tc := range []struct {
		token, origin, header, cookie string
		want                          int
	}{
		{"", passkeyTestOrigin, "csrf", "csrf", 401},
		{owner, "", "csrf", "csrf", 403},
		{owner, passkeyTestOrigin + ":8443", "csrf", "csrf", 403},
		{owner, passkeyTestOrigin, "", "csrf", 403},
		{owner, passkeyTestOrigin, "csrf", "", 403},
		{owner, passkeyTestOrigin, "csrf", "other", 403},
	} {
		res := webUICommandRequestForTest(s, "POST", browserAPI, body, tc.token, tc.origin, tc.header, tc.cookie)
		if res.Code != tc.want {
			t.Fatalf("browser POST got %d want %d", res.Code, tc.want)
		}
	}
	testUserRequest(t, s, owner, "GET", browserAPI, "", 405)
	for _, bad := range []string{
		browserBody("bad", "start"), browserBody(uuid.Nil.String(), "start"), browserBody(id, "control"),
		body[:len(body)-1] + `,"limit":8}`, body[:len(body)-1] + `,"command":"exit"}`,
	} {
		testUserRequest(t, s, owner, "POST", browserAPI, bad, 400)
	}
	if _, err := db.Exec("UPDATE admin_sessions SET created_at=strftime('%Y-%m-%dT%H:%M:%f','now','-6 minutes') || '000000Z'"); err != nil {
		t.Fatal(err)
	}
	if out := testUserRequest(t, s, owner, "POST", browserAPI, body, 403); !strings.Contains(out, "reauthentication_required") {
		t.Fatalf("stale login should prompt reauthentication: %s", out)
	}
}

// Use real HTTPS and WSS against the same isolated gateway and enrolled worker.
func (f *webUIFileFixture) browserPost(token, action string) <-chan webUIFileHTTPResult {
	return f.browserPostBody(token, browserBody(f.session.ID, action))
}

func (f *webUIFileFixture) browserPostBody(token, body string) <-chan webUIFileHTTPResult {
	f.t.Helper()
	r, err := http.NewRequestWithContext(f.ctx, "POST", passkeyTestOrigin+browserAPI, strings.NewReader(body))
	if err != nil {
		f.t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Origin", passkeyTestOrigin)
	r.Header.Set("X-CSRF-Token", "csrf")
	r.AddCookie(cookie(adminCookie, token, true))
	r.AddCookie(cookie(csrfCookie, "csrf", false))
	done := make(chan webUIFileHTTPResult, 1)
	go func() {
		res, err := f.client.Do(r)
		done <- webUIFileHTTPResult{response: res, err: err}
	}()
	return done
}

func (f *webUIFileFixture) browserOpen(session, action string, limit int) string {
	f.t.Helper()
	frame := f.frame()
	req, err := protocol.DecodeBrowserRequest(frame.Data)
	if err != nil || frame.Action != "browser_open" || frame.SessionID != session || frame.RuntimeID != f.runtimeID.String() || frame.RuntimeGeneration != 1 || req.Action != action || req.Limit != limit {
		f.t.Fatalf("wrong browser target or request: %+v %+v %v", frame, req, err)
	}
	return frame.ID
}

func (f *webUIFileFixture) browserDial(path string, header http.Header, want int) *websocket.Conn {
	f.t.Helper()
	conn, res, err := websocket.Dial(f.ctx, "wss"+strings.TrimPrefix(passkeyTestOrigin, "https")+path, &websocket.DialOptions{HTTPClient: f.client, HTTPHeader: header})
	if conn != nil {
		f.t.Cleanup(func() { conn.CloseNow() })
	}
	if res == nil || res.StatusCode != want || (err == nil) != (want == 101) {
		f.t.Fatalf("expected browser socket status %d, got %v, err %v", want, res, err)
	}
	return conn
}

func (f *webUIFileFixture) browserViewer(token, origin, session, mode string, want int) *websocket.Conn {
	f.t.Helper()
	h := make(http.Header)
	if token != "" {
		h.Set("Cookie", adminCookie+"="+token)
	}
	if origin != "" {
		h.Set("Origin", origin)
	}
	return f.browserDial(webAPI+"connect?session_id="+session+"&browser="+mode, h, want)
}

func (f *webUIFileFixture) browserWorker(token, id string, want int) *websocket.Conn {
	f.t.Helper()
	h := make(http.Header)
	h.Set("Authorization", "Bearer "+token)
	h.Set(protocol.BrowserChannelHeader, id)
	return f.browserDial("/tgw/api/v1/workers/connect", h, want)
}

func TestWebUIBrowserActionsAndGrants(t *testing.T) {
	f := newWebUIWorkerFixture(t, false, true)
	id := f.session.ID
	_, regular, _ := invitedBrowser(t, f.console, f.adminToken, registry.WebUserSettings{Name: "No browser", WebPermissions: registry.WebPermissions{AllSessions: true}})
	_, viewer, _ := invitedBrowser(t, f.console, f.adminToken, registry.WebUserSettings{Name: "Viewer", SessionIDs: []string{id}, WebPermissions: registry.WebPermissions{CanViewBrowser: true}})
	_, controller, _ := invitedBrowser(t, f.console, f.adminToken, registry.WebUserSettings{Name: "Controller", SessionIDs: []string{id}, WebPermissions: registry.WebPermissions{CanControlBrowser: true}})
	for _, tc := range []struct{ token, action string }{{regular, "status"}, {viewer, "start"}, {viewer, "stop"}, {viewer, "install"}, {controller, "install"}} {
		requireHTTPStatus(t, f.response(f.browserPost(tc.token, tc.action)), 403)
	}
	f.browserViewer("", passkeyTestOrigin, id, "view", 401)
	f.browserViewer(viewer, "", id, "view", 403)
	f.browserViewer(viewer, "https://outside.example", id, "view", 403)
	f.browserViewer(viewer, passkeyTestOrigin, id, "other", 400)
	f.browserViewer(regular, passkeyTestOrigin, id, "view", 403)
	f.browserViewer(viewer, passkeyTestOrigin, id, "control", 403)

	path := "/tgw/api/v1/admin/workers/" + f.workerID.String() + "/browser-limit"
	testUserRequest(t, f.console, f.adminToken, "PUT", path, `{"limit":5}`, 204)
	change, err := protocol.Payload[protocol.WorkerBrowserLimit](f.read("worker_browser_limit"))
	if err != nil || change.WorkerID != f.workerID.String() || change.Limit != 5 {
		t.Fatalf("worker admission change: %+v %v", change, err)
	}
	for _, tc := range []struct {
		token, action    string
		install, control bool
	}{
		{viewer, "status", false, false}, {controller, "start", false, true},
		{controller, "stop", false, true}, {f.adminToken, "install", true, true},
		{controller, "save_state", false, true}, {controller, "clear_state", false, true},
	} {
		pending := f.browserPost(tc.token, tc.action)
		channel := f.browserOpen(id, tc.action, 5)
		f.browserWorker(f.workerToken, channel, 404) // A control request is never a screen.
		data := json.RawMessage(`{"state":"running","message":"secret-sentinel","missing":["secret-sentinel"],"can_install":true,"can_control":true}`)
		f.send("webui", protocol.WebUIFrame{ID: channel, Action: "ready", Data: data})
		res := f.response(pending)
		body, err := io.ReadAll(res.Body)
		res.Body.Close()
		var result struct {
			State   string
			Install bool `json:"can_install"`
			Control bool `json:"can_control"`
		}
		if err != nil || res.StatusCode != 200 || json.Unmarshal(body, &result) != nil || result.State != "running" || result.Install != tc.install || result.Control != tc.control || bytes.Contains(body, []byte("secret-sentinel")) || bytes.Contains(body, []byte(channel)) {
			t.Fatalf("%s: unsafe status %d %s, err %v", tc.action, res.StatusCode, body, err)
		}
		f.expectClose(channel)
	}
	for _, action := range []string{"save_state", "clear_state"} {
		requireHTTPStatus(t, f.response(f.browserPost(viewer, action)), 403)
	}
	options := protocol.BrowserOptions{Managed: true, Proxy: "socks5://127.0.0.1:1080"}
	body, _ := json.Marshal(map[string]any{"session_id": id, "action": "configure", "options": options})
	requireHTTPStatus(t, f.response(f.browserPostBody(viewer, string(body))), 403)
	pendingSettings := f.browserPostBody(controller, string(body))
	frame := f.frame()
	request, err := protocol.DecodeBrowserRequest(frame.Data)
	if err != nil || frame.SessionID != id || request.Action != "configure" || request.Options == nil || *request.Options != options || request.Limit != 5 {
		t.Fatal("proxy settings did not reach the selected worker", err)
	}
	status, _ := json.Marshal(protocol.BrowserStatus{State: "default", Preferences: &protocol.BrowserPreferences{BrowserOptions: options}})
	f.send("webui", protocol.WebUIFrame{ID: frame.ID, Action: "ready", Data: status})
	requireHTTPStatus(t, f.response(pendingSettings), 200)
	f.expectClose(frame.ID)
	pending := f.browserPost(viewer, "status")
	channel := f.browserOpen(id, "status", 5)
	f.send("webui", protocol.WebUIFrame{ID: channel, Action: "ready", Data: json.RawMessage(`{"state":"invalid"}`)})
	requireHTTPStatus(t, f.response(pending), 409)
	f.expectClose(channel)
	// A second, real session on the same worker is outside both grants.
	f.session.ID, f.session.ThreadID = uuid.NewString(), "private-thread"
	f.ingestSession()
	requireHTTPStatus(t, f.response(f.browserPost(controller, "start")), 403)
	f.browserViewer(controller, passkeyTestOrigin, f.session.ID, "control", 403)
	f.browserViewer(viewer, passkeyTestOrigin, f.session.ID, "view", 403)
	f.connectWorker(false, false)
	requireHTTPStatus(t, f.response(f.browserPost(f.adminToken, "status")), 409)
	f.browserViewer(f.adminToken, passkeyTestOrigin, id, "view", 409)
}

func checkScreenBytes(t *testing.T, from, to *websocket.Conn, data []byte) {
	t.Helper()
	checkScreenFrame(t, from, to, websocket.MessageBinary, data)
}

func checkScreenFrame(t *testing.T, from, to *websocket.Conn, msg websocket.MessageType, data []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := from.Write(ctx, msg, data); err != nil {
		t.Fatal(err)
	}
	to.SetReadLimit(65536)
	kind, got, err := to.Read(ctx)
	if err != nil || kind != msg || !bytes.Equal(got, data) {
		t.Fatalf("screen relay returned kind %v, size %d, err %v", kind, len(got), err)
	}
}

func checkScreenClosed(t *testing.T, sockets ...*websocket.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	for _, conn := range sockets {
		if _, _, err := conn.Read(ctx); err == nil || ctx.Err() != nil {
			t.Fatalf("expected prompt socket close: %v", err)
		}
	}
}

func TestWebUIBrowserScreenPairingAndLiveRevocation(t *testing.T) {
	f := newWebUIWorkerFixture(t, false, true)
	id := f.session.ID
	_, viewer, userID := invitedBrowser(t, f.console, f.adminToken, registry.WebUserSettings{Name: "Screen viewer", SessionIDs: []string{id}, WebPermissions: registry.WebPermissions{CanViewBrowser: true}})
	other, err := auth.GenerateWorkerToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.store.CreateWorker(f.ctx, registry.CreateWorkerInput{Name: "Unrelated", OS: "linux", Arch: "arm64", TokenHash: auth.HashWorkerToken(other)}); err != nil {
		t.Fatal(err)
	}

	view := f.browserViewer(viewer, passkeyTestOrigin, id, "view", 101)
	first := f.browserOpen(id, "view", registry.DefaultBrowserLimit)
	f.browserWorker("invalid", first, 401)
	f.browserWorker(other, first, 404)
	f.browserWorker(f.workerToken, uuid.NewString(), 404)
	screen := f.browserWorker(f.workerToken, first, 101)
	f.browserWorker(f.workerToken, first, 404) // Cannot be claimed twice.
	checkScreenBytes(t, screen, view, bytes.Repeat([]byte{0, 255, 1, 2}, 16384))
	checkScreenBytes(t, view, screen, []byte("RFB 003.008\n"))

	f.session.ID, f.session.ThreadID = uuid.NewString(), "other-thread"
	f.ingestSession()
	control := f.browserViewer(f.adminToken, passkeyTestOrigin, f.session.ID, "control", 101)
	second := f.browserOpen(f.session.ID, "control", registry.DefaultBrowserLimit)
	screen2 := f.browserWorker(f.workerToken, second, 101)
	checkScreenBytes(t, screen2, control, []byte("separate screen"))
	checkScreenBytes(t, control, screen2, []byte{5, 0, 0, 42, 0, 17})
	checkScreenFrame(t, control, screen2, websocket.MessageText, []byte("paste\n café\n\t🔑 "))
	checkScreenFrame(t, screen2, control, websocket.MessageText, []byte("pasted"))
	checkScreenFrame(t, control, screen2, websocket.MessageText, []byte("copy"))
	checkScreenFrame(t, screen2, control, websocket.MessageText, []byte("copied\n𐐀"))
	checkScreenBytes(t, screen, view, []byte("view still isolated"))

	users, err := f.store.WebUsers(f.ctx)
	if err != nil || len(users) != 2 || users[1].ID != userID {
		t.Fatal("viewer account missing", err)
	}
	settings := users[1].WebUserSettings
	settings.CanViewBrowser = false
	if err := f.store.UpdateWebUser(f.ctx, f.adminToken, userID, settings); err != nil {
		t.Fatal(err)
	}
	checkScreenClosed(t, view, screen)
	f.expectClose(first)
	f.browserWorker(f.workerToken, first, 404)
	checkScreenBytes(t, screen2, control, []byte("still live"))
	control.CloseNow()
	checkScreenClosed(t, screen2)
	f.expectClose(second)
	if commands, err := f.store.PendingCommands(f.ctx, 10); err != nil || len(commands) != 0 {
		t.Fatal("screen bytes became durable commands", err)
	}
}

func TestWebUIBrowserClipboardRequiresControl(t *testing.T) {
	f := newWebUIWorkerFixture(t, false, true)
	for _, tc := range []struct{ mode, request, reply string }{
		{"view", "paste\nexample", ""},
		{"view", "", "copied\nexample"},
		{"control", "copied\nexample", ""},
		{"control", "", "paste\nexample"},
	} {
		view := f.browserViewer(f.adminToken, passkeyTestOrigin, f.session.ID, tc.mode, 101)
		id := f.browserOpen(f.session.ID, tc.mode, registry.DefaultBrowserLimit)
		screen := f.browserWorker(f.workerToken, id, 101)
		checkScreenBytes(t, screen, view, []byte("screen"))
		sender, data := view, tc.request
		if tc.reply != "" {
			sender, data = screen, tc.reply
		}
		if err := sender.Write(f.ctx, websocket.MessageText, []byte(data)); err != nil {
			t.Fatal(err)
		}
		checkScreenClosed(t, screen, view)
		f.expectClose(id)
	}
}

func TestWebUIBrowserScreenPeerReplacementAndCancellation(t *testing.T) {
	f := newWebUIWorkerFixture(t, false, true)
	// Even an unpaired request must release its manual control lease
	// promptly when a viewer disappears during startup.
	early := f.browserViewer(f.adminToken, passkeyTestOrigin, f.session.ID, "control", 101)
	pending := f.browserOpen(f.session.ID, "control", registry.DefaultBrowserLimit)
	early.CloseNow()
	start := time.Now()
	f.expectClose(pending)
	if time.Since(start) > 3*time.Second {
		t.Fatal("unpaired viewer kept its worker lease")
	}
	f.browserWorker(f.workerToken, pending, 404)
	for _, scenario := range []string{"replacement", "unknown text frame", "worker closed"} {
		view := f.browserViewer(f.adminToken, passkeyTestOrigin, f.session.ID, "control", 101)
		id := f.browserOpen(f.session.ID, "control", registry.DefaultBrowserLimit)
		screen := f.browserWorker(f.workerToken, id, 101)
		checkScreenBytes(t, screen, view, []byte("screen"))
		switch scenario {
		case "replacement":
			f.connectWorker(false, true)
			checkScreenClosed(t, screen, view)
		case "unknown text frame":
			if err := view.Write(f.ctx, websocket.MessageText, []byte("invalid")); err != nil {
				t.Fatal(err)
			}
			checkScreenClosed(t, screen, view)
			f.expectClose(id)
		case "worker closed":
			screen.CloseNow()
			checkScreenClosed(t, view)
			f.expectClose(id)
		}
		f.browserWorker(f.workerToken, id, 404)
	}
}

func TestWebUIBrowserDeviceRevocation(t *testing.T) {
	f := newWebUIWorkerFixture(t, false, true)
	for _, action := range []string{"logout", "force sign-out"} {
		token, err := f.store.CreateAdminSession(f.ctx, []byte("webui-test-passkey"))
		if err != nil {
			t.Fatal(err)
		}
		device, err := f.store.AdminSessionInfo(f.ctx, token)
		if err != nil {
			t.Fatal(err)
		}
		view := f.browserViewer(token, passkeyTestOrigin, f.session.ID, "control", 101)
		id := f.browserOpen(f.session.ID, "control", registry.DefaultBrowserLimit)
		screen := f.browserWorker(f.workerToken, id, 101)
		checkScreenBytes(t, screen, view, []byte("screen"))
		if action == "logout" {
			err = f.store.RevokeAdminSession(f.ctx, token)
		} else {
			err = f.store.RevokeAdminBrowserSessions(f.ctx, f.adminToken, &device.DeviceID)
		}
		if err != nil {
			t.Fatal(err)
		}
		// The close deadline is deliberately shorter than the five-second poll.
		checkScreenClosed(t, view, screen)
		f.expectClose(id)
		f.browserViewer(token, passkeyTestOrigin, f.session.ID, "control", 401)
		if _, err := f.store.ValidateAdminSession(f.ctx, f.adminToken); err != nil {
			t.Fatalf("%s also revoked a different device: %v", action, err)
		}
	}
}
