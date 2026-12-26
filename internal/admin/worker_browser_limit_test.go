package admin

import (
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/auth"
	"github.com/iaia/telegramgw/internal/registry"
)

func TestWorkerBrowserLimitRequiresFreshAdministrator(t *testing.T) {
	s, store, db, owner := enrollmentHTTPServer(t, passkeyTestOrigin)
	worker, err := store.CreateWorker(t.Context(), registry.CreateWorkerInput{Name: "Host", OS: "linux", Arch: "arm64", TokenHash: auth.HashWorkerToken("worker-browser-test")})
	if err != nil {
		t.Fatal(err)
	}
	_, member, _ := invitedBrowser(t, s, owner, registry.WebUserSettings{Name: "Controller", WebPermissions: registry.WebPermissions{CanControlBrowser: true}})
	const base = "/tgw/api/v1/admin/workers/"
	path := base + worker.ID.String() + "/browser-limit"
	const body = `{"limit":8}`
	testUserRequest(t, s, "", "PUT", path, body, 401)
	testUserRequest(t, s, member, "PUT", path, body, 403)
	testUserRequest(t, s, owner, "POST", path, body, 405)
	testUserRequest(t, s, owner, "PUT", base+uuid.NewString()+"/browser-limit", body, 404)
	for _, bad := range []string{`{}`, `{"limit":0}`, `{"limit":9}`, `{"limit":2.5}`, `{"limit":1,"other":"unknown"}`} {
		testUserRequest(t, s, owner, "PUT", path, bad, 400)
	}
	for _, req := range []struct{ origin, header string }{{passkeyTestOrigin, ""}, {"https://foreign.example", "csrf"}} {
		if res := webUICommandRequestForTest(s, "PUT", path, body, owner, req.origin, req.header, "csrf"); res.Code != 403 {
			t.Fatalf("mutation without origin or CSRF protection: %d", res.Code)
		}
	}
	testUserRequest(t, s, owner, "PUT", path, body, 204)
	if d, err := store.WebUIInventorySnapshot(t.Context()); err != nil || len(d.Workers) != 1 || d.Workers[0].BrowserLimit != 8 {
		t.Fatalf("updated limit absent: %+v %v", d.Workers, err)
	}
	if err := store.RevokeWorker(t.Context(), worker.ID); err != nil {
		t.Fatal(err)
	}
	testUserRequest(t, s, owner, "PUT", path, body, 404)
	if _, err := db.Exec(`UPDATE admin_sessions SET created_at=strftime('%Y-%m-%dT%H:%M:%f','now','-6 minutes') || '000000Z'`); err != nil {
		t.Fatal(err)
	}
	if text := testUserRequest(t, s, owner, "PUT", path, body, 403); !strings.Contains(text, "reauthentication_required") {
		t.Fatal("stale login should prompt reauthentication")
	}
}
