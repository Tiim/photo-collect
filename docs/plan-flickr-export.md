# Exploration: export to Flickr

Status: **implemented** ([#25](https://github.com/Tiim/photo-collect/issues/25)). Decisions are listed at the end;
"Implementation notes" at the very end lists where the code differs from this design.

## Goal

From a folder, send photos to the signed-in user's Flickr account:

1. **New album from a filter**: "everything tagged `ceremony` with ≥ 4 stars → new Flickr album
   *Wedding – Ceremony*".
2. **Add to an existing album**: same selection sources, target is an album picked from the user's
   Flickr albums.
3. **Re-run = sync**: running the same export again only uploads photos that are not on Flickr yet
   (mirrors how "Save to folder" behaves today).

Selection sources are the ones the ZIP export already has (`prepareExport` in
`internal/http/exports.go`): selected images, the whole folder, or `matching=1` + the filter query.
Trashed images are never sent.

## Flickr API facts the design relies on

> Written from prior knowledge; flickr.com was not reachable from the environment this was written
> in. Items marked ⚠ must be checked against the current API docs before implementing.

- **Auth is OAuth 1.0a** (no OAuth 2): request token → `https://www.flickr.com/services/oauth/authorize?perms=write`
  → access token. The access token does not expire until the user revokes it. Every self-hosted
  instance needs its **own API key + secret** from the Flickr App Garden, with
  `$BASE_URL/flickr/callback` as callback.
- **Upload** is a signed multipart `POST https://up.flickr.com/services/upload/` with the file plus
  `title`, `description`, `tags`, `is_public`, `is_friend`, `is_family`, `safety_level`,
  `content_type`, `hidden`. The XML response carries the new `photoid`. (`async=1` returns a ticket
  instead; not needed here.)
- **Albums = photosets.** `flickr.photosets.create` **requires a primary photo**, so an album can
  only be created after its first photo is uploaded. `flickr.photosets.addPhoto` adds the rest
  (error "photo already in set" is harmless). `flickr.photosets.getList` lists the user's albums.
- **Dates**: Flickr reads "taken" from EXIF. Our corrected capture time (clock QR / manual time) is
  not in the original, so it must be pushed with `flickr.photos.setDates` (`date_taken`, wall-clock,
  no zone; matches how we store it).
- **Location**: Flickr can import GPS from EXIF depending on the *account's* import setting ⚠;
  `flickr.photos.geo.setLocation` / `geo.removeLocation` / `geo.setPerms` control it explicitly.
- **Limits** ⚠: ~3600 API calls/hour per key; free accounts hold max 1000 photos+videos (uploads
  past that fail); photo ≤ 200 MB, video size/length limits differ between free and Pro. HEIC
  support is unclear ⚠; if it is not accepted, we'd send a full-size JPEG derivative instead (see Q5).
- There is **no CORS** on the upload endpoint, and the consumer secret cannot go to the browser, so
  a browser-side upload (like "Save to folder") is not an option. Uploads run on the server.

## Options considered

| Option | Verdict |
|---|---|
| **A. Server-side via Flickr API, background job** | **Recommended.** Fits the existing job queue, survives closed tabs and restarts, one place to dedupe. |
| B. Upload from the browser | Not possible (no CORS, secret would leak). |
| C. ZIP + Flickr's own Uploadr | Already works today, but no albums, no corrected dates, no tags, no sync. |
| D. Generic "remote export" target (Flickr, Google Photos, Immich…) | Tempting, but design the second target when it exists. Keep the Flickr client behind a small interface so it can be extracted later. |

## Proposed design (option A)

### Configuration

| Variable | Default | Description |
|---|---|---|
| `FLICKR_API_KEY` / `FLICKR_API_SECRET` | – (feature off) | App Garden key. If unset, the Flickr UI is not shown at all. |
| `FLICKR_CONCURRENCY` | `1` | Uploads in flight per instance (respects the hourly call budget and keeps `WORKER_COUNT` workers free for derivatives). |

Callback: `$BASE_URL/flickr/callback` (derived, like `OIDC_REDIRECT_URL`).

### Accounts: per user

Every signed-in user can connect **their own** Flickr account (users have no roles, so an
instance-wide account would let every member post as one person). Stored per `users.id`:

```sql
CREATE TABLE flickr_accounts (
    user_id      TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
    nsid         TEXT NOT NULL,          -- Flickr user id
    username     TEXT NOT NULL,
    token        TEXT NOT NULL,
    token_secret TEXT NOT NULL,          -- see "Secrets at rest"
    created_at   TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);
```

The OAuth request-token secret lives in a signed short-lived cookie (same signer as the OIDC login
state), so nothing half-finished is written to the DB.

### Runs and per-photo state

```sql
-- One click on "Send to Flickr". The selection is resolved at click time (like ZIP "all matching").
CREATE TABLE flickr_runs (
    id            TEXT PRIMARY KEY,
    folder_id     TEXT NOT NULL REFERENCES folders(id) ON DELETE CASCADE,
    user_id       TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    nsid          TEXT NOT NULL,
    photoset_id   TEXT,                  -- NULL until created (new album) / set at start (existing)
    album_title   TEXT NOT NULL,
    album_desc    TEXT NOT NULL DEFAULT '',
    options       TEXT NOT NULL,         -- JSON: visibility, include tags/rating/corrected date
    status        TEXT NOT NULL DEFAULT 'pending'
                  CHECK (status IN ('pending','running','done','failed','cancelled')),
    error         TEXT,
    created_at    TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    finished_at   TEXT
);
CREATE TABLE flickr_run_images (
    run_id   TEXT NOT NULL REFERENCES flickr_runs(id) ON DELETE CASCADE,
    image_id TEXT NOT NULL REFERENCES images(id) ON DELETE CASCADE,
    status   TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','done','skipped','failed')),
    error    TEXT,
    PRIMARY KEY (run_id, image_id)
);

-- Which of our images exist in which Flickr account: the dedupe key for sync and "add to album".
CREATE TABLE flickr_photos (
    image_id    TEXT NOT NULL REFERENCES images(id) ON DELETE CASCADE,
    nsid        TEXT NOT NULL,
    photo_id    TEXT NOT NULL,
    meta_sha256 TEXT NOT NULL DEFAULT '',  -- metadata last pushed, for "Update on Flickr"
    uploaded_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    PRIMARY KEY (image_id, nsid)
);
```

`flickr_photos` is what makes "add to album" cheap: a photo that is already in the account is
**not re-uploaded**, only added to the target album (and to a second album, if exported twice).
If Flickr answers "photo not found" (deleted there), the row is dropped and the image re-uploaded.

### Job flow

New job type `flickr_export` with payload `{run_id}`. It processes the run in **slices** (e.g. 20
photos or 5 minutes, whichever first) and then re-enqueues itself, so a 2000-photo run never holds a
worker for hours or exceeds the 30 min lease. Per pending image:

1. Look up `flickr_photos(image_id, nsid)`. If missing: stream the original from storage into the
   upload request (no temp file), then **immediately** insert `flickr_photos`. Crash window between
   upload and insert = possible duplicate on Flickr; acceptable, documented.
2. If the run has no `photoset_id` yet: `photosets.create` with this photo as primary, store the id.
   Otherwise `photosets.addPhoto`.
3. Optional metadata calls: `setDates` (only if the corrected time differs from EXIF), geo (see
   privacy), tags are sent with the upload.
4. Mark the run image `done`; per-photo failures (too large, quota full, unsupported type) are
   `failed` with a message and do **not** fail the run. Auth errors (token revoked) fail the whole
   run permanently (`jobs.Permanent`). HTTP 429/5xx → retry via the queue's back-off.

Only one run per user runs at a time (later runs `jobs.Defer`), which keeps the album-creation step
race-free and the hourly budget predictable. Budget per photo: 1 upload + 1–3 API calls, so about
1000–1500 photos/hour per key in the worst case.

### Metadata mapping

| Photo Collect | Flickr | Default |
|---|---|---|
| Export name (`IMG_0001.jpg`) | title (without extension) | on |
| Tags | tags (multi-word tags quoted) | on |
| Rating | machine tag `photocollect:rating=4` | off |
| Uploader nickname | – | **never sent** (guests uploaded anonymously) |
| Corrected capture time | `photos.setDates` | on |
| GPS | Flickr location (from the original's EXIF) | **kept** |
| Folder name | album description default | – |

**Metadata sync (v1)**: an "Update on Flickr" action on a run (and implicitly every re-run) calls
`setTags` / `setDates` for photos already in the account whose tags, rating or corrected time
changed since the last push. `flickr_photos` stores a hash of the pushed metadata
(`meta_sha256`) so unchanged photos cost no API call. Tags added on Flickr by hand are overwritten
by `setTags`; this is documented in the dialog.

**Videos** are skipped in v1 (run image status `skipped`, counted in the dialog summary).

**HEIC**: the original is uploaded. Only if Flickr rejects it as an unsupported type, the job
converts it to a full-size JPEG (existing HEIC decoder, EXIF incl. GPS copied over) and retries
once; the run remembers the rejection so later HEIC photos in it are converted straight away.

### Privacy

This is the first feature that **publishes** guest photos to a third party, so the defaults are
conservative:

- Visibility defaults to **private** (`is_public=0, is_friend=0, is_family=0`), plus "hidden from
  public searches". Public/friends/family are explicit choices in the dialog.
- Location is **kept**: the original's EXIF GPS goes to Flickr and is set as the photo's location
  (`geo.setLocation` when the account doesn't import EXIF positions ⚠). Who sees it follows the
  photo's visibility and the account's geo privacy settings; the dialog says so.
- Share links already promise "ratings, tags and nicknames stay private"; Flickr export is a
  signed-in action by the account owner, so the dialog shows what will be included.
- Flickr's guidelines expect uploaders to own or have rights to the content ⚠; the README should
  mention this for operators.

### Secrets at rest

OAuth tokens give write access to the user's Flickr account. Options: store as-is (DB backups then
contain them, same as session hashes do today), or encrypt with a key derived from
`SESSION_SECRET` (HKDF + AES-GCM; rotating the secret then requires reconnecting Flickr).
Recommendation: encrypt; it is ~40 lines and backups leave the host.

### UI

- **Account**: a small "Flickr" entry in the header menu → `/flickr` page: connect / disconnect,
  shows the connected username. Disconnect deletes the token (and offers a link to revoke the app
  on Flickr).
- **Folder page**: next to *Download selected / all / all matching*, a **Send to Flickr…** button
  with the same three modes. It opens a dialog:
  - Album: *New album* (title, prefilled from the folder name + filter summary; description) or
    *Existing album* (dropdown from `photosets.getList`, loaded via htmx when the dialog opens).
  - Visibility (private default), include tags / rating / corrected date.
  - Summary: "142 photos, 37 already on Flickr (will only be added to the album), 3 videos skipped".
- **Run page** `/flickr/runs/{id}`: progress bar (htmx polling every few seconds), list of failed
  photos with reason, link to the album on Flickr, **Cancel** (stops after the current photo),
  **Retry failed**. The folder page lists the folder's recent runs.
- Not connected yet → the button leads to the connect flow and returns to the folder with the
  dialog reopened.

### Routes

```
GET  /flickr                         account page
POST /flickr/connect                 start OAuth (CSRF-protected), redirect to Flickr
GET  /flickr/callback                finish OAuth, store token
POST /flickr/disconnect
GET  /flickr/albums                  htmx fragment: album dropdown
GET  /folders/{id}/flickr            dialog (same selection params as export.zip, shows the summary)
POST /folders/{id}/flickr            create run + enqueue job → redirect to run page
GET  /flickr/runs/{id}               run page (+ htmx progress fragment)
POST /flickr/runs/{id}/cancel
POST /flickr/runs/{id}/retry
```

### Code layout

- `internal/flickr`: small hand-written client: OAuth 1.0a HMAC-SHA1 signing (or
  `github.com/dghubble/oauth1`), `Upload(ctx, io.Reader, name, size, opts)`, `CreatePhotoset`,
  `AddPhoto`, `ListPhotosets`, `SetDates`, `SetTags`, `SetLocation`, typed errors (`ErrAuth`,
  `ErrNotFound`, `ErrQuota`, `ErrRateLimited`). Base URLs injectable so tests run against
  `httptest.Server`. Existing Go Flickr libraries are old and thin; a ~300-line client is easier to
  test and has no extra dependencies.
- `internal/jobs`: `TypeFlickrExport` handler.
- `internal/http/flickr.go`: routes above; selection reuses `prepareExport`'s ID resolution
  (factor the "which IDs" part out of it).
- Migration `0011_flickr.sql`, queries in `internal/database/queries/flickr.sql`.
- i18n strings in both catalogs; README section + env vars.

### Tests

- Client: signature base string against Flickr's documented example ⚠, XML error parsing, upload
  multipart streams without buffering the whole file.
- Job: fake Flickr server; first photo creates the album, rest are added; already-uploaded photo is
  only added; "photo not found" triggers re-upload; revoked token fails the run; per-photo error
  doesn't; slices re-enqueue; restart mid-run resumes without duplicates.
- HTTP: feature hidden without key; selection modes match `export.zip`; CSRF on connect;
  another user cannot see or cancel someone else's run.

## Effort estimate

Roughly the size of the share-links feature: client + OAuth (1 PR), runs/job + run page (1 PR),
folder dialog + album picker + i18n + README (1 PR).

## Decisions (confirmed)

1. **Accounts**: per user.
2. **Videos**: skipped in v1.
3. **Location**: kept (EXIF GPS goes to Flickr).
4. **HEIC**: upload the original; convert to JPEG only if Flickr rejects it.
5. **Uploader nickname**: never sent.
6. **Metadata sync**: in v1 ("Update on Flickr").
7. **Default visibility**: private + hidden from search.
8. **Removing from Flickr**: not supported, export is add-only.

## Implementation notes

- Selection reuses `prepareExport`, so the modes behave exactly like the ZIP export. The dialog is a
  page (`GET|POST /folders/{id}/flickr`) that carries the selection; it posts to
  `POST /folders/{id}/flickr/runs`, which resolves the selection again.
- Runs have a generation counter (`flickr_runs.gen`). Cancel, *Retry failed* and *Update on Flickr*
  bump it, so a job of an older generation that is still in flight stops instead of sending in
  parallel. "One run per user" and `FLICKR_CONCURRENCY` are enforced in one `UPDATE` when a job
  starts.
- Temporary Flickr trouble (rate limit, 5xx, network) defers the job by 2 minutes without counting
  an attempt.
- The position is always set with `flickr.photos.geo.setLocation` when the photo has one, since
  whether Flickr imports EXIF GPS depends on the account.
- A HEIC photo converted to JPEG does not carry the original's EXIF; its capture time and position
  are set through the API instead.
- Checked against the Flickr docs (pasted in by hand; flickr.com is unreachable from the development
  environment): the OAuth endpoints, `perms=write`, the callback taken from `oauth_callback`, the
  `access_token` and `flickr.test.login` answers, the error codes of upload,
  `photosets.create`, `photosets.addPhoto`, `photos.setDates`, `photos.setTags` and
  `photos.geo.setLocation`, and the `photosets.getList` answer. The base string of Flickr's signing
  example is a test; its signature cannot be checked (the docs omit the consumer secret), so
  HMAC-SHA1 is tested against the RFC 5849 / Twitter example instead.
- HEIC: the upload API does not accept it, so HEIC/HEIF is always converted to JPEG before
  uploading (the "try first, convert on rejection" idea above was dropped).
- Rate limit: 3600 calls per hour **per key, across all users**. The client shares one token bucket
  (`FLICKR_CALLS_PER_HOUR`, default 3000, burst 20) for every call it makes.
- Error handling following the codes: upload 14 (server at capacity) is retried later;
  `photosets.create` 3 (no more albums) and `addPhoto` 10 (album full) stop the run with their own
  reason; `setDates` 5/6, `setTags` 2 and `geo.setLocation` 3–5/7 (no default location privacy)
  only skip that piece of metadata; `geo.setLocation` 6 is retried later.
- The upload answer is accepted both as `<rsp stat="ok"><photoid>…` and as a bare `<photoid>`.
- Free accounts: 1000 items, of which 50 non-public. Which error code Flickr returns for the
  non-public limit is not documented; it is shown as Flickr's own message.
