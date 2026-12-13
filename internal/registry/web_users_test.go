package registry

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/iaia/telegramgw/internal/auth"
	"github.com/iaia/telegramgw/internal/protocol"
)

func testWebUser(t *testing.T, s *Store, owner string, input WebUserSettings) (string, WebAccess) {
	t.Helper()
	ctx := t.Context()
	inv, err := s.CreateWebUser(ctx, owner, input)
	if err != nil {
		t.Fatal(err)
	}
	handle, name, err := s.WebInvitationAccount(ctx, inv.Token)
	if err != nil || name != input.Name {
		t.Fatalf("resolve invited user: %v", err)
	}
	c := newAdminTestCeremony(t, s, ctx, handle)
	cred := adminLoginCredential([]byte(uuid.NewString()))
	cred.UserHandle = handle
	if err = s.CompleteWebInvitation(ctx, c.ID, c.Binding, inv.Token, cred); err != nil {
		t.Fatal(err)
	}
	login := adminLoginCeremony(t, s, "")
	token, err := s.CompleteAdminLogin(ctx, login.ID, login.Binding, cred)
	if err != nil {
		t.Fatal(err)
	}
	account, err := s.ValidateAdminSession(ctx, token)
	if err != nil || account.Access.ID != inv.UserID {
		t.Fatalf("resolve signed-in user: %v", err)
	}
	return token, account.Access
}

func webUserByID(t *testing.T, s *Store, id int64) WebUser {
	t.Helper()
	users, err := s.WebUsers(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range users {
		if u.ID == id {
			return u
		}
	}
	t.Fatalf("missing account %d", id)
	return WebUser{}
}

func TestWebUserThemeSurvivesRestartAndNewSignIn(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "theme.db")
	open := func() *Store {
		t.Helper()
		s, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Migrate(ctx); err != nil {
			s.Close()
			t.Fatal(err)
		}
		return s
	}
	s := open()
	owner, id := passwordTestAdmin(t, s)
	first, err := s.ValidateAdminSession(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	before := webUserByID(t, s, first.Access.ID)
	saved, err := s.SetWebUserTheme(ctx, first.Access, "dark")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RevokeAdminSession(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetWebUserTheme(ctx, first.Access, "light"); !errors.Is(err, ErrAdminSessionInvalid) {
		t.Fatalf("revoked session could update theme: %v", err)
	}
	s.Close()
	s = open()
	defer s.Close()
	next, err := s.CreateAdminSession(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	current, err := s.ValidateAdminSession(ctx, next)
	if err != nil || current.Access.WebUserTheme != saved || saved.Theme != "dark" {
		t.Fatalf("saved theme not restored: %+v %v", current.Access.WebUserTheme, err)
	}
	if after := webUserByID(t, s, first.Access.ID); after.Revision != before.Revision || after.WebPermissions != before.WebPermissions {
		t.Fatal("theme change modified administrative grants or revision")
	}
}

func TestWebUserInvitationsBindAccountAndExpire(t *testing.T) {
	s := integrationStore(t)
	ctx := t.Context()
	owner, _ := passwordTestAdmin(t, s)
	one, err := s.CreateWebUser(ctx, owner, WebUserSettings{Name: "Alice"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateWebUser(ctx, owner, WebUserSettings{Name: "  aLiCe "}); !errors.Is(err, ErrWebUserConflict) {
		t.Fatalf("reused name: %v", err)
	}
	if _, err := s.CreateWebUser(ctx, owner, WebUserSettings{Name: "Stale selection", SessionIDs: []string{uuid.NewString()}}); !errors.Is(err, ErrWebUserInvalid) {
		t.Fatalf("invalid session selection: %v", err)
	}
	users, err := s.WebUsers(ctx)
	if err != nil || len(users) != 2 || users[1].Enrolled || users[1].InviteExpiresAt == nil || users[1].WebPermissions != (WebPermissions{}) {
		t.Fatalf("default access or rollback: %+v %v", users, err)
	}
	encoded, _ := json.Marshal(users)
	var stored []byte
	if err := s.pool.QueryRow(ctx, `SELECT invite_hash FROM admin_users WHERE user_id=$1`, one.UserID).Scan(&stored); err != nil || !bytes.Equal(stored, hashSecret(one.Token)) || strings.Contains(string(encoded), one.Token) {
		t.Fatal("invitation exposed or stored incorrectly")
	}
	other, err := s.CreateWebUser(ctx, owner, WebUserSettings{Name: "Bob", WebPermissions: WebPermissions{IsAdmin: true}})
	if err != nil {
		t.Fatal(err)
	}
	handle, _, err := s.WebInvitationAccount(ctx, one.Token)
	if err != nil {
		t.Fatal(err)
	}
	c := newAdminTestCeremony(t, s, ctx, handle)
	cred := adminLoginCredential([]byte("alice-passkey"))
	cred.UserHandle = handle
	if err = s.CompleteWebInvitation(ctx, c.ID, c.Binding, other.Token, cred); !errors.Is(err, ErrWebInvitationInvalid) {
		t.Fatalf("cross-account registration: %v", err)
	}
	replacement, err := s.RenewWebInvitation(ctx, owner, one.UserID, users[1].Revision)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.RenewWebInvitation(ctx, owner, one.UserID, users[1].Revision); !errors.Is(err, ErrWebUserConflict) {
		t.Fatal("stale administrator replaced a newer invitation")
	}
	if err = s.CompleteWebInvitation(ctx, c.ID, c.Binding, one.Token, cred); !errors.Is(err, ErrWebInvitationInvalid) {
		t.Fatalf("old invitation accepted: %v", err)
	}
	if err = s.CompleteWebInvitation(ctx, c.ID, "bad-binding", replacement.Token, cred); !errors.Is(err, ErrAdminCeremonyInvalid) {
		t.Fatalf("bad ceremony: %v", err)
	}
	if err = s.CompleteWebInvitation(ctx, c.ID, c.Binding, replacement.Token, cred); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.WebInvitationAccount(ctx, replacement.Token); !errors.Is(err, ErrWebInvitationInvalid) {
		t.Fatal("invitation replayed")
	}
	if _, err = s.RenewWebInvitation(ctx, owner, one.UserID, webUserByID(t, s, one.UserID).Revision); !errors.Is(err, ErrWebUserProtected) {
		t.Fatal("issuer could take over enrolled account")
	}
	if _, err = s.pool.Exec(ctx, `UPDATE admin_users SET invite_expires_at=$2 WHERE user_id=$1`, other.UserID, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.WebInvitationAccount(ctx, other.Token); !errors.Is(err, ErrWebInvitationInvalid) {
		t.Fatal("expired invitation accepted")
	}
	if _, err = s.pool.Exec(ctx, `UPDATE admin_sessions SET created_at=$1 WHERE token_hash=$2`, time.Now().Add(-time.Hour), hashSecret(owner)); err != nil {
		t.Fatal(err)
	}
	if _, err = s.RenewWebInvitation(ctx, owner, other.UserID, webUserByID(t, s, other.UserID).Revision); !errors.Is(err, ErrAdminReauthenticationRequired) {
		t.Fatalf("stale login: %v", err)
	}
}

func TestWebUserAdministratorsHaveIndependentCredentials(t *testing.T) {
	s := integrationStore(t)
	ctx := t.Context()
	owner, ownerPasskey := passwordTestAdmin(t, s)
	second, access := testWebUser(t, s, owner, WebUserSettings{Name: "Operator", WebPermissions: WebPermissions{IsAdmin: true}})
	if !access.IsAdmin || !access.AllSessions || !access.CanBindTelegram || !access.CanUseVoice || !access.CanCreateSessions {
		t.Fatalf("administrator lacked access: %+v", access)
	}
	if _, err := s.CreateWebUser(ctx, second, WebUserSettings{Name: "Member"}); err != nil {
		t.Fatal("administrator cannot invite", err)
	}
	for _, id := range []int64{1, access.ID} {
		input := webUserByID(t, s, id).WebUserSettings
		input.Disabled = true
		if err := s.UpdateWebUser(ctx, second, id, input); !errors.Is(err, ErrWebUserProtected) {
			t.Fatalf("unprotected account %d: %v", id, err)
		}
	}
	if err := s.RevokeAdminCredential(ctx, ownerPasskey); err == nil {
		t.Fatal("last owner passkey removed")
	}
	secondKeys, err := s.UserPasskeys(ctx, access.ID)
	if err != nil || len(secondKeys) != 1 || bytes.Equal(ownerPasskey, secondKeys[0].ID) {
		t.Fatal("passkey inventory crossed accounts")
	}
	passwordTestEnable(t, s, owner)
	if err = s.SetAdminPassword(ctx, second, "operator", testAdminPassword); !errors.Is(err, ErrWebUserConflict) {
		t.Fatalf("duplicate login: %v", err)
	}
	if err = s.SetAdminPassword(ctx, second, "second", testAdminPassword); err != nil {
		t.Fatal(err)
	}
	passwordToken, err := s.LoginAdminPassword(ctx, "second", testAdminPassword, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if signed, err := s.ValidateAdminSession(ctx, passwordToken); err != nil || signed.Access.ID != access.ID {
		t.Fatalf("wrong password owner: %v", err)
	}
	primaryToken := passwordTestLogin(t, s, "")
	input := webUserByID(t, s, access.ID).WebUserSettings
	input.WebPermissions = WebPermissions{}
	if err = s.UpdateWebUser(ctx, owner, access.ID, input); err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{second, passwordToken} {
		if _, err = s.ValidateAdminSession(ctx, token); !errors.Is(err, ErrAdminSessionInvalid) {
			t.Fatal("old admin session still valid")
		}
	}
	if _, err = s.ValidateAdminSession(ctx, primaryToken); err != nil {
		t.Fatal("owner lost password session", err)
	}
	if settings, err := s.UserPasswordSettings(ctx, access.ID); err != nil || settings.Enabled {
		t.Fatalf("demoted admin retained password: %+v %v", settings, err)
	}
	login := adminLoginCeremony(t, s, "")
	regular, err := s.CompleteAdminLogin(ctx, login.ID, login.Binding, adminLoginCredential(secondKeys[0].ID))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateWebUser(ctx, regular, WebUserSettings{Name: "forbidden"}); !errors.Is(err, ErrAdminCredentialGone) {
		t.Fatalf("regular account managed users: %v", err)
	}
	if err = s.SetAdminPassword(ctx, regular, "admin", testAdminPassword); !errors.Is(err, ErrAdminCredentialGone) {
		t.Fatal("regular account changed password settings")
	}
}

func TestWebUserCreationOwnershipAndRevocation(t *testing.T) {
	env, target := webUICreationTestEnv(t)
	ctx, s := t.Context(), env.store
	owner, _ := passwordTestAdmin(t, s)
	input := WebUserSettings{Name: "Creator", WebPermissions: WebPermissions{CanCreateSessions: true}}
	token, creator := testWebUser(t, s, owner, input)
	input.Name = "Peer"
	_, peer := testWebUser(t, s, owner, input)
	before := webUserByID(t, s, creator.ID)
	if creator.AllowsSession(uuid.NewString()) {
		t.Fatal("creator has unassigned sessions")
	}
	target.Requester = creator
	queued, err := s.QueueWebUISessionCreation(ctx, target, "Shared", "~/CODEX/Shared")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.WebUICreationFor(ctx, peer, env.worker, target.RequestID, protocol.NewSession); !errors.Is(err, ErrWebUICreationNotFound) {
		t.Fatalf("peer read pending request: %v", err)
	}
	target.Requester = peer
	if _, err = s.QueueWebUISessionCreation(ctx, target, "Shared", "~/CODEX/Shared"); err == nil {
		t.Fatal("peer replayed another user's request")
	}
	created := protocol.Session{ID: uuid.NewString(), WorkerID: env.worker.String(), RuntimeID: env.runtime.String(), ThreadID: "new-thread", Name: "Shared", CWD: "/home/test/CODEX/Shared", State: "idle", Loaded: true, UpdatedAt: time.Now().UTC()}
	raw, _ := json.Marshal(protocol.Result{CommandID: queued.CommandID, State: "completed", Session: &created})
	if err = s.IngestEvent(ctx, env.worker, env.connection, protocol.Event{ID: uuid.NewString(), Seq: 1, WorkerID: created.WorkerID, RuntimeID: created.RuntimeID, RuntimeGeneration: 1, Kind: "command_completed", OccurredAt: time.Now().UTC(), Data: raw}); err != nil {
		t.Fatal(err)
	}
	account, err := s.ValidateAdminSession(ctx, token)
	if err != nil || !account.Access.AllowsSession(created.ID) || len(webUserByID(t, s, peer.ID).SessionIDs) != 0 {
		t.Fatalf("incorrect grant: %+v %v", account.Access, err)
	}
	if err = s.UpdateWebUser(ctx, owner, creator.ID, before.WebUserSettings); !errors.Is(err, ErrWebUserConflict) {
		t.Fatal("stale editor overwrote new grant")
	}
	if result, err := s.WebUICreationFor(ctx, account.Access, env.worker, target.RequestID, protocol.NewSession); err != nil || result.Session == nil || result.Session.ID != created.ID {
		t.Fatalf("creator cannot read result: %+v %v", result, err)
	}
	after := webUserByID(t, s, creator.ID)
	after.SessionIDs = nil
	changed := s.WebAccessChanges()
	if err = s.UpdateWebUser(ctx, owner, creator.ID, after.WebUserSettings); err != nil {
		t.Fatal(err)
	}
	select {
	case <-changed:
	default:
		t.Fatal("open socket was not notified")
	}
	if _, err = s.WebUICreationFor(ctx, account.Access, env.worker, target.RequestID, protocol.NewSession); !errors.Is(err, ErrWebUICreationNotFound) {
		t.Fatal("old command result visible after access change")
	}
	target.RequestID, target.Requester = uuid.New(), creator
	if _, err = s.QueueWebUIWorkspace(ctx, target, protocol.WorkspaceRequest{Path: "~/CODEX"}); !errors.Is(err, ErrAdminSessionInvalid) {
		t.Fatalf("revoked account could still browse: %v", err)
	}
}

func TestWebUserPushScopedAtEnqueueAndClaim(t *testing.T) {
	e := newEventTestEnv(t)
	s, ctx := e.store, t.Context()
	webPushIngest(t, e, e.discovery(t))
	owner, _ := passwordTestAdmin(t, s)
	visible, allowed := testWebUser(t, s, owner, WebUserSettings{Name: "Shared", SessionIDs: []string{e.session.String()}})
	all, _ := testWebUser(t, s, owner, WebUserSettings{Name: "Everything", WebPermissions: WebPermissions{AllSessions: true}})
	hidden, _ := testWebUser(t, s, owner, WebUserSettings{Name: "Private"})
	webPushTestRegister(t, s, visible)
	shared := webPushTestRegister(t, s, all)
	webPushTestRegister(t, s, hidden)
	webPushIngest(t, e, webPushTerminal(t, e, 2, "turn_completed", "one"))
	if n := webPushCount(t, s, "webpush_deliveries"); n != 2 {
		t.Fatalf("delivery count %d", n)
	}
	if _, err := s.pool.Exec(ctx, `DELETE FROM web_user_sessions WHERE user_id=$1`, allowed.ID); err != nil {
		t.Fatal(err)
	}
	deliveries, err := s.ClaimWebPushDeliveries(ctx, 10)
	if err != nil || len(deliveries) != 1 || deliveries[0].Subscription.ID != shared.ID {
		t.Fatalf("notification scope: %v (%d claims)", err, len(deliveries))
	}
}

func TestWebUserMigrationKeepsCurrentAdminAndTrustedDevices(t *testing.T) {
	ctx := t.Context()
	s, tx := legacyAdminStore(t, 30)
	handle := []byte("original-administrator-user-handle")
	device, browser := uuid.New(), uuid.New()
	expires := time.Now().UTC().Add(11 * 24 * time.Hour)
	trusted, password := "existing-passkey-device", "existing-password-device"
	passwordHash, err := auth.HashPassword("original secret phrase")
	if err != nil {
		t.Fatal(err)
	}
	insert := func(query string, args ...any) {
		t.Helper()
		if _, err := tx.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	insert(`INSERT INTO admin_users(user_id,user_handle) VALUES(1,$1)`, handle)
	insert(`INSERT INTO admin_credentials(credential_id,user_handle,public_key,credential_json,kind) VALUES
		($1,$2,$1,'{"authenticator":{"signCount":1}}','passkey'),($3,$2,$3,'{}','password')`, []byte("first-passkey"), handle, []byte("password-credential"))
	insert(`INSERT INTO admin_password_login(login_id,username,password_hash,credential_id) VALUES(1,'owner',$1,$2)`, passwordHash, []byte("password-credential"))
	insert(`INSERT INTO admin_sessions(session_id,device_id,credential_id,token_hash,expires_at,trusted_device,device_name)
		VALUES($1,$2,$3,$4,$5,1,'My iPhone')`, browser, device, []byte("first-passkey"), hashSecret(trusted), expires)
	insert(`INSERT INTO admin_sessions(session_id,device_id,credential_id,token_hash,expires_at)
		VALUES($1,$1,$2,$3,$4)`, uuid.New(), []byte("password-credential"), hashSecret(password), time.Now().Add(time.Hour))
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.CheckMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	fresh, err := s.LoginAdminPassword(ctx, "owner", "original secret phrase", "", "Safari")
	if err != nil {
		t.Fatal("password login after upgrade", err)
	}
	for _, token := range []string{trusted, password, fresh} {
		c, err := s.ValidateAdminSession(ctx, token)
		a := c.Access
		if err != nil || !bytes.Equal(c.UserHandle, handle) || a.ID != 1 || a.Name != "admin" || !a.IsAdmin || !a.AllSessions || !a.CanCreateSessions || !a.CanUseVoice || !a.CanBindTelegram {
			t.Fatalf("admin access changed during upgrade: %+v %v", a, err)
		}
		if a.Theme != "system" || a.ThemeRevision != 0 {
			t.Fatalf("existing user has unexpected theme after upgrade: %+v", a.WebUserTheme)
		}
	}
	info, err := s.AdminSessionInfo(ctx, trusted)
	if err != nil || !info.TrustedDevice || info.DeviceID != device || info.ID != browser || !info.ExpiresAt.Equal(expires) || info.DeviceName != "My iPhone" {
		t.Fatalf("trusted login changed during upgrade: %+v %v", info, err)
	}
	if _, err = s.CreateWebUser(ctx, trusted, WebUserSettings{Name: "Second account"}); err != nil {
		t.Fatal("upgraded owner could not invite", err)
	}
}
