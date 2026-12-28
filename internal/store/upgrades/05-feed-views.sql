-- v5 -> v6: Per-feed article layout, separately for the web and the apps
ALTER TABLE subscriptions ADD COLUMN view_web TEXT NOT NULL DEFAULT '';
ALTER TABLE subscriptions ADD COLUMN view_app TEXT NOT NULL DEFAULT '';
