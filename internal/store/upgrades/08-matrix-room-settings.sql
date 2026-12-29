-- v8 -> v9: Matrix bot: room settings, chosen sources and muted feeds
-- digest_over: a batch with more articles than this becomes a digest
-- (0: always, -1: never). quiet: post as notices. reactions: the bot adds
-- reaction shortcuts under articles.
ALTER TABLE matrix_rooms ADD COLUMN digest_over INTEGER NOT NULL DEFAULT 15;
ALTER TABLE matrix_rooms ADD COLUMN quiet BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE matrix_rooms ADD COLUMN reactions BOOLEAN NOT NULL DEFAULT false;
-- When a room has any chosen feeds or folders, it gets only those.
CREATE TABLE matrix_room_feeds (
	room_id TEXT   NOT NULL REFERENCES matrix_rooms (room_id) ON DELETE CASCADE,
	feed_id BIGINT NOT NULL REFERENCES feeds (id) ON DELETE CASCADE,
	PRIMARY KEY (room_id, feed_id)
);
CREATE TABLE matrix_room_folders (
	room_id   TEXT   NOT NULL REFERENCES matrix_rooms (room_id) ON DELETE CASCADE,
	folder_id BIGINT NOT NULL REFERENCES folders (id) ON DELETE CASCADE,
	PRIMARY KEY (room_id, folder_id)
);
-- Feeds a room never gets.
CREATE TABLE matrix_mutes (
	room_id TEXT   NOT NULL REFERENCES matrix_rooms (room_id) ON DELETE CASCADE,
	feed_id BIGINT NOT NULL REFERENCES feeds (id) ON DELETE CASCADE,
	PRIMARY KEY (room_id, feed_id)
);
