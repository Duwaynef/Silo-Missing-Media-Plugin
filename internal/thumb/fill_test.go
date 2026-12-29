package thumb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/history"
	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/silo"
)

type fillFake struct {
	mu      sync.Mutex
	uploads map[string]string
	epHits  int
	// uploadStatus, when set, is returned by the upload endpoint.
	uploadStatus int
}

func startFake(t *testing.T, vids map[string]string) (*fillFake, *silo.Client) {
	t.Helper()
	f := &fillFake{uploads: map[string]string{}}
	mux := http.NewServeMux()
	j := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	mux.HandleFunc("GET /api/v2/profiles", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"items": []map[string]any{{"id": "p", "is_primary": true}}})
	})
	mux.HandleFunc("GET /api/v2/libraries", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"items": []map[string]any{{"id": "L", "name": "TV", "type": "series", "enabled": true}}})
	})
	mux.HandleFunc("GET /api/v2/catalog", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"items": []map[string]any{{"content_id": "s", "title": "Molly Show", "genres": []string{"Kids", "Animation"}}}})
	})
	mux.HandleFunc("GET /api/v2/catalog/series/s/seasons", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"items": []map[string]any{{"content_id": "sn", "season_number": 1, "title": "S1", "episode_count": 3}}})
	})
	mux.HandleFunc("GET /api/v2/catalog/series/s/seasons/1/episodes", func(w http.ResponseWriter, r *http.Request) {
		j(w, map[string]any{"items": []map[string]any{
			{"content_id": "e1", "season_number": 1, "episode_number": 1, "title": "One", "files": []map[string]any{{"file_id": "f-e1"}}, "still_url": "u", "still_is_episode_still": true},
			{"content_id": "e2", "season_number": 1, "episode_number": 2, "title": "Two", "files": []map[string]any{{"file_id": "f-e2"}}, "still_url": "u", "still_is_episode_still": false},
			{"content_id": "e3", "season_number": 1, "episode_number": 3, "title": "Three", "files": []map[string]any{{"file_id": "f-e3"}}},
			{"content_id": "e4", "season_number": 1, "episode_number": 4, "title": "Unripped", "files": []any{}},
		}})
	})
	mux.HandleFunc("GET /api/v2/admin/items/{id}/files", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("id") != "s" {
			f.mu.Lock()
			f.epHits++
			f.mu.Unlock()
			http.Error(w, `{"detail":"Item not found"}`, 404)
			return
		}
		var items []map[string]any
		for id, p := range vids {
			items = append(items, map[string]any{"id": "f-" + id, "file_path": p})
		}
		j(w, map[string]any{"items": items})
	})
	mux.HandleFunc("POST /api/v2/admin/items/{id}/images/upload", func(w http.ResponseWriter, r *http.Request) {
		if f.uploadStatus != 0 {
			http.Error(w, `{"detail":"nope"}`, f.uploadStatus)
			return
		}
		_ = r.ParseMultipartForm(1 << 20)
		file, _, _ := r.FormFile("image")
		data, _ := io.ReadAll(file)
		f.mu.Lock()
		f.uploads[r.PathValue("id")] = r.FormValue("type") + ":" + string(data)
		f.mu.Unlock()
		j(w, map[string]any{"content_id": r.PathValue("id"), "stored_path": "p", "thumbhash": "t"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return f, silo.New(srv.URL, "key")
}

type fakeFramer struct {
	queries []string
	prefer  []bool
}

func (f *fakeFramer) BestFrame(_ context.Context, video, query string, prefer bool) (Frame, error) {
	f.queries = append(f.queries, query)
	f.prefer = append(f.prefer, prefer)
	return Frame{JPEG: []byte("JPG:" + filepath.Base(video)), Timestamp: 12.5, CLIPScore: 0.4}, nil
}

func TestFillerUploadsOnlyMissingAndWritesNothingBesideMedia(t *testing.T) {
	dir := t.TempDir()
	v2, v3 := filepath.Join(dir, "two.mkv"), filepath.Join(dir, "three.mkv")
	touch(t, v2)
	touch(t, v3)
	fake, c := startFake(t, map[string]string{"e2": v2, "e3": v3})
	fr := &fakeFramer{}
	st, err := (&Filler{Config: DefaultConfig(), Silo: c, Frames: fr, Log: quiet()}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if fake.epHits != 0 || st.Unripped != 1 {
		t.Errorf("episode files endpoint hit %d times, unripped %d", fake.epHits, st.Unripped)
	}
	if st.Libraries != 1 || st.Checked != 3 || st.HadStill != 1 || st.Uploaded != 2 || st.Failed != 0 {
		t.Errorf("%+v", st)
	}
	if fake.uploads["e2"] != "still:JPG:two.mkv" || fake.uploads["e3"] != "still:JPG:three.mkv" || len(fake.uploads) != 2 {
		t.Errorf("uploads %v", fake.uploads)
	}
	if strings.Join(fr.queries, "|") != "Molly Show Two|Molly Show Three" {
		t.Errorf("queries %v", fr.queries)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 2 {
		t.Errorf("media dir must be untouched, has %d entries", len(entries))
	}
}

func TestFillerDryRunMaxPerRunAndMissingFile(t *testing.T) {
	dir := t.TempDir()
	v2 := filepath.Join(dir, "two.mkv")
	touch(t, v2)
	fake, c := startFake(t, map[string]string{"e2": v2, "e3": filepath.Join(dir, "gone.mkv")})
	cfg := DefaultConfig()
	cfg.DryRun = true
	st, err := (&Filler{Config: cfg, Silo: c, Log: quiet()}).Run(context.Background())
	if err != nil || st.WouldMake != 2 || st.Uploaded != 0 || len(fake.uploads) != 0 {
		t.Fatalf("dry run %+v %v %v", st, err, fake.uploads)
	}
	cfg.MaxPerRun = 1
	st, _ = (&Filler{Config: cfg, Silo: c, Log: quiet()}).Run(context.Background())
	if st.WouldMake != 1 || !st.Limited {
		t.Errorf("max_per_run: %+v", st)
	}
	st, err = (&Filler{Config: DefaultConfig(), Silo: c, Frames: &fakeFramer{}, Log: quiet()}).Run(context.Background())
	if err != nil || st.Uploaded != 1 || st.Failed != 1 {
		t.Errorf("unreadable file counts as failed: %+v %v", st, err)
	}
}

func TestFillerCancelled(t *testing.T) {
	_, c := startFake(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := (&Filler{Config: DefaultConfig(), Silo: c, Log: quiet()}).Run(ctx); err == nil {
		t.Error("cancelled run must return an error")
	}
}

func TestFillerPreferAnimationAndHistory(t *testing.T) {
	dir := t.TempDir()
	v2, v3 := filepath.Join(dir, "two.mkv"), filepath.Join(dir, "three.mkv")
	touch(t, v2)
	touch(t, v3)
	_, c := startFake(t, map[string]string{"e2": v2, "e3": v3})
	hist, _ := history.Open(filepath.Join(dir, "h", "history.json"))
	cfg := DefaultConfig()
	cfg.ClipEndpoint = "http://clip.invalid:8099"
	fr := &fakeFramer{}
	if _, err := (&Filler{Config: cfg, Silo: c, Frames: fr, Log: quiet(), History: hist}).Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(fr.prefer) != 2 || !fr.prefer[0] || !fr.prefer[1] {
		t.Errorf("animated series with CLIP should prefer animation: %v", fr.prefer)
	}
	e, ok := hist.Get("e2")
	if !ok || e.Source != "auto" || e.Timestamp != 12.5 || e.CLIPScore != 0.4 || e.Label != "S01E02" || e.SeriesTitle != "Molly Show" || e.SeriesContentID != "s" {
		t.Errorf("history: %+v %v", e, ok)
	}
	cfg.PreferAnimation = false
	fr = &fakeFramer{}
	_, _ = (&Filler{Config: cfg, Silo: c, Frames: fr, Log: quiet()}).Run(context.Background())
	if len(fr.prefer) != 2 || fr.prefer[0] || fr.prefer[1] {
		t.Errorf("prefer_animation off: %v", fr.prefer)
	}
	fr = &fakeFramer{}
	_, _ = (&Filler{Config: DefaultConfig(), Silo: c, Frames: fr, Log: quiet()}).Run(context.Background())
	if len(fr.prefer) != 2 || fr.prefer[0] {
		t.Errorf("no CLIP endpoint: %v", fr.prefer)
	}
}

func TestClipQueryDedupesSeries(t *testing.T) {
	if got := ClipQuery("Arthur", "Arthur vs. the Piano"); got != "Arthur vs. the Piano" {
		t.Errorf("got %q", got)
	}
	if got := ClipQuery("Show", "Canoe"); got != "Show Canoe" {
		t.Errorf("got %q", got)
	}
}

type failFramer struct{ calls int }

func (f *failFramer) BestFrame(context.Context, string, string, bool) (Frame, error) {
	f.calls++
	return Frame{}, errors.New("broken file")
}

func TestFailuresDoNotSpendMaxPerRunBudget(t *testing.T) {
	dir := t.TempDir()
	v2, v3 := filepath.Join(dir, "two.mkv"), filepath.Join(dir, "three.mkv")
	touch(t, v2)
	touch(t, v3)
	_, c := startFake(t, map[string]string{"e2": v2, "e3": v3})
	cfg := DefaultConfig()
	cfg.MaxPerRun = 1
	ff := &failFramer{}
	st, err := (&Filler{Config: cfg, Silo: c, Frames: ff, Log: quiet()}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ff.calls != 2 || st.Failed != 2 || st.Uploaded != 0 || st.Limited {
		t.Errorf("failures must not use up max_per_run: calls=%d %+v", ff.calls, st)
	}
}

func TestRunStopsOnForbiddenUpload(t *testing.T) {
	dir := t.TempDir()
	v2, v3 := filepath.Join(dir, "two.mkv"), filepath.Join(dir, "three.mkv")
	touch(t, v2)
	touch(t, v3)
	f, c := startFake(t, map[string]string{"e2": v2, "e3": v3})
	f.uploadStatus = http.StatusForbidden
	fr := &fakeFramer{}
	st, err := (&Filler{Config: DefaultConfig(), Silo: c, Frames: fr, Log: quiet()}).Run(context.Background())
	if err == nil || len(fr.prefer) != 1 || st.Failed != 1 {
		t.Errorf("403 must stop the run: err=%v frames=%d %+v", err, len(fr.prefer), st)
	}
}

func TestRunDoesNotOverwriteHandPickedStill(t *testing.T) {
	dir := t.TempDir()
	v2, v3 := filepath.Join(dir, "two.mkv"), filepath.Join(dir, "three.mkv")
	touch(t, v2)
	touch(t, v3)
	f, c := startFake(t, map[string]string{"e2": v2, "e3": v3})
	hist, _ := history.Open(filepath.Join(dir, "h", "history.json"))
	// e2 was picked by hand "in the future", i.e. after the run started.
	_ = hist.Record(history.Entry{ContentID: "e2", Source: "manual", UpdatedAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano)})
	st, err := (&Filler{Config: DefaultConfig(), Silo: c, Frames: &fakeFramer{}, Log: quiet(), History: hist}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.uploads["e2"]; ok || st.Skipped != 1 || st.Uploaded != 1 {
		t.Errorf("hand-picked still overwritten: uploads=%v %+v", f.uploads, st)
	}
}

func TestRunStopsAfterTooManyFailures(t *testing.T) {
	dir := t.TempDir()
	vids := map[string]string{}
	var items []map[string]any
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("x%d", i)
		p := filepath.Join(dir, id+".mkv")
		touch(t, p)
		vids[id] = p
		items = append(items, map[string]any{"content_id": id, "season_number": 1, "episode_number": i + 1, "title": id, "files": []map[string]any{{"file_id": "f-" + id}}})
	}
	_, c := startFake(t, vids)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/catalog/series/s/seasons/1/episodes" {
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
			return
		}
		u, _ := url.Parse(c.Origin)
		r.URL.Scheme, r.URL.Host, r.RequestURI = "http", u.Host, ""
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	ff := &failFramer{}
	st, err := (&Filler{Config: DefaultConfig(), Silo: silo.New(srv.URL, "key"), Frames: ff, Log: quiet()}).Run(context.Background())
	if err != nil || ff.calls != maxFailuresPerRun || !st.Limited {
		t.Errorf("calls=%d err=%v %+v", ff.calls, err, st)
	}
}

// recheckSetup returns a fake Silo where e1 already has an episode still,
// plus a history store seeded with entry for e1 (skipped when entry is nil).
func recheckSetup(t *testing.T, entry *history.Entry) (*fillFake, *silo.Client, *history.Store) {
	t.Helper()
	dir := t.TempDir()
	vids := map[string]string{}
	for _, id := range []string{"e1", "e2", "e3"} {
		p := filepath.Join(dir, id+".mkv")
		touch(t, p)
		vids[id] = p
	}
	f, c := startFake(t, vids)
	hist, _ := history.Open(filepath.Join(dir, "h", "history.json"))
	if entry != nil {
		entry.ContentID = "e1"
		entry.UpdatedAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
		_ = hist.Record(*entry)
	}
	return f, c, hist
}

func runRecheck(t *testing.T, c *silo.Client, hist *history.Store, auto, manual bool) Stats {
	t.Helper()
	cfg := DefaultConfig()
	cfg.RecheckAuto, cfg.OverwriteManual = auto, manual
	st, err := (&Filler{Config: cfg, Silo: c, Frames: &fakeFramer{}, Log: quiet(), History: hist}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestRecheckSkipsStillsWithoutPluginHistory(t *testing.T) {
	f, c, hist := recheckSetup(t, nil)
	st := runRecheck(t, c, hist, true, true)
	if _, ok := f.uploads["e1"]; ok || st.Rechecked != 0 || st.HadStill != 1 {
		t.Errorf("TMDB/TVDB still touched: %v %+v", f.uploads, st)
	}
}

func TestRecheckAutoOnlyManualProtected(t *testing.T) {
	f, c, hist := recheckSetup(t, &history.Entry{Source: "manual", CLIPScore: 0.1})
	st := runRecheck(t, c, hist, true, false)
	if _, ok := f.uploads["e1"]; ok || st.Rechecked != 0 {
		t.Errorf("manual pick re-evaluated: %v %+v", f.uploads, st)
	}
	f, c, hist = recheckSetup(t, &history.Entry{Source: "auto", CLIPScore: 0.1})
	st = runRecheck(t, c, hist, true, false)
	if _, ok := f.uploads["e1"]; !ok || st.Rechecked != 1 {
		t.Errorf("auto still not re-evaluated: %v %+v", f.uploads, st)
	}
}

func TestRecheckKeepsUnlessScoreHigher(t *testing.T) {
	f, c, hist := recheckSetup(t, &history.Entry{Source: "auto", CLIPScore: 0.4})
	st := runRecheck(t, c, hist, true, false) // new score 0.4 is not higher
	if _, ok := f.uploads["e1"]; ok || st.Kept != 1 || st.Rechecked != 1 {
		t.Errorf("equal score must keep: %v %+v", f.uploads, st)
	}
	f, c, hist = recheckSetup(t, &history.Entry{Source: "auto", CLIPScore: 0.9})
	if st = runRecheck(t, c, hist, true, false); st.Kept != 1 || len(f.uploads["e1"]) > 0 {
		t.Errorf("lower score must keep: %v %+v", f.uploads, st)
	}
	f, c, hist = recheckSetup(t, &history.Entry{Source: "auto", CLIPScore: 0.2})
	if st = runRecheck(t, c, hist, true, false); st.Kept != 0 || f.uploads["e1"] == "" {
		t.Errorf("higher score must replace: %v %+v", f.uploads, st)
	}
	if e, _ := hist.Get("e1"); e.CLIPScore != 0.4 {
		t.Errorf("history not updated: %+v", e)
	}
	f, c, hist = recheckSetup(t, &history.Entry{Source: "auto"}) // no score recorded
	if runRecheck(t, c, hist, true, false); f.uploads["e1"] == "" {
		t.Errorf("entry without CLIP score must be replaceable: %v", f.uploads)
	}
}

func TestRecheckOffLeavesStillsAlone(t *testing.T) {
	f, c, hist := recheckSetup(t, &history.Entry{Source: "auto", CLIPScore: 0.1})
	runRecheck(t, c, hist, false, false)
	if _, ok := f.uploads["e1"]; ok {
		t.Errorf("recheck off must not touch existing stills: %v", f.uploads)
	}
}

func TestRecheckOverwriteManual(t *testing.T) {
	f, c, hist := recheckSetup(t, &history.Entry{Source: "manual", CLIPScore: 0.1})
	st := runRecheck(t, c, hist, true, true)
	if f.uploads["e1"] == "" || st.Rechecked != 1 {
		t.Errorf("manual pick should be re-evaluated: %v %+v", f.uploads, st)
	}
}
