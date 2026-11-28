-- ---- accounts ----

-- name: UpsertFlickrAccount :exec
INSERT INTO flickr_accounts (user_id, nsid, username, token, token_secret)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(user_id) DO UPDATE SET nsid = excluded.nsid, username = excluded.username,
    token = excluded.token, token_secret = excluded.token_secret,
    created_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now');

-- name: GetFlickrAccount :one
SELECT * FROM flickr_accounts WHERE user_id = ?;

-- name: DeleteFlickrAccount :exec
DELETE FROM flickr_accounts WHERE user_id = ?;

-- ---- runs ----

-- name: CreateFlickrRun :one
INSERT INTO flickr_runs (id, folder_id, user_id, nsid, photoset_id, album_title, album_desc, options)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- Adds the folder's (not trashed) images among image_ids to a run. Videos are
-- skipped: Flickr export only sends photos.
-- name: AddFlickrRunImages :exec
INSERT OR IGNORE INTO flickr_run_images (run_id, image_id, seq, status, error)
SELECT sqlc.arg(run_id), id, seq,
       CASE WHEN mime_type LIKE 'video/%' THEN 'skipped' ELSE 'pending' END,
       CASE WHEN mime_type LIKE 'video/%' THEN 'video' ELSE NULL END
FROM images
WHERE folder_id = sqlc.arg(folder_id) AND deleted_at IS NULL AND id IN (sqlc.slice(image_ids));

-- Runs of folders that still exist.
-- name: GetFlickrRun :one
SELECT r.* FROM flickr_runs r
JOIN folders f ON f.id = r.folder_id
WHERE r.id = ? AND f.deleted_at IS NULL;

-- name: ListFolderFlickrRuns :many
SELECT * FROM flickr_runs
WHERE folder_id = ? AND user_id = ?
ORDER BY created_at DESC, id
LIMIT 5;

-- name: CountFlickrRunImages :many
SELECT status, COUNT(*) AS n FROM flickr_run_images WHERE run_id = ? GROUP BY status;

-- name: ListFlickrRunFailures :many
SELECT ri.image_id, ri.error, COALESCE(i.export_name, i.original_filename) AS name
FROM flickr_run_images ri
JOIN images i ON i.id = ri.image_id
WHERE ri.run_id = ? AND ri.status = 'failed'
ORDER BY ri.seq
LIMIT 200;

-- The next pending images of a run in upload order, trashed ones included
-- (the job skips them).
-- name: NextFlickrRunImages :many
SELECT i.* FROM flickr_run_images ri
JOIN images i ON i.id = ri.image_id
WHERE ri.run_id = sqlc.arg(run_id) AND ri.status = 'pending'
ORDER BY ri.seq
LIMIT sqlc.arg(n);

-- name: SetFlickrRunImageStatus :exec
UPDATE flickr_run_images SET status = ?, error = ? WHERE run_id = ? AND image_id = ?;

-- name: ResetFailedFlickrRunImages :execrows
UPDATE flickr_run_images SET status = 'pending', error = NULL WHERE run_id = ? AND status = 'failed';

-- name: ResetSentFlickrRunImages :execrows
UPDATE flickr_run_images SET status = 'pending', error = NULL WHERE run_id = ? AND status IN ('done', 'failed');

-- Finishes a run of the given generation (a cancelled or reopened run is left alone).
-- name: FinishFlickrRun :exec
UPDATE flickr_runs SET status = ?, error = ?, finished_at = ? WHERE id = ? AND gen = ? AND status = 'running';

-- Marks a pending run of the given generation as running, unless another run
-- of the same user is being sent or max_running runs are being sent overall
-- (runs of deleted folders do not count: their jobs stop).
-- A cancelled or finished run stays as it is.
-- name: StartFlickrRun :execrows
UPDATE flickr_runs SET status = 'running'
WHERE flickr_runs.id = sqlc.arg(id) AND flickr_runs.gen = sqlc.arg(gen) AND flickr_runs.status IN ('pending', 'running')
  AND NOT EXISTS (SELECT 1 FROM flickr_runs o JOIN folders f ON f.id = o.folder_id
                  WHERE o.user_id = flickr_runs.user_id AND o.status = 'running' AND o.id != flickr_runs.id
                    AND f.deleted_at IS NULL)
  AND (SELECT COUNT(*) FROM flickr_runs o JOIN folders f ON f.id = o.folder_id
       WHERE o.status = 'running' AND o.id != flickr_runs.id AND f.deleted_at IS NULL) < CAST(sqlc.arg(max_running) AS INTEGER);

-- Cancels a run that has not finished yet; its job stops after the current photo.
-- name: CancelFlickrRun :execrows
UPDATE flickr_runs SET status = 'cancelled', finished_at = ?, gen = gen + 1 WHERE id = ? AND status IN ('pending', 'running');

-- Puts a finished run back in the queue (retry, update on Flickr) and returns
-- the generation its new job must carry.
-- name: ReopenFlickrRun :one
UPDATE flickr_runs SET status = 'pending', error = NULL, finished_at = NULL, gen = gen + 1
WHERE id = ? AND status IN ('done', 'failed', 'cancelled')
RETURNING gen;

-- name: SetFlickrRunPhotoset :exec
UPDATE flickr_runs SET photoset_id = ? WHERE id = ?;

-- name: SetFlickrRunHEICRejected :exec
UPDATE flickr_runs SET heic_rejected = 1 WHERE id = ?;

-- ---- photos already on Flickr ----

-- name: GetFlickrPhoto :one
SELECT * FROM flickr_photos WHERE image_id = ? AND nsid = ?;

-- name: UpsertFlickrPhoto :exec
INSERT INTO flickr_photos (image_id, nsid, photo_id, meta_sha256)
VALUES (?, ?, ?, ?)
ON CONFLICT(image_id, nsid) DO UPDATE SET photo_id = excluded.photo_id, meta_sha256 = excluded.meta_sha256,
    uploaded_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now');

-- name: SetFlickrPhotoMeta :exec
UPDATE flickr_photos SET meta_sha256 = ? WHERE image_id = ? AND nsid = ?;

-- name: DeleteFlickrPhoto :exec
DELETE FROM flickr_photos WHERE image_id = ? AND nsid = ?;

-- name: ListFlickrPhotoImageIDs :many
SELECT image_id FROM flickr_photos WHERE nsid = sqlc.arg(nsid) AND image_id IN (sqlc.slice(image_ids));
