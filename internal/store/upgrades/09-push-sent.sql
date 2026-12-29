-- v9 -> v10: which articles were pushed to each user, so their
-- notifications can be dismissed once read elsewhere
CREATE TABLE push_sent (
	user_id BIGINT NOT NULL REFERENCES users (id) ON DELETE CASCADE,
	item_id BIGINT NOT NULL REFERENCES items (id) ON DELETE CASCADE,
	sent_at BIGINT NOT NULL,
	PRIMARY KEY (user_id, item_id)
);
