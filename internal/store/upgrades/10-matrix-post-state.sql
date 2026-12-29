-- v10 -> v11: Matrix posts keep their content (to edit them) and the
-- read/starred state they show
ALTER TABLE matrix_posts ADD COLUMN content TEXT;
ALTER TABLE matrix_posts ADD COLUMN shown_read BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE matrix_posts ADD COLUMN shown_starred BOOLEAN NOT NULL DEFAULT false;
