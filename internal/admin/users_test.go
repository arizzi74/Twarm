package admin

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/audio"
	"github.com/iaia/telegramgw/internal/gateway"
	"github.com/iaia/telegramgw/internal/protocol"
	"github.com/iaia/telegramgw/internal/registry"
)

const usersAPI = "/tgw/api/v1/admin/users"
const webAPI = "/tgw/api/v1/webui/"

func testUserRequest(t *testing.T, s *Server, token, method, path, body string, want int) string {
	t.Helper()
	res := webUICommandRequestForTest(s, method, path, body, token, passkeyTestOrigin, "csrf", "csrf")
	if res.Code != want {
		t.Fatalf("%s %s: got %d want %d, %s", method, path, res.Code, want, res.Body.String())
	}
	return res.Body.String()
}

// Use a different cookie jar and a new resident passkey for each invitation.
func invitedBrowser(t *testing.T, s *Server, owner string, settings registry.WebUserSettings) (*http.Client, string, int64) {
	t.Helper()
	encoded, _ := json.Marshal(settings)
	body := testUserRequest(t, s, owner, "POST", usersAPI, string(encoded), 201)
	var inv registry.WebInvitation
	if json.Unmarshal([]byte(body), &inv) != nil || inv.UserID <= 1 || len(inv.Token) != 43 {
		t.Fatal("missing invitation")
	}
	if strings.Contains(testUserRequest(t, s, owner, "GET", usersAPI, "", 200), inv.Token) {
		t.Fatal("list reveals one-use secret")
	}
	server := httptest.NewTLSServer(s)
	t.Cleanup(server.Close)
	client := passkeyHTTPClient(t, server)
	t.Cleanup(client.CloseIdleConnections)
	const origin = passkeyTestOrigin
	requireHTTPStatus(t, adminRequest(t, client, origin, "GET", "/tgw/webui/admin/", nil, "", ""), 200)
	csrf := cookieValue(t, client, origin, csrfCookie)
	post := func(path string, data any) *http.Response {
		t.Helper()
		return adminRequest(t, client, origin, "POST", "/tgw/api/v1/admin/"+path, data, origin, csrf)
	}
	var ceremony struct {
		ID        string `json:"ceremony_id"`
		PublicKey struct {
			Challenge string                    `json:"challenge"`
			User      struct{ ID, Name string } `json:"user"`
		} `json:"publicKey"`
	}
	proof := map[string]string{"invitation_token": inv.Token}
	decodeHTTPJSON(t, post("passkeys/register/begin", proof), 200, &ceremony)
	handle, err := base64.RawURLEncoding.DecodeString(ceremony.PublicKey.User.ID)
	if err != nil || len(handle) != 32 || ceremony.PublicKey.User.Name != settings.Name {
		t.Fatalf("invalid passkey account: %v", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := []byte(uuid.NewString())
	rp := strings.TrimPrefix(origin, "https://")
	attestation := registrationCredential(t, key, id, ceremony.PublicKey.Challenge, origin, rp, 0x45)
	requireHTTPStatus(t, post("passkeys/register/finish", map[string]any{"ceremony_id": ceremony.ID, "invitation_token": inv.Token, "credential": attestation}), 201)
	requireHTTPStatus(t, post("passkeys/register/begin", proof), 403)
	decodeHTTPJSON(t, post("login/begin", map[string]any{"trust_device": true, "device_name": "Test browser"}), 200, &ceremony)
	assertion := browserAssertion(t, key, id, handle, ceremony.PublicKey.Challenge, origin, rp, 0x05)
	requireHTTPStatus(t, loginFinishRequest(t, client, origin, csrf, ceremony.ID, assertion), 200)
	token := cookieValue(t, client, origin, adminCookie)
	var state struct {
		User    registry.WebAccess `json:"user"`
		Trusted bool               `json:"trusted_device"`
	}
	if err = json.Unmarshal([]byte(testUserRequest(t, s, token, "GET", "/tgw/api/v1/admin/session", "", 200)), &state); err != nil || !state.Trusted || state.User.ID != inv.UserID || state.User.Name != settings.Name || state.User.IsAdmin != settings.IsAdmin {
		t.Fatalf("wrong signed-in account: %+v %v", state, err)
	}
	return client, token, inv.UserID
}

func TestWebUserPermissionsHTTP(t *testing.T) {
	f := newWebUITelegramBotFixture(t)
	owner := webuiTestLogin(t, f.store)
	voice, err := audio.NewLiveVoice(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hub := gateway.NewHub(f.store, slog.New(slog.NewTextHandler(io.Discard, nil)), time.Second, 30*time.Second)
	s, err := New(f.store, Config{Origin: passkeyTestOrigin, LiveVoice: voice, WebUI: hub})
	if err != nil {
		t.Fatal(err)
	}
	if r := webUICommandRequestForTest(s, "POST", usersAPI, `{"name":"Forged"}`, owner, passkeyTestOrigin, "", "csrf"); r.Code != 403 {
		t.Fatalf("missing CSRF accepted: %d", r.Code)
	}
	_, admin, _ := invitedBrowser(t, s, owner, registry.WebUserSettings{Name: "Additional", WebPermissions: registry.WebPermissions{IsAdmin: true}})
	testUserRequest(t, s, admin, "GET", "/tgw/api/v1/admin/dashboard", "", 200)
	if keys := testUserRequest(t, s, admin, "GET", "/tgw/api/v1/admin/passkeys", "", 200); strings.Contains(keys, base64.RawURLEncoding.EncodeToString([]byte("webui-test-passkey"))) {
		t.Fatal("another admin's passkey visible")
	}
	shared, private := f.sessions[0].String(), f.sessions[1].String()
	_, regular, _ := invitedBrowser(t, s, admin, registry.WebUserSettings{Name: "Member", SessionIDs: []string{shared}})
	inventory := testUserRequest(t, s, regular, "GET", webAPI+"sessions", "", 200)
	if !strings.Contains(inventory, shared) || strings.Contains(inventory, private) || strings.Contains(inventory, "selector-thread-1") {
		t.Fatalf("session disclosure: %s", inventory)
	}
	for _, endpoint := range []string{"users", "dashboard", "passkeys", "password", "sessions", "telegram-bots", "audio"} {
		testUserRequest(t, s, regular, "GET", "/tgw/api/v1/admin/"+endpoint, "", 403)
	}
	testUserRequest(t, s, regular, "POST", usersAPI, `{"name":"forged","is_admin":true}`, 403)
	testUserRequest(t, s, regular, "POST", "/tgw/api/v1/admin/passkeys/register/begin", "{}", 403)
	for _, endpoint := range []string{"sessions/new", "workspaces", "sessions/archive", "sessions/edit", "sessions/delete", "sessions/restore", "session-archives", "commands", "telegram-bots", "live-voice/settings", "live-voice/models", "live-voice/calls", "live-voice/coding-prompt"} {
		testUserRequest(t, s, regular, "POST", webAPI+endpoint, "{}", 403)
	}
	for _, endpoint := range []string{"workspaces", "sessions/new", "commands", "telegram-bots", "live-voice/settings", "session-archives"} {
		testUserRequest(t, s, regular, "GET", webAPI+endpoint, "", 403)
	}
	testUserRequest(t, s, regular, "GET", webAPI+"connect?session_id="+private, "", 404)
	testUserRequest(t, s, regular, "GET", webAPI+"question-answers?session_id="+private, "", 404)
	testUserRequest(t, s, regular, "GET", webAPI+"question-answers?session_id="+shared, "", 200)
	testUserRequest(t, s, regular, "POST", webAPI+"files", `{"session_id":"`+private+`","path":"report.txt"}`, 404)
	testUserRequest(t, s, regular, "POST", webAPI+"sessions/capacity-retry", `{"session_id":"`+private+`","action":"schedule","error_revision":"1"}`, 404)
	testUserRequest(t, s, regular, "POST", "/tgw/api/v1/admin/logout", "{}", 204)
	testUserRequest(t, s, regular, "GET", webAPI+"sessions", "", 401)
	_, all, _ := invitedBrowser(t, s, owner, registry.WebUserSettings{Name: "Every session", WebPermissions: registry.WebPermissions{AllSessions: true}})
	inventory = testUserRequest(t, s, all, "GET", webAPI+"sessions", "", 200)
	if !strings.Contains(inventory, shared) || !strings.Contains(inventory, private) {
		t.Fatal("all sessions restricted")
	}
	testUserRequest(t, s, all, "POST", webAPI+"sessions/new", "{}", 403)
	testUserRequest(t, s, all, "GET", webAPI+"live-voice/settings", "", 403)
	testUserRequest(t, s, all, "GET", webAPI+"telegram-bots", "", 403)
	_, voiceOnly, _ := invitedBrowser(t, s, owner, registry.WebUserSettings{Name: "Voice only", SessionIDs: []string{shared}, WebPermissions: registry.WebPermissions{CanUseVoice: true}})
	testUserRequest(t, s, voiceOnly, "GET", webAPI+"live-voice/settings", "", 200)
	testUserRequest(t, s, voiceOnly, "GET", webAPI+"telegram-bots", "", 403)
	_, botOnly, _ := invitedBrowser(t, s, owner, registry.WebUserSettings{Name: "Binding only", SessionIDs: []string{shared}, WebPermissions: registry.WebPermissions{CanBindTelegram: true}})
	testUserRequest(t, s, botOnly, "GET", webAPI+"live-voice/settings", "", 403)
	testUserRequest(t, s, botOnly, "GET", webAPI+"telegram-bots", "", 200)
	testUserRequest(t, s, botOnly, "POST", "/tgw/api/v1/admin/telegram-bots", "{}", 403)
	_, granted, _ := invitedBrowser(t, s, owner, registry.WebUserSettings{Name: "Voice and bots", SessionIDs: []string{shared}, WebPermissions: registry.WebPermissions{CanUseVoice: true, CanBindTelegram: true}})
	testUserRequest(t, s, granted, "GET", webAPI+"live-voice/settings", "", 200)
	testUserRequest(t, s, granted, "POST", webAPI+"live-voice/settings", "{}", 403)
	testUserRequest(t, s, granted, "POST", webAPI+"live-voice/models", "{}", 403)
	testUserRequest(t, s, granted, "POST", webAPI+"live-voice/coding-prompt", `{"session_id":"`+private+`"}`, 404)
	testUserRequest(t, s, granted, "POST", webAPI+"live-voice/calls", `{"session_id":"`+private+`","sdp":"v=0"}`, 404)
	testUserRequest(t, s, granted, "POST", webAPI+"live-voice/calls", `{"session_id":"`+shared+`","sdp":"v=0"}`, 409)
	testUserRequest(t, s, granted, "POST", webAPI+"sessions/new", "{}", 403)
	if _, err = f.store.SetWebUITelegramBot(t.Context(), f.sessions[1], f.bots[1].ID); err != nil {
		t.Fatal(err)
	}
	bots := testUserRequest(t, s, granted, "GET", webAPI+"telegram-bots", "", 200)
	if strings.Contains(bots, f.bots[1].ID) || strings.Contains(bots, private) || !strings.Contains(bots, f.bots[0].ID) {
		t.Fatalf("bot picker: %s", bots)
	}
	bind := func(id, bot string, want int) string {
		return testUserRequest(t, s, granted, "POST", webAPI+"telegram-bots", fmt.Sprintf(`{"session_id":%q,"bot_id":%q}`, id, bot), want)
	}
	bind(private, f.bots[0].ID, 404)
	bind(shared, f.bots[1].ID, 400)
	if result := bind(shared, f.bots[0].ID, 200); !strings.Contains(result, shared) || strings.Contains(result, private) {
		t.Fatal("bot changed outside grants")
	}
	bind(shared, "", 200)
	if snapshot, err := f.store.WebUITelegramBots(t.Context()); err != nil || snapshot.Bots[1].SessionID != private {
		t.Fatal("private bot was moved")
	}
}

func TestWebUserActivityScopeAndDisable(t *testing.T) {
	f := newWebUITelegramBotFixture(t)
	s, err := New(f.store, Config{Origin: passkeyTestOrigin})
	if err != nil {
		t.Fatal(err)
	}
	owner := webuiTestLogin(t, f.store)
	shared, private := f.sessions[0], f.sessions[1]
	client, token, id := invitedBrowser(t, s, owner, registry.WebUserSettings{Name: "Subscriber", SessionIDs: []string{shared.String()}})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	dial := func(version string) *websocket.Conn {
		t.Helper()
		conn, _, err := websocket.Dial(ctx, "wss://gateway.example.com"+webAPI+"activity"+version, &websocket.DialOptions{HTTPClient: client, HTTPHeader: http.Header{"Origin": []string{passkeyTestOrigin}}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.CloseNow() })
		return conn
	}
	read := func(conn *websocket.Conn, want string) {
		t.Helper()
		_, raw, err := conn.Read(ctx)
		if err != nil || !strings.Contains(string(raw), want) || strings.Contains(string(raw), private.String()) || strings.Contains(string(raw), f.bots[0].ID) {
			t.Fatalf("unexpected activity %s: %v", raw, err)
		}
	}
	legacy := dial("")
	read(legacy, shared.String())
	legacy.CloseNow()
	live := dial("?v=3")
	read(live, shared.String())
	f.emit(private, "turn_started", protocol.Result{TurnID: "not-for-this-user", State: "running"})
	f.emit(shared, "turn_started", protocol.Result{TurnID: "shared", State: "running"})
	read(live, shared.String())
	users, err := f.store.WebUsers(ctx)
	if err != nil || len(users) != 2 || users[1].ID != id {
		t.Fatal("unexpected users", err)
	}
	input := users[1].WebUserSettings
	input.Disabled = true
	body, _ := json.Marshal(input)
	testUserRequest(t, s, owner, "PUT", fmt.Sprintf("%s/%d", usersAPI, id), string(body), 204)
	read(live, "session expired")
	testUserRequest(t, s, token, "GET", webAPI+"sessions", "", 401)
	testUserRequest(t, s, owner, "GET", webAPI+"sessions", "", 200)
}

func TestRegularWebUIRequest(t *testing.T) {
	for _, method := range []string{"thread/resume", "thread/read", "turn/start", "turn/steer", "turn/interrupt", "gateway/upload", "gateway/history/messages", "gateway/tool/read", "gateway/answer", "gateway/questions"} {
		if _, ok := regularWebUIRequest([]byte(fmt.Sprintf(`{"id":1,"method":%q}`, method))); !ok {
			t.Errorf("%s blocked", method)
		}
	}
	for _, name := range []string{"new", "fork", "permissions", "approvals", "debug-config", "archive", "delete", "rename", "mcp", "usage", "unknown"} {
		if _, ok := regularWebUIRequest([]byte(fmt.Sprintf(`{"id":2,"method":"gateway/command","params":{"name":%q}}`, name))); ok {
			t.Errorf("%s allowed", name)
		}
	}
	for _, body := range []string{`{"id":1,"method":"thread/start"}`, `{"id":1,"method":"turn/start","METHOD":"gateway/command","params":{"name":"new"}}`, `{"id":1,"method":"gateway/command","params":{"name":"model","name":"delete"}}`, `{"id":1,"method":"gateway/command","params":{"name":"model"},"PARAMS":{"name":"fork"}}`} {
		if _, ok := regularWebUIRequest([]byte(body)); ok {
			t.Errorf("unauthorized RPC %s", body)
		}
	}
}
