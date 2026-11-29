// Package flickr is a small client for the parts of the Flickr API that the
// Flickr export uses: the OAuth 1.0a connect flow, photo upload, albums
// (photosets), dates, tags and location. All base URLs are configurable so
// tests can run against an httptest server.
package flickr

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

// Default endpoints.
const (
	DefaultOAuthURL  = "https://www.flickr.com/services/oauth"
	DefaultRESTURL   = "https://api.flickr.com/services/rest/"
	DefaultUploadURL = "https://up.flickr.com/services/upload/"
	// AppsURL is where users can revoke the access they granted.
	AppsURL = "https://www.flickr.com/account/sharing"
)

// Error kinds. Every error returned by an API call wraps one of these when the
// cause is known, so callers can decide with errors.Is.
var (
	// ErrAuth means the token is revoked or invalid, or the key is wrong:
	// retrying cannot help until the user reconnects.
	ErrAuth = errors.New("flickr: not authorized")
	// ErrNotFound means the photo or album does not exist (any more).
	ErrNotFound = errors.New("flickr: not found")
	// ErrAlreadyInSet is returned by AddPhoto when the photo is in the album already.
	ErrAlreadyInSet = errors.New("flickr: photo already in album")
	// ErrUnsupportedType means Flickr did not accept the file type.
	ErrUnsupportedType = errors.New("flickr: file type not accepted")
	// ErrQuota means the account cannot take more uploads.
	ErrQuota = errors.New("flickr: upload limit reached")
	// ErrTooLarge means the file exceeds Flickr's size limit.
	ErrTooLarge = errors.New("flickr: file too large")
	// ErrAlbumFull means the album holds the maximum number of photos.
	ErrAlbumFull = errors.New("flickr: album is full")
	// ErrInvalidDate means Flickr refused a date taken (e.g. in the future).
	ErrInvalidDate = errors.New("flickr: invalid date taken")
	// ErrTooManyAlbums means the account cannot create more albums.
	ErrTooManyAlbums = errors.New("flickr: album limit reached")
	// ErrTooManyTags means the photo has the maximum number of tags.
	ErrTooManyTags = errors.New("flickr: too many tags")
	// ErrLocationRefused means Flickr did not take the position: invalid
	// coordinates, or the user has no default location privacy set up.
	ErrLocationRefused = errors.New("flickr: location not accepted")
	// ErrRateLimited means too many calls; try again later.
	ErrRateLimited = errors.New("flickr: rate limited")
	// ErrUnavailable means Flickr is temporarily unavailable; try again later.
	ErrUnavailable = errors.New("flickr: service unavailable")
)

// APIError is an error answer from Flickr.
type APIError struct {
	Method  string
	Status  int // HTTP status
	Code    int // Flickr error code, 0 if none
	Message string
	Kind    error // one of the Err* values, or nil
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	if e.Code != 0 {
		return fmt.Sprintf("flickr %s: %s (code %d)", e.Method, msg, e.Code)
	}
	return fmt.Sprintf("flickr %s: %s (HTTP %d)", e.Method, msg, e.Status)
}

func (e *APIError) Unwrap() error { return e.Kind }

// Temporary reports whether err is worth retrying later.
func Temporary(err error) bool {
	return errors.Is(err, ErrRateLimited) || errors.Is(err, ErrUnavailable)
}

// Config configures an App.
type Config struct {
	Key, Secret string
	// Endpoints; empty means the Flickr defaults.
	OAuthURL, RESTURL, UploadURL string
	HTTP                         *http.Client
	// CallsPerHour caps the calls made with this key (Flickr counts them per
	// key, across all users). 0 means DefaultCallsPerHour, negative no limit.
	CallsPerHour int
}

// DefaultCallsPerHour stays below Flickr's limit of 3600 calls per hour and
// key, leaving room for the account pages.
const DefaultCallsPerHour = 3000

// App is the registered Flickr application (API key and secret).
type App struct {
	cfg   Config
	limit *rate.Limiter // nil = unlimited
	now   func() time.Time
	nonce func() string
}

func New(cfg Config) *App {
	if cfg.OAuthURL == "" {
		cfg.OAuthURL = DefaultOAuthURL
	}
	if cfg.RESTURL == "" {
		cfg.RESTURL = DefaultRESTURL
	}
	if cfg.UploadURL == "" {
		cfg.UploadURL = DefaultUploadURL
	}
	if cfg.HTTP == nil {
		// No overall timeout: uploads of large originals take long. Calls use
		// their context for deadlines.
		cfg.HTTP = &http.Client{}
	}
	a := &App{cfg: cfg, now: time.Now, nonce: randomNonce}
	if cfg.CallsPerHour == 0 {
		cfg.CallsPerHour = DefaultCallsPerHour
	}
	if cfg.CallsPerHour > 0 {
		a.limit = rate.NewLimiter(rate.Limit(float64(cfg.CallsPerHour)/3600), 20)
	}
	return a
}

// wait blocks until the hourly call budget allows another call.
func (a *App) wait(ctx context.Context) error {
	if a.limit == nil {
		return nil
	}
	return a.limit.Wait(ctx)
}

func randomNonce() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Token is an OAuth token and its secret (a request token during the connect
// flow, an access token afterwards).
type Token struct {
	Token, Secret string
}

// Account is a connected Flickr account.
type Account struct {
	NSID     string // Flickr user id
	Username string
	Token    Token
}

// sign adds the OAuth parameters and the signature to params.
func (a *App) sign(method, rawURL string, params url.Values, tok Token) {
	params.Set("oauth_consumer_key", a.cfg.Key)
	params.Set("oauth_nonce", a.nonce())
	params.Set("oauth_signature_method", "HMAC-SHA1")
	params.Set("oauth_timestamp", strconv.FormatInt(a.now().Unix(), 10))
	params.Set("oauth_version", "1.0")
	if tok.Token != "" {
		params.Set("oauth_token", tok.Token)
	}
	params.Del("oauth_signature")
	params.Set("oauth_signature", signature(baseString(method, rawURL, params), a.cfg.Secret, tok.Secret))
}

// oauthCall performs a signed GET against one of the OAuth endpoints, whose
// answers are form encoded.
func (a *App) oauthCall(ctx context.Context, endpoint string, params url.Values, tok Token) (url.Values, error) {
	u := a.cfg.OAuthURL + "/" + endpoint
	if err := a.wait(ctx); err != nil {
		return nil, err
	}
	a.sign(http.MethodGet, u, params, tok)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u+"?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.cfg.HTTP.Do(req)
	if err != nil {
		return nil, transportError(endpoint, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, fmt.Errorf("flickr %s: %w", endpoint, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, httpError(endpoint, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return url.ParseQuery(string(body))
}

// RequestToken starts the connect flow. callback is where Flickr sends the
// user back to.
func (a *App) RequestToken(ctx context.Context, callback string) (Token, error) {
	v, err := a.oauthCall(ctx, "request_token", url.Values{"oauth_callback": {callback}}, Token{})
	if err != nil {
		return Token{}, err
	}
	t := Token{Token: v.Get("oauth_token"), Secret: v.Get("oauth_token_secret")}
	if t.Token == "" || t.Secret == "" {
		return Token{}, errors.New("flickr request_token: incomplete answer")
	}
	return t, nil
}

// AuthorizeURL is the page where the user grants write access.
func (a *App) AuthorizeURL(requestToken string) string {
	return a.cfg.OAuthURL + "/authorize?" + url.Values{"oauth_token": {requestToken}, "perms": {"write"}}.Encode()
}

// AccessToken finishes the connect flow with the verifier Flickr passed to the callback.
func (a *App) AccessToken(ctx context.Context, req Token, verifier string) (Account, error) {
	v, err := a.oauthCall(ctx, "access_token", url.Values{"oauth_verifier": {verifier}}, req)
	if err != nil {
		return Account{}, err
	}
	acc := Account{
		NSID: v.Get("user_nsid"), Username: v.Get("username"),
		Token: Token{Token: v.Get("oauth_token"), Secret: v.Get("oauth_token_secret")},
	}
	if acc.NSID == "" || acc.Token.Token == "" || acc.Token.Secret == "" {
		return Account{}, errors.New("flickr access_token: incomplete answer")
	}
	if acc.Username == "" {
		acc.Username = acc.NSID
	}
	return acc, nil
}

// User returns a client acting as the owner of tok.
func (a *App) User(tok Token) *User { return &User{app: a, tok: tok} }

// User makes calls on behalf of one connected account.
type User struct {
	app *App
	tok Token
}

// rest calls an API method and decodes the JSON answer into out (may be nil).
// codes maps method-specific error codes to error kinds.
func (u *User) rest(ctx context.Context, method string, params url.Values, out any, codes map[int]error) error {
	if params == nil {
		params = url.Values{}
	}
	params.Set("method", method)
	params.Set("format", "json")
	params.Set("nojsoncallback", "1")
	endpoint := u.app.cfg.RESTURL
	if err := u.app.wait(ctx); err != nil {
		return err
	}
	u.app.sign(http.MethodPost, endpoint, params, u.tok)

	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(params.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := u.app.cfg.HTTP.Do(req)
	if err != nil {
		return transportError(method, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("flickr %s: %w", method, err)
	}
	if resp.StatusCode != http.StatusOK {
		return httpError(method, resp.StatusCode, "")
	}
	var st struct {
		Stat    string `json:"stat"`
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &st); err != nil {
		return fmt.Errorf("flickr %s: decode answer: %w", method, err)
	}
	if st.Stat != "ok" {
		return apiError(method, resp.StatusCode, st.Code, st.Message, codes)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("flickr %s: decode answer: %w", method, err)
	}
	return nil
}

// globalCodes are the error codes every method can return.
var globalCodes = map[int]error{
	95: ErrAuth, 96: ErrAuth, 97: ErrAuth, 98: ErrAuth, 99: ErrAuth, 100: ErrAuth,
	105: ErrUnavailable, 106: ErrUnavailable,
}

func apiError(method string, status, code int, msg string, codes map[int]error) *APIError {
	e := &APIError{Method: method, Status: status, Code: code, Message: msg}
	if k, ok := codes[code]; ok {
		e.Kind = k
	} else {
		e.Kind = globalCodes[code]
	}
	return e
}

// transportError wraps a failed request (network trouble) as temporary.
// Context cancellation is passed on as it is.
func transportError(method string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("flickr %s: %w", method, err)
	}
	return fmt.Errorf("flickr %s: %w: %w", method, ErrUnavailable, err)
}

func httpError(method string, status int, msg string) *APIError {
	e := &APIError{Method: method, Status: status, Message: msg}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		e.Kind = ErrAuth
	case status == http.StatusTooManyRequests:
		e.Kind = ErrRateLimited
	case status >= 500:
		e.Kind = ErrUnavailable
	}
	return e
}

type content struct {
	Content string `json:"_content"`
}

// Login returns the account the token belongs to (flickr.test.login).
func (u *User) Login(ctx context.Context) (nsid, username string, err error) {
	var out struct {
		User struct {
			ID       string  `json:"id"`
			Username content `json:"username"`
		} `json:"user"`
	}
	if err := u.rest(ctx, "flickr.test.login", nil, &out, nil); err != nil {
		return "", "", err
	}
	return out.User.ID, out.User.Username.Content, nil
}

// Photoset is one of the user's albums.
type Photoset struct {
	ID     string
	Title  string
	Photos int // photos and videos
}

// flexInt decodes numbers that Flickr sends either as number or as string.
type flexInt int

func (n *flexInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*n = 0
		return nil
	}
	v, err := strconv.Atoi(s)
	*n = flexInt(v)
	return err
}

// ListPhotosets returns all albums of the user, as Flickr orders them.
func (u *User) ListPhotosets(ctx context.Context) ([]Photoset, error) {
	var sets []Photoset
	for page := 1; ; page++ {
		var out struct {
			Photosets struct {
				Page     flexInt `json:"page"`
				Pages    flexInt `json:"pages"`
				Photoset []struct {
					ID     string  `json:"id"`
					Title  content `json:"title"`
					Photos flexInt `json:"photos"`
					Videos flexInt `json:"videos"`
				} `json:"photoset"`
			} `json:"photosets"`
		}
		params := url.Values{"per_page": {"500"}, "page": {strconv.Itoa(page)}}
		if err := u.rest(ctx, "flickr.photosets.getList", params, &out, nil); err != nil {
			return nil, err
		}
		for _, p := range out.Photosets.Photoset {
			sets = append(sets, Photoset{ID: p.ID, Title: p.Title.Content, Photos: int(p.Photos + p.Videos)})
		}
		if int(out.Photosets.Pages) <= page || len(out.Photosets.Photoset) == 0 || page >= 50 {
			return sets, nil
		}
	}
}

// CreatePhotoset creates an album; Flickr requires its first (primary) photo.
func (u *User) CreatePhotoset(ctx context.Context, title, description, primaryPhotoID string) (string, error) {
	var out struct {
		Photoset struct {
			ID string `json:"id"`
		} `json:"photoset"`
	}
	params := url.Values{"title": {title}, "description": {description}, "primary_photo_id": {primaryPhotoID}}
	// 1: no title, 2: photo not found, 3: too many photosets.
	if err := u.rest(ctx, "flickr.photosets.create", params, &out, map[int]error{2: ErrNotFound, 3: ErrTooManyAlbums}); err != nil {
		return "", err
	}
	if out.Photoset.ID == "" {
		return "", errors.New("flickr flickr.photosets.create: no album id in answer")
	}
	return out.Photoset.ID, nil
}

// AddPhoto adds a photo to an album. ErrAlreadyInSet is returned when it is
// there already; ErrNotFound when the album or the photo does not exist.
func (u *User) AddPhoto(ctx context.Context, photosetID, photoID string) error {
	params := url.Values{"photoset_id": {photosetID}, "photo_id": {photoID}}
	return u.rest(ctx, "flickr.photosets.addPhoto", params, nil, map[int]error{
		1: ErrNotFound, 2: ErrNotFound, 3: ErrAlreadyInSet, 10: ErrAlbumFull,
	})
}

// PhotosetMissing reports whether err from AddPhoto means the album (rather
// than the photo) is gone.
func PhotosetMissing(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Method == "flickr.photosets.addPhoto" && ae.Code == 1
}

// DateLayout is the format of date_taken: a wall-clock time without zone.
const DateLayout = "2006-01-02 15:04:05"

// SetDates sets when the photo was taken. t is a wall-clock time; its zone is ignored.
func (u *User) SetDates(ctx context.Context, photoID string, t time.Time) error {
	params := url.Values{"photo_id": {photoID}, "date_taken": {t.Format(DateLayout)}, "date_taken_granularity": {"0"}}
	// 5: invalid date taken format, 6: invalid date taken (future or too far back).
	return u.rest(ctx, "flickr.photos.setDates", params, nil, map[int]error{1: ErrNotFound, 5: ErrInvalidDate, 6: ErrInvalidDate})
}

// SetTags replaces the tags of a photo.
func (u *User) SetTags(ctx context.Context, photoID string, tags []string) error {
	params := url.Values{"photo_id": {photoID}, "tags": {TagString(tags)}}
	return u.rest(ctx, "flickr.photos.setTags", params, nil, map[int]error{1: ErrNotFound, 2: ErrTooManyTags})
}

// SetLocation sets the position of a photo.
func (u *User) SetLocation(ctx context.Context, photoID string, lat, lon float64) error {
	params := url.Values{
		"photo_id": {photoID},
		"lat":      {strconv.FormatFloat(lat, 'f', 6, 64)},
		"lon":      {strconv.FormatFloat(lon, 'f', 6, 64)},
	}
	// 3/4: invalid latitude/longitude, 5: invalid accuracy, 6: server error,
	// 7: the user has not set default viewing settings for location data.
	return u.rest(ctx, "flickr.photos.geo.setLocation", params, nil, map[int]error{
		1: ErrNotFound, 3: ErrLocationRefused, 4: ErrLocationRefused, 5: ErrLocationRefused,
		6: ErrUnavailable, 7: ErrLocationRefused,
	})
}

// TagString joins tags as Flickr expects them: space separated, tags
// containing spaces in double quotes. Quotes inside a tag are dropped.
func TagString(tags []string) string {
	parts := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.Join(strings.Fields(strings.ReplaceAll(t, `"`, "")), " ")
		if t == "" {
			continue
		}
		if strings.Contains(t, " ") {
			t = `"` + t + `"`
		}
		parts = append(parts, t)
	}
	return strings.Join(parts, " ")
}

// Visibility of an uploaded photo.
type Visibility struct {
	Public, Friends, Family bool
	// Hidden keeps the photo out of public searches.
	Hidden bool
}

// UploadOptions are the metadata sent with an upload.
type UploadOptions struct {
	Title, Description string
	Tags               []string
	Visibility         Visibility
}

func boolParam(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

// switchWriter lets the multipart writer write the part headers and the
// closing boundary into different buffers.
type switchWriter struct{ w io.Writer }

func (s *switchWriter) Write(p []byte) (int, error) { return s.w.Write(p) }

// Upload sends a photo of the given size, read from r, and returns the new
// photo id. The file is streamed: only the form fields are buffered.
func (u *User) Upload(ctx context.Context, r io.Reader, filename string, size int64, opts UploadOptions) (string, error) {
	const method = "upload"
	params := url.Values{
		"title":        {opts.Title},
		"description":  {opts.Description},
		"tags":         {TagString(opts.Tags)},
		"is_public":    {boolParam(opts.Visibility.Public)},
		"is_friend":    {boolParam(opts.Visibility.Friends)},
		"is_family":    {boolParam(opts.Visibility.Family)},
		"safety_level": {"1"},
		"content_type": {"1"},
		"hidden":       {"1"},
	}
	if opts.Visibility.Hidden {
		params.Set("hidden", "2")
	}
	endpoint := u.app.cfg.UploadURL
	if err := u.app.wait(ctx); err != nil {
		return "", err
	}
	// The photo itself is not part of the signature.
	u.app.sign(http.MethodPost, endpoint, params, u.tok)

	var head, tail bytes.Buffer
	sw := &switchWriter{&head}
	mw := multipart.NewWriter(sw)
	for k, vs := range params {
		for _, v := range vs {
			if err := mw.WriteField(k, v); err != nil {
				return "", err
			}
		}
	}
	if _, err := mw.CreateFormFile("photo", filename); err != nil {
		return "", err
	}
	sw.w = &tail
	if err := mw.Close(); err != nil {
		return "", err
	}
	body := io.MultiReader(&head, io.LimitReader(r, size), &tail)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return "", err
	}
	req.ContentLength = int64(head.Len()) + size + int64(tail.Len())
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := u.app.cfg.HTTP.Do(req)
	if err != nil {
		return "", transportError(method, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("flickr upload: %w", err)
	}
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		return "", &APIError{Method: method, Status: resp.StatusCode, Kind: ErrTooLarge}
	}
	if resp.StatusCode != http.StatusOK {
		return "", httpError(method, resp.StatusCode, "")
	}
	return parseUploadAnswer(data, resp.StatusCode)
}

// parseUploadAnswer reads the upload's XML answer: <rsp stat="ok"> with a
// <photoid>, a bare <photoid> (as the docs show it), or <rsp stat="fail">
// with an <err>.
func parseUploadAnswer(data []byte, status int) (string, error) {
	var rsp struct {
		XMLName xml.Name
		Stat    string `xml:"stat,attr"`
		Content string `xml:",chardata"`
		PhotoID string `xml:"photoid"`
		Err     *struct {
			Code int    `xml:"code,attr"`
			Msg  string `xml:"msg,attr"`
		} `xml:"err"`
	}
	if err := xml.Unmarshal(data, &rsp); err != nil {
		return "", fmt.Errorf("flickr upload: decode answer: %w", err)
	}
	if rsp.XMLName.Local == "photoid" {
		rsp.PhotoID = rsp.Content
	} else if rsp.Stat != "ok" {
		e := apiError("upload", status, 0, "upload failed", uploadCodes)
		if rsp.Err != nil {
			e = apiError("upload", status, rsp.Err.Code, rsp.Err.Msg, uploadCodes)
		}
		return "", e
	}
	id := strings.TrimSpace(rsp.PhotoID)
	if id == "" {
		return "", errors.New("flickr upload: no photo id in answer")
	}
	return id, nil
}

// uploadCodes are the upload API's own error codes.
var uploadCodes = map[int]error{
	5:  ErrUnsupportedType, // Filetype was not recognised
	6:  ErrQuota,           // Upload limit reached (free account)
	8:  ErrTooLarge,        // Filesize was too large
	14: ErrRateLimited,     // Server at capacity (the answer suggests a wait time)
}
