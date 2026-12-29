package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
	h    *Handler
	root string
	tv   string
	log  string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	tv := filepath.Join(root, "tv")
	show := filepath.Join(tv, "Molly Show", "Season 1")
	if err := os.MkdirAll(show, 0o755); err != nil {
		t.Fatal(err)
	}
	otherDir := filepath.Join(tv, "Other Show")
	_ = os.MkdirAll(otherDir, 0o755)
	if err := os.WriteFile(filepath.Join(otherDir, "Other S01E01.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"Molly S01E01.mkv", "Molly S01E02.mkv", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(show, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Molly S01E02 already has a thumbnail.
	if err := os.WriteFile(filepath.Join(show, "Molly S01E02-thumb.jpg"), []byte("jpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(root, "bin")
	_ = os.MkdirAll(bin, 0o755)
	logf := filepath.Join(root, "ffmpeg.log")
	probe := writeExe(t, bin, "ffprobe", `echo 1000`)
	// Writes the seek time to the log; outputs to the last arg, or stdout for pipe:1.
	ffmpeg := writeExe(t, bin, "ffmpeg", `ss=""; prev=""; for a; do [ "$prev" = "-ss" ] && ss="$a"; prev="$a"; out="$a"; done
echo "$ss" >> `+logf+`
if [ "$out" = "pipe:1" ]; then printf 'JPEGDATA'; else printf 'FULL-%s' "$ss" > "$out"; fi`)
	f := &fixture{root: root, tv: tv, log: logf}
	f.h = &Handler{
		Config: func() thumb.Config {
			c := thumb.DefaultConfig()
			c.MediaPaths = []string{tv}
			return c
		},
		Tools: func(thumb.Config) (thumb.Tools, error) { return thumb.Tools{FFmpeg: ffmpeg, FFprobe: probe}, nil },
		Rand:  func() float64 { return 0.5 },
	}
	return f
}

func (f *fixture) ep(name string) string {
	return filepath.Join(f.tv, "Molly Show", "Season 1", name)
}

func (f *fixture) get(t *testing.T, path string, query map[string]any) *pluginv1.HandleHTTPResponse {
	t.Helper()
	q, _ := structpb.NewStruct(query)
	return f.h.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "GET", Path: path, Query: q, Headers: adminHeaders()})
}

func adminHeaders() map[string]string {
	return map[string]string{"X-Silo-User-Id": "1", "X-Silo-User-Role": "admin"}
}

func (f *fixture) post(t *testing.T, path string, body map[string]any) *pluginv1.HandleHTTPResponse {
	t.Helper()
	body["csrf_token"] = f.h.CSRFToken(1)
	b, _ := json.Marshal(body)
	return f.h.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "POST", Path: path, Body: b, Headers: adminHeaders()})
}

func TestAdminOnlyAndCSRF(t *testing.T) {
	f := newFixture(t)
	for _, h := range []map[string]string{nil, {"X-Silo-User-Id": "2", "X-Silo-User-Role": "user"}} {
		r := f.h.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "GET", Path: PagePath, Headers: h})
		if r.GetStatusCode() != http.StatusForbidden {
			t.Errorf("non-admin %v got %d", h, r.GetStatusCode())
		}
	}
	r := f.h.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "POST", Path: SavePath, Headers: adminHeaders(),
		Body: []byte(`{"video_path":"x","timestamp":1,"csrf_token":"bad"}`)})
	if r.GetStatusCode() != http.StatusForbidden {
		t.Errorf("bad csrf got %d", r.GetStatusCode())
	}
	page := f.get(t, PagePath, nil)
	if page.GetStatusCode() != 200 || !strings.Contains(string(page.GetBody()), f.h.CSRFToken(1)) || strings.Contains(string(page.GetBody()), "{{CSRF}}") {
		t.Errorf("page not rendered with token: %d", page.GetStatusCode())
	}
}

func TestResolveVideoRejections(t *testing.T) {
	f := newFixture(t)
	roots := []string{f.tv}
	outside := filepath.Join(f.root, "outside.mkv")
	_ = os.WriteFile(outside, []byte("x"), 0o644)
	link := f.ep("escape.mkv")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"traversal":      f.tv + "/Molly Show/../../outside.mkv",
		"outside":        outside,
		"symlink escape": link,
		"bad extension":  f.ep("notes.txt"),
		"relative":       "Molly Show/Season 1/Molly S01E01.mkv",
		"root itself":    f.tv,
		"missing":        f.ep("nope.mkv"),
		"empty":          "",
	}
	for name, p := range cases {
		if _, err := ResolveVideo(p, roots); err == nil {
			t.Errorf("%s: %q should be rejected", name, p)
		}
	}
	if _, err := ResolveVideo(f.ep("Molly S01E01.mkv"), roots); err != nil {
		t.Errorf("valid path rejected: %v", err)
	}
	if _, err := ResolveVideo(f.tv+"/Molly Show/Season 1/../Season 1/Molly S01E01.mkv", roots); err != nil {
		t.Errorf("inner .. that stays inside should be fine: %v", err)
	}
	// Endpoints return 400 for traversal.
	for _, p := range []string{SavePath, PreviewPath} {
		r := f.post(t, p, map[string]any{"video_path": cases["traversal"], "timestamp": 5, "grid": 3})
		if r.GetStatusCode() != http.StatusBadRequest {
			t.Errorf("%s traversal got %d", p, r.GetStatusCode())
		}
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
	f := newFixture(t)
	r := f.post(t, PreviewPath, map[string]any{"video_path": f.ep("Molly S01E01.mkv"), "grid": 7})
	if r.GetStatusCode() != http.StatusBadRequest {
		t.Errorf("grid 7 got %d", r.GetStatusCode())
	}
}

func TestEpisodesFilters(t *testing.T) {
	f := newFixture(t)
	decodeEps := func(r *pluginv1.HandleHTTPResponse) episodesResponse {
		var out episodesResponse
		if r.GetStatusCode() != 200 {
			t.Fatalf("status %d: %s", r.GetStatusCode(), r.GetBody())
		}
		if err := json.Unmarshal(r.GetBody(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	all := decodeEps(f.get(t, EpisodesPath, nil))
	if all.Total != 3 || all.Missing != 2 || !all.Configured {
		t.Errorf("all: %+v", all)
	}
	q := decodeEps(f.get(t, EpisodesPath, map[string]any{"q": "MOLLY"}))
	if q.Total != 2 {
		t.Errorf("q=MOLLY total %d", q.Total)
	}
	mo := decodeEps(f.get(t, EpisodesPath, map[string]any{"q": "molly", "missing_only": "true"}))
	if mo.Total != 1 || mo.Episodes[0].Filename != "Molly S01E01.mkv" || mo.Episodes[0].HasThumb {
		t.Errorf("missing_only: %+v", mo)
	}
	var has thumb.Episode
	for _, e := range all.Episodes {
		if e.Filename == "Molly S01E02.mkv" {
			has = e
		}
	}
	if !has.HasThumb || !strings.HasSuffix(has.ThumbPath, "Molly S01E02-thumb.jpg") || has.Show != "Molly Show/Season 1" {
		t.Errorf("has-thumb episode: %+v", has)
	}
	f.h.Config = func() thumb.Config { return thumb.DefaultConfig() }
	if r := decodeEps(f.get(t, EpisodesPath, nil)); r.Configured || len(r.Episodes) != 0 {
		t.Errorf("unconfigured: %+v", r)
	}
}

func TestPreviewFrames(t *testing.T) {
	f := newFixture(t)
	for _, grid := range []int{3, 4, 5} {
		r := f.post(t, PreviewPath, map[string]any{"video_path": f.ep("Molly S01E01.mkv"), "grid": grid})
		if r.GetStatusCode() != 200 {
			t.Fatalf("grid %d: %d %s", grid, r.GetStatusCode(), r.GetBody())
		}
		var out previewResponse
		if err := json.Unmarshal(r.GetBody(), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Frames) != grid*grid || out.Duration != 1000 {
			t.Fatalf("grid %d: %d frames, duration %v", grid, len(out.Frames), out.Duration)
		}
		prev := -1.0
		for _, fr := range out.Frames {
			if fr.Timestamp < 200 || fr.Timestamp > 750 || fr.Timestamp <= prev {
				t.Errorf("timestamp %v outside [200,750] or unsorted", fr.Timestamp)
			}
			prev = fr.Timestamp
			if fr.Label == "" || !strings.HasPrefix(fr.ImageDataURL, "data:image/jpeg;base64,") {
				t.Errorf("bad frame %+v", fr)
			}
		}
	}
}

func TestPreviewFfmpegFailure(t *testing.T) {
	f := newFixture(t)
	bad := writeExe(t, filepath.Join(f.root, "bin"), "ffmpeg-bad", `echo boom >&2; exit 1`)
	probe := filepath.Join(f.root, "bin", "ffprobe")
	f.h.Tools = func(thumb.Config) (thumb.Tools, error) { return thumb.Tools{FFmpeg: bad, FFprobe: probe}, nil }
	r := f.post(t, PreviewPath, map[string]any{"video_path": f.ep("Molly S01E01.mkv"), "grid": 3})
	if r.GetStatusCode() != http.StatusBadGateway || !strings.Contains(string(r.GetBody()), "boom") {
		t.Errorf("got %d %s", r.GetStatusCode(), r.GetBody())
	}
	f.h.Tools = func(thumb.Config) (thumb.Tools, error) { return thumb.Tools{}, os.ErrNotExist }
	r = f.post(t, PreviewPath, map[string]any{"video_path": f.ep("Molly S01E01.mkv"), "grid": 3})
	if r.GetStatusCode() != http.StatusServiceUnavailable {
		t.Errorf("missing tools got %d", r.GetStatusCode())
	}
}

func TestSaveWritesThumbAtTimestamp(t *testing.T) {
	f := newFixture(t)
	video := f.ep("Molly S01E01.mkv")
	r := f.post(t, SavePath, map[string]any{"video_path": video, "timestamp": 123.5})
	if r.GetStatusCode() != 200 {
		t.Fatalf("%d %s", r.GetStatusCode(), r.GetBody())
	}
	var out saveResponse
	_ = json.Unmarshal(r.GetBody(), &out)
	want := f.ep("Molly S01E01-thumb.jpg")
	if !out.OK || out.ThumbPath != want || out.Timestamp != 123.5 {
		t.Errorf("response %+v", out)
	}
	got, err := os.ReadFile(want)
	if err != nil || string(got) != "FULL-123.500" {
		t.Errorf("thumb content %q err %v", got, err)
	}
	entries, _ := os.ReadDir(filepath.Dir(want))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".thumb-") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
	// Overriding an existing thumb works too.
	if r := f.post(t, SavePath, map[string]any{"video_path": f.ep("Molly S01E02.mkv"), "timestamp": 0}); r.GetStatusCode() != 200 {
		t.Errorf("override: %d %s", r.GetStatusCode(), r.GetBody())
	}
	// Negative / missing timestamps are rejected and write nothing.
	for _, body := range []map[string]any{{"video_path": video, "timestamp": -1}, {"video_path": video}} {
		if r := f.post(t, SavePath, body); r.GetStatusCode() != http.StatusBadRequest {
			t.Errorf("%v got %d", body, r.GetStatusCode())
		}
	}
	// ffmpeg failure surfaces an error and leaves no file.
	other := filepath.Join(f.tv, "Other Show", "Other S01E01.mp4")
	bad := writeExe(t, filepath.Join(f.root, "bin"), "ffmpeg-bad", `echo "Read-only file system" >&2; exit 1`)
	f.h.Tools = func(thumb.Config) (thumb.Tools, error) { return thumb.Tools{FFmpeg: bad, FFprobe: "x"}, nil }
	r = f.post(t, SavePath, map[string]any{"video_path": other, "timestamp": 5})
	if r.GetStatusCode() != http.StatusInternalServerError || !strings.Contains(string(r.GetBody()), "Read-only") {
		t.Errorf("failure: %d %s", r.GetStatusCode(), r.GetBody())
	}
	if _, err := os.Stat(filepath.Join(f.tv, "Other Show", "Other S01E01-thumb.jpg")); err == nil {
		t.Error("failed save must not leave a thumbnail")
	}
}

func TestFormatLabel(t *testing.T) {
	for in, want := range map[float64]string{0: "00:00", 65.9: "01:05", 3599: "59:59", 3725: "1:02:05", -3: "00:00"} {
		if got := FormatLabel(in); got != want {
			t.Errorf("FormatLabel(%v) = %q, want %q", in, got, want)
		}
	}
}

func listTotal(t *testing.T, f *fixture, q map[string]any) episodesResponse {
	t.Helper()
	r := f.get(t, EpisodesPath, q)
	var out episodesResponse
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &out) != nil {
		t.Fatalf("list: %d %s", r.GetStatusCode(), r.GetBody())
	}
	return out
}

func TestEpisodeCache(t *testing.T) {
	f := newFixture(t)
	first := listTotal(t, f, nil)
	if first.Cached || first.Total != 3 {
		t.Fatalf("first: %+v", first)
	}
	extra := f.ep("Molly S01E03.mkv")
	if err := os.WriteFile(extra, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Hit: new file is not visible yet; filters still work on cached data.
	if hit := listTotal(t, f, nil); !hit.Cached || hit.Total != 3 {
		t.Errorf("expected cache hit, got %+v", hit)
	}
	if hit := listTotal(t, f, map[string]any{"q": "other"}); !hit.Cached || hit.Total != 1 {
		t.Errorf("filter on cache: %+v", hit)
	}
	// refresh=1 bypasses the cache and refills it.
	if ref := listTotal(t, f, map[string]any{"refresh": "1"}); ref.Cached || ref.Total != 4 {
		t.Errorf("refresh: %+v", ref)
	}
	if hit := listTotal(t, f, nil); !hit.Cached || hit.Total != 4 {
		t.Errorf("after refresh: %+v", hit)
	}
	// Save invalidates: the new thumb shows up without refresh.
	if r := f.post(t, SavePath, map[string]any{"video_path": extra, "timestamp": 3}); r.GetStatusCode() != 200 {
		t.Fatalf("save: %d %s", r.GetStatusCode(), r.GetBody())
	}
	after := listTotal(t, f, nil)
	if after.Cached || after.Missing != 2 {
		t.Errorf("after save: %+v", after)
	}
	// Changing media_paths misses the cache; negative TTL disables it.
	f.h.CacheTTL = -1
	if r := listTotal(t, f, nil); r.Cached {
		t.Error("cache should be disabled")
	}
}

func TestPreviewPartialOnSoftDeadline(t *testing.T) {
	f := newFixture(t)
	probe := filepath.Join(f.root, "bin", "ffprobe")
	slow := writeExe(t, filepath.Join(f.root, "bin"), "ffmpeg-slow", `ss=""; prev=""; for a; do [ "$prev" = "-ss" ] && ss="$a"; prev="$a"; out="$a"; done
case "$ss" in [5-9]*) exec sleep 20;; esac
printf 'JPEG' > "$out"`)
	f.h.Tools = func(thumb.Config) (thumb.Tools, error) { return thumb.Tools{FFmpeg: slow, FFprobe: probe}, nil }
	f.h.PreviewBudget = 1500 * 1e6 // 1.5s
	r := f.post(t, PreviewPath, map[string]any{"video_path": f.ep("Molly S01E01.mkv"), "grid": 3})
	if r.GetStatusCode() != 200 {
		t.Fatalf("%d %s", r.GetStatusCode(), r.GetBody())
	}
	var out previewResponse
	_ = json.Unmarshal(r.GetBody(), &out)
	if !out.Partial || len(out.Frames) == 0 || len(out.Frames) >= 9 {
		t.Errorf("partial=%v frames=%d", out.Partial, len(out.Frames))
	}
	// Nothing finishing in time is a 504 with a clear message.
	never := writeExe(t, filepath.Join(f.root, "bin"), "ffmpeg-never", `exec sleep 20`)
	f.h.Tools = func(thumb.Config) (thumb.Tools, error) { return thumb.Tools{FFmpeg: never, FFprobe: probe}, nil }
	f.h.PreviewBudget = 500 * 1e6
	r = f.post(t, PreviewPath, map[string]any{"video_path": f.ep("Molly S01E01.mkv"), "grid": 3})
	if r.GetStatusCode() != http.StatusGatewayTimeout || !strings.Contains(string(r.GetBody()), "error") {
		t.Errorf("got %d %s", r.GetStatusCode(), r.GetBody())
	}
}

func TestPreviewClipRankingAndFallback(t *testing.T) {
	f := newFixture(t)
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query  string   `json:"query"`
			Images []string `json:"images"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		query = req.Query
		scores := make([]float64, len(req.Images))
		for i := range scores {
			scores[i] = float64(i) / 10 // later frames score higher
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"scores": scores})
	}))
	defer srv.Close()
	base := f.h.Config
	f.h.Config = func() thumb.Config { c := base(); c.ClipEndpoint = srv.URL; return c }

	r := f.post(t, PreviewPath, map[string]any{"video_path": f.ep("Molly S01E01.mkv"), "grid": 3})
	var out previewResponse
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &out) != nil {
		t.Fatalf("%d %s", r.GetStatusCode(), r.GetBody())
	}
	if !out.ClipUsed || out.ClipQuery != "Molly" || query != "Molly" || len(out.Frames) != 9 {
		t.Fatalf("clip_used=%v query=%q sent=%q frames=%d", out.ClipUsed, out.ClipQuery, query, len(out.Frames))
	}
	for i := 1; i < len(out.Frames); i++ {
		if out.Frames[i].Score > out.Frames[i-1].Score {
			t.Errorf("frames not sorted by CLIP score at %d", i)
		}
	}
	if out.Frames[0].Timestamp < out.Frames[8].Timestamp {
		t.Error("highest score (latest frame) should come first")
	}

	// A failing sidecar must not fail the preview.
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", 500) })
	r = f.post(t, PreviewPath, map[string]any{"video_path": f.ep("Molly S01E01.mkv"), "grid": 3})
	out = previewResponse{}
	_ = json.Unmarshal(r.GetBody(), &out)
	if r.GetStatusCode() != 200 || out.ClipUsed || !strings.Contains(out.ClipError, "HTTP 500") || len(out.Frames) != 9 {
		t.Errorf("fallback: %d used=%v err=%q frames=%d", r.GetStatusCode(), out.ClipUsed, out.ClipError, len(out.Frames))
	}
}

func TestProbeFrameRankRoutes(t *testing.T) {
	f := newFixture(t)
	vid := f.ep("Molly S01E01.mkv")

	r := f.post(t, ProbePath, map[string]any{"video_path": vid, "grid": 4})
	var pr probeResponse
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &pr) != nil || len(pr.Timestamps) != 16 || pr.Duration != 1000 || pr.ClipEnabled || pr.ClipQuery != "Molly" {
		t.Fatalf("probe: %d %s", r.GetStatusCode(), r.GetBody())
	}
	for i := 1; i < len(pr.Timestamps); i++ {
		if pr.Timestamps[i] <= pr.Timestamps[i-1] {
			t.Errorf("timestamps not ascending: %v", pr.Timestamps)
		}
	}
	if r := f.post(t, ProbePath, map[string]any{"video_path": vid, "grid": 7}); r.GetStatusCode() != 400 {
		t.Errorf("bad grid: %d", r.GetStatusCode())
	}

	r = f.post(t, FramePath, map[string]any{"video_path": vid, "timestamp": 125.0})
	var fr frameResponse
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &fr) != nil || fr.Label != "02:05" || !strings.HasPrefix(fr.ImageDataURL, "data:image/jpeg;base64,") {
		t.Fatalf("frame: %d %s", r.GetStatusCode(), r.GetBody())
	}
	if r := f.post(t, FramePath, map[string]any{"video_path": vid, "timestamp": -1}); r.GetStatusCode() != 400 {
		t.Errorf("negative ts: %d", r.GetStatusCode())
	}
	if r := f.post(t, FramePath, map[string]any{"video_path": vid}); r.GetStatusCode() != 400 {
		t.Errorf("missing ts: %d", r.GetStatusCode())
	}

	// Path traversal / outside roots rejected on probe and frame.
	bad := f.tv + "/Molly Show/../../outside.mkv"
	for _, p := range []string{ProbePath, FramePath} {
		if r := f.post(t, p, map[string]any{"video_path": bad, "grid": 3, "timestamp": 1}); r.GetStatusCode() != 400 {
			t.Errorf("%s traversal: %d", p, r.GetStatusCode())
		}
	}

	// Admin + CSRF.
	for _, p := range []string{ProbePath, FramePath, RankPath} {
		r := f.h.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "POST", Path: p, Headers: adminHeaders(), Body: []byte(`{"csrf_token":"bad"}`)})
		if r.GetStatusCode() != 403 {
			t.Errorf("%s bad csrf: %d", p, r.GetStatusCode())
		}
		r = f.h.Handle(context.Background(), &pluginv1.HandleHTTPRequest{Method: "POST", Path: p, Headers: map[string]string{"X-Silo-User-Id": "2", "X-Silo-User-Role": "user"}, Body: []byte(`{}`)})
		if r.GetStatusCode() != 403 {
			t.Errorf("%s non-admin: %d", p, r.GetStatusCode())
		}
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
	r = f.post(t, RankPath, map[string]any{"query": "Molly", "images": imgs})
	rk = rankResponse{}
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &rk) != nil || !rk.ClipUsed || len(rk.Scores) != 2 || rk.Scores[1] != 0.9 || rk.Query != "Molly" {
		t.Fatalf("rank ok: %d %s", r.GetStatusCode(), r.GetBody())
	}
	if r := f.post(t, RankPath, map[string]any{"query": "x", "images": []string{"not-a-data-url"}}); r.GetStatusCode() != 400 {
		t.Errorf("bad image: %d", r.GetStatusCode())
	}

	// Failing sidecar: HTTP 200 with clip_error.
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", 500) })
	r = f.post(t, RankPath, map[string]any{"query": "Molly", "images": imgs})
	rk = rankResponse{}
	if r.GetStatusCode() != 200 || json.Unmarshal(r.GetBody(), &rk) != nil || rk.ClipUsed || !strings.Contains(rk.ClipError, "HTTP 500") {
		t.Errorf("rank fallback: %d %s", r.GetStatusCode(), r.GetBody())
	}
}
