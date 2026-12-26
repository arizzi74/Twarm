package registry

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/auth"
	"github.com/iaia/telegramgw/internal/protocol"
)

func TestInteractiveBrowserMigration(t *testing.T) {
	ctx := t.Context()
	s, tx := legacyAdminStore(t, 32)
	if _, err := tx.Exec(ctx, `INSERT INTO admin_users(user_id,user_handle,name,is_admin,all_sessions,theme)
 VALUES(1,randomblob(32),'admin',1,1,'dark'),(2,randomblob(32),'regular',0,1,'light')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO workers(worker_id,name,os,arch,auth_token_hash)
 VALUES($1,'existing','linux','arm64',randomblob(32))`, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.CheckMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	if a := webUserByID(t, s, 1); !a.CanViewBrowser || !a.CanControlBrowser {
		t.Fatal("administrators must inherit browser grants")
	}
	if a := webUserByID(t, s, 2); !a.AllSessions || a.CanViewBrowser || a.CanControlBrowser {
		t.Fatal("regular accounts must keep their session scope without receiving browser permissions")
	}
	d, err := s.WebUIInventorySnapshot(ctx)
	if err != nil || len(d.Workers) != 1 || d.Workers[0].BrowserLimit != DefaultBrowserLimit || d.Workers[0].SupportsInteractiveBrowser {
		t.Fatalf("legacy worker after migration: %+v %v", d.Workers, err)
	}
}

func TestInteractiveBrowserPermissionsAndRevocation(t *testing.T) {
	s, ctx := integrationStore(t), t.Context()
	owner, _ := passwordTestAdmin(t, s)
	_, viewer := testWebUser(t, s, owner, WebUserSettings{Name: "Viewer", WebPermissions: WebPermissions{CanViewBrowser: true}})
	if !viewer.CanViewBrowser || viewer.CanControlBrowser || viewer.AllowsSession(uuid.NewString()) {
		t.Fatal("view access expanded to control or to another session")
	}
	token, controller := testWebUser(t, s, owner, WebUserSettings{Name: "Controller", WebPermissions: WebPermissions{CanControlBrowser: true}})
	if !controller.CanControlBrowser || !controller.CanViewBrowser || controller.CanUseVoice || controller.IsAdmin {
		t.Fatal("control must include viewing and no other grants")
	}
	input := webUserByID(t, s, controller.ID).WebUserSettings
	changes := s.WebAccessChanges()
	input.CanControlBrowser = false
	if err := s.UpdateWebUser(ctx, owner, controller.ID, input); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changes:
	default:
		t.Fatal("browser permission changes must notify connected viewers")
	}
	if _, err := s.ValidateAdminSession(ctx, token); !errors.Is(err, ErrAdminSessionInvalid) {
		t.Fatalf("controller session survived revocation: %v", err)
	}
	if a := webUserByID(t, s, controller.ID); !a.CanViewBrowser || a.CanControlBrowser {
		t.Fatal("revoking control must preserve explicit view permission")
	}
}

func TestInteractiveBrowserLimitSurvivesWorkerHeartbeat(t *testing.T) {
	s, ctx := integrationStore(t), t.Context()
	owner, _ := passwordTestAdmin(t, s)
	worker, err := s.CreateWorker(ctx, CreateWorkerInput{Name: "host", OS: "linux", Arch: "arm64", TokenHash: auth.HashWorkerToken("browser-test")})
	if err != nil {
		t.Fatal(err)
	}
	conn := uuid.New()
	hello := protocol.Hello{WorkerID: worker.ID.String(), WorkerName: worker.Name, OS: "linux", Arch: "arm64", SupportsInteractiveBrowser: true}
	if _, err := s.RegisterConnection(ctx, "browser-test", conn, hello); err != nil {
		t.Fatal(err)
	}
	check := func(enabled bool, limit int) string {
		t.Helper()
		d, err := s.WebUIInventorySnapshot(ctx)
		if err != nil || len(d.Workers) != 1 || d.Workers[0].BrowserLimit != limit || d.Workers[0].SupportsInteractiveBrowser != enabled {
			t.Fatalf("inventory: %+v %v", d.Workers, err)
		}
		snapshot, err := s.LiveSessionActivity(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot.InventoryRevision
	}
	before := check(true, 2)
	if err := s.SetWorkerBrowserLimit(ctx, owner, worker.ID, 1); err != nil {
		t.Fatal(err)
	}
	saved := check(true, 1)
	if saved == before {
		t.Fatal("limit change did not invalidate inventory")
	}
	if err := s.RecordHeartbeat(ctx, Heartbeat{WorkerID: worker.ID, ConnectionID: conn,
		Metadata: json.RawMessage(`{"browser_limit":8}`)}); err != nil {
		t.Fatal(err)
	}
	if saved == check(false, 1) {
		t.Fatal("capability change did not invalidate inventory")
	}
}
