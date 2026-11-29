package jobs_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tiim/photo-collect/internal/database"
	"github.com/tiim/photo-collect/internal/database/sqlc"
	"github.com/tiim/photo-collect/internal/flickr/flickrtest"
	"github.com/tiim/photo-collect/internal/images/imagetest"
	"github.com/tiim/photo-collect/internal/jobs"
	"github.com/tiim/photo-collect/internal/secretbox"
	"github.com/tiim/photo-collect/internal/storage"
	"github.com/tiim/photo-collect/internal/storage/filesystem"
)

type fakeConverter struct{ calls int }

func (c *fakeConverter) ConvertToJPEG(_ context.Context, r io.Reader, _ string) ([]byte, error) {
	c.calls++
	io.Copy(io.Discard, r)
	return imagetest.PlainJPEG(8, 8), nil
}

type flickrEnv struct {
	t      *testing.T
	db     *database.DB
	store  storage.Store
	fl     *flickrtest.Server
	exp    *jobs.FlickrExporter
	queue  *jobs.Queue
	conv   *fakeConverter
	folder string
	n      int
}

func newFlickrEnv(t *testing.T) *flickrEnv {
	t.Helper()
	db := open(t)
	store, err := filesystem.New(filepath.Join(t.TempDir(), "photos"))
	if err != nil {
		t.Fatal(err)
	}
	box, err := secretbox.New(strings.Repeat("s", 32), "flickr")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := db.Q.UpsertUser(ctx, sqlc.UpsertUserParams{ID: "u1", OidcSub: "sub"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Q.CreateFolder(ctx, sqlc.CreateFolderParams{ID: "f1", Name: "Wedding"}); err != nil {
		t.Fatal(err)
	}
	if err := db.Q.UpsertFlickrAccount(ctx, sqlc.UpsertFlickrAccountParams{
		UserID: "u1", Nsid: flickrtest.NSID, Username: flickrtest.Username,
		Token: box.Seal("acctok"), TokenSecret: box.Seal("accsecret"),
	}); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	fl := flickrtest.New(t)
	q := jobs.New(db, log)
	conv := &fakeConverter{}
	exp := &jobs.FlickrExporter{DB: db, Store: store, App: fl.App(), Tokens: box, Converter: conv, Queue: q, Log: log, SliceSize: 2}
	exp.Register(q)
	return &flickrEnv{t: t, db: db, store: store, fl: fl, exp: exp, queue: q, conv: conv, folder: "f1"}
}

type imgOpt func(*sqlc.InsertImageParams)

func (e *flickrEnv) image(name, mime string, opts ...imgOpt) string {
	e.t.Helper()
	e.n++
	data := imagetest.PlainJPEG(8, 8)
	p := sqlc.InsertImageParams{
		ID: "img" + string(rune('a'+e.n)), FolderID: e.folder, OriginalFilename: name, MimeType: mime,
		SizeBytes: int64(len(data)), Width: 8, Height: 8, Sha256: name, UploaderNickname: "guest",
	}
	for _, o := range opts {
		o(&p)
	}
	ctx := context.Background()
	if _, err := e.db.Q.InsertImage(ctx, p); err != nil {
		e.t.Fatal(err)
	}
	if err := e.db.Q.SetImageExportName(ctx, sqlc.SetImageExportNameParams{ExportName: sql.NullString{String: name, Valid: true}, ID: p.ID}); err != nil {
		e.t.Fatal(err)
	}
	if err := e.store.Put(ctx, storage.OriginalKey(e.folder, p.ID), bytes.NewReader(data), int64(len(data)), mime); err != nil {
		e.t.Fatal(err)
	}
	return p.ID
}

// startRun creates a run like the HTTP handler does and enqueues its job.
func (e *flickrEnv) startRun(id, photoset string, opts jobs.FlickrOptions, ids ...string) {
	e.t.Helper()
	ctx := context.Background()
	b, _ := json.Marshal(opts)
	err := e.db.InTx(ctx, func(q *sqlc.Queries) error {
		if _, err := q.CreateFlickrRun(ctx, sqlc.CreateFlickrRunParams{
			ID: id, FolderID: e.folder, UserID: "u1", Nsid: flickrtest.NSID,
			PhotosetID: sql.NullString{String: photoset, Valid: photoset != ""},
			AlbumTitle: "Wedding – Ceremony", Options: string(b),
		}); err != nil {
			return err
		}
		if err := q.AddFlickrRunImages(ctx, sqlc.AddFlickrRunImagesParams{RunID: id, FolderID: e.folder, ImageIds: ids}); err != nil {
			return err
		}
		return e.queue.Enqueue(ctx, q, jobs.TypeFlickrExport, jobs.FlickrExportPayload{RunID: id})
	})
	if err != nil {
		e.t.Fatal(err)
	}
}

// runQueue processes jobs until the run is no longer pending/running.
func (e *flickrEnv) wait(runID string) sqlc.FlickrRun {
	e.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.queue.Run(ctx, 1); close(done) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		run, err := e.db.Q.GetFlickrRun(context.Background(), runID)
		if err != nil {
			e.t.Fatal(err)
		}
		if run.Status != "pending" && run.Status != "running" {
			return run
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("run still %s", run.Status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *flickrEnv) statuses(runID string) map[string]string {
	rows, err := e.db.Query("SELECT image_id, status || COALESCE(':' || error, '') FROM flickr_run_images WHERE run_id = ?", runID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, st string
		rows.Scan(&id, &st)
		out[id] = st
	}
	return out
}

func TestFlickrExportNewAlbumAndSync(t *testing.T) {
	e := newFlickrEnv(t)
	ctx := context.Background()
	a := e.image("IMG_0001.jpg", "image/jpeg", func(p *sqlc.InsertImageParams) {
		p.GpsLat, p.GpsLon = sql.NullFloat64{Float64: 47.5, Valid: true}, sql.NullFloat64{Float64: 8.25, Valid: true}
		p.ExifTime = sql.NullString{String: "2026-06-01T14:00:00", Valid: true}
	})
	b := e.image("IMG_0002.jpg", "image/jpeg")
	c := e.image("IMG_0003.jpg", "image/jpeg")
	v := e.image("VID_0004.mp4", "video/mp4")
	// a has a corrected time, a rating and tags.
	if _, err := e.db.Exec("UPDATE images SET time_offset_seconds = 3600, rating = 4 WHERE id = ?", a); err != nil {
		t.Fatal(err)
	}
	tag, _ := e.db.Q.UpsertTag(ctx, "first dance")
	e.db.Q.AddImageTag(ctx, sqlc.AddImageTagParams{ImageID: a, TagID: tag.ID})

	opts := jobs.FlickrOptions{Visibility: jobs.VisPrivate, Tags: true, Rating: true, Date: true}
	e.startRun("r1", "", opts, a, b, c, v)
	run := e.wait("r1")
	if run.Status != "done" || !run.PhotosetID.Valid {
		t.Fatalf("run = %+v", run)
	}
	st := e.statuses("r1")
	if st[a] != "done" || st[b] != "done" || st[c] != "done" || st[v] != "skipped:video" {
		t.Fatalf("statuses = %v", st)
	}
	photos := e.fl.Photos()
	sets := e.fl.Sets()
	if len(photos) != 3 || e.fl.Calls("upload") != 3 {
		t.Fatalf("%d photos, %d uploads", len(photos), e.fl.Calls("upload"))
	}
	if len(sets) != 1 || sets[0].Title != "Wedding – Ceremony" || len(sets[0].Photos) != 3 {
		t.Fatalf("sets = %+v", sets)
	}
	var pa flickrtest.Photo
	for _, p := range photos {
		if p.Filename == "IMG_0001.jpg" {
			pa = p
		}
		if p.Public || p.Friend || p.Family || p.Hidden != "2" {
			t.Errorf("photo must be private and hidden: %+v", p)
		}
	}
	if pa.Title != "IMG_0001" || pa.Tags != `"first dance" photocollect:rating=4` || pa.DateTaken != "2026-06-01 15:00:00" || pa.Lat != "47.500000" {
		t.Fatalf("photo a = %+v", pa)
	}

	// Second run into a new album: nothing is uploaded again, photos are only
	// added, and only changed metadata is pushed.
	e.db.Q.RemoveImageTag(ctx, sqlc.RemoveImageTagParams{ImageID: a, TagID: tag.ID})
	tagsBefore := e.fl.Calls("flickr.photos.setTags")
	e.startRun("r2", "", opts, a, b, c)
	if run := e.wait("r2"); run.Status != "done" {
		t.Fatalf("run 2 = %+v", run)
	}
	if e.fl.Calls("upload") != 3 {
		t.Fatalf("re-run uploaded again: %d uploads", e.fl.Calls("upload"))
	}
	if n := e.fl.Calls("flickr.photos.setTags") - tagsBefore; n != 1 {
		t.Fatalf("setTags called %d times, want 1 (only the changed photo)", n)
	}
	if got := e.fl.Photos()[pa.ID].Tags; got != "photocollect:rating=4" {
		t.Fatalf("tags after sync = %q", got)
	}
	if sets := e.fl.Sets(); len(sets) != 2 || len(sets[1].Photos) != 3 {
		t.Fatalf("sets = %+v", sets)
	}

	// A photo deleted on Flickr is uploaded again.
	e.fl.DeletePhoto(pa.ID)
	existing := e.fl.AddSet("Existing")
	e.startRun("r3", existing, opts, a, b)
	if run := e.wait("r3"); run.Status != "done" {
		t.Fatalf("run 3 = %+v", run)
	}
	if e.fl.Calls("upload") != 4 {
		t.Fatalf("deleted photo not re-uploaded: %d uploads", e.fl.Calls("upload"))
	}
	for _, s := range e.fl.Sets() {
		if s.ID == existing && len(s.Photos) != 2 {
			t.Fatalf("existing album = %+v", s)
		}
	}
}

func TestFlickrExportFailures(t *testing.T) {
	e := newFlickrEnv(t)
	big := e.image("BIG.jpg", "image/jpeg")
	heic1 := e.image("IMG_1.heic", "image/heic")
	heic2 := e.image("IMG_2.heic", "image/heic")
	ok := e.image("OK.jpg", "image/jpeg")
	e.fl.RejectHEIC = true
	e.fl.FailUpload = func(name string) (int, string) {
		if name == "BIG.jpg" {
			return 8, "Filesize was too large"
		}
		return 0, ""
	}
	e.startRun("r1", "", jobs.FlickrOptions{Visibility: jobs.VisPublic}, big, heic1, heic2, ok)
	run := e.wait("r1")
	if run.Status != "done" {
		t.Fatalf("run = %+v", run)
	}
	st := e.statuses("r1")
	if st[big] != "failed:too_large" || st[heic1] != "done" || st[heic2] != "done" || st[ok] != "done" {
		t.Fatalf("statuses = %v", st)
	}
	// HEIC is converted before uploading: the upload API does not take it.
	if e.conv.calls != 2 || e.fl.Calls("upload") != 4 {
		t.Fatalf("conversions %d, uploads %d", e.conv.calls, e.fl.Calls("upload"))
	}
	for _, p := range e.fl.Photos() {
		if strings.HasSuffix(p.Filename, ".heic") || !p.Public || p.Hidden != "1" {
			t.Fatalf("photo = %+v", p)
		}
	}

	// A revoked token fails the whole run.
	e.fl.Revoked = true
	other := e.image("NEW.jpg", "image/jpeg")
	e.startRun("r2", "", jobs.FlickrOptions{Visibility: jobs.VisPrivate}, other)
	run = e.wait("r2")
	if run.Status != "failed" || run.Error.String != jobs.FlickrErrAuth {
		t.Fatalf("run = %+v", run)
	}
}

func TestFlickrRunCancelAndOnePerUser(t *testing.T) {
	e := newFlickrEnv(t)
	ctx := context.Background()
	var ids []string
	for i := range 3 {
		ids = append(ids, e.image("IMG_"+string(rune('a'+i))+".jpg", "image/jpeg"))
	}
	e.startRun("r1", "", jobs.FlickrOptions{Visibility: jobs.VisPrivate}, ids...)
	e.startRun("r2", "", jobs.FlickrOptions{Visibility: jobs.VisPrivate}, ids[0])
	// r1 counts as running: r2 must wait for it.
	if _, err := e.db.Exec("UPDATE flickr_runs SET status = 'running' WHERE id = 'r1'"); err != nil {
		t.Fatal(err)
	}
	n, err := e.db.Q.StartFlickrRun(ctx, sqlc.StartFlickrRunParams{ID: "r2", Gen: 0, MaxRunning: 5})
	if err != nil || n != 0 {
		t.Fatalf("second run of the same user started: %d %v", n, err)
	}
	// Cancelling r1 bumps its generation: its queued job does nothing.
	if _, err := e.db.Q.CancelFlickrRun(ctx, sqlc.CancelFlickrRunParams{FinishedAt: sql.NullString{String: database.Time(time.Now()), Valid: true}, ID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if run := e.wait("r2"); run.Status != "done" {
		t.Fatalf("r2 = %+v", run)
	}
	if run, _ := e.db.Q.GetFlickrRun(ctx, "r1"); run.Status != "cancelled" {
		t.Fatalf("r1 = %+v", run)
	}
	if e.fl.Calls("upload") != 1 {
		t.Fatalf("cancelled run uploaded: %d uploads", e.fl.Calls("upload"))
	}
}

func TestBuildFlickrMeta(t *testing.T) {
	img := sqlc.Image{
		OriginalFilename: "x.HEIC", ExportName: sql.NullString{String: "IMG_7.heic", Valid: true},
		Rating: sql.NullInt64{Int64: 5, Valid: true}, UploaderNickname: "Secret Guest",
		ExifTime: sql.NullString{String: "2026-01-01T10:00:00", Valid: true},
	}
	m := jobs.BuildFlickrMeta(img, []string{"party"}, jobs.FlickrOptions{Tags: true, Date: true})
	if m.Title != "IMG_7" || len(m.Tags) != 1 || m.HasDate {
		t.Fatalf("meta = %+v (an uncorrected EXIF time is left to Flickr)", m)
	}
	m2 := jobs.BuildFlickrMeta(img, []string{"party"}, jobs.FlickrOptions{Tags: true, Rating: true, Date: true})
	if m2.Hash == m.Hash || m2.Tags[1] != "photocollect:rating=5" {
		t.Fatalf("meta = %+v", m2)
	}
	for _, tag := range m2.Tags {
		if strings.Contains(tag, "Guest") {
			t.Fatal("nickname must never be sent")
		}
	}
}

func TestFlickrLocationRefusedAndAlbumLimit(t *testing.T) {
	e := newFlickrEnv(t)
	a := e.image("GEO.jpg", "image/jpeg", func(p *sqlc.InsertImageParams) {
		p.GpsLat, p.GpsLon = sql.NullFloat64{Float64: 47.5, Valid: true}, sql.NullFloat64{Float64: 8.25, Valid: true}
	})
	// No default location privacy on the account: sent without position.
	e.fl.NoGeoPerms = true
	e.startRun("r1", "", jobs.FlickrOptions{Visibility: jobs.VisPrivate}, a)
	if run := e.wait("r1"); run.Status != "done" || e.statuses("r1")[a] != "done" {
		t.Fatalf("run = %+v, statuses %v", run, e.statuses("r1"))
	}
	// The account cannot create more albums: the run stops with that reason.
	e.fl.MaxSets = 1
	b := e.image("B.jpg", "image/jpeg")
	e.startRun("r2", "", jobs.FlickrOptions{Visibility: jobs.VisPrivate}, b)
	if run := e.wait("r2"); run.Status != "failed" || run.Error.String != jobs.FlickrErrAlbumLimit {
		t.Fatalf("run = %+v", run)
	}
}
