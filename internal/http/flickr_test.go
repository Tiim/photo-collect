package http_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	nethttp "net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tiim/photo-collect/internal/database/sqlc"
	"github.com/tiim/photo-collect/internal/flickr/flickrtest"
	apphttp "github.com/tiim/photo-collect/internal/http"
	"github.com/tiim/photo-collect/internal/images"
	"github.com/tiim/photo-collect/internal/jobs"
	"github.com/tiim/photo-collect/internal/secretbox"
	"github.com/tiim/photo-collect/internal/sessions"
	"github.com/tiim/photo-collect/internal/storage"
	"github.com/tiim/photo-collect/internal/storage/filesystem"
)

func setupFlickr(t *testing.T) (*env, *flickrtest.Server) {
	t.Helper()
	fl := flickrtest.New(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	e := setupDeps(t, nil, log, func(d *apphttp.Deps) {
		box, err := secretbox.New(d.Config.SessionSecret, "flickr-token")
		if err != nil {
			t.Fatal(err)
		}
		d.Flickr, d.FlickrTokens = fl.App(), box
		(&jobs.FlickrExporter{
			DB: d.DB, Store: d.Store, App: d.Flickr, Tokens: box, Converter: images.NewGoProcessor(40, 80, 1),
			Queue: d.Queue, Log: log,
		}).Register(d.Queue)
	})
	return e, fl
}

// seedOriginals stores a small original for each image of folder g1.
func seedOriginals(t *testing.T, e *env) {
	t.Helper()
	store, err := filesystem.New(e.storeDir)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := e.db.Query("SELECT id FROM images WHERE folder_id = 'g1'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		rows.Scan(&id)
		if err := store.Put(context.Background(), storage.OriginalKey("g1", id), bytes.NewReader([]byte("0123456789")), 10, "image/jpeg"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFlickrHiddenWithoutConfig(t *testing.T) {
	e := setup(t)
	seedFolder(t, e, gallerySeeds)
	if rec := e.authed("GET", "/flickr", nil); rec.Code != nethttp.StatusNotFound {
		t.Fatalf("GET /flickr = %d", rec.Code)
	}
	if rec := e.authed("GET", "/folders/g1/flickr?all=1", nil); rec.Code != nethttp.StatusNotFound {
		t.Fatalf("dialog = %d", rec.Code)
	}
	body := e.authed("GET", "/folders/g1", nil).Body.String()
	if strings.Contains(body, "Flickr") {
		t.Fatal("folder page mentions Flickr although it is not configured")
	}
}

func TestFlickrConnectSendAndRun(t *testing.T) {
	e, fl := setupFlickr(t)
	seedFolder(t, e, gallerySeeds)
	seedOriginals(t, e)
	ctx := context.Background()

	page := e.authed("GET", "/folders/g1", nil).Body.String()
	if !strings.Contains(page, "Send all to Flickr") || !strings.Contains(page, `href="/flickr"`) {
		t.Fatal("folder page lacks the Flickr actions")
	}
	if body := e.authed("GET", "/folders/g1/flickr?all=1", nil).Body.String(); !strings.Contains(body, "Connect Flickr account") {
		t.Fatalf("dialog without account should offer to connect: %s", body)
	}

	// Connect: CSRF protected, then Flickr's authorize page with a flow cookie.
	if rec := e.do("POST", "/flickr/connect", strings.NewReader("next=/folders/g1"), map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, e.cookie); rec.Code != nethttp.StatusForbidden {
		t.Fatalf("connect without CSRF = %d", rec.Code)
	}
	rec := e.authed("POST", "/flickr/connect", url.Values{"next": {"/folders/g1/flickr?all=1"}})
	if loc := rec.Header().Get("HX-Redirect"); !strings.HasPrefix(loc, fl.URL+"/oauth/authorize?") || !strings.Contains(loc, "perms=write") {
		t.Fatalf("connect redirect = %q", loc)
	}
	var flow *nethttp.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "flickr_flow" {
			flow = c
		}
	}
	if flow == nil {
		t.Fatal("no flow cookie")
	}
	// A forged token is refused.
	if rec := e.do("GET", "/flickr/callback?oauth_token=other&oauth_verifier=v", nil, nil, e.cookie, flow); !strings.Contains(rec.Header().Get("Location"), "error=failed") {
		t.Fatalf("forged callback = %d %s", rec.Code, rec.Header().Get("Location"))
	}
	rec = e.do("GET", "/flickr/callback?oauth_token=reqtok&oauth_verifier=v", nil, nil, e.cookie, flow)
	if rec.Code != nethttp.StatusSeeOther || rec.Header().Get("Location") != "/folders/g1/flickr?all=1" {
		t.Fatalf("callback = %d %q", rec.Code, rec.Header().Get("Location"))
	}
	acc, err := e.db.Q.GetFlickrAccount(ctx, "u1")
	if err != nil || acc.Nsid != flickrtest.NSID || strings.Contains(acc.Token, "acctok") || strings.Contains(acc.TokenSecret, "accsecret") {
		t.Fatalf("account = %+v, %v (tokens must be encrypted)", acc, err)
	}
	if body := e.authed("GET", "/flickr", nil).Body.String(); !strings.Contains(body, flickrtest.Username) {
		t.Fatal("account page does not show the connected user")
	}

	// Dialog for everything tagged "summer": a, c, d.
	body := e.authed("GET", "/folders/g1/flickr?tag=summer&matching=1", nil).Body.String()
	if !strings.Contains(body, "3 files selected") || !strings.Contains(body, `value="Gallery – summer"`) {
		t.Fatalf("dialog summary: %s", body)
	}
	fl.AddSet("Holidays")
	if body := e.authed("GET", "/flickr/albums", nil).Body.String(); !strings.Contains(body, "Holidays") {
		t.Fatalf("album picker: %s", body)
	}
	// An album that is not the user's is refused.
	form := url.Values{"album": {"existing"}, "photoset": {"nope"}, "visibility": {"private"}}
	if rec := e.authed("POST", "/folders/g1/flickr/runs?tag=summer&matching=1", form); rec.Code != nethttp.StatusBadRequest {
		t.Fatalf("unknown album = %d", rec.Code)
	}

	form = url.Values{"album": {"new"}, "title": {"Summer"}, "visibility": {"private"}, "tags": {"1"}, "date": {"1"}}
	rec = e.authed("POST", "/folders/g1/flickr/runs?tag=summer&matching=1", form)
	runURL := rec.Header().Get("HX-Redirect")
	if !regexp.MustCompile(`^/flickr/runs/[\w-]+$`).MatchString(runURL) {
		t.Fatalf("create run = %d %q %s", rec.Code, runURL, rec.Body)
	}
	runID := strings.TrimPrefix(runURL, "/flickr/runs/")
	deadline := time.Now().Add(10 * time.Second)
	for {
		run, err := e.db.Q.GetFlickrRun(ctx, runID)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status == "done" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("run = %+v", run)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if n := len(fl.Photos()); n != 3 {
		t.Fatalf("%d photos on Flickr, want 3", n)
	}
	sets := fl.Sets()
	if len(sets) != 2 || sets[1].Title != "Summer" || len(sets[1].Photos) != 3 {
		t.Fatalf("sets = %+v", sets)
	}
	runPage := e.authed("GET", runURL, nil).Body.String()
	if !strings.Contains(runPage, "Finished") || !strings.Contains(runPage, "3 of 3 sent") || !strings.Contains(runPage, "/albums/"+sets[1].ID) {
		t.Fatalf("run page: %s", runPage)
	}
	if body := e.authed("GET", "/folders/g1", nil).Body.String(); !strings.Contains(body, runURL) {
		t.Fatal("folder page does not list the run")
	}
	// Sending again: the dialog knows the photos are there already.
	if body := e.authed("GET", "/folders/g1/flickr?tag=summer&matching=1", nil).Body.String(); !strings.Contains(body, "3 already on Flickr") {
		t.Fatalf("dialog after sending: %s", body)
	}

	// Another user can neither see nor cancel the run.
	other := otherUser(t, e)
	if rec := e.do("GET", runURL, nil, nil, other); rec.Code != nethttp.StatusNotFound {
		t.Fatalf("other user sees run: %d", rec.Code)
	}

	if rec := e.authed("POST", "/flickr/disconnect", url.Values{}); rec.Code != nethttp.StatusNoContent {
		t.Fatalf("disconnect = %d", rec.Code)
	}
	if _, err := e.db.Q.GetFlickrAccount(ctx, "u1"); err == nil {
		t.Fatal("account still stored after disconnect")
	}
}

// otherUser signs in a second user and returns their session cookie.
func otherUser(t *testing.T, e *env) *nethttp.Cookie {
	t.Helper()
	ctx := context.Background()
	if _, err := e.db.Q.UpsertUser(ctx, sqlc.UpsertUserParams{ID: "u2", OidcSub: "sub2", Name: "Other"}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	if err := sessions.NewManager(e.db, time.Hour, false).Create(ctx, rec, "u2"); err != nil {
		t.Fatal(err)
	}
	return rec.Result().Cookies()[0]
}
