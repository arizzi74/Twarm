package admin

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/iaia/telegramgw/internal/registry"
)

func TestWebUIThemeBelongsToSignedInAccount(t *testing.T) {
	store := adminIntegrationStore(t)
	owner := webuiTestLogin(t, store)
	s, err := New(store, Config{Origin: passkeyTestOrigin})
	if err != nil {
		t.Fatal(err)
	}
	_, member, _ := invitedBrowser(t, s, owner, registry.WebUserSettings{Name: "Member"})
	const path = webAPI + "theme"
	assertTheme := func(token, want string, revision int64) {
		t.Helper()
		var session struct{ User registry.WebUserTheme }
		body := testUserRequest(t, s, token, "GET", "/tgw/api/v1/admin/session", "", 200)
		if err := json.Unmarshal([]byte(body), &session); err != nil || session.User.Theme != want || session.User.ThemeRevision != revision {
			t.Fatalf("theme = %+v, want %s at %d, error %v", session.User, want, revision, err)
		}
	}
	assertTheme(owner, "system", 0)
	assertTheme(member, "system", 0)
	testUserRequest(t, s, "", "PUT", path, `{"theme":"dark"}`, 401)
	testUserRequest(t, s, member, "GET", path, "", 405)
	for _, body := range []string{`{}`, `{"theme":null}`, `{"theme":"blue"}`, `{"theme":"dark","user_id":1}`, `{"theme":"light","is_admin":true}`} {
		testUserRequest(t, s, member, "PUT", path, body, 400)
	}
	for _, origin := range []string{passkeyTestOrigin, "https://example.invalid"} {
		csrf := "csrf"
		if origin == passkeyTestOrigin {
			csrf = ""
		}
		response := webUICommandRequestForTest(s, "PUT", path, `{"theme":"dark"}`, member, origin, csrf, "csrf")
		if response.Code != http.StatusForbidden {
			t.Fatalf("missing CSRF or wrong origin accepted: %d", response.Code)
		}
	}
	assertTheme(member, "system", 0)
	body := testUserRequest(t, s, member, "PUT", path, `{"theme":"dark"}`, 200)
	var saved registry.WebUserTheme
	if err := json.Unmarshal([]byte(body), &saved); err != nil || saved.Theme != "dark" || saved.ThemeRevision != 1 {
		t.Fatalf("unexpected save response %s", body)
	}
	assertTheme(owner, "system", 0)
	assertTheme(member, "dark", 1)
	testUserRequest(t, s, owner, "PUT", path, `{"theme":"light"}`, 200)
	assertTheme(owner, "light", 1)
	assertTheme(member, "dark", 1)
	testUserRequest(t, s, member, "PUT", path, `{"theme":"system"}`, 200)
	assertTheme(member, "system", 2)
	assertTheme(owner, "light", 1)
}
