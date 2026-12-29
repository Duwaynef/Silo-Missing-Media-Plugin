package silo

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestUploadStillRetriesWithFreshBody(t *testing.T) {
	var calls atomic.Int32
	var bodies []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/profiles") {
			_, _ = w.Write([]byte(`{"items":[{"id":"p","is_primary":true}]}`))
			return
		}
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, len(b))
		if calls.Add(1) < 3 {
			w.Header().Set("Retry-After", "0")
			http.Error(w, `{"title":"busy"}`, http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"content_id":"e1","image_url":"/x"}`))
	}))
	defer srv.Close()
	a, err := New(srv.URL, "k").UploadStill(context.Background(), "e1", []byte("JPEGDATA"))
	if err != nil || a.ContentID != "e1" || calls.Load() != 3 {
		t.Fatalf("err=%v calls=%d applied=%+v", err, calls.Load(), a)
	}
	if len(bodies) != 3 || bodies[0] == 0 || bodies[0] != bodies[1] || bodies[1] != bodies[2] {
		t.Errorf("every attempt must send the full body: %v", bodies)
	}
}

func TestResolveFilePathSafeOrdering(t *testing.T) {
	var itemHits atomic.Int32
	itemOK := atomic.Bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/profiles"):
			_, _ = w.Write([]byte(`{"items":[{"id":"p","is_primary":true}]}`))
		case strings.Contains(r.URL.Path, "/items/ser/files"):
			_, _ = w.Write([]byte(`{"items":[
				{"id":"fa","file_path":"/tv/by-id.mkv","season_number":0,"episode_number":3},
				{"id":"fb","file_path":"/tv/s0e5.mkv","season_number":0,"episode_number":5},
				{"id":"fc","file_path":"/tv/s1e2.mkv","season_number":1,"episode_number":2}]}`))
		case strings.Contains(r.URL.Path, "/items/own/files"):
			itemHits.Add(1)
			if itemOK.Load() {
				_, _ = w.Write([]byte(`{"items":[{"file_path":"/tv/own.mkv"}]}`))
				return
			}
			http.Error(w, `{"detail":"nope"}`, 404)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "k")
	ctx := context.Background()
	// file_id match wins over everything and never asks the episode endpoint.
	p, err := c.ResolveFilePath(ctx, Episode{ContentID: "own", SeriesID: "ser", SeasonNumber: 1, EpisodeNumber: 9, Files: []EpisodeFile{{FileID: "fa"}}})
	if err != nil || p != "/tv/by-id.mkv" || itemHits.Load() != 0 {
		t.Fatalf("by id: %q %v hits=%d", p, err, itemHits.Load())
	}
	// no file_id match: the episode's own files come before number matching.
	itemOK.Store(true)
	p, err = c.ResolveFilePath(ctx, Episode{ContentID: "own", SeriesID: "ser", SeasonNumber: 1, EpisodeNumber: 2})
	if err != nil || p != "/tv/own.mkv" {
		t.Fatalf("own files first: %q %v", p, err)
	}
	// number fallback works for a real season...
	itemOK.Store(false)
	p, err = c.ResolveFilePath(ctx, Episode{ContentID: "own", SeriesID: "ser", SeasonNumber: 1, EpisodeNumber: 2})
	if err != nil || p != "/tv/s1e2.mkv" {
		t.Fatalf("number fallback: %q %v", p, err)
	}
	// ...but never for season 0 / unknown season.
	if p, err = c.ResolveFilePath(ctx, Episode{ContentID: "own", SeriesID: "ser", SeasonNumber: 0, EpisodeNumber: 5}); err == nil {
		t.Fatalf("season 0 must not match by number, got %q", p)
	}
}

// Silo rejects unknown query parameters with 422, so seasons and episodes
// must be read with a plain GET and no limit/cursor.
func TestListSeasonsAndEpisodesSendNoQuery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/profiles") {
			_, _ = w.Write([]byte(`{"items":[{"id":"p","is_primary":true}]}`))
			return
		}
		if r.URL.RawQuery != "" {
			http.Error(w, `{"detail":"unknown query parameter"}`, 422)
			return
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/seasons"):
			_, _ = w.Write([]byte(`{"items":[{"content_id":"a","season_number":1},{"content_id":"b","season_number":2}]}`))
		case strings.HasSuffix(r.URL.Path, "/episodes"):
			_, _ = w.Write([]byte(`{"items":[{"content_id":"e1","episode_number":1},{"content_id":"e2","episode_number":2}]}`))
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "k")
	seasons, err := c.ListSeasons(context.Background(), "s")
	if err != nil || len(seasons) != 2 || seasons[1].SeasonNumber != 2 {
		t.Fatalf("seasons %+v %v", seasons, err)
	}
	eps, err := c.ListEpisodes(context.Background(), "s", 1)
	if err != nil || len(eps) != 2 {
		t.Fatalf("episodes %+v %v", eps, err)
	}
}

func TestUploadRetriesOnlyOn429And503(t *testing.T) {
	for status, want := range map[int]int32{502: 1, 504: 1, 503: 2, 429: 2} {
		var hits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/profiles") {
				_, _ = w.Write([]byte(`{"items":[{"id":"p","is_primary":true}]}`))
				return
			}
			if hits.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				http.Error(w, `{"detail":"x"}`, status)
				return
			}
			_, _ = w.Write([]byte(`{"content_id":"e"}`))
		}))
		_, _ = New(srv.URL, "k").UploadStill(context.Background(), "e", []byte("jpg"))
		srv.Close()
		if hits.Load() != want {
			t.Errorf("status %d: %d upload attempts, want %d", status, hits.Load(), want)
		}
	}
}

func TestEmptyProfileIsCached(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/profiles") {
			hits.Add(1)
			_, _ = w.Write([]byte(`{"items":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "k")
	for range 3 {
		if _, err := c.ListSeasons(context.Background(), "s"); err != nil {
			t.Fatal(err)
		}
	}
	if hits.Load() != 1 {
		t.Errorf("/profiles called %d times", hits.Load())
	}
}

func TestCrawlStopsOnUnauthorized(t *testing.T) {
	var seasonCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/profiles"):
			_, _ = w.Write([]byte(`{"items":[{"id":"p","is_primary":true}]}`))
		case strings.HasSuffix(r.URL.Path, "/libraries"):
			_, _ = w.Write([]byte(`{"items":[{"id":"L","name":"TV","type":"series","enabled":true}]}`))
		case strings.HasSuffix(r.URL.Path, "/catalog"):
			var items []string
			for i := range 40 {
				items = append(items, `{"content_id":"s`+string(rune('a'+i%26))+string(rune('a'+i/26))+`","title":"T"}`)
			}
			_, _ = w.Write([]byte(`{"items":[` + strings.Join(items, ",") + `]}`))
		default:
			seasonCalls.Add(1)
			http.Error(w, `{"title":"no"}`, 401)
		}
	}))
	defer srv.Close()
	_, _, err := New(srv.URL, "k").ListAllEpisodes(context.Background(), nil, nil)
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("want 401 error, got %v", err)
	}
	if n := seasonCalls.Load(); n > 10 {
		t.Errorf("crawl kept going after 401: %d season calls", n)
	}
}
