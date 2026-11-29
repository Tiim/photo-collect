// Package flickrtest is an in-memory fake of the Flickr API parts the export
// uses, for tests. It does not check OAuth signatures (the client tests do).
package flickrtest

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tiim/photo-collect/internal/flickr"
)

// The account every token belongs to.
const (
	NSID     = "1234@N01"
	Username = "jane"
)

// Photo is an uploaded photo.
type Photo struct {
	ID, Filename, Title, Tags string
	Size                      int64
	Public, Friend, Family    bool
	Hidden                    string
	DateTaken                 string
	Lat, Lon                  string
}

// Set is an album.
type Set struct {
	ID, Title, Description string
	Photos                 []string
}

type Server struct {
	*httptest.Server
	mu         sync.Mutex
	next       int
	photos     map[string]*Photo
	sets       map[string]*Set
	setOrder   []string
	calls      map[string]int
	RejectHEIC bool // answer HEIC uploads with "file type not recognised"
	Revoked    bool // answer every call with "invalid auth token"
	// NoGeoPerms answers geo.setLocation with code 7 (no default location
	// privacy set up); MaxSets limits how many albums can exist (0 = no limit).
	NoGeoPerms bool
	MaxSets    int
	// FailUpload, if set, is called for each upload; a non-zero code fails it.
	FailUpload func(filename string) (code int, msg string)
}

func New(t *testing.T) *Server {
	s := &Server{next: 1000, photos: map[string]*Photo{}, sets: map[string]*Set{}, calls: map[string]int{}}
	mux := http.NewServeMux()
	mux.HandleFunc("/oauth/request_token", func(w http.ResponseWriter, r *http.Request) {
		s.count("request_token")
		fmt.Fprint(w, "oauth_callback_confirmed=true&oauth_token=reqtok&oauth_token_secret=reqsecret")
	})
	mux.HandleFunc("/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		s.count("access_token")
		if r.URL.Query().Get("oauth_token") != "reqtok" || r.URL.Query().Get("oauth_verifier") == "" {
			http.Error(w, "oauth_problem=token_rejected", http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, url.Values{
			"oauth_token": {"acctok"}, "oauth_token_secret": {"accsecret"},
			"user_nsid": {NSID}, "username": {Username}, "fullname": {"Jane Doe"},
		}.Encode())
	})
	mux.HandleFunc("/rest/", s.rest)
	mux.HandleFunc("/upload/", s.upload)
	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)
	return s
}

// App returns a client app talking to the fake.
func (s *Server) App() *flickr.App {
	return flickr.New(flickr.Config{
		Key: "key", Secret: "secret",
		OAuthURL: s.URL + "/oauth", RESTURL: s.URL + "/rest/", UploadURL: s.URL + "/upload/",
		CallsPerHour: -1,
	})
}

func (s *Server) count(name string) {
	s.mu.Lock()
	s.calls[name]++
	s.mu.Unlock()
}

// Calls returns how often a method ("upload", "flickr.photos.setTags", ...) was called.
func (s *Server) Calls(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[name]
}

// Photos returns a copy of all photos by id.
func (s *Server) Photos() map[string]Photo {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]Photo{}
	for k, v := range s.photos {
		out[k] = *v
	}
	return out
}

// Sets returns a copy of the albums in creation order.
func (s *Server) Sets() []Set {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Set
	for _, id := range s.setOrder {
		if st, ok := s.sets[id]; ok {
			c := *st
			c.Photos = slices.Clone(st.Photos)
			out = append(out, c)
		}
	}
	return out
}

// AddSet creates an album with no photos (as if made on Flickr).
func (s *Server) AddSet(title string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.newID()
	s.sets[id] = &Set{ID: id, Title: title}
	s.setOrder = append(s.setOrder, id)
	return id
}

// DeletePhoto removes a photo, as if deleted on Flickr.
func (s *Server) DeletePhoto(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.photos, id)
	for _, st := range s.sets {
		st.Photos = slices.DeleteFunc(st.Photos, func(p string) bool { return p == id })
	}
}

// DeleteSet removes an album, as if deleted on Flickr.
func (s *Server) DeleteSet(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sets, id)
}

func (s *Server) newID() string {
	s.next++
	return strconv.Itoa(s.next)
}

func fail(w http.ResponseWriter, code int, msg string) {
	json.NewEncoder(w).Encode(map[string]any{"stat": "fail", "code": code, "message": msg})
}

func ok(w http.ResponseWriter, extra map[string]any) {
	m := map[string]any{"stat": "ok"}
	for k, v := range extra {
		m[k] = v
	}
	json.NewEncoder(w).Encode(m)
}

func (s *Server) rest(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f := r.PostForm
	method := f.Get("method")
	s.count(method)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Revoked || f.Get("oauth_token") != "acctok" {
		fail(w, 98, "Invalid auth token")
		return
	}
	photo := s.photos[f.Get("photo_id")]
	switch method {
	case "flickr.test.login":
		ok(w, map[string]any{"user": map[string]any{"id": NSID, "username": map[string]string{"_content": Username}}})
	case "flickr.photosets.getList":
		var list []map[string]any
		for _, id := range s.setOrder {
			if st, found := s.sets[id]; found {
				list = append(list, map[string]any{"id": st.ID, "photos": len(st.Photos), "videos": 0, "title": map[string]string{"_content": st.Title}})
			}
		}
		ok(w, map[string]any{"photosets": map[string]any{"page": 1, "pages": 1, "photoset": list}})
	case "flickr.photosets.create":
		photo := s.photos[f.Get("primary_photo_id")]
		if s.MaxSets > 0 && len(s.sets) >= s.MaxSets {
			fail(w, 3, "Can't create any more sets")
			return
		}
		if photo == nil {
			fail(w, 2, "Photo not found")
			return
		}
		id := s.newID()
		s.sets[id] = &Set{ID: id, Title: f.Get("title"), Description: f.Get("description"), Photos: []string{photo.ID}}
		s.setOrder = append(s.setOrder, id)
		ok(w, map[string]any{"photoset": map[string]string{"id": id, "url": "https://flickr.test/sets/" + id}})
	case "flickr.photosets.addPhoto":
		st := s.sets[f.Get("photoset_id")]
		switch {
		case st == nil:
			fail(w, 1, "Photoset not found")
		case photo == nil:
			fail(w, 2, "Photo not found")
		case slices.Contains(st.Photos, photo.ID):
			fail(w, 3, "Photo already in set")
		default:
			st.Photos = append(st.Photos, photo.ID)
			ok(w, nil)
		}
	case "flickr.photos.setDates", "flickr.photos.setTags", "flickr.photos.geo.setLocation":
		if photo == nil {
			fail(w, 1, "Photo not found")
			return
		}
		switch method {
		case "flickr.photos.setDates":
			photo.DateTaken = f.Get("date_taken")
		case "flickr.photos.setTags":
			photo.Tags = f.Get("tags")
		case "flickr.photos.geo.setLocation":
			if s.NoGeoPerms {
				fail(w, 7, "User has not configured default viewing settings for location data")
				return
			}
			fallthrough
		default:
			photo.Lat, photo.Lon = f.Get("lat"), f.Get("lon")
		}
		ok(w, nil)
	default:
		fail(w, 112, "Method not found")
	}
}

func (s *Server) upload(w http.ResponseWriter, r *http.Request) {
	s.count("upload")
	_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	mr := multipart.NewReader(r.Body, params["boundary"])
	fields := url.Values{}
	p := &Photo{}
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if part.FormName() == "photo" {
			p.Filename = part.FileName()
			p.Size, _ = io.Copy(io.Discard, part)
			continue
		}
		b, _ := io.ReadAll(part)
		fields.Add(part.FormName(), string(b))
	}
	xmlFail := func(code int, msg string) {
		fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8" ?><rsp stat="fail"><err code="%d" msg="%s" /></rsp>`, code, msg)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Revoked || fields.Get("oauth_token") != "acctok" {
		xmlFail(98, "Invalid auth token")
		return
	}
	if s.RejectHEIC && strings.EqualFold(path.Ext(p.Filename), ".heic") {
		xmlFail(5, "Filetype was not recognised")
		return
	}
	if s.FailUpload != nil {
		if code, msg := s.FailUpload(p.Filename); code != 0 {
			xmlFail(code, msg)
			return
		}
	}
	p.ID = s.newID()
	p.Title, p.Tags, p.Hidden = fields.Get("title"), fields.Get("tags"), fields.Get("hidden")
	p.Public, p.Friend, p.Family = fields.Get("is_public") == "1", fields.Get("is_friend") == "1", fields.Get("is_family") == "1"
	s.photos[p.ID] = p
	fmt.Fprintf(w, `<?xml version="1.0" encoding="utf-8" ?><rsp stat="ok"><photoid>%s</photoid></rsp>`, p.ID)
}
