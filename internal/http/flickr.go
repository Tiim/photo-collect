package http

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tiim/photo-collect/internal/database"
	"github.com/tiim/photo-collect/internal/database/sqlc"
	"github.com/tiim/photo-collect/internal/domain"
	"github.com/tiim/photo-collect/internal/flickr"
	"github.com/tiim/photo-collect/internal/images"
	"github.com/tiim/photo-collect/internal/jobs"
	"github.com/tiim/photo-collect/internal/oidc"
	"github.com/tiim/photo-collect/internal/secretbox"
)

// Flickr export: every signed-in user can connect their own Flickr account
// and send photos of a folder to an album there. The upload itself runs in
// the background (jobs.FlickrExporter); these handlers connect accounts,
// create runs and show their progress. All routes exist only when
// FLICKR_API_KEY and FLICKR_API_SECRET are set.

const flickrFlowCookie = "flickr_flow"

func (s *Server) flickrEnabled() bool { return s.flickr != nil }

func (s *Server) flickrRoutes(mux *http.ServeMux) {
	if !s.flickrEnabled() {
		return
	}
	mux.Handle("GET /flickr", s.auth(s.flickrAccountPage))
	mux.Handle("POST /flickr/connect", s.auth(s.flickrConnect))
	mux.Handle("GET /flickr/callback", s.auth(s.flickrCallback))
	mux.Handle("POST /flickr/disconnect", s.auth(s.flickrDisconnect))
	mux.Handle("GET /flickr/albums", s.auth(s.flickrAlbums))
	// GET for the whole folder or a filter, POST for a selection (as export.zip).
	mux.Handle("GET /folders/{id}/flickr", s.auth(s.flickrDialog))
	mux.Handle("POST /folders/{id}/flickr", s.auth(s.flickrDialog))
	mux.Handle("POST /folders/{id}/flickr/runs", s.auth(s.flickrRunCreate))
	mux.Handle("GET /flickr/runs/{id}", s.auth(s.flickrRunPage))
	mux.Handle("GET /flickr/runs/{id}/progress", s.auth(s.flickrRunProgress))
	mux.Handle("POST /flickr/runs/{id}/cancel", s.auth(s.flickrRunCancel))
	mux.Handle("POST /flickr/runs/{id}/retry", s.auth(s.flickrRunReopen(false)))
	mux.Handle("POST /flickr/runs/{id}/update", s.auth(s.flickrRunReopen(true)))
}

// flickrUser returns the current user's Flickr client. ok is false (and acc
// zero) when no usable account is connected.
func (s *Server) flickrUser(ctx context.Context) (*flickr.User, sqlc.FlickrAccount, bool, error) {
	u, acc, err := jobs.UserClient(ctx, s.db.Q, s.flickr, s.flickrTokens, sessionFrom(ctx).UserID)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, secretbox.ErrUndecryptable) {
		return nil, sqlc.FlickrAccount{}, false, nil
	}
	if err != nil {
		return nil, acc, false, err
	}
	return u, acc, true, nil
}

// ---- account ----

type FlickrAccountPage struct {
	Connected bool
	Username  string
	Since     string
	AppsURL   string
	Error     string // message key
	CSRF      string
}

func (s *Server) flickrAccountPage(w http.ResponseWriter, r *http.Request) {
	_, acc, ok, err := s.flickrUser(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	p := FlickrAccountPage{Connected: ok, Username: acc.Username, Since: acc.CreatedAt, AppsURL: flickr.AppsURL, CSRF: sessionFrom(r.Context()).CSRFToken}
	switch r.URL.Query().Get("error") {
	case "denied":
		p.Error = "flickr.connect_denied"
	case "failed":
		p.Error = "flickr.connect_failed"
	}
	s.page(w, r, http.StatusOK, "flickr", s.translator(r).T("flickr.title"), p)
}

// flickrConnect gets a request token and sends the user to Flickr to allow
// access. The request token secret travels in a signed, short-lived cookie.
func (s *Server) flickrConnect(w http.ResponseWriter, r *http.Request) {
	next := oidc.SafeRedirect(r.PostFormValue("next"))
	if next == "/" {
		next = "/flickr"
	}
	tok, err := s.flickr.RequestToken(r.Context(), s.cfg.FlickrCallbackURL())
	if err != nil {
		s.log.Error("flickr request token", "err", err, "user_id", sessionFrom(r.Context()).UserID)
		s.fail(w, r, http.StatusBadGateway, "flickr.unreachable")
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     flickrFlowCookie,
		Value:    s.signer.Sign(flickrFlowCookie, strings.Join([]string{tok.Token, tok.Secret, next, sessionFrom(r.Context()).UserID}, "\n")),
		Path:     "/flickr/",
		MaxAge:   900,
		HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode,
	})
	redirect(w, r, s.flickr.AuthorizeURL(tok.Token))
}

func (s *Server) flickrCallback(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r.Context())
	c, err := r.Cookie(flickrFlowCookie)
	http.SetCookie(w, &http.Cookie{Name: flickrFlowCookie, Value: "", Path: "/flickr/", MaxAge: -1, HttpOnly: true, Secure: s.secure, SameSite: http.SameSiteLaxMode})
	if err != nil {
		http.Redirect(w, r, "/flickr?error=failed", http.StatusSeeOther)
		return
	}
	payload, err := s.signer.Verify(flickrFlowCookie, c.Value)
	parts := strings.Split(payload, "\n")
	q := r.URL.Query()
	if err != nil || len(parts) != 4 || parts[3] != sess.UserID || q.Get("oauth_token") != parts[0] {
		s.log.Warn("flickr callback: invalid state", "user_id", sess.UserID, "err", err)
		http.Redirect(w, r, "/flickr?error=failed", http.StatusSeeOther)
		return
	}
	next := oidc.SafeRedirect(parts[2])
	verifier := q.Get("oauth_verifier")
	if verifier == "" {
		http.Redirect(w, r, "/flickr?error=denied", http.StatusSeeOther)
		return
	}
	acc, err := s.flickr.AccessToken(r.Context(), flickr.Token{Token: parts[0], Secret: parts[1]}, verifier)
	if err != nil {
		s.log.Error("flickr access token", "err", err, "user_id", sess.UserID)
		http.Redirect(w, r, "/flickr?error=failed", http.StatusSeeOther)
		return
	}
	if err := s.db.Q.UpsertFlickrAccount(r.Context(), sqlc.UpsertFlickrAccountParams{
		UserID: sess.UserID, Nsid: acc.NSID, Username: acc.Username,
		Token: s.flickrTokens.Seal(acc.Token.Token), TokenSecret: s.flickrTokens.Seal(acc.Token.Secret),
	}); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.log.Info("flickr account connected", "user_id", sess.UserID, "nsid", acc.NSID)
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func (s *Server) flickrDisconnect(w http.ResponseWriter, r *http.Request) {
	sess := sessionFrom(r.Context())
	if err := s.db.Q.DeleteFlickrAccount(r.Context(), sess.UserID); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.log.Info("flickr account disconnected", "user_id", sess.UserID)
	redirect(w, r, "/flickr")
}

// ---- dialog ----

type FlickrAlbumsView struct {
	Albums []flickr.Photoset
	Error  bool
}

// flickrAlbums renders the album picker of the dialog.
func (s *Server) flickrAlbums(w http.ResponseWriter, r *http.Request) {
	user, _, ok, err := s.flickrUser(r.Context())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	v := FlickrAlbumsView{}
	if !ok {
		v.Error = true
	} else if v.Albums, err = user.ListPhotosets(r.Context()); err != nil {
		s.log.Warn("flickr album list", "err", err, "user_id", sessionFrom(r.Context()).UserID)
		v.Error = true
	}
	s.fragment(w, r, "flickr_albums", v)
}

// FlickrDialog is the "Send to Flickr" page for a selection.
type FlickrDialog struct {
	Folder    sqlc.Folder
	Connected bool
	Username  string
	// Where the form posts to: the selection is resolved again there.
	Action   string
	ImageIDs []string // a hand-picked selection
	All      bool
	Matching bool
	// Summary of the selection.
	Total, Already, Videos, Uploads int
	DefaultTitle                    string
	ConnectNext                     string // where to come back after connecting
	CSRF                            string
}

func (s *Server) flickrDialog(w http.ResponseWriter, r *http.Request) {
	exp, ok := s.prepareExport(w, r)
	if !ok {
		return
	}
	f, _ := s.db.Q.GetFolder(r.Context(), exp.FolderID)
	ctx := r.Context()
	d := FlickrDialog{Folder: f, CSRF: sessionFrom(ctx).CSRFToken, Matching: r.URL.Query().Get("matching") == "1"}
	d.All = !d.Matching && r.Form.Get("all") == "1"
	d.Action = "/folders/" + f.ID + "/flickr/runs"
	d.ConnectNext = "/folders/" + f.ID
	if d.Matching || d.All {
		d.Action += "?" + r.URL.RawQuery
		d.ConnectNext = r.URL.RequestURI()
	}
	ids := make([]string, len(exp.Files))
	d.DefaultTitle = f.Name
	for i, file := range exp.Files {
		ids[i] = file.ImageID
	}
	if !d.Matching && !d.All {
		d.ImageIDs = ids
	}
	if d.Matching {
		if sum := filterSummary(r.URL.Query()); sum != "" {
			d.DefaultTitle += " – " + sum
		}
	}
	_, acc, connected, err := s.flickrUser(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Connected, d.Username = connected, acc.Username
	if d.Total, d.Videos, d.Already, err = s.flickrSummary(ctx, exp.FolderID, ids, acc.Nsid); err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Uploads = d.Total - d.Videos - d.Already
	s.page(w, r, http.StatusOK, "flickr_send", s.translator(r).T("flickr.send_title"), d)
}

// filterSummary describes the tag and rating filter for an album title.
func filterSummary(q url.Values) string {
	var parts []string
	if t := strings.TrimSpace(q.Get("tag")); t != "" {
		var tags []string
		for _, x := range strings.Split(t, ",") {
			if x = strings.TrimSpace(x); x != "" {
				tags = append(tags, x)
			}
		}
		parts = append(parts, strings.Join(tags, ", "))
	}
	if n, err := strconv.Atoi(q.Get("rating_min")); err == nil && n >= 1 && n <= 5 {
		parts = append(parts, strings.Repeat("★", n)+"+")
	}
	return strings.Join(parts, " ")
}

// flickrSummary counts the selection, its videos and the photos already in the account.
func (s *Server) flickrSummary(ctx context.Context, folderID string, ids []string, nsid string) (total, videos, already int, err error) {
	total = len(ids)
	for part := range slices.Chunk(ids, 500) {
		imgs, err := s.db.Q.ListImagesByIDs(ctx, sqlc.ListImagesByIDsParams{FolderID: folderID, ImageIds: part})
		if err != nil {
			return 0, 0, 0, err
		}
		for _, im := range imgs {
			if images.IsVideo(im.MimeType) {
				videos++
			}
		}
		if nsid == "" {
			continue
		}
		on, err := s.db.Q.ListFlickrPhotoImageIDs(ctx, sqlc.ListFlickrPhotoImageIDsParams{Nsid: nsid, ImageIds: part})
		if err != nil {
			return 0, 0, 0, err
		}
		already += len(on)
	}
	return total, videos, already, nil
}

// flickrRunCreate resolves the selection again, stores the run and queues it.
func (s *Server) flickrRunCreate(w http.ResponseWriter, r *http.Request) {
	exp, ok := s.prepareExport(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	sess := sessionFrom(ctx)
	user, acc, connected, err := s.flickrUser(ctx)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if !connected {
		redirect(w, r, "/flickr")
		return
	}
	opts := jobs.FlickrOptions{
		Visibility: r.PostFormValue("visibility"),
		Tags:       r.PostFormValue("tags") == "1",
		Rating:     r.PostFormValue("rating") == "1",
		Date:       r.PostFormValue("date") == "1",
	}
	if !jobs.ValidVisibility(opts.Visibility) {
		s.fail(w, r, http.StatusBadRequest, "err.bad_request")
		return
	}
	var photoset sql.NullString
	title := strings.Join(strings.Fields(r.PostFormValue("title")), " ")
	desc := strings.TrimSpace(r.PostFormValue("description"))
	if r.PostFormValue("album") == "existing" {
		id := r.PostFormValue("photoset")
		sets, err := user.ListPhotosets(ctx)
		if err != nil {
			s.log.Warn("flickr album list", "err", err, "user_id", sess.UserID)
			s.fail(w, r, http.StatusBadGateway, "flickr.unreachable")
			return
		}
		i := slices.IndexFunc(sets, func(p flickr.Photoset) bool { return p.ID == id })
		if i < 0 {
			s.fail(w, r, http.StatusBadRequest, "flickr.err_album")
			return
		}
		photoset = sql.NullString{String: id, Valid: true}
		title, desc = sets[i].Title, ""
	} else if title == "" || len([]rune(title)) > 255 || len([]rune(desc)) > 2000 {
		s.fail(w, r, http.StatusBadRequest, "flickr.err_title")
		return
	}
	ids := make([]string, len(exp.Files))
	for i, f := range exp.Files {
		ids[i] = f.ImageID
	}
	if len(ids) == 0 {
		s.fail(w, r, http.StatusBadRequest, "err.select_one")
		return
	}
	optJSON, _ := json.Marshal(opts)
	runID := domain.NewID()
	err = s.db.InTx(ctx, func(q *sqlc.Queries) error {
		if _, err := q.CreateFlickrRun(ctx, sqlc.CreateFlickrRunParams{
			ID: runID, FolderID: exp.FolderID, UserID: sess.UserID, Nsid: acc.Nsid,
			PhotosetID: photoset, AlbumTitle: title, AlbumDesc: desc, Options: string(optJSON),
		}); err != nil {
			return err
		}
		for part := range slices.Chunk(ids, 500) {
			if err := q.AddFlickrRunImages(ctx, sqlc.AddFlickrRunImagesParams{RunID: runID, FolderID: exp.FolderID, ImageIds: part}); err != nil {
				return err
			}
		}
		return s.queue.Enqueue(ctx, q, jobs.TypeFlickrExport, jobs.FlickrExportPayload{RunID: runID})
	})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.log.Info("flickr run created", "run_id", runID, "folder_id", exp.FolderID, "user_id", sess.UserID, "images", len(ids))
	redirect(w, r, "/flickr/runs/"+runID)
}

// ---- runs ----

type FlickrFailure struct {
	Name, Reason string
}

// FlickrProgress is the live part of the run page.
type FlickrProgress struct {
	RunID                                 string
	Status                                string
	Error                                 string // translated
	Total, Done, Skipped, Failed, Pending int
	Percent                               int
	Active                                bool
	AlbumURL                              string
	Failures                              []FlickrFailure
	CSRF                                  string
}

type FlickrRunPage struct {
	Run      sqlc.FlickrRun
	Folder   sqlc.Folder
	Options  jobs.FlickrOptions
	Progress FlickrProgress
}

// FlickrPanel lists the current user's recent runs of a folder.
type FlickrPanel struct {
	Enabled  bool
	FolderID string
	Runs     []sqlc.FlickrRun
}

func (s *Server) flickrPanel(ctx context.Context, folderID string) (FlickrPanel, error) {
	p := FlickrPanel{Enabled: s.flickrEnabled(), FolderID: folderID}
	if !p.Enabled {
		return p, nil
	}
	var err error
	p.Runs, err = s.db.Q.ListFolderFlickrRuns(ctx, sqlc.ListFolderFlickrRunsParams{FolderID: folderID, UserID: sessionFrom(ctx).UserID})
	return p, err
}

// flickrRun loads the run in the path if it belongs to the current user, or writes a 404.
func (s *Server) flickrRun(w http.ResponseWriter, r *http.Request) (sqlc.FlickrRun, bool) {
	run, err := s.db.Q.GetFlickrRun(r.Context(), r.PathValue("id"))
	if err == nil && run.UserID != sessionFrom(r.Context()).UserID {
		err = sql.ErrNoRows // other users' runs do not exist for them
	}
	if err != nil {
		s.notFoundOr(w, r, err)
		return run, false
	}
	return run, true
}

func (s *Server) flickrProgress(r *http.Request, run sqlc.FlickrRun) (FlickrProgress, error) {
	ctx := r.Context()
	loc := s.translator(r)
	p := FlickrProgress{RunID: run.ID, Status: run.Status, CSRF: sessionFrom(ctx).CSRFToken}
	p.Active = run.Status == "pending" || run.Status == "running"
	if run.PhotosetID.Valid {
		p.AlbumURL = "https://www.flickr.com/photos/" + url.PathEscape(run.Nsid) + "/albums/" + url.PathEscape(run.PhotosetID.String)
	}
	if run.Error.Valid {
		p.Error = flickrReason(loc.T, run.Error.String)
	}
	counts, err := s.db.Q.CountFlickrRunImages(ctx, run.ID)
	if err != nil {
		return p, err
	}
	for _, c := range counts {
		n := int(c.N)
		p.Total += n
		switch c.Status {
		case "done":
			p.Done = n
		case "skipped":
			p.Skipped = n
		case "failed":
			p.Failed = n
		case "pending":
			p.Pending = n
		}
	}
	if p.Total > 0 {
		p.Percent = (p.Total - p.Pending) * 100 / p.Total
	}
	fails, err := s.db.Q.ListFlickrRunFailures(ctx, run.ID)
	if err != nil {
		return p, err
	}
	for _, f := range fails {
		p.Failures = append(p.Failures, FlickrFailure{Name: f.Name, Reason: flickrReason(loc.T, f.Error.String)})
	}
	return p, nil
}

// flickrReason translates a stored error code; other texts are shown as they are.
func flickrReason(t func(string, ...any) string, code string) string {
	switch code {
	case jobs.FlickrErrAuth:
		return t("flickr.reason.auth")
	case jobs.FlickrErrVideo:
		return t("flickr.reason.video")
	case jobs.FlickrErrTrashed:
		return t("flickr.reason.trashed")
	case jobs.FlickrErrUnsupported:
		return t("flickr.reason.unsupported")
	case jobs.FlickrErrQuota:
		return t("flickr.reason.quota")
	case jobs.FlickrErrTooLarge:
		return t("flickr.reason.too_large")
	case jobs.FlickrErrAlbumFull:
		return t("flickr.reason.album_full")
	case jobs.FlickrErrAlbumLimit:
		return t("flickr.reason.album_limit")
	case jobs.FlickrErrUnreadable:
		return t("flickr.reason.unreadable")
	}
	return code
}

func (s *Server) flickrRunPage(w http.ResponseWriter, r *http.Request) {
	run, ok := s.flickrRun(w, r)
	if !ok {
		return
	}
	f, err := s.db.Q.GetFolder(r.Context(), run.FolderID)
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	p := FlickrRunPage{Run: run, Folder: f}
	_ = json.Unmarshal([]byte(run.Options), &p.Options)
	if p.Progress, err = s.flickrProgress(r, run); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.page(w, r, http.StatusOK, "flickr_run", run.AlbumTitle, p)
}

func (s *Server) flickrRunProgress(w http.ResponseWriter, r *http.Request) {
	run, ok := s.flickrRun(w, r)
	if !ok {
		return
	}
	p, err := s.flickrProgress(r, run)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.fragment(w, r, "flickr_progress", p)
}

func (s *Server) flickrRunCancel(w http.ResponseWriter, r *http.Request) {
	run, ok := s.flickrRun(w, r)
	if !ok {
		return
	}
	if _, err := s.db.Q.CancelFlickrRun(r.Context(), sqlc.CancelFlickrRunParams{
		FinishedAt: sql.NullString{String: database.Time(time.Now()), Valid: true}, ID: run.ID,
	}); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.log.Info("flickr run cancelled", "run_id", run.ID, "user_id", run.UserID)
	redirect(w, r, "/flickr/runs/"+run.ID)
}

// flickrRunReopen sends a run's photos again: only the failed ones (retry),
// or all of them (update on Flickr: photos already there are not uploaded
// again, only their changed tags and dates are pushed).
func (s *Server) flickrRunReopen(all bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		run, ok := s.flickrRun(w, r)
		if !ok {
			return
		}
		ctx := r.Context()
		err := s.db.InTx(ctx, func(q *sqlc.Queries) error {
			var err error
			if all {
				_, err = q.ResetSentFlickrRunImages(ctx, run.ID)
			} else {
				_, err = q.ResetFailedFlickrRunImages(ctx, run.ID)
			}
			if err != nil {
				return err
			}
			gen, err := q.ReopenFlickrRun(ctx, run.ID)
			if errors.Is(err, sql.ErrNoRows) {
				return nil // still sending: the running job picks the photos up
			}
			if err != nil {
				return err
			}
			return s.queue.Enqueue(ctx, q, jobs.TypeFlickrExport, jobs.FlickrExportPayload{RunID: run.ID, Gen: gen})
		})
		if err != nil {
			s.serverError(w, r, err)
			return
		}
		s.log.Info("flickr run reopened", "run_id", run.ID, "user_id", run.UserID, "all", all)
		redirect(w, r, "/flickr/runs/"+run.ID)
	}
}
