package registry

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
)

var (
	ErrWebUserInvalid       = errors.New("registry: invalid user name or session selection")
	ErrWebUserConflict      = errors.New("registry: account changed or name already in use")
	ErrWebUserProtected     = errors.New("registry: cannot modify this account")
	ErrWebThemeInvalid      = errors.New("registry: invalid web theme")
	ErrWebInvitationInvalid = errors.New("registry: invitation invalid or expired")
)

// Administrators inherit every grant. Browser control always includes viewing.
type WebPermissions struct {
	IsAdmin           bool `json:"is_admin"`
	AllSessions       bool `json:"all_sessions"`
	CanCreateSessions bool `json:"can_create_sessions"`
	CanUseVoice       bool `json:"can_use_voice"`
	CanBindTelegram   bool `json:"can_bind_telegram"`
	CanViewBrowser    bool `json:"can_view_browser"`
	CanControlBrowser bool `json:"can_control_browser"`
}

func (p *WebPermissions) normalize() {
	if p.IsAdmin {
		p.AllSessions, p.CanCreateSessions, p.CanUseVoice, p.CanBindTelegram = true, true, true, true
		p.CanControlBrowser = true
	}
	if p.CanControlBrowser {
		p.CanViewBrowser = true
	}
}

// WebAccess is resolved from the signed-in browser, never from a browser
// request body. Only the admin user editor needs to receive the actual list.
type WebAccess struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	WebPermissions
	WebUserTheme
	browserID uuid.UUID
	sessions  map[string]bool
}

// WebUserTheme belongs to the signed-in user, independent of the sessions
// and permissions managed by an administrator.
type WebUserTheme struct {
	Theme         string `json:"theme"`
	ThemeRevision int64  `json:"theme_revision"`
}

func (s *Store) SetWebUserTheme(ctx context.Context, access WebAccess, theme string) (WebUserTheme, error) {
	switch theme {
	case "dark", "light", "system":
	default:
		return WebUserTheme{}, ErrWebThemeInvalid
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return WebUserTheme{}, err
	}
	defer tx.Rollback(ctx)
	if err := access.checkBrowser(ctx, tx); err != nil {
		return WebUserTheme{}, err
	}
	var saved WebUserTheme
	err = tx.QueryRow(ctx, `UPDATE admin_users SET theme=$2,theme_revision=theme_revision+1
 WHERE user_id=$1 RETURNING theme,theme_revision`, access.ID, theme).Scan(&saved.Theme, &saved.ThemeRevision)
	if err != nil {
		return WebUserTheme{}, err
	}
	return saved, tx.Commit(ctx)
}

func (a WebAccess) AllowsSession(id string) bool {
	return a.AllSessions || a.sessions[id]
}

const webSessionIDsSQL = `CASE WHEN u.is_admin OR u.all_sessions THEN '[]' ELSE
 (SELECT json_group_array(g.session_id) FROM web_user_sessions g
 JOIN sessions s ON s.session_id=g.session_id AND NOT s.archived WHERE g.user_id=u.user_id) END`

type WebUserSettings struct {
	Name string `json:"name"`
	WebPermissions
	SessionIDs []string `json:"session_ids"`
	Disabled   bool     `json:"disabled"`
	Revision   int64    `json:"revision"`
}

type WebUser struct {
	ID int64 `json:"id"`
	WebUserSettings
	Enrolled        bool       `json:"enrolled"`
	InviteExpiresAt *time.Time `json:"invite_expires_at,omitempty"`
}

// WebInvitation is returned only once to the inviting administrator.
type WebInvitation struct {
	UserID    int64     `json:"user_id"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (s *Store) WebUsers(ctx context.Context) ([]WebUser, error) {
	rows, err := s.pool.Query(ctx, `SELECT u.user_id,u.name,u.is_admin,u.all_sessions,u.can_create_sessions,u.can_use_voice,u.can_bind_telegram,
 u.can_view_browser,u.can_control_browser,NOT u.enabled,u.revision,u.invite_expires_at,
 EXISTS(SELECT 1 FROM admin_credentials c WHERE c.user_handle=u.user_handle AND c.kind='passkey' AND c.revoked_at IS NULL),
 `+webSessionIDsSQL+` FROM admin_users u ORDER BY u.user_id=1 DESC,u.name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	users := []WebUser{}
	for rows.Next() {
		var u WebUser
		var ids []byte
		if err := rows.Scan(&u.ID, &u.Name, &u.IsAdmin, &u.AllSessions, &u.CanCreateSessions, &u.CanUseVoice, &u.CanBindTelegram,
			&u.CanViewBrowser, &u.CanControlBrowser, &u.Disabled, &u.Revision, &u.InviteExpiresAt, &u.Enrolled, &ids); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(ids, &u.SessionIDs); err != nil {
			return nil, err
		}
		u.normalize()
		users = append(users, u)
	}
	return users, rows.Err()
}

func validateWebUser(ctx context.Context, tx *dbTx, id int64, input *WebUserSettings) error {
	name, valid := normalizeAdminUsername(input.Name)
	if !valid || strings.ContainsAny(name, "<>") {
		return ErrWebUserInvalid
	}
	input.Name = name
	input.normalize()
	if input.AllSessions {
		input.SessionIDs = nil
	}
	var taken bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM admin_users WHERE name=$1 AND user_id<>$2)`, name, id).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return ErrWebUserConflict
	}
	return nil
}

// Replace the whole list atomically. Invalid, stale and duplicate selections
// fail the write instead of silently turning into broader permissions.
func replaceWebGrants(ctx context.Context, tx *dbTx, id int64, ids []string) error {
	if _, err := tx.Exec(ctx, `DELETE FROM web_user_sessions WHERE user_id=$1`, id); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}
	selected, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	result, err := tx.Exec(ctx, `INSERT INTO web_user_sessions(user_id,session_id)
 SELECT $1,session_id FROM sessions WHERE NOT archived AND session_id IN (SELECT value FROM json_each($2))`, id, string(selected))
	if err != nil {
		return err
	}
	if result.RowsAffected() != int64(len(ids)) {
		return ErrWebUserInvalid
	}
	return nil
}

func (s *Store) CreateWebUser(ctx context.Context, token string, input WebUserSettings) (WebInvitation, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return WebInvitation{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = authorizeWebAdminWrite(ctx, tx, token); err != nil {
		return WebInvitation{}, err
	}
	if input.Disabled || input.Revision != 0 {
		return WebInvitation{}, ErrWebUserInvalid
	}
	if err = validateWebUser(ctx, tx, 0, &input); err != nil {
		return WebInvitation{}, err
	}
	handle := make([]byte, 32)
	if _, err = rand.Read(handle); err != nil {
		return WebInvitation{}, err
	}
	var id int64
	err = tx.QueryRow(ctx, `INSERT INTO admin_users(user_handle,name,is_admin,all_sessions,can_create_sessions,can_use_voice,can_bind_telegram,can_view_browser,can_control_browser)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) RETURNING user_id`, handle, input.Name, input.IsAdmin, input.AllSessions, input.CanCreateSessions,
		input.CanUseVoice, input.CanBindTelegram, input.CanViewBrowser, input.CanControlBrowser).Scan(&id)
	if err != nil {
		return WebInvitation{}, err
	}
	if err = replaceWebGrants(ctx, tx, id, input.SessionIDs); err != nil {
		return WebInvitation{}, err
	}
	invitation, err := issueWebInvitation(ctx, tx, id)
	if err != nil {
		return WebInvitation{}, err
	}
	return invitation, tx.Commit(ctx)
}

func (s *Store) UpdateWebUser(ctx context.Context, token string, id int64, input WebUserSettings) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	actor, err := authorizeWebAdminWrite(ctx, tx, token)
	if err != nil {
		return err
	}
	var handle []byte
	var wasAdmin bool
	err = tx.QueryRow(ctx, `SELECT user_handle,is_admin FROM admin_users WHERE user_id=$1 AND revision=$2`, id, input.Revision).Scan(&handle, &wasAdmin)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrWebUserConflict
	}
	if err != nil {
		return err
	}
	if id <= 1 || bytes.Equal(handle, actor) {
		return ErrWebUserProtected
	}
	if err = validateWebUser(ctx, tx, id, &input); err != nil {
		return err
	}
	// A pending link cannot silently acquire new privileges. An administrator
	// can issue a fresh invitation after reviewing the updated account.
	_, err = tx.Exec(ctx, `UPDATE admin_users SET name=$2,is_admin=$3,all_sessions=$4,can_create_sessions=$5,can_use_voice=$6,can_bind_telegram=$7,
 can_view_browser=$8,can_control_browser=$9,enabled=$10,revision=revision+1,invite_hash=NULL,invite_expires_at=NULL WHERE user_id=$1`,
		id, input.Name, input.IsAdmin, input.AllSessions, input.CanCreateSessions, input.CanUseVoice, input.CanBindTelegram,
		input.CanViewBrowser, input.CanControlBrowser, !input.Disabled)
	if err != nil {
		return err
	}
	if err = replaceWebGrants(ctx, tx, id, input.SessionIDs); err != nil {
		return err
	}
	if wasAdmin && !input.IsAdmin {
		if err = revokeAdminPasswordCredential(ctx, tx, handle); err != nil {
			return err
		}
	}
	// Revoke even expired browser sessions. Draft recovery, pending push
	// deliveries and in-flight workspace requests must not survive a change.
	if _, err = tx.Exec(ctx, `UPDATE admin_sessions SET revoked_at=`+sqliteNow+` WHERE revoked_at IS NULL AND credential_id IN
 (SELECT credential_id FROM admin_credentials WHERE user_handle=$1)`, handle); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM webpush_subscriptions WHERE credential_id IN
 (SELECT credential_id FROM admin_credentials WHERE user_handle=$1)`, handle); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE admin_drafts SET ciphertext=NULL,deleted=1 WHERE user_handle=$1`, handle); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE commands SET web_user_id=NULL WHERE web_user_id=$1`, id); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	s.notifyWebAccessChanges()
	s.notifySessionActivity()
	return nil
}

func (s *Store) RenewWebInvitation(ctx context.Context, token string, id, revision int64) (WebInvitation, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return WebInvitation{}, err
	}
	defer tx.Rollback(ctx)
	if _, err = authorizeWebAdminWrite(ctx, tx, token); err != nil {
		return WebInvitation{}, err
	}
	// A second administrator may have changed the role, name or grants
	// after this one opened the list. Only issue the link they reviewed.
	var current int64
	if err = tx.QueryRow(ctx, `SELECT revision FROM admin_users WHERE user_id=$1`, id).Scan(&current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return WebInvitation{}, ErrWebUserProtected
		}
		return WebInvitation{}, err
	}
	if revision != current {
		return WebInvitation{}, ErrWebUserConflict
	}
	invitation, err := issueWebInvitation(ctx, tx, id)
	if err != nil {
		return WebInvitation{}, err
	}
	return invitation, tx.Commit(ctx)
}

const pendingWebUserSQL = `user_id>1 AND enabled AND NOT EXISTS (
 SELECT 1 FROM admin_credentials c WHERE c.user_handle=admin_users.user_handle)`

func issueWebInvitation(ctx context.Context, tx *dbTx, id int64) (WebInvitation, error) {
	token, err := randomSecret(32)
	if err != nil {
		return WebInvitation{}, err
	}
	inv := WebInvitation{UserID: id, Token: token, ExpiresAt: time.Now().UTC().Add(time.Hour)}
	result, err := tx.Exec(ctx, `UPDATE admin_users SET invite_hash=$1,invite_expires_at=$2,revision=revision+1
 WHERE user_id=$3 AND `+pendingWebUserSQL, hashSecret(token), inv.ExpiresAt, id)
	if err != nil {
		return WebInvitation{}, err
	}
	if result.RowsAffected() != 1 {
		return WebInvitation{}, ErrWebUserProtected
	}
	return inv, nil
}

func (s *Store) WebInvitationAccount(ctx context.Context, token string) ([]byte, string, error) {
	var handle []byte
	var name string
	err := s.pool.QueryRow(ctx, `SELECT user_handle,name FROM admin_users WHERE invite_hash=$1 AND invite_expires_at>`+sqliteNow+` AND `+pendingWebUserSQL, hashSecret(token)).Scan(&handle, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", ErrWebInvitationInvalid
	}
	return handle, name, err
}

func (s *Store) CompleteWebInvitation(ctx context.Context, id uuid.UUID, binding, token string, credential AdminCredential) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	result, err := tx.Exec(ctx, `UPDATE admin_users SET invite_hash=NULL,invite_expires_at=NULL,revision=revision+1
 WHERE user_handle=$1 AND invite_hash=$2 AND invite_expires_at>`+sqliteNow+` AND `+pendingWebUserSQL+`
 AND user_handle=(SELECT user_handle FROM admin_challenges WHERE challenge_id=$3)`, credential.UserHandle, hashSecret(token), id)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return ErrWebInvitationInvalid
	}
	if err = claimAdminCeremony(ctx, tx, id, "registration", binding); err != nil {
		return err
	}
	if err = insertAdminCredential(ctx, tx, credential); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// WebAccessChanges wakes active relay connections on account changes or logout, without
// a database lookup for each streaming token. Subscribe before validation.
func (s *Store) WebAccessChanges() <-chan struct{} {
	s.accessMu.Lock()
	defer s.accessMu.Unlock()
	if s.accessChanged == nil {
		s.accessChanged = make(chan struct{})
	}
	return s.accessChanged
}

// Wake readers only after the new access state has committed.
func (s *Store) notifyWebAccessChanges() {
	s.accessMu.Lock()
	defer s.accessMu.Unlock()
	if s.accessChanged != nil {
		close(s.accessChanged)
		s.accessChanged = nil
	}
}

// Recheck the browser in the same transaction as a privileged write. Changing
// an account revokes all its browser tokens, even if it is later re-enabled.
func (a WebAccess) checkBrowser(ctx context.Context, tx *dbTx) error {
	var valid bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM admin_sessions a JOIN admin_credentials c ON c.credential_id=a.credential_id
 JOIN admin_users u ON u.user_handle=c.user_handle WHERE a.session_id=$1 AND u.user_id=$2 AND u.enabled
 AND a.revoked_at IS NULL AND c.revoked_at IS NULL AND a.expires_at>`+sqliteNow+`)`, a.browserID, a.ID).Scan(&valid)
	if err != nil {
		return err
	}
	if !valid {
		return ErrAdminSessionInvalid
	}
	return nil
}
