package webui

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/history"
	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/thumb"
	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

func writeExe(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

type fixture struct {
	h           *Handler
	root        string
	media       string
	ffmpeg      string
	silo        *httptest.Server
	mu          sync.Mutex
	uploads     map[string]string
	files       map[string]string // content_id -> path reported by Silo
	listed      int               // GET /api/v2/catalog calls
	seriesFiles map[string]string // file_id -> path (series endpoint)
	filesN      int               // GET .../files calls on an episode id (must stay 0)
	seriesN     int               // GET .../files calls on a series id
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	media := filepath.Join(root, "tv", "Molly Show", "Season 1")
	if err := os.MkdirAll(media, 0o755); err != nil {
		t.Fatal(err)
	}
	f := &fixture{root: root, media: media, uploads: map[string]string{}, files: map[string]string{}}
	f.seriesFiles = map[string]string{}
	for id, name := range map[string]string{"f1": "Molly S01E01.mkv", "f2": "Molly S01E02.mkv", "f9": "Molly S01E41-E42.mkv"} {
		p := filepath.Join(media, name)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		f.seriesFiles[id] = p
	}
	bin := filepath.Join(root, "bin")
	_ = os.MkdirAll(bin, 0o755)
	probe := writeExe(t, bin, "ffprobe", `echo 1000`)
	f.ffmpeg = writeExe(t, bin, "ffmpeg", `ss=""; prev=""; for a; do [ "$prev" = "-ss" ] && ss="$a"; prev="$a"; out="$a"; done
if [ "$out" = "pipe:1" ]; then printf 'JPEGDATA'; else printf 'FULL-%s' "$ss" > "$out"; fi`)

	mux := http.NewServeMux()
	j := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	mux.HandleFunc("GET /api/v2/profiles", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"items": []map[string]any{{"id": "p", "is_primary": true}}})
	})
	mux.HandleFunc("GET /api/v2/libraries", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"items": []map[string]any{{"id": "L", "name": "TV", "type": "series", "enabled": true}}})
	})
	mux.HandleFunc("GET /api/v2/catalog", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.listed++
		f.mu.Unlock()
		j(w, map[string]any{"items": []map[string]any{{"content_id": "s1", "title": "Molly Show"}, {"content_id": "s2", "title": "Other Show"}}})
	})
	mux.HandleFunc("GET /api/v2/catalog/series/{id}/seasons", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"items": []map[string]any{{"content_id": "sn", "season_number": 1, "title": "S1", "episode_count": 2}}})
	})
	mux.HandleFunc("GET /api/v2/catalog/series/{id}/seasons/1/episodes", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") == "s1" {
			j(w, map[string]any{"items": []map[string]any{
				{"content_id": "e1", "season_number": 1, "episode_number": 1, "title": "Canoe Trip", "files": []map[string]any{{"file_id": "f1"}}, "still_url": "http://x/1", "still_is_episode_still": true},
				{"content_id": "e2", "season_number": 1, "episode_number": 2, "title": "Rain", "files": []map[string]any{{"file_id": "f2"}}, "still_url": "http://x/series", "still_is_episode_still": false},
				{"content_id": "e9", "season_number": 1, "episode_number": 41, "episode_number_end": 42, "title": "Twins", "files": []map[string]any{{"file_id": "f9"}}},
				{"content_id": "e8", "season_number": 1, "episode_number": 29, "title": "Unripped", "files": []any{}},
			}})
			return
		}
		j(w, map[string]any{"items": []map[string]any{{"content_id": "e3", "season_number": 1, "episode_number": 1, "title": "Pilot", "files": []map[string]any{{"file_id": "f3"}}}}})
	})
	mux.HandleFunc("GET /api/v2/admin/items/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		if r.PathValue("id") == "s1" {
			f.seriesN++
			f.mu.Unlock()
			if r.URL.Query().Get("cursor") == "" {
				j(w, map[string]any{"items": []map[string]any{{"id": "f1", "file_path": f.seriesFiles["f1"]}}, "page": map[string]any{"has_more": true, "next_cursor": "c2"}})
			} else {
				j(w, map[string]any{"items": []map[string]any{{"id": "f2", "file_path": f.seriesFiles["f2"]}, {"id": "f9", "file_path": f.seriesFiles["f9"]}}})
			}
			return
		}
		if r.PathValue("id") == "s2" {
			f.seriesN++
			f.mu.Unlock()
			j(w, map[string]any{"items": []any{}})
			return
		}
		f.filesN++
		p, ok := f.files[r.PathValue("id")]
		f.mu.Unlock()
		if !ok {
			http.Error(w, `{"title":"not found"}`, 404)
			return
		}
		j(w, map[string]any{"items": []map[string]any{{"file_path": p}}})
	})
	mux.HandleFunc("POST /api/v2/admin/items/{id}/images/upload", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		file, _, err := r.FormFile("image")
		if err != nil {
			http.Error(w, "no image", 400)
			return
		}
		data, _ := io.ReadAll(file)
		f.mu.Lock()
		f.uploads[r.PathValue("id")] = r.FormValue("type") + ":" + string(data)
		f.mu.Unlock()
		j(w, map[string]any{"content_id": r.PathValue("id"), "image_url": "/img/new", "stored_path": "p", "thumbhash": "t"})
	})
	f.silo = httptest.NewServer(mux)
	t.Cleanup(f.silo.Close)

	hist, _ := history.Open(filepath.Join(root, "hist", "history.json"))
	f.h = &Handler{
		History: hist,
		Config: func() thumb.Config {
			c := thumb.DefaultConfig()
			c.SiloOrigin, c.APIKey = f.silo.URL, "sa_key"
			return c
		},
		Tools: func(thumb.Config) (thumb.Tools, error) { return thumb.Tools{FFmpeg: f.ffmpeg, FFprobe: probe}, nil },
		Rand:  func() float64 { return 0.5 },
	}
	return f
}

func adminHeaders() map[string]string {
	return map[string]string{"X-Silo-User-Id": "1", "X-Silo-User-Role": "admin"}
}

func (f *fixture) get(t *testing.T, path string, query map[string]any) *pluginv1.HandleHTTPResponse {
	t.Helper()
	q, _ := structpb.NewStruct(query)
	return f.h.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "GET", Path: path, Query: q, Headers: adminHeaders()})
}

func (f *fixture) post(t *testing.T, path string, body map[string]any) *pluginv1.HandleHTTPResponse {
	t.Helper()
	body["csrf_token"] = f.h.CSRFToken(1)
	b, _ := json.Marshal(body)
	return f.h.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "POST", Path: path, Body: b, Headers: adminHeaders()})
}

func list(t *testing.T, f *fixture, q map[string]any) episodesResponse {
	t.Helper()
	r := f.get(t, EpisodesPath, q)
	var out episodesResponse
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &out) != nil {
		t.Fatalf("list: %d %s", r.GetStatusCode(), r.GetBody())
	}
	return out
}

func TestAdminOnlyAndCSRF(t *testing.T) {
	f := newFixture(t)
	for _, h := range []map[string]string{nil, {"X-Silo-User-Id": "2", "X-Silo-User-Role": "user"}} {
		r := f.h.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "GET", Path: PagePath, Headers: h})
		if r.GetStatusCode() != http.StatusForbidden {
			t.Errorf("non-admin %v got %d", h, r.GetStatusCode())
		}
	}
	for _, p := range []string{ProbePath, FramePath, RankPath, SavePath} {
		r := f.h.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "POST", Path: p, Headers: adminHeaders(), Body: []byte(`{"csrf_token":"bad"}`)})
		if r.GetStatusCode() != 403 {
			t.Errorf("%s bad csrf: %d", p, r.GetStatusCode())
		}
		r = f.h.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "POST", Path: p, Headers: map[string]string{"X-Silo-User-Id": "2", "X-Silo-User-Role": "user"}, Body: []byte(`{}`)})
		if r.GetStatusCode() != 403 {
			t.Errorf("%s non-admin: %d", p, r.GetStatusCode())
		}
	}
	page := f.get(t, PagePath, nil)
	if page.GetStatusCode() != 200 || !strings.Contains(string(page.GetBody()), f.h.CSRFToken(1)) || strings.Contains(string(page.GetBody()), "{{CSRF}}") {
		t.Errorf("page not rendered with token: %d", page.GetStatusCode())
	}
}

func TestGridSize(t *testing.T) {
	for in, want := range map[int]int{0: 3, 3: 3, 9: 3, 4: 4, 16: 4, 5: 5, 25: 5} {
		got, err := GridSize(in)
		if err != nil || got != want {
			t.Errorf("GridSize(%d) = %d, %v", in, got, err)
		}
	}
	for _, in := range []int{-1, 1, 2, 6, 7, 10, 100} {
		if _, err := GridSize(in); err == nil {
			t.Errorf("GridSize(%d) should fail", in)
		}
	}
}

func TestEpisodesNeedsAPIKey(t *testing.T) {
	f := newFixture(t)
	f.h.Config = func() thumb.Config { return thumb.DefaultConfig() }
	r := f.get(t, EpisodesPath, nil)
	var out episodesResponse
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &out) != nil || out.Configured || len(out.Episodes) != 0 ||
		out.Message != "Set your Silo API key in Missing Media plugin settings to load episodes." {
		t.Errorf("%d %s", r.GetStatusCode(), r.GetBody())
	}
}

func TestEpisodesFiltersAndNoFileLookups(t *testing.T) {
	f := newFixture(t)
	all := list(t, f, nil)
	if !all.Configured || all.Total != 4 || all.Missing != 3 {
		t.Fatalf("all: %+v", all)
	}
	if all.Episodes[0].SeriesTitle != "Molly Show" || all.Episodes[0].ContentID != "e1" || !all.Episodes[0].HasStill ||
		all.Episodes[1].HasStill || all.Episodes[1].ClipQuery != "Molly Show Rain" || all.Episodes[0].StillURL == "" {
		t.Errorf("episodes: %+v", all.Episodes)
	}
	if m := list(t, f, map[string]any{"missing_only": "true"}); m.Total != 3 || m.Episodes[0].ContentID != "e2" {
		t.Errorf("missing_only: %+v", m)
	}
	for q, want := range map[string]int{"molly": 3, "s01e41-e42": 1, "arthur": 0, "unripped": 0, "canoe": 1, "s01e02": 1, "other": 1, "nothing": 0} {
		if got := list(t, f, map[string]any{"q": q}); got.Total != want {
			t.Errorf("q=%q total %d, want %d", q, got.Total, want)
		}
	}
	if f.filesN != 0 || f.seriesN != 0 {
		t.Errorf("listing must not call /admin/items/{id}/files, got %d/%d calls", f.filesN, f.seriesN)
	}
	for _, e := range all.Episodes {
		if e.ContentID == "e8" {
			t.Errorf("unripped episode listed: %+v", e)
		}
		if e.ContentID == "e9" && (e.Label != "S01E41-E42" || e.EpisodeNumberEnd != 42 || e.FileID != "f9" || e.SeriesContentID != "s1") {
			t.Errorf("double episode: %+v", e)
		}
	}
}

func TestEpisodeCacheRefreshAndLoadingState(t *testing.T) {
	f := newFixture(t)
	list(t, f, nil)
	list(t, f, map[string]any{"q": "x"})
	if f.listed != 1 {
		t.Errorf("cache hit expected, silo listed %d times", f.listed)
	}
	list(t, f, map[string]any{"refresh": "1"})
	if f.listed != 2 {
		t.Errorf("refresh must re-crawl, silo listed %d times", f.listed)
	}
	// A crawl slower than ListWait answers loading=true and finishes in the background.
	f2 := newFixture(t)
	release := make(chan struct{})
	slow := f2.silo.Config.Handler
	f2.silo.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/catalog" {
			<-release
		}
		slow.ServeHTTP(w, r)
	})
	f2.h.ListWait = 50 * 1e6
	out := list(t, f2, nil)
	if !out.Loading || !out.Configured || len(out.Episodes) != 0 {
		t.Fatalf("expected loading: %+v", out)
	}
	close(release)
	f2.h.ListWait = 5 * 1e9
	if out = list(t, f2, nil); out.Loading || out.Total != 4 {
		t.Errorf("after load: %+v", out)
	}
}

func TestEpisodesSiloAuthError(t *testing.T) {
	f := newFixture(t)
	f.silo.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", 401) })
	r := f.get(t, EpisodesPath, nil)
	if r.GetStatusCode() != http.StatusBadGateway || !strings.Contains(string(r.GetBody()), "API key") {
		t.Errorf("%d %s", r.GetStatusCode(), r.GetBody())
	}
}

func TestProbeFrameRankRoutes(t *testing.T) {
	f := newFixture(t)
	list(t, f, nil) // fills the cache so probe can build the real clip query

	r := f.post(t, ProbePath, map[string]any{"content_id": "e1", "grid": 4})
	var pr probeResponse
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &pr) != nil || len(pr.Timestamps) != 16 || pr.Duration != 1000 ||
		pr.ClipEnabled || pr.ClipQuery != "Molly Show Canoe Trip" || pr.ContentID != "e1" {
		t.Fatalf("probe: %d %s", r.GetStatusCode(), r.GetBody())
	}
	for i := 1; i < len(pr.Timestamps); i++ {
		if pr.Timestamps[i] <= pr.Timestamps[i-1] {
			t.Errorf("timestamps not ascending: %v", pr.Timestamps)
		}
	}
	f.post(t, ProbePath, map[string]any{"content_id": "e1", "grid": 3})
	f.post(t, FramePath, map[string]any{"content_id": "e1", "timestamp": 1.0})
	if f.filesN != 0 || f.seriesN != 2 {
		t.Errorf("series files fetched once (2 pages) and never per episode: episode=%d series=%d", f.filesN, f.seriesN)
	}
	if r := f.post(t, ProbePath, map[string]any{"content_id": "e9", "grid": 3}); r.GetStatusCode() != 200 || f.filesN != 0 || f.seriesN != 2 {
		t.Errorf("double episode probe: %d %s episode=%d series=%d", r.GetStatusCode(), r.GetBody(), f.filesN, f.seriesN)
	}
	if r := f.post(t, ProbePath, map[string]any{"content_id": "e1", "grid": 7}); r.GetStatusCode() != 400 {
		t.Errorf("bad grid: %d", r.GetStatusCode())
	}

	r = f.post(t, FramePath, map[string]any{"content_id": "e1", "timestamp": 125.0})
	var fr frameResponse
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &fr) != nil || fr.Label != "02:05" || !strings.HasPrefix(fr.ImageDataURL, "data:image/jpeg;base64,") {
		t.Fatalf("frame: %d %s", r.GetStatusCode(), r.GetBody())
	}
	if r := f.post(t, FramePath, map[string]any{"content_id": "e1", "timestamp": -1}); r.GetStatusCode() != 400 {
		t.Errorf("negative ts: %d", r.GetStatusCode())
	}
	if r := f.post(t, FramePath, map[string]any{"content_id": "e1"}); r.GetStatusCode() != 400 {
		t.Errorf("missing ts: %d", r.GetStatusCode())
	}

	// Bad ids never reach Silo; unknown ids and unreadable files are reported.
	for _, id := range []string{"", "../x", "a/b", "a\\b", strings.Repeat("a", 300)} {
		for _, p := range []string{ProbePath, FramePath, SavePath} {
			if r := f.post(t, p, map[string]any{"content_id": id, "grid": 3, "timestamp": 1}); r.GetStatusCode() != 400 {
				t.Errorf("%s id %q: %d", p, id, r.GetStatusCode())
			}
		}
	}
	if r := f.post(t, ProbePath, map[string]any{"content_id": "missing", "grid": 3}); r.GetStatusCode() != http.StatusNotFound {
		t.Errorf("unknown item: %d %s", r.GetStatusCode(), r.GetBody())
	}
	f.files["gone"] = filepath.Join(f.media, "gone.mkv")
	if r := f.post(t, FramePath, map[string]any{"content_id": "gone", "timestamp": 1}); r.GetStatusCode() != http.StatusBadGateway || !strings.Contains(string(r.GetBody()), "mounted") {
		t.Errorf("unreadable: %d %s", r.GetStatusCode(), r.GetBody())
	}
	f.files["txt"] = filepath.Join(f.root, "notes.txt")
	_ = os.WriteFile(f.files["txt"], []byte("x"), 0o644)
	if r := f.post(t, FramePath, map[string]any{"content_id": "txt", "timestamp": 1}); r.GetStatusCode() != http.StatusBadGateway {
		t.Errorf("non-video: %d", r.GetStatusCode())
	}

	// Rank: no endpoint.
	imgs := []string{fr.ImageDataURL, fr.ImageDataURL}
	r = f.post(t, RankPath, map[string]any{"query": "Molly", "images": imgs})
	var rk rankResponse
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &rk) != nil || rk.ClipUsed || len(rk.Scores) != 0 {
		t.Fatalf("rank no endpoint: %d %s", r.GetStatusCode(), r.GetBody())
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"scores": []float64{0.2, 0.9}})
	}))
	defer srv.Close()
	base := f.h.Config
	f.h.Config = func() thumb.Config { c := base(); c.ClipEndpoint = srv.URL; return c }
	if r := f.post(t, ProbePath, map[string]any{"content_id": "e1", "grid": 3}); !strings.Contains(string(r.GetBody()), `"clip_enabled":true`) {
		t.Errorf("clip_enabled: %s", r.GetBody())
	}
	r = f.post(t, RankPath, map[string]any{"query": "Molly", "images": imgs})
	rk = rankResponse{}
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &rk) != nil || !rk.ClipUsed || len(rk.Scores) != 2 || rk.Scores[1] != 0.9 || rk.Query != "Molly" {
		t.Fatalf("rank ok: %d %s", r.GetStatusCode(), r.GetBody())
	}
	if r := f.post(t, RankPath, map[string]any{"query": "x", "images": []string{"not-a-data-url"}}); r.GetStatusCode() != 400 {
		t.Errorf("bad image: %d", r.GetStatusCode())
	}
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", 500) })
	r = f.post(t, RankPath, map[string]any{"query": "Molly", "images": imgs})
	rk = rankResponse{}
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &rk) != nil || rk.ClipUsed || !strings.Contains(rk.ClipError, "HTTP 500") {
		t.Errorf("rank fallback: %d %s", r.GetStatusCode(), r.GetBody())
	}
}

func TestSaveUploadsToSiloAndWritesNothingToMedia(t *testing.T) {
	f := newFixture(t)
	list(t, f, nil)
	before, _ := os.ReadDir(f.media)

	r := f.post(t, SavePath, map[string]any{"content_id": "e2", "timestamp": 42.5})
	var out saveResponse
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &out) != nil || !out.OK || out.ContentID != "e2" || out.Timestamp != 42.5 || out.ImageURL != "/img/new" {
		t.Fatalf("save: %d %s", r.GetStatusCode(), r.GetBody())
	}
	if got := f.uploads["e2"]; got != "still:FULL-42.500" {
		t.Errorf("uploaded %q", got)
	}
	after, _ := os.ReadDir(f.media)
	if len(after) != len(before) {
		t.Errorf("media folder changed: %d -> %d entries", len(before), len(after))
	}
	// The cached list reflects the new still without a re-crawl.
	if m := list(t, f, map[string]any{"missing_only": "true"}); m.Total != 2 || m.Episodes[0].ContentID != "e9" || f.listed != 1 {
		t.Errorf("after save: %+v listed=%d", m, f.listed)
	}
	for _, body := range []map[string]any{{"content_id": "e2", "timestamp": -1}, {"content_id": "e2"}} {
		if r := f.post(t, SavePath, body); r.GetStatusCode() != http.StatusBadRequest {
			t.Errorf("%v got %d", body, r.GetStatusCode())
		}
	}
	// ffmpeg failure surfaces an error and uploads nothing.
	bad := writeExe(t, filepath.Join(f.root, "bin"), "ffmpeg-bad", `echo "boom" >&2; exit 1`)
	f.h.Tools = func(thumb.Config) (thumb.Tools, error) { return thumb.Tools{FFmpeg: bad, FFprobe: "x"}, nil }
	delete(f.uploads, "e2")
	r = f.post(t, SavePath, map[string]any{"content_id": "e2", "timestamp": 5})
	if r.GetStatusCode() != http.StatusInternalServerError || !strings.Contains(string(r.GetBody()), "boom") || len(f.uploads) != 0 {
		t.Errorf("failure: %d %s %v", r.GetStatusCode(), r.GetBody(), f.uploads)
	}
}

func TestSaveSiloForbidden(t *testing.T) {
	f := newFixture(t)
	inner := f.silo.Config.Handler
	f.silo.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/images/upload") {
			http.Error(w, `{"detail":"admin required"}`, 403)
			return
		}
		inner.ServeHTTP(w, r)
	})
	list(t, f, nil)
	r := f.post(t, SavePath, map[string]any{"content_id": "e1", "timestamp": 5})
	if r.GetStatusCode() != http.StatusBadGateway || !strings.Contains(string(r.GetBody()), "403") {
		t.Errorf("%d %s", r.GetStatusCode(), r.GetBody())
	}
}

func TestFormatLabel(t *testing.T) {
	for in, want := range map[float64]string{0: "00:00", 65.9: "01:05", 3599: "59:59", 3725: "1:02:05", -3: "00:00"} {
		if got := FormatLabel(in); got != want {
			t.Errorf("FormatLabel(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestUpdatedFilterAndManualHistory(t *testing.T) {
	f := newFixture(t)
	list(t, f, nil)
	if u := list(t, f, map[string]any{"filter": "updated"}); u.Total != 0 {
		t.Fatalf("nothing updated yet: %+v", u)
	}
	for _, id := range []string{"e2", "e1"} { // e1 saved last: newest
		if r := f.post(t, SavePath, map[string]any{"content_id": id, "timestamp": 42.5, "clip_score": 0.31}); r.GetStatusCode() != 200 {
			t.Fatalf("save %s: %d %s", id, r.GetStatusCode(), r.GetBody())
		}
	}
	he, ok := f.h.History.Get("e2")
	if !ok || he.Source != "manual" || he.Timestamp != 42.5 || he.CLIPScore != 0.31 || he.Label != "S01E02" || he.SeriesTitle != "Molly Show" {
		t.Fatalf("history entry: %+v %v", he, ok)
	}
	u := list(t, f, map[string]any{"filter": "updated"})
	if u.Total != 2 || u.Episodes[0].ContentID != "e1" || u.Episodes[1].ContentID != "e2" {
		t.Fatalf("updated newest first: %+v", u.Episodes)
	}
	if h := u.Episodes[0].History; h == nil || h.Source != "manual" || h.Timestamp != 42.5 || h.UpdatedAt == "" {
		t.Errorf("history metadata: %+v", u.Episodes[0].History)
	}
	if a := list(t, f, map[string]any{"filter": "all"}); a.Total != 4 {
		t.Errorf("all: %d", a.Total)
	}
	if m := list(t, f, map[string]any{"filter": "missing"}); m.Total != 2 { // e9 and e3 left
		t.Errorf("missing: %d", m.Total)
	}
	if m := list(t, f, map[string]any{"missing_only": "true"}); m.Total != 2 {
		t.Errorf("legacy missing_only: %d", m.Total)
	}
}
