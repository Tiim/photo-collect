-- +goose Up
-- Flickr export: each signed-in user can connect their own Flickr account and
-- send photos of a folder to an album there.

-- The connected account per user. token and token_secret are encrypted with a
-- key derived from SESSION_SECRET.
CREATE TABLE flickr_accounts (
    user_id      TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    nsid         TEXT NOT NULL,
    username     TEXT NOT NULL,
    token        TEXT NOT NULL,
    token_secret TEXT NOT NULL,
    created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

-- One click on "Send to Flickr". The selection is resolved when the run is created.
CREATE TABLE flickr_runs (
    id            TEXT PRIMARY KEY,
    folder_id     TEXT NOT NULL REFERENCES folders(id) ON DELETE CASCADE,
    user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    nsid          TEXT NOT NULL,
    photoset_id   TEXT,                  -- NULL until the new album is created
    album_title   TEXT NOT NULL,
    album_desc    TEXT NOT NULL DEFAULT '',
    options       TEXT NOT NULL,         -- JSON, see jobs.FlickrOptions
    heic_rejected INTEGER NOT NULL DEFAULT 0, -- Flickr refused a HEIC original: convert the rest straight away
    gen           INTEGER NOT NULL DEFAULT 0, -- bumped on cancel/reopen; jobs of an older generation stop
    status        TEXT NOT NULL DEFAULT 'pending'
                  CHECK (status IN ('pending', 'running', 'done', 'failed', 'cancelled')),
    error         TEXT,
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    finished_at   TEXT
);
CREATE INDEX flickr_runs_folder ON flickr_runs(folder_id, created_at);
CREATE INDEX flickr_runs_user ON flickr_runs(user_id, status);

CREATE TABLE flickr_run_images (
    run_id   TEXT    NOT NULL REFERENCES flickr_runs(id) ON DELETE CASCADE,
    image_id TEXT    NOT NULL REFERENCES images(id) ON DELETE CASCADE,
    seq      INTEGER NOT NULL,           -- upload order
    status   TEXT    NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'done', 'skipped', 'failed')),
    error    TEXT,
    PRIMARY KEY (run_id, image_id)
);
CREATE INDEX flickr_run_images_status ON flickr_run_images(run_id, status, seq);
CREATE INDEX flickr_run_images_image ON flickr_run_images(image_id);

-- Which of our images exist in which Flickr account: avoids uploading a photo
-- twice and lets metadata changes be pushed later.
CREATE TABLE flickr_photos (
    image_id    TEXT NOT NULL REFERENCES images(id) ON DELETE CASCADE,
    nsid        TEXT NOT NULL,
    photo_id    TEXT NOT NULL,
    meta_sha256 TEXT NOT NULL DEFAULT '', -- metadata last pushed
    uploaded_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    PRIMARY KEY (image_id, nsid)
);

-- +goose Down
DROP TABLE flickr_photos;
DROP TABLE flickr_run_images;
DROP TABLE flickr_runs;
DROP TABLE flickr_accounts;
