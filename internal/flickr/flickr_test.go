package flickr

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The worked example of RFC 5849-style HMAC-SHA1 signing that Twitter
// documents ("Creating a signature"); Flickr uses the same algorithm.
func TestSignatureKnownVector(t *testing.T) {
	params := url.Values{
		"status":                 {"Hello Ladies + Gentlemen, a signed OAuth request!"},
		"include_entities":       {"true"},
		"oauth_consumer_key":     {"xvz1evFS4wEEPTGEFPHBog"},
		"oauth_nonce":            {"kYjzVBB8Y0ZFabxSWbWovY3uYSQ2pTgmZeNu2VS4cg"},
		"oauth_signature_method": {"HMAC-SHA1"},
		"oauth_timestamp":        {"1318622958"},
		"oauth_token":            {"370773112-GmHxMAgYyLbNEtIKZeRNFsMKPR9EyMZeS9weJAEb"},
		"oauth_version":          {"1.0"},
	}
	base := baseString("POST", "https://api.twitter.com/1.1/statuses/update.json", params)
	wantBase := "POST&https%3A%2F%2Fapi.twitter.com%2F1.1%2Fstatuses%2Fupdate.json&include_entities%3Dtrue%26oauth_consumer_key%3Dxvz1evFS4wEEPTGEFPHBog%26oauth_nonce%3DkYjzVBB8Y0ZFabxSWbWovY3uYSQ2pTgmZeNu2VS4cg%26oauth_signature_method%3DHMAC-SHA1%26oauth_timestamp%3D1318622958%26oauth_token%3D370773112-GmHxMAgYyLbNEtIKZeRNFsMKPR9EyMZeS9weJAEb%26oauth_version%3D1.0%26status%3DHello%2520Ladies%2520%252B%2520Gentlemen%252C%2520a%2520signed%2520OAuth%2520request%2521"
	if base != wantBase {
		t.Fatalf("base string\n got %s\nwant %s", base, wantBase)
	}
	got := signature(base, "kAcSOqF21Fu85e7zjz7ZN2U4ZRhfV3WpwPAoE3Z7kBw", "LswwdoUaIvS8ltyTt5jkRh4J50vUPVVHtR2YPi5kE")
	if want := "hCtSmYh+iHYCEqBWrE7C7hYmtUk="; got != want {
		t.Fatalf("signature = %s, want %s", got, want)
	}
}

func TestTagString(t *testing.T) {
	got := TagString([]string{"ceremony", "first dance", ` "odd" `, "", "photocollect:rating=4"})
	if want := `ceremony "first dance" odd photocollect:rating=4`; got != want {
		t.Fatalf("TagString = %q, want %q", got, want)
	}
}

// verify checks the OAuth signature of a request the way Flickr would.
func verify(t *testing.T, method, rawURL string, params url.Values, consumerSecret, tokenSecret string) {
	t.Helper()
	sig := params.Get("oauth_signature")
	p := url.Values{}
	for k, v := range params {
		if k != "oauth_signature" {
			p[k] = v
		}
	}
	if want := signature(baseString(method, rawURL, p), consumerSecret, tokenSecret); sig != want {
		t.Errorf("bad signature %q, want %q", sig, want)
	}
}

func newTestApp(t *testing.T, h http.Handler) (*App, *httptest.Server) {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	a := New(Config{Key: "key", Secret: "secret", OAuthURL: srv.URL + "/oauth", RESTURL: srv.URL + "/rest/", UploadURL: srv.URL + "/upload/", CallsPerHour: -1})
	a.now = func() time.Time { return time.Unix(1700000000, 0) }
	return a, srv
}

func TestConnectFlow(t *testing.T) {
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/request_token", func(w http.ResponseWriter, r *http.Request) {
		verify(t, "GET", srvURL+"/oauth/request_token", r.URL.Query(), "secret", "")
		if r.URL.Query().Get("oauth_callback") != "https://app.test/flickr/callback" {
			t.Errorf("callback = %q", r.URL.Query().Get("oauth_callback"))
		}
		fmt.Fprint(w, "oauth_callback_confirmed=true&oauth_token=req&oauth_token_secret=reqsecret")
	})
	mux.HandleFunc("/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		verify(t, "GET", srvURL+"/oauth/access_token", r.URL.Query(), "secret", "reqsecret")
		if r.URL.Query().Get("oauth_verifier") != "ver" || r.URL.Query().Get("oauth_token") != "req" {
			t.Errorf("query = %v", r.URL.Query())
		}
		fmt.Fprint(w, "fullname=Jane%20Doe&oauth_token=acc&oauth_token_secret=accsecret&user_nsid=12345%40N01&username=jane")
	})
	a, srv := newTestApp(t, mux)
	srvURL = srv.URL
	ctx := context.Background()
	req, err := a.RequestToken(ctx, "https://app.test/flickr/callback")
	if err != nil {
		t.Fatal(err)
	}
	if req != (Token{"req", "reqsecret"}) {
		t.Fatalf("request token = %+v", req)
	}
	if u := a.AuthorizeURL("req"); !strings.Contains(u, "perms=write") || !strings.Contains(u, "oauth_token=req") {
		t.Fatalf("authorize URL = %s", u)
	}
	acc, err := a.AccessToken(ctx, req, "ver")
	if err != nil {
		t.Fatal(err)
	}
	if acc.NSID != "12345@N01" || acc.Username != "jane" || acc.Token != (Token{"acc", "accsecret"}) {
		t.Fatalf("account = %+v", acc)
	}
}

func TestRESTErrors(t *testing.T) {
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		verify(t, "POST", srvURL+"/rest/", r.PostForm, "secret", "tsecret")
		switch r.PostForm.Get("method") {
		case "flickr.photosets.addPhoto":
			switch r.PostForm.Get("photo_id") {
			case "in":
				fmt.Fprint(w, `{"stat":"fail","code":3,"message":"Photo already in set"}`)
			case "gone":
				fmt.Fprint(w, `{"stat":"fail","code":2,"message":"Photo not found"}`)
			case "noset":
				fmt.Fprint(w, `{"stat":"fail","code":1,"message":"Photoset not found"}`)
			default:
				fmt.Fprint(w, `{"stat":"ok"}`)
			}
		case "flickr.photos.setTags":
			fmt.Fprint(w, `{"stat":"fail","code":98,"message":"Invalid auth token"}`)
		case "flickr.photos.setDates":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "flickr.photosets.getList":
			if r.PostForm.Get("page") == "1" {
				fmt.Fprint(w, `{"photosets":{"page":1,"pages":2,"photoset":[{"id":"s1","photos":"3","videos":1,"title":{"_content":"Wedding"}}]},"stat":"ok"}`)
			} else {
				fmt.Fprint(w, `{"photosets":{"page":"2","pages":"2","photoset":[{"id":"s2","photos":0,"videos":0,"title":{"_content":"Trip"}}]},"stat":"ok"}`)
			}
		}
	})
	a, srv := newTestApp(t, mux)
	srvURL = srv.URL
	u := a.User(Token{"tok", "tsecret"})
	ctx := context.Background()

	if err := u.AddPhoto(ctx, "s", "ok"); err != nil {
		t.Fatal(err)
	}
	if err := u.AddPhoto(ctx, "s", "in"); !errors.Is(err, ErrAlreadyInSet) {
		t.Fatalf("already in set: %v", err)
	}
	if err := u.AddPhoto(ctx, "s", "gone"); !errors.Is(err, ErrNotFound) || PhotosetMissing(err) {
		t.Fatalf("photo gone: %v", err)
	}
	if err := u.AddPhoto(ctx, "s", "noset"); !errors.Is(err, ErrNotFound) || !PhotosetMissing(err) {
		t.Fatalf("set gone: %v", err)
	}
	if err := u.SetTags(ctx, "p", []string{"a"}); !errors.Is(err, ErrAuth) {
		t.Fatalf("revoked: %v", err)
	}
	if err := u.SetDates(ctx, "p", time.Now()); !Temporary(err) {
		t.Fatalf("503 should be temporary: %v", err)
	}
	sets, err := u.ListPhotosets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(sets) != 2 || sets[0] != (Photoset{"s1", "Wedding", 4}) || sets[1].ID != "s2" {
		t.Fatalf("sets = %+v", sets)
	}
}

// chunkReader produces a file of the given size; the upload must read it in
// many small calls (streamed), not buffer it at once.
type chunkReader struct {
	remaining int64
	reads     int
}

func (c *chunkReader) Read(p []byte) (int, error) {
	if c.remaining == 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > c.remaining {
		p = p[:c.remaining]
	}
	for i := range p {
		p[i] = 'x'
	}
	c.remaining -= int64(len(p))
	c.reads++
	return len(p), nil
}

func TestUpload(t *testing.T) {
	var srvURL string
	const size = 3 << 20
	mux := http.NewServeMux()
	mux.HandleFunc("/upload/", func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength <= size {
			t.Errorf("content length %d not announced", r.ContentLength)
		}
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mr := multipart.NewReader(r.Body, params["boundary"])
		fields := url.Values{}
		var fileSize int64
		var filename string
		for {
			p, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if p.FormName() == "photo" {
				filename = p.FileName()
				fileSize, _ = io.Copy(io.Discard, p)
				continue
			}
			b, _ := io.ReadAll(p)
			fields.Add(p.FormName(), string(b))
		}
		verify(t, "POST", srvURL+"/upload/", fields, "secret", "tsecret")
		if fileSize != size || filename != "IMG_1.jpg" {
			t.Errorf("file %q of %d bytes", filename, fileSize)
		}
		if fields.Get("is_public") != "0" || fields.Get("hidden") != "2" || fields.Get("tags") != `a "b c"` || fields.Get("title") != "IMG_1" {
			t.Errorf("fields = %v", fields)
		}
		if fields.Get("description") == "heic" {
			fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8" ?><rsp stat="fail"><err code="5" msg="Filetype was not recognised" /></rsp>`)
			return
		}
		fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8" ?>
<rsp stat="ok">
<photoid>1234</photoid>
</rsp>`)
	})
	a, srv := newTestApp(t, mux)
	srvURL = srv.URL
	u := a.User(Token{"tok", "tsecret"})
	opts := UploadOptions{Title: "IMG_1", Tags: []string{"a", "b c"}, Visibility: Visibility{Hidden: true}}
	cr := &chunkReader{remaining: size}
	id, err := u.Upload(context.Background(), cr, "IMG_1.jpg", size, opts)
	if err != nil {
		t.Fatal(err)
	}
	if id != "1234" {
		t.Fatalf("photo id = %q", id)
	}
	if cr.reads < 2 {
		t.Fatalf("file read in %d calls; expected streaming", cr.reads)
	}
	opts.Description = "heic"
	_, err = u.Upload(context.Background(), &chunkReader{remaining: size}, "IMG_1.jpg", size, opts)
	if !errors.Is(err, ErrUnsupportedType) {
		t.Fatalf("unsupported type: %v", err)
	}
}

// The base string of Flickr's own example (auth.oauth docs). The docs do not
// give the consumer secret, so only the base string can be checked.
func TestBaseStringFlickrExample(t *testing.T) {
	params := url.Values{
		"oauth_nonce":            {"95613465"},
		"oauth_timestamp":        {"1305586162"},
		"oauth_consumer_key":     {"653e7a6ecc1d528c516cc8f92cf98611"},
		"oauth_signature_method": {"HMAC-SHA1"},
		"oauth_version":          {"1.0"},
		"oauth_callback":         {"http://www.example.com"},
	}
	got := baseString("GET", "https://www.flickr.com/services/oauth/request_token", params)
	want := "GET&https%3A%2F%2Fwww.flickr.com%2Fservices%2Foauth%2Frequest_token&oauth_callback%3Dhttp%253A%252F%252Fwww.example.com%26oauth_consumer_key%3D653e7a6ecc1d528c516cc8f92cf98611%26oauth_nonce%3D95613465%26oauth_signature_method%3DHMAC-SHA1%26oauth_timestamp%3D1305586162%26oauth_version%3D1.0"
	if got != want {
		t.Fatalf("base string\n got %s\nwant %s", got, want)
	}
}

// Error codes as documented by Flickr for upload, photosets.addPhoto and photos.setDates.
func TestDocumentedErrorCodes(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		switch r.PostForm.Get("method") {
		case "flickr.photosets.addPhoto":
			fmt.Fprint(w, `{"stat":"fail","code":10,"message":"Maximum number of photos in set"}`)
		case "flickr.photos.setDates":
			fmt.Fprint(w, `{"stat":"fail","code":6,"message":"Invalid Date Taken"}`)
		}
	})
	mux.HandleFunc("/upload/", func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		fmt.Fprint(w, `<rsp stat="fail"><err code="14" msg="Auto Upload disabled for Non pro User/Server at capacity" /></rsp>`)
	})
	a, _ := newTestApp(t, mux)
	u := a.User(Token{"tok", "tsecret"})
	ctx := context.Background()
	if err := u.AddPhoto(ctx, "s", "p"); !errors.Is(err, ErrAlbumFull) {
		t.Errorf("album full: %v", err)
	}
	if err := u.SetDates(ctx, "p", time.Now()); !errors.Is(err, ErrInvalidDate) {
		t.Errorf("invalid date: %v", err)
	}
	if _, err := u.Upload(ctx, strings.NewReader("x"), "a.jpg", 1, UploadOptions{}); !Temporary(err) {
		t.Errorf("server at capacity should be temporary: %v", err)
	}
}

func TestParseUploadAnswer(t *testing.T) {
	for _, tc := range []struct{ body, id string }{
		{`<?xml version="1.0" encoding="utf-8" ?><rsp stat="ok"><photoid>1234</photoid></rsp>`, "1234"},
		{`<photoid>5678</photoid>`, "5678"}, // as the docs show it
	} {
		if id, err := parseUploadAnswer([]byte(tc.body), 200); err != nil || id != tc.id {
			t.Errorf("%s: %q %v", tc.body, id, err)
		}
	}
	_, err := parseUploadAnswer([]byte(`<rsp stat="fail"><err code="6" msg="Upload limit reached" /></rsp>`), 200)
	if !errors.Is(err, ErrQuota) {
		t.Errorf("fail answer: %v", err)
	}
	if _, err := parseUploadAnswer([]byte(`<rsp stat="ok"></rsp>`), 200); err == nil {
		t.Error("an answer without photo id must fail")
	}
}

func TestCallsPerHourLimit(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/rest/", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"stat":"ok"}`) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	a := New(Config{Key: "k", Secret: "s", RESTURL: srv.URL + "/rest/", CallsPerHour: 3600})
	u := a.User(Token{"t", "s"})
	ctx := context.Background()
	for i := range 20 { // the burst
		if err := u.SetTags(ctx, "p", nil); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if err := u.SetTags(short, "p", nil); err == nil {
		t.Fatal("call beyond the budget did not wait")
	}
}
