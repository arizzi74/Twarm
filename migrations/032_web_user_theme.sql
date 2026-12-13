-- Appearance follows the account across browsers. Its revision is independent
-- of the administrator's edit revision and never invalidates a sign-in.
ALTER TABLE admin_users ADD COLUMN theme TEXT NOT NULL DEFAULT 'system'
    CHECK (theme IN ('system', 'dark', 'light'));
ALTER TABLE admin_users ADD COLUMN theme_revision INTEGER NOT NULL DEFAULT 0;
