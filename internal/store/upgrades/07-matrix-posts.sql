-- v7 -> v8: Matrix bot: which article each posted message is about
-- Lets reactions and buttons on a message act on its article.
CREATE TABLE matrix_posts (
	event_id   TEXT   PRIMARY KEY,
	room_id    TEXT   NOT NULL REFERENCES matrix_rooms (room_id) ON DELETE CASCADE,
	item_id    BIGINT NOT NULL REFERENCES items (id) ON DELETE CASCADE,
	created_at BIGINT NOT NULL
);
CREATE INDEX matrix_posts_room_idx ON matrix_posts (room_id);
