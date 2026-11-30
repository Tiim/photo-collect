package jobs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/tiim/photo-collect/internal/database"
	"github.com/tiim/photo-collect/internal/database/sqlc"
	"github.com/tiim/photo-collect/internal/flickr"
	"github.com/tiim/photo-collect/internal/images"
	"github.com/tiim/photo-collect/internal/secretbox"
	"github.com/tiim/photo-collect/internal/storage"
)

// TypeFlickrExport sends the pending photos of a Flickr run.
const TypeFlickrExport = "flickr_export"

// FlickrExportPayload names the run and the generation of the run the job
// belongs to: cancelling or reopening a run bumps its generation, so an
// older job still in flight stops instead of sending in parallel.
type FlickrExportPayload struct {
	RunID string `json:"run_id"`
	Gen   int64  `json:"gen"`
}

// Run statuses and the error codes stored for runs and their photos. Codes are
// translated in the UI; any other error text is shown as it is.
const (
	FlickrErrAuth        = "auth"        // run: token revoked or account disconnected
	FlickrErrVideo       = "video"       // photo: videos are not sent
	FlickrErrTrashed     = "trashed"     // photo: moved to the trash after the run started
	FlickrErrUnsupported = "unsupported" // photo: Flickr refused the file type
	FlickrErrQuota       = "quota"       // photo: upload limit of the account reached
	FlickrErrTooLarge    = "too_large"   // photo: file too large for Flickr
	FlickrErrAlbumFull   = "album_full"  // run: the album holds the maximum number of photos
	FlickrErrAlbumLimit  = "album_limit" // run: the account cannot create more albums
	FlickrErrUnreadable  = "unreadable"  // photo: original could not be read or converted
)

// Visibility choices for a run.
const (
	VisPrivate       = "private"
	VisFriends       = "friends"
	VisFamily        = "family"
	VisFriendsFamily = "friends_family"
	VisPublic        = "public"
)

// FlickrOptions are the choices made in the "Send to Flickr" dialog, stored
// with the run as JSON.
type FlickrOptions struct {
	Visibility string `json:"visibility"`
	Tags       bool   `json:"tags"`   // send the photo's tags
	Rating     bool   `json:"rating"` // add photocollect:rating=N
	Date       bool   `json:"date"`   // set the corrected capture time
}

// FlickrVisibility maps the stored choice to Flickr's flags. Everything that
// is not public stays out of public searches.
func (o FlickrOptions) FlickrVisibility() flickr.Visibility {
	v := flickr.Visibility{Hidden: true}
	switch o.Visibility {
	case VisPublic:
		v = flickr.Visibility{Public: true}
	case VisFriends:
		v.Friends = true
	case VisFamily:
		v.Family = true
	case VisFriendsFamily:
		v.Friends, v.Family = true, true
	}
	return v
}

// ValidVisibility reports whether v is one of the Vis* values.
func ValidVisibility(v string) bool {
	switch v {
	case VisPrivate, VisFriends, VisFamily, VisFriendsFamily, VisPublic:
		return true
	}
	return false
}

// RatingTagPrefix starts the machine tag that carries the star rating.
const RatingTagPrefix = "photocollect:rating="

// FlickrMeta is what a photo's Flickr copy should carry.
type FlickrMeta struct {
	Title    string
	Tags     []string
	SendTags bool // whether tags are managed by the export at all
	Date     time.Time
	HasDate  bool // a corrected capture time to set
	Hash     string
}

// BuildFlickrMeta computes the metadata of img for the run options. The
// uploader nickname is never sent.
func BuildFlickrMeta(img sqlc.Image, tags []string, o FlickrOptions) FlickrMeta {
	name := img.OriginalFilename
	if img.ExportName.Valid {
		name = img.ExportName.String
	}
	m := FlickrMeta{Title: strings.TrimSuffix(name, path.Ext(name))}
	if o.Tags {
		m.Tags = append(m.Tags, tags...)
		m.SendTags = true
	}
	if o.Rating && img.Rating.Valid {
		m.Tags = append(m.Tags, RatingTagPrefix+strconv.FormatInt(img.Rating.Int64, 10))
		m.SendTags = true
	}
	if o.Date && (img.ManualTime.Valid || img.TimeOffsetSeconds.Valid) {
		m.Date, m.HasDate = images.EffectiveTime(img.ManualTime, img.ExifTime, img.TimeOffsetSeconds)
	}
	h := sha256.New()
	fmt.Fprintf(h, "tags:%t:%s\n", m.SendTags, flickr.TagString(m.Tags))
	if m.HasDate {
		fmt.Fprintf(h, "date:%s\n", m.Date.Format(flickr.DateLayout))
	}
	m.Hash = hex.EncodeToString(h.Sum(nil))
	return m
}

// JPEGConverter turns an original into a JPEG (HEIC is not accepted by the upload API).
type JPEGConverter interface {
	ConvertToJPEG(ctx context.Context, original io.Reader, mime string) ([]byte, error)
}

// FlickrExporter runs TypeFlickrExport jobs.
type FlickrExporter struct {
	DB        *database.DB
	Store     storage.Store
	App       *flickr.App
	Tokens    *secretbox.Box
	Converter JPEGConverter
	Queue     *Queue
	Log       *slog.Logger
	// MaxRunning is how many runs may send at the same time (all users
	// together); one user's runs always go one after another. Default 1.
	MaxRunning int
	// A job handles at most SliceSize photos or SliceTime, then queues the
	// rest as a new job, so it never holds a worker for long.
	SliceSize int
	SliceTime time.Duration
}

// Register installs the handler on q.
func (f *FlickrExporter) Register(q *Queue) { q.Handle(TypeFlickrExport, f.export) }

// UserClient returns the Flickr client of a user's connected account.
// sql.ErrNoRows means no account is connected; secretbox.ErrUndecryptable that
// the stored token cannot be read any more (SESSION_SECRET changed).
func UserClient(ctx context.Context, q *sqlc.Queries, app *flickr.App, box *secretbox.Box, userID string) (*flickr.User, sqlc.FlickrAccount, error) {
	acc, err := q.GetFlickrAccount(ctx, userID)
	if err != nil {
		return nil, acc, err
	}
	tok, err := box.Open(acc.Token)
	if err != nil {
		return nil, acc, err
	}
	sec, err := box.Open(acc.TokenSecret)
	if err != nil {
		return nil, acc, err
	}
	return app.User(flickr.Token{Token: tok, Secret: sec}), acc, nil
}

// errRunFatal wraps an error that ends the whole run.
type errRunFatal struct{ code string }

func (e *errRunFatal) Error() string { return "flickr run failed: " + e.code }

func (f *FlickrExporter) export(ctx context.Context, raw json.RawMessage) error {
	var p FlickrExportPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return Permanent(err)
	}
	run, err := f.DB.Q.GetFlickrRun(ctx, p.RunID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // folder or run deleted
	}
	if err != nil {
		return err
	}
	if run.Gen != p.Gen || (run.Status != "pending" && run.Status != "running") {
		return nil // superseded, cancelled or finished
	}
	maxRunning := max(f.MaxRunning, 1)
	n, err := f.DB.Q.StartFlickrRun(ctx, sqlc.StartFlickrRunParams{ID: run.ID, Gen: run.Gen, MaxRunning: int64(maxRunning)})
	if err != nil {
		return err
	}
	if n == 0 {
		return Defer(30 * time.Second) // another run is sending
	}
	log := f.Log.With("run_id", run.ID, "folder_id", run.FolderID, "user_id", run.UserID)

	user, acc, err := UserClient(ctx, f.DB.Q, f.App, f.Tokens, run.UserID)
	if err != nil || acc.Nsid != run.Nsid {
		if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, secretbox.ErrUndecryptable) {
			return err
		}
		log.Warn("flickr run failed: account not connected", "err", err)
		return f.finish(ctx, run, "failed", FlickrErrAuth)
	}
	var opts FlickrOptions
	if err := json.Unmarshal([]byte(run.Options), &opts); err != nil {
		return f.finish(ctx, run, "failed", "invalid options")
	}

	sliceSize := f.SliceSize
	if sliceSize <= 0 {
		sliceSize = 20
	}
	sliceTime := f.SliceTime
	if sliceTime <= 0 {
		sliceTime = 5 * time.Minute
	}
	deadline := time.Now().Add(sliceTime)
	done := 0
	for done < sliceSize && time.Now().Before(deadline) {
		imgs, err := f.DB.Q.NextFlickrRunImages(ctx, sqlc.NextFlickrRunImagesParams{RunID: run.ID, N: 1})
		if err != nil {
			return err
		}
		if len(imgs) == 0 {
			log.Info("flickr run finished")
			return f.finish(ctx, run, "done", "")
		}
		// Stop between photos when the run was cancelled or superseded.
		cur, err := f.DB.Q.GetFlickrRun(ctx, run.ID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if cur.Gen != run.Gen || cur.Status != "running" {
			return nil
		}
		run = cur

		img := imgs[0]
		status, code, err := f.sendOne(ctx, user, &run, opts, img)
		var fatal *errRunFatal
		switch {
		case errors.As(err, &fatal):
			log.Warn("flickr run failed", "err", err)
			return f.finish(ctx, run, "failed", fatal.code)
		case err != nil && ctx.Err() != nil:
			return ctx.Err()
		case err != nil && flickr.Temporary(err):
			log.Warn("flickr temporarily unavailable, retrying later", "err", err)
			return Defer(2 * time.Minute)
		case err != nil:
			return err // database or storage trouble: retry via the queue
		}
		if status == "failed" {
			log.Warn("flickr photo failed", "image_id", img.ID, "reason", code)
		}
		if err := f.DB.Q.SetFlickrRunImageStatus(ctx, sqlc.SetFlickrRunImageStatusParams{
			Status: status, Error: sql.NullString{String: code, Valid: code != ""}, RunID: run.ID, ImageID: img.ID,
		}); err != nil {
			return err
		}
		done++
	}
	// More to do: continue in a fresh job so the worker is free for others.
	return f.Queue.Enqueue(ctx, f.DB.Q, TypeFlickrExport, FlickrExportPayload{RunID: run.ID, Gen: run.Gen})
}

func (f *FlickrExporter) finish(ctx context.Context, run sqlc.FlickrRun, status, code string) error {
	return f.DB.Q.FinishFlickrRun(ctx, sqlc.FinishFlickrRunParams{
		Status: status, Error: sql.NullString{String: code, Valid: code != ""},
		FinishedAt: sql.NullString{String: database.Time(time.Now()), Valid: true},
		ID:         run.ID, Gen: run.Gen,
	})
}

// sendOne makes sure img is on Flickr, in the run's album and carries the
// current metadata. It returns the photo's run status ("done", "skipped" or
// "failed") with an error code, or an error for problems that are not the
// photo's fault (auth, rate limit, database).
func (f *FlickrExporter) sendOne(ctx context.Context, user *flickr.User, run *sqlc.FlickrRun, opts FlickrOptions, img sqlc.Image) (status, code string, err error) {
	if img.DeletedAt.Valid {
		return "skipped", FlickrErrTrashed, nil
	}
	if images.IsVideo(img.MimeType) {
		return "skipped", FlickrErrVideo, nil
	}
	tags, err := f.DB.Q.ListImageTags(ctx, img.ID)
	if err != nil {
		return "", "", err
	}
	names := make([]string, len(tags))
	for i, t := range tags {
		names[i] = t.Name
	}
	meta := BuildFlickrMeta(img, names, opts)

	key := sqlc.GetFlickrPhotoParams{ImageID: img.ID, Nsid: run.Nsid}
	fp, err := f.DB.Q.GetFlickrPhoto(ctx, key)
	switch {
	case err == nil:
		// Already in the account: only add it to the album and push changed metadata.
		err = f.addToAlbum(ctx, user, run, fp.PhotoID)
		if err == nil && fp.MetaSha256 != meta.Hash {
			err = f.pushMeta(ctx, user, run, img, fp.PhotoID, meta, false, false)
		}
		if !errors.Is(err, flickr.ErrNotFound) {
			return f.result(err)
		}
		// Deleted on Flickr: forget it and upload again.
		if err := f.DB.Q.DeleteFlickrPhoto(ctx, sqlc.DeleteFlickrPhotoParams(key)); err != nil {
			return "", "", err
		}
	case !errors.Is(err, sql.ErrNoRows):
		return "", "", err
	}

	photoID, converted, err := f.upload(ctx, user, run, img, meta)
	if err != nil {
		return f.result(err)
	}
	// Record the upload at once, so a retry never uploads the photo twice.
	if err := f.DB.Q.UpsertFlickrPhoto(ctx, sqlc.UpsertFlickrPhotoParams{
		ImageID: img.ID, Nsid: run.Nsid, PhotoID: photoID, MetaSha256: meta.Hash,
	}); err != nil {
		return "", "", err
	}
	if err := f.pushMeta(ctx, user, run, img, photoID, meta, true, converted); err != nil {
		return f.result(err)
	}
	return f.result(f.addToAlbum(ctx, user, run, photoID))
}

// result maps a Flickr error to the photo's status, or passes it on when it
// concerns the whole run.
func (f *FlickrExporter) result(err error) (status, code string, _ error) {
	var ae *flickr.APIError
	switch {
	case err == nil:
		return "done", "", nil
	case errors.Is(err, flickr.ErrAuth):
		return "", "", &errRunFatal{FlickrErrAuth}
	case flickr.Temporary(err) || isCtxErr(err):
		return "", "", err
	case errors.Is(err, flickr.ErrUnsupportedType):
		return "failed", FlickrErrUnsupported, nil
	case errors.Is(err, flickr.ErrQuota):
		return "failed", FlickrErrQuota, nil
	case errors.Is(err, flickr.ErrTooLarge):
		return "failed", FlickrErrTooLarge, nil
	case errors.Is(err, flickr.ErrAlbumFull):
		return "", "", &errRunFatal{FlickrErrAlbumFull} // every further photo would fail too
	case errors.Is(err, flickr.ErrTooManyAlbums):
		return "", "", &errRunFatal{FlickrErrAlbumLimit}
	case errors.Is(err, errUnreadable):
		return "failed", FlickrErrUnreadable, nil
	case errors.As(err, &ae):
		return "failed", ae.Error(), nil
	}
	return "", "", err
}

func isCtxErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

var errUnreadable = errors.New("original unreadable")

// upload sends the original, or a JPEG copy of a HEIC original.
func (f *FlickrExporter) upload(ctx context.Context, user *flickr.User, run *sqlc.FlickrRun, img sqlc.Image, meta FlickrMeta) (photoID string, converted bool, err error) {
	name := img.OriginalFilename
	if img.ExportName.Valid {
		name = img.ExportName.String
	}
	opts := flickr.UploadOptions{Title: meta.Title, Tags: meta.Tags, Visibility: optsVisibility(run)}
	rc, err := f.Store.Get(ctx, storage.OriginalKey(img.FolderID, img.ID))
	if err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		return "", false, fmt.Errorf("%w: %v", errUnreadable, err)
	}
	defer rc.Close()
	if !needsJPEG(img.MimeType) {
		photoID, err = user.Upload(ctx, rc, name, img.SizeBytes, opts)
		return photoID, false, err
	}
	jpg, err := f.Converter.ConvertToJPEG(ctx, rc, img.MimeType)
	if err != nil {
		if ctx.Err() != nil {
			return "", false, ctx.Err()
		}
		return "", false, fmt.Errorf("%w: %v", errUnreadable, err)
	}
	name = strings.TrimSuffix(name, path.Ext(name)) + ".jpg"
	photoID, err = user.Upload(ctx, bytes.NewReader(jpg), name, int64(len(jpg)), opts)
	return photoID, true, err
}

// needsJPEG reports whether originals of this type must be converted: the
// upload API does not take HEIC/HEIF (only Flickr's mobile app does).
func needsJPEG(mime string) bool { return mime == "image/heic" || mime == "image/heif" }

func optsVisibility(run *sqlc.FlickrRun) flickr.Visibility {
	var o FlickrOptions
	_ = json.Unmarshal([]byte(run.Options), &o)
	return o.FlickrVisibility()
}

// pushMeta sets what the upload itself cannot carry. After a fresh upload
// the tags are already set; a converted copy has lost the original's EXIF,
// so its capture time is set explicitly. The position is set on every fresh
// upload: Flickr only reads it from EXIF when the account allows that.
func (f *FlickrExporter) pushMeta(ctx context.Context, user *flickr.User, run *sqlc.FlickrRun, img sqlc.Image, photoID string, meta FlickrMeta, fresh, converted bool) error {
	if !fresh && meta.SendTags {
		if err := user.SetTags(ctx, photoID, meta.Tags); errors.Is(err, flickr.ErrTooManyTags) {
			f.Log.Warn("flickr refused tags", "image_id", img.ID, "err", err)
		} else if err != nil {
			return err
		}
	}
	date, hasDate := meta.Date, meta.HasDate
	if converted && !hasDate {
		date, hasDate = images.EffectiveTime(img.ManualTime, img.ExifTime, img.TimeOffsetSeconds)
	}
	if hasDate {
		// A date Flickr refuses (e.g. a wrong camera clock in the future) is
		// left out rather than failing the photo.
		if err := user.SetDates(ctx, photoID, date); errors.Is(err, flickr.ErrInvalidDate) {
			f.Log.Warn("flickr refused capture time", "image_id", img.ID, "date", date.Format(flickr.DateLayout), "err", err)
		} else if err != nil {
			return err
		}
	}
	if fresh && img.GpsLat.Valid && img.GpsLon.Valid {
		// Refused when the account has no default location privacy set up
		// (or the position is invalid): the photo is sent without it.
		if err := user.SetLocation(ctx, photoID, img.GpsLat.Float64, img.GpsLon.Float64); errors.Is(err, flickr.ErrLocationRefused) {
			f.Log.Warn("flickr refused location", "image_id", img.ID, "err", err)
		} else if err != nil {
			return err
		}
	}
	if fresh {
		return nil
	}
	return f.DB.Q.SetFlickrPhotoMeta(ctx, sqlc.SetFlickrPhotoMetaParams{MetaSha256: meta.Hash, ImageID: img.ID, Nsid: run.Nsid})
}

// addToAlbum puts the photo into the run's album. The first photo of a new
// album creates it (Flickr needs a primary photo); an album deleted on Flickr
// meanwhile is created again.
func (f *FlickrExporter) addToAlbum(ctx context.Context, user *flickr.User, run *sqlc.FlickrRun, photoID string) error {
	if run.PhotosetID.Valid {
		err := user.AddPhoto(ctx, run.PhotosetID.String, photoID)
		if err == nil || errors.Is(err, flickr.ErrAlreadyInSet) {
			return nil
		}
		if !flickr.PhotosetMissing(err) {
			return err
		}
		f.Log.Warn("flickr album gone, creating it again", "run_id", run.ID, "photoset_id", run.PhotosetID.String)
	}
	id, err := user.CreatePhotoset(ctx, run.AlbumTitle, run.AlbumDesc, photoID)
	if err != nil {
		return err
	}
	if err := f.DB.Q.SetFlickrRunPhotoset(ctx, sqlc.SetFlickrRunPhotosetParams{
		PhotosetID: sql.NullString{String: id, Valid: true}, ID: run.ID,
	}); err != nil {
		return err
	}
	run.PhotosetID = sql.NullString{String: id, Valid: true}
	return nil
}
