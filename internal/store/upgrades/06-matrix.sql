-- v6 -> v7: Matrix bot: one-time link codes, linked Matrix accounts and rooms
-- A code the bot gave a Matrix user, confirmed on the web (single use).
CREATE TABLE matrix_link_codes (
	code_hash   BYTEA  PRIMARY KEY,
	matrix_user TEXT   NOT NULL,
	room_id     TEXT   NOT NULL,
	expires_at  BIGINT NOT NULL
);

-- A Matrix account linked to a Vigilum account (one Vigilum account may
-- have several).
CREATE TABLE matrix_links (
	matrix_user TEXT   PRIMARY KEY,
	user_id     BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	created_at  BIGINT NOT NULL
);
CREATE INDEX matrix_links_user_idx ON matrix_links (user_id);

-- A room that receives a Vigilum user's new articles.
CREATE TABLE matrix_rooms (
	room_id     TEXT    PRIMARY KEY,
	user_id     BIGINT  NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	-- The linked Matrix account that set the room up (its owner in Matrix).
	matrix_user TEXT    NOT NULL REFERENCES matrix_links (matrix_user) ON DELETE CASCADE,
	created_at  BIGINT  NOT NULL,
	paused      BOOLEAN NOT NULL DEFAULT false
);
CREATE INDEX matrix_rooms_user_idx ON matrix_rooms (user_id);
