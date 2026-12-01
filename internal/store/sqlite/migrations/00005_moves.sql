-- +goose Up
-- A move's event is recorded at the object's new key, with the project it
-- left and its data as it was there (docs/decisions/project-move.md); every
-- other event leaves both empty.
ALTER TABLE events ADD COLUMN from_project TEXT NOT NULL DEFAULT '';
ALTER TABLE events ADD COLUMN from_data BLOB;

-- +goose Down
ALTER TABLE events DROP COLUMN from_data;
ALTER TABLE events DROP COLUMN from_project;
