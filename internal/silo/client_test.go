package silo

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type fake struct {
	mu       sync.Mutex
	profiles int
	upload   struct {
		typ, filename, ctype string
		data                 []byte
		profile, auth        string
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func newFake(t *testing.T) (*fake, *Client) {
	t.Helper()
	f := &fake{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v2/profiles", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.profiles++
		f.mu.Unlock()
		writeJSON(w, map[string]any{"items": []map[string]any{{"id": "p2", "is_primary": false}, {"id": "p1", "is_primary": true}}})
	})
	mux.HandleFunc("GET /api/v2/libraries", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"items": []map[string]any{
			{"id": "1", "name": "Movies", "type": "movies", "enabled": true},
			{"id": "2", "name": "TV Shows", "type": "series", "enabled": true},
			{"id": "3", "name": "Anime", "type": "mixed", "enabled": true},
			{"id": "4", "name": "Old TV", "type": "series", "enabled": false},
		}})
	})
	mux.HandleFunc("GET /api/v2/catalog", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Profile-Id") != "p1" {
			http.Error(w, `{"title":"profile required"}`, 422)
			return
		}
		q := r.URL.Query()
		if q.Get("type") != "series" {
			http.Error(w, "bad type", 400)
			return
		}
		switch {
		case q.Get("library_id") == "2" && q.Get("cursor") == "":
			writeJSON(w, map[string]any{"items": []map[string]any{{"content_id": "s1", "title": "Show One"}}, "page": map[string]any{"has_more": true, "next_cursor": "c2"}})
		case q.Get("library_id") == "2" && q.Get("cursor") == "c2":
			writeJSON(w, map[string]any{"items": []map[string]any{{"content_id": "s2", "title": "Show Two"}}, "page": map[string]any{"has_more": false}})
		default:
			writeJSON(w, map[string]any{"items": []any{}})
		}
	})
	mux.HandleFunc("GET /api/v2/catalog/series/{id}/seasons", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("limit") || r.URL.Query().Has("cursor") {
			http.Error(w, `{"detail":"unknown query parameter"}`, 422)
			return
		}
		writeJSON(w, map[string]any{"items": []map[string]any{
			{"content_id": r.PathValue("id") + "-sn1", "season_number": 1, "title": "Season 1", "episode_count": 2},
		}})
	})
	mux.HandleFunc("GET /api/v2/catalog/series/{id}/seasons/{num}/episodes", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("limit") || r.URL.Query().Has("cursor") {
			http.Error(w, `{"detail":"unknown query parameter"}`, 422)
			return
		}
		id := r.PathValue("id")
		writeJSON(w, map[string]any{"items": []map[string]any{
			{"content_id": id + "-e1", "season_number": 1, "episode_number": 1, "title": "Pilot", "files": []map[string]any{{"file_id": "f1"}}, "still_url": "http://x/a.jpg", "still_is_episode_still": true},
			{"content_id": id + "-e2", "season_number": 1, "episode_number": 2, "title": "Fallback", "still_url": "http://x/series.jpg", "still_is_episode_still": false},
			{"content_id": id + "-e3", "season_number": 1, "episode_number": 3, "title": "None"},
			{"content_id": id + "-e4", "season_number": 1, "episode_number": 4, "title": "Unknown", "still_url": "http://x/u.jpg"},
		}})
	})
	mux.HandleFunc("GET /api/v2/admin/items/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		if n, _ := strconv.Atoi(r.URL.Query().Get("limit")); n > 200 {
			http.Error(w, `{"detail":"expected number <= 200"}`, 422)
			return
		}
		switch r.PathValue("id") {
		case "nofiles":
			writeJSON(w, map[string]any{"items": []any{}})
		case "forbidden":
			http.Error(w, `{"detail":"admin required"}`, 403)
		default:
			writeJSON(w, map[string]any{"items": []map[string]any{{"id": "f0", "file_path": " "}, {"id": "f1", "file_path": "/tv/" + r.PathValue("id") + ".mkv"}}})
		}
	})
	mux.HandleFunc("POST /api/v2/admin/items/{id}/images/upload", func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		file, hdr, err := r.FormFile("image")
		if err != nil {
			http.Error(w, "no image", 400)
			return
		}
		data, _ := io.ReadAll(file)
		f.mu.Lock()
		f.upload.typ, f.upload.filename, f.upload.ctype = r.FormValue("type"), hdr.Filename, hdr.Header.Get("Content-Type")
		f.upload.data, f.upload.profile, f.upload.auth = data, r.Header.Get("X-Profile-Id"), r.Header.Get("Authorization")
		f.mu.Unlock()
		writeJSON(w, map[string]any{"content_id": r.PathValue("id"), "image_url": "/img/1", "stored_path": "/store/1", "thumbhash": "th"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, New(srv.URL+"/", "sa_key")
}

func TestListTVLibrariesFilter(t *testing.T) {
	_, c := newFake(t)
	libs, err := c.ListTVLibraries(context.Background(), nil)
	if err != nil || len(libs) != 2 || libs[0].ID != "2" || libs[1].ID != "3" {
		t.Fatalf("libs=%v err=%v", libs, err)
	}
	libs, _ = c.ListTVLibraries(context.Background(), []string{"anime"})
	if len(libs) != 1 || libs[0].ID != "3" {
		t.Errorf("name filter: %v", libs)
	}
	libs, _ = c.ListTVLibraries(context.Background(), []string{" 2 ", "1"})
	if len(libs) != 1 || libs[0].Name != "TV Shows" {
		t.Errorf("id filter (movies excluded): %v", libs)
	}
}

func TestListSeriesPaginatesWithProfileHeader(t *testing.T) {
	f, c := newFake(t)
	series, err := c.ListSeries(context.Background(), "2")
	if err != nil || len(series) != 2 || series[1].ContentID != "s2" {
		t.Fatalf("series=%v err=%v", series, err)
	}
	if _, err := c.ListSeries(context.Background(), "3"); err != nil {
		t.Fatal(err)
	}
	if f.profiles != 1 {
		t.Errorf("profile looked up %d times, want once (cached)", f.profiles)
	}
}

func TestListSeasonsAndEpisodesStillDetection(t *testing.T) {
	_, c := newFake(t)
	seasons, err := c.ListSeasons(context.Background(), "s1")
	if err != nil || len(seasons) != 1 || seasons[0].SeasonNumber != 1 || seasons[0].EpisodeCount != 2 {
		t.Fatalf("%v %v", seasons, err)
	}
	eps, err := c.ListEpisodes(context.Background(), "s1", 1)
	if err != nil || len(eps) != 4 {
		t.Fatalf("%v %v", eps, err)
	}
	want := []bool{true, false, false, true} // real still, series fallback, none, unknown provenance
	for i, e := range eps {
		if e.HasEpisodeStill != want[i] {
			t.Errorf("%s (%s): has still = %v, want %v", e.Title, e.Label(), e.HasEpisodeStill, want[i])
		}
	}
	if eps[0].Label() != "S01E01" || eps[0].SeriesID != "s1" {
		t.Errorf("%+v", eps[0])
	}
}

func TestListAllEpisodes(t *testing.T) {
	_, c := newFake(t)
	var last atomic.Int64
	crawl, errs, err := c.ListAllEpisodes(context.Background(), []string{"TV Shows"}, func(d, total int) { last.Store(int64(total)) })
	if err != nil || len(errs) != 0 {
		t.Fatalf("%v %v", err, errs)
	}
	if crawl.Libraries != 1 || crawl.Series != 2 || len(crawl.Episodes) != 8 || last.Load() != 2 {
		t.Fatalf("%+v", crawl)
	}
	for _, e := range crawl.Episodes {
		if e.SeriesTitle == "" || e.LibraryID != "2" {
			t.Errorf("not filled: %+v", e)
		}
	}
}

func TestGetItemFilePath(t *testing.T) {
	_, c := newFake(t)
	p, err := c.GetItemFilePath(context.Background(), "e1")
	if err != nil || p != "/tv/e1.mkv" {
		t.Fatalf("%q %v", p, err)
	}
	if _, err := c.GetItemFilePath(context.Background(), "nofiles"); err == nil || !strings.Contains(err.Error(), "no file path") {
		t.Errorf("nofiles: %v", err)
	}
	_, err = c.GetItemFilePath(context.Background(), "forbidden")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 403 || !strings.Contains(err.Error(), "admin") {
		t.Errorf("403: %v", err)
	}
}

func TestUploadStillMultipart(t *testing.T) {
	f, c := newFake(t)
	jpg := []byte("\xff\xd8JPEGBYTES\xff\xd9")
	a, err := c.UploadStill(context.Background(), "e1", jpg)
	if err != nil || a.ContentID != "e1" || a.StoredPath != "/store/1" || a.Thumbhash != "th" {
		t.Fatalf("%+v %v", a, err)
	}
	u := f.upload
	if u.typ != "still" || u.filename != "still.jpg" || u.ctype != "image/jpeg" || string(u.data) != string(jpg) {
		t.Errorf("upload: %+v", u)
	}
	if u.auth != "Bearer sa_key" || u.profile != "p1" {
		t.Errorf("headers auth=%q profile=%q", u.auth, u.profile)
	}
	if _, err := c.UploadStill(context.Background(), "e1", nil); err == nil {
		t.Error("empty image must fail")
	}
}

func TestAuthErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, `{"title":"nope"}`, 401) }))
	defer srv.Close()
	_, err := New(srv.URL, "bad").ListTVLibraries(context.Background(), nil)
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 401 || !strings.Contains(err.Error(), "API key") {
		t.Errorf("401: %v", err)
	}
	if _, err := New(srv.URL, "").ListTVLibraries(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "no Silo API key") {
		t.Errorf("empty key: %v", err)
	}
	if _, err := New("ftp://x", "k").ListTVLibraries(context.Background(), nil); err == nil {
		t.Error("bad origin must fail")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := New(srv.URL, "k").ListTVLibraries(ctx, nil); err == nil {
		t.Error("cancelled ctx must fail")
	}
}

func TestRetryOn503AndLooseTypes(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/profiles") {
			w.Write([]byte(`{"items":[{"id":"p","is_primary":true}]}`))
			return
		}
		calls++
		if calls < 3 {
			w.Header().Set("Retry-After", "0")
			http.Error(w, `{"title":"busy"}`, 503)
			return
		}
		w.Write([]byte(`{"items":[{"content_id":"e1","season_number":"3","episode_number":null,"still_url":"/x","still_is_episode_still":false}]}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "k")
	eps, err := c.ListEpisodes(context.Background(), "s", 3)
	if err != nil || calls != 3 {
		t.Fatalf("err=%v calls=%d", err, calls)
	}
	if len(eps) != 1 || eps[0].SeasonNumber != 3 || eps[0].EpisodeNumber != 0 || eps[0].HasEpisodeStill {
		t.Errorf("%+v", eps)
	}
}

func TestMultiEpisodeResolvedViaSeriesFiles(t *testing.T) {
	epHits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/profiles"):
			w.Write([]byte(`{"items":[{"id":"p","is_primary":true}]}`))
		case strings.HasSuffix(p, "/seasons/1/episodes"):
			w.Write([]byte(`{"items":[
			 {"content_id":"episode-tvdb-1-41","season_number":1,"episode_number":41,"episode_number_end":42,"title":"Double","files":[{"file_id":"f41"}]},
			 {"content_id":"episode-tvdb-1-29","season_number":1,"episode_number":29,"title":"Unripped","files":[]}]}`))
		case p == "/api/v2/admin/items/ser/files":
			if n, _ := strconv.Atoi(r.URL.Query().Get("limit")); n > 200 {
				http.Error(w, `{"detail":"expected number <= 200"}`, 422)
				return
			}
			if r.URL.Query().Get("cursor") == "" {
				w.Write([]byte(`{"items":[{"id":"f1","file_path":"/tv/a.mkv"}],"page":{"has_more":true,"next_cursor":"c2"}}`))
			} else {
				w.Write([]byte(`{"items":[{"id":"f41","file_path":"/tv/double.mkv"}],"page":{"has_more":false}}`))
			}
		default:
			epHits++
			http.Error(w, `{"detail":"Item not found"}`, 404)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "k")
	eps, err := c.ListEpisodes(context.Background(), "ser", 1)
	if err != nil || len(eps) != 2 {
		t.Fatal(eps, err)
	}
	if eps[0].Label() != "S01E41-E42" || eps[0].FileID != "f41" || len(eps[1].Files) != 0 || eps[1].Label() != "S01E29" {
		t.Errorf("%+v", eps)
	}
	path, err := c.ResolveFilePath(context.Background(), eps[0])
	if err != nil || path != "/tv/double.mkv" || epHits != 0 {
		t.Fatalf("path=%q err=%v episodeEndpointHits=%d", path, err, epHits)
	}
	// Fallback: no matching file_id, matched by season+episode range.
	if _, err := c.ResolveFilePath(context.Background(), Episode{ContentID: "x", SeriesID: "ser", SeasonNumber: 1, EpisodeNumber: 9, Files: []EpisodeFile{{FileID: "zz"}}}); err == nil || epHits != 1 {
		t.Errorf("unmatched episode should fall back to its own endpoint: err=%v hits=%d", err, epHits)
	}
}

func TestIsAnimatedSeriesAndLenientGenres(t *testing.T) {
	for g, want := range map[string]bool{"Animation": true, " anime ": true, "CARTOON": true, "Animated": true, "Drama": false, "": false} {
		if got := IsAnimatedSeries([]string{"Comedy", g}); got != want {
			t.Errorf("%q: %v", g, got)
		}
	}
	if IsAnimatedSeries(nil) {
		t.Error("nil genres")
	}
	for in, want := range map[string]string{
		`{"content_id":"a","title":"A","genres":["Animation","Kids"]}`:        "Animation,Kids",
		`{"content_id":"a","title":"A","genres":[{"name":"Anime"},{"id":3}]}`: "Anime",
		`{"content_id":"a","title":"A","genres":"Cartoon"}`:                   "Cartoon",
		`{"content_id":"a","title":"A","genres":null}`:                        "",
		`{"content_id":"a","title":"A"}`:                                      "",
		`{"content_id":"a","title":"A","genres":42}`:                          "",
	} {
		var s Series
		if err := json.Unmarshal([]byte(in), &s); err != nil || strings.Join(s.Genres, ",") != want || s.ContentID != "a" {
			t.Errorf("%s -> %+v %v", in, s, err)
		}
	}
}

func TestRetry429FourTimes(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/profiles") {
			w.Write([]byte(`{"items":[{"id":"p","is_primary":true}]}`))
			return
		}
		calls++
		w.Header().Set("Retry-After", "0")
		http.Error(w, `{"title":"slow down"}`, 429)
	}))
	defer srv.Close()
	_, err := New(srv.URL, "k").ListSeasons(context.Background(), "s")
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 429 || calls != 5 {
		t.Fatalf("err=%v calls=%d (want 1 try + 4 retries)", err, calls)
	}
}
