-- Existing regular accounts must opt in through an administrator. As with
-- the other grants, administrators inherit both permissions at read time.
ALTER TABLE admin_users ADD COLUMN can_view_browser INTEGER NOT NULL DEFAULT 0
    CHECK (can_view_browser IN (0,1));
ALTER TABLE admin_users ADD COLUMN can_control_browser INTEGER NOT NULL DEFAULT 0
    CHECK (can_control_browser IN (0,1) AND can_control_browser <= can_view_browser);

-- This is the gateway's admission policy, independent of worker heartbeats.
ALTER TABLE workers ADD COLUMN browser_limit INTEGER NOT NULL DEFAULT 2
    CHECK (browser_limit BETWEEN 1 AND 8);
