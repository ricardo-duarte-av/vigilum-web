-- v3 -> v4: Track when a feed's site icon was last looked up
ALTER TABLE feeds ADD COLUMN icon_checked_at BIGINT NOT NULL DEFAULT 0;
