-- Keep the existing WebAuthn handle, credentials, device IDs and session
-- tokens intact. Account 1 is the original, permanent administrator.
ALTER TABLE admin_users RENAME TO original_admin;
CREATE TABLE admin_users (
    user_id INTEGER PRIMARY KEY,
    user_handle BLOB NOT NULL UNIQUE CHECK (length(user_handle) BETWEEN 16 AND 64),
    name TEXT NOT NULL COLLATE NOCASE UNIQUE CHECK (length(CAST(name AS BLOB)) BETWEEN 1 AND 64),
    is_admin INTEGER NOT NULL DEFAULT 0 CHECK (is_admin IN (0,1)),
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0,1)),
    all_sessions INTEGER NOT NULL DEFAULT 0 CHECK (all_sessions IN (0,1)),
    can_create_sessions INTEGER NOT NULL DEFAULT 0 CHECK (can_create_sessions IN (0,1)),
    can_use_voice INTEGER NOT NULL DEFAULT 0 CHECK (can_use_voice IN (0,1)),
    can_bind_telegram INTEGER NOT NULL DEFAULT 0 CHECK (can_bind_telegram IN (0,1)),
    invite_hash BLOB UNIQUE CHECK (length(invite_hash)=32),
    invite_expires_at TEXT,
    revision INTEGER NOT NULL DEFAULT 1,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f','now') || '000000Z'),
    CHECK (user_id<>1 OR (enabled AND is_admin AND invite_hash IS NULL)),
    CHECK ((invite_hash IS NULL) = (invite_expires_at IS NULL))
) STRICT;
INSERT INTO admin_users(user_id,user_handle,name,is_admin,created_at)
    SELECT user_id,user_handle,'admin',1,created_at FROM original_admin;
DROP TABLE original_admin;

CREATE TABLE web_user_sessions (
    user_id INTEGER NOT NULL REFERENCES admin_users(user_id) ON DELETE CASCADE,
    session_id TEXT NOT NULL REFERENCES sessions(session_id) ON DELETE CASCADE,
    PRIMARY KEY (user_id, session_id)
) STRICT;
CREATE INDEX web_user_sessions_session ON web_user_sessions(session_id);

-- Only Web UI requests have an account. Old requests remain admin-only.
ALTER TABLE commands ADD COLUMN web_user_id INTEGER REFERENCES admin_users(user_id);
CREATE INDEX commands_web_user ON commands(web_user_id) WHERE web_user_id IS NOT NULL;

-- An administrator's optional password belongs to their own passkey account.
ALTER TABLE admin_password_login RENAME TO original_password_login;
CREATE TABLE admin_password_login (
    login_id INTEGER PRIMARY KEY REFERENCES admin_users(user_id),
    username TEXT NOT NULL UNIQUE CHECK (length(CAST(username AS BLOB)) BETWEEN 1 AND 64),
    password_hash TEXT NOT NULL CHECK (length(password_hash) BETWEEN 1 AND 128),
    credential_id BLOB NOT NULL UNIQUE REFERENCES admin_credentials(credential_id),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%f','now') || '000000Z')
) STRICT;
INSERT INTO admin_password_login SELECT * FROM original_password_login;
DROP TABLE original_password_login;
