-- v1 -> v2: Invites and email tokens
CREATE TABLE invites (
	-- SHA-256 of the invite code
	code_hash  BYTEA  PRIMARY KEY,
	created_by BIGINT REFERENCES users (id) ON DELETE SET NULL,
	-- optional: invite is only valid for this email
	email      TEXT   NOT NULL DEFAULT '',
	created_at BIGINT NOT NULL,
	expires_at BIGINT NOT NULL,
	used_by    BIGINT REFERENCES users (id) ON DELETE SET NULL,
	used_at    BIGINT
);

CREATE TABLE email_tokens (
	token_hash BYTEA  PRIMARY KEY,
	user_id    BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	-- 'verify' or 'reset'
	purpose    TEXT   NOT NULL,
	created_at BIGINT NOT NULL,
	expires_at BIGINT NOT NULL
);
CREATE INDEX email_tokens_user_idx ON email_tokens (user_id, purpose);
