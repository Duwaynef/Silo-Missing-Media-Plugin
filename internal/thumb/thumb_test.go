package thumb

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestHasSidecarAllExtensions(t *testing.T) {
	for _, ext := range []string{".jpg", ".jpeg", ".png", ".webp", ".tbn", ".gif"} {
		for _, pattern := range []string{"-thumb", ""} {
			dir := t.TempDir()
			video := filepath.Join(dir, "Show S01E01.mkv")
			touch(t, video)
			if HasSidecar(video) {
				t.Fatal("no sidecar yet")
			}
			touch(t, filepath.Join(dir, "Show S01E01"+pattern+ext))
			if !HasSidecar(video) {
				t.Errorf("sidecar %q%s not detected", pattern, ext)
			}
		}
	}
}

func TestHasSidecarIgnoresOtherEpisodes(t *testing.T) {
	dir := t.TempDir()
	touch(t, filepath.Join(dir, "S01E02-thumb.jpg"))
	if HasSidecar(filepath.Join(dir, "S01E01.mkv")) {
		t.Error("other episode's thumb matched")
	}
}

func TestIsVideoAndIgnoredDirs(t *testing.T) {
	for _, n := range []string{"a.mkv", "a.MP4", "a.m4v", "a.avi", "a.mov", "a.ts", "a.webm", "a.wmv"} {
		if !IsVideo(n) {
			t.Errorf("%s should be video", n)
		}
	}
	for _, n := range []string{"a.jpg", "a.srt", "a.nfo", "a"} {
		if IsVideo(n) {
			t.Errorf("%s should not be video", n)
		}
	}
	for _, n := range []string{"Extras", "FEATURETTES", "trailers", "Sample", ".trickplay", "@eaDir", ".hidden"} {
		if !IsIgnoredDir(n) {
			t.Errorf("%s should be ignored", n)
		}
	}
	if IsIgnoredDir("Season 01") {
		t.Error("Season 01 must not be ignored")
	}
}

func TestRandomTimestampBounds(t *testing.T) {
	const d = 3000.0
	for _, r := range []float64{0, 0.25, 0.5, 0.999999, 1, 5, -1} {
		ts := RandomTimestamp(d, 20, 75, r)
		if ts < d*0.20 || ts > d*0.75 {
			t.Errorf("r=%v ts=%v out of bounds", r, ts)
		}
	}
	if got := RandomTimestamp(d, 20, 75, 0); got != 600 {
		t.Errorf("r=0 want 600 got %v", got)
	}
	if got := RandomTimestamp(d, 50, 10, 0.5); got != 1500 {
		t.Errorf("inverted range collapses to min, got %v", got)
	}
}

func TestRandomTimestampShortAndZero(t *testing.T) {
	if got := RandomTimestamp(0, 20, 75, 0.5); got != FallbackOffsetSeconds {
		t.Errorf("zero duration: %v", got)
	}
	if got := RandomTimestamp(-5, 20, 75, 0.5); got != FallbackOffsetSeconds {
		t.Errorf("negative duration: %v", got)
	}
	if got := RandomTimestamp(8, 20, 75, 0.5); got != 4 {
		t.Errorf("short duration: %v", got)
	}
}

func TestParseDuration(t *testing.T) {
	if d, err := parseDuration(" 1234.5\n"); err != nil || d != 1234.5 {
		t.Errorf("got %v %v", d, err)
	}
	for _, bad := range []string{"", "N/A", "-3", "NaN"} {
		if _, err := parseDuration(bad); err == nil {
			t.Errorf("%q should fail", bad)
		}
	}
}

func fakeExe(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func withCandidates(t *testing.T, ffmpeg, ffprobe []string, lp func(string) (string, error)) {
	t.Helper()
	of, op, ol := ffmpegCandidates, ffprobeCandidates, lookPath
	ffmpegCandidates, ffprobeCandidates, lookPath = ffmpeg, ffprobe, lp
	t.Cleanup(func() { ffmpegCandidates, ffprobeCandidates, lookPath = of, op, ol })
}

func TestResolveToolsOrder(t *testing.T) {
	dir := t.TempDir()
	override := fakeExe(t, dir, "my-ffmpeg", "")
	c1 := fakeExe(t, dir, "c1-ffmpeg", "")
	c2 := fakeExe(t, dir, "c2-ffmpeg", "")
	p1 := fakeExe(t, dir, "c1-ffprobe", "")
	onPath := fakeExe(t, dir, "path-ffprobe", "")
	lp := func(n string) (string, error) {
		if n == "ffprobe" {
			return onPath, nil
		}
		return "", errors.New("nf")
	}
	withCandidates(t, []string{filepath.Join(dir, "missing"), c1, c2}, []string{filepath.Join(dir, "none")}, lp)

	tools, err := ResolveTools(override, "")
	if err != nil || tools.FFmpeg != override || tools.FFprobe != onPath {
		t.Fatalf("override/PATH: %+v %v", tools, err)
	}
	tools, err = ResolveTools("", p1)
	if err != nil || tools.FFmpeg != c1 || tools.FFprobe != p1 {
		t.Fatalf("candidate order: %+v %v", tools, err)
	}
}

func TestResolveToolsErrors(t *testing.T) {
	withCandidates(t, []string{"/nonexistent/ffmpeg"}, []string{"/nonexistent/ffprobe"},
		func(string) (string, error) { return "", errors.New("nf") })
	if _, err := ResolveTools("", ""); err == nil {
		t.Fatal("expected error when ffmpeg missing")
	}
	if _, err := ResolveTools("/nonexistent/custom", ""); err == nil {
		t.Fatal("expected error for bad override")
	}
}

func TestFFmpegGeneratorWithFakeBinaries(t *testing.T) {
	dir := t.TempDir()
	probe := fakeExe(t, dir, "ffprobe", `echo 1000`)
	// last arg is output file; record -ss value
	ffmpeg := fakeExe(t, dir, "ffmpeg", `for a; do out="$a"; done
echo "$@" > "`+filepath.Join(dir, "args.txt")+`"
echo jpegdata > "$out"`)
	video := filepath.Join(dir, "ep.mkv")
	touch(t, video)
	g := &FFmpegGenerator{Tools: Tools{ffmpeg, probe}, MinPercent: 20, MaxPercent: 75, Rand: func() float64 { return 0 }}
	dest := filepath.Join(dir, "ep-thumb.jpg")
	if err := g.Generate(context.Background(), video, dest); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(dest); string(b) != "jpegdata\n" {
		t.Errorf("dest content %q", b)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args.txt"))
	want := "-nostdin -hide_banner -loglevel error -ss 200.000 -i " + video + " -frames:v 1 -q:v 2 -y "
	if got := string(args); len(got) < len(want) || got[:len(want)] != want {
		t.Errorf("args = %q", got)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if len(e.Name()) > 7 && e.Name()[:7] == ".thumb-" {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

func TestFFmpegGeneratorFailureLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	probe := fakeExe(t, dir, "ffprobe", `exit 1`) // duration unreadable -> fallback
	ffmpeg := fakeExe(t, dir, "ffmpeg", `echo boom >&2; exit 1`)
	g := &FFmpegGenerator{Tools: Tools{ffmpeg, probe}, MinPercent: 20, MaxPercent: 75}
	dest := filepath.Join(dir, "x-thumb.jpg")
	if err := g.Generate(context.Background(), filepath.Join(dir, "x.mkv"), dest); err == nil {
		t.Fatal("expected error")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Error("dest should not exist")
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() != "ffprobe" && e.Name() != "ffmpeg" {
			t.Errorf("leftover %s", e.Name())
		}
	}
}

func TestFFmpegGeneratorCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	g := &FFmpegGenerator{}
	if err := g.Generate(ctx, "a.mkv", "a-thumb.jpg"); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

type fakeGen struct {
	mu    sync.Mutex
	calls []string
	after func(n int)
}

func (f *fakeGen) Generate(_ context.Context, video, dest string) error {
	f.mu.Lock()
	f.calls = append(f.calls, video)
	n := len(f.calls)
	f.mu.Unlock()
	if f.after != nil {
		f.after(n)
	}
	return os.WriteFile(dest, []byte("img"), 0o644)
}

func quiet() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

func libraryFixture(t *testing.T) string {
	root := t.TempDir()
	for _, f := range []string{
		"Show/Season 01/S01E01.mkv",
		"Show/Season 01/S01E02.mkv",
		"Show/Season 01/S01E03.mp4",
		"Show/Season 01/S01E03-thumb.png", // has sidecar
		"Show/Season 01/S01E04.mkv",
		"Show/Season 01/S01E04.jpg", // has sidecar
		"Show/Season 01/notes.txt",
		"Show/Extras/bonus.mkv",
		"Show/.trickplay/x.mkv",
		"Show/@eaDir/y.mkv",
		"Show/Season 01/.hidden.mkv",
	} {
		touch(t, filepath.Join(root, f))
	}
	return root
}

func cfgFor(roots ...string) Config {
	c := DefaultConfig()
	c.MediaPaths = roots
	return c
}

func TestScannerFillsOnlyMissing(t *testing.T) {
	root := libraryFixture(t)
	g := &fakeGen{}
	st, err := (&Scanner{Config: cfgFor(root, "/nonexistent-root"), Gen: g, Log: quiet()}).Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := append([]string(nil), g.calls...)
	sort.Strings(got)
	want := []string{filepath.Join(root, "Show/Season 01/S01E01.mkv"), filepath.Join(root, "Show/Season 01/S01E02.mkv")}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("calls = %v", got)
	}
	if st.Created != 2 || st.Skipped != 2 || st.Scanned != 4 || st.MissingRoots != 1 {
		t.Errorf("stats %+v", st)
	}
	if _, err := os.Stat(filepath.Join(root, "Show/Season 01/S01E01-thumb.jpg")); err != nil {
		t.Error("thumb not written")
	}
	// second run is a no-op
	g2 := &fakeGen{}
	st, _ = (&Scanner{Config: cfgFor(root), Gen: g2, Log: quiet()}).Run(context.Background())
	if len(g2.calls) != 0 || st.Created != 0 {
		t.Error("second run should do nothing")
	}
}

func TestScannerOverwrite(t *testing.T) {
	root := libraryFixture(t)
	g := &fakeGen{}
	c := cfgFor(root)
	c.OverwriteExisting = true
	st, _ := (&Scanner{Config: c, Gen: g, Log: quiet()}).Run(context.Background())
	if st.Created != 4 || st.Skipped != 0 {
		t.Errorf("stats %+v", st)
	}
}

func TestScannerDryRun(t *testing.T) {
	root := libraryFixture(t)
	g := &fakeGen{}
	c := cfgFor(root)
	c.DryRun = true
	st, err := (&Scanner{Config: c, Gen: g, Log: quiet()}).Run(context.Background())
	if err != nil || st.WouldMake != 2 || st.Created != 0 || len(g.calls) != 0 {
		t.Fatalf("%+v %v %v", st, err, g.calls)
	}
	if _, err := os.Stat(filepath.Join(root, "Show/Season 01/S01E01-thumb.jpg")); !os.IsNotExist(err) {
		t.Error("dry run wrote a file")
	}
}

func TestScannerMaxPerRun(t *testing.T) {
	root := libraryFixture(t)
	g := &fakeGen{}
	c := cfgFor(root)
	c.MaxPerRun = 1
	st, _ := (&Scanner{Config: c, Gen: g, Log: quiet()}).Run(context.Background())
	if st.Created != 1 || len(g.calls) != 1 || !st.Limited {
		t.Errorf("%+v", st)
	}
}

func TestScannerCancellation(t *testing.T) {
	root := libraryFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	g := &fakeGen{after: func(int) { cancel() }}
	st, err := (&Scanner{Config: cfgFor(root), Gen: g, Log: quiet()}).Run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if len(g.calls) != 1 {
		t.Errorf("should stop after cancel, calls=%d stats=%+v", len(g.calls), st)
	}
}

func TestScannerFailureContinues(t *testing.T) {
	root := libraryFixture(t)
	n := 0
	gen := genFunc(func(_ context.Context, _, dest string) error {
		n++
		if n == 1 {
			return errors.New("bad file")
		}
		return os.WriteFile(dest, []byte("i"), 0o644)
	})
	st, err := (&Scanner{Config: cfgFor(root), Gen: gen, Log: quiet()}).Run(context.Background())
	if err != nil || st.Failed != 1 || st.Created != 1 {
		t.Errorf("%+v %v", st, err)
	}
}

type genFunc func(ctx context.Context, video, dest string) error

func (f genFunc) Generate(ctx context.Context, v, d string) error { return f(ctx, v, d) }

func TestCustomSuffix(t *testing.T) {
	if got := ThumbPath("/a/b/ep.mkv", "-poster.png"); got != "/a/b/ep-poster.png" {
		t.Error(got)
	}
	if got := ThumbPath("/a/b/ep.mkv", ""); got != "/a/b/ep-thumb.jpg" {
		t.Error(got)
	}
}

func entry(key string, m map[string]any) *pluginv1.ConfigEntry {
	s, _ := structpb.NewStruct(m)
	return &pluginv1.ConfigEntry{Key: key, Value: s}
}

func TestParseEntries(t *testing.T) {
	d := ParseEntries(nil)
	if d.MinPercent != 20 || d.MaxPercent != 75 || d.ThumbSuffix != "-thumb.jpg" || d.MaxPerRun != 0 || d.DryRun || d.OverwriteExisting || d.LogLevel != slog.LevelInfo {
		t.Errorf("defaults %+v", d)
	}
	c := ParseEntries([]*pluginv1.ConfigEntry{
		entry("thumbnails", map[string]any{
			"media_paths": "/a/tv, /b/tv\n/c/tv\r\n\n", "min_percent": 30, "max_percent": 10,
			"thumb_suffix": "-t.jpg", "ffmpeg_path": " /x/ffmpeg ", "max_per_run": 5,
			"dry_run": true, "overwrite_existing": true,
		}),
		entry("logging", map[string]any{"level": "DEBUG"}),
		nil,
	})
	if len(c.MediaPaths) != 3 || c.MediaPaths[1] != "/b/tv" || c.MediaPaths[2] != "/c/tv" {
		t.Errorf("paths %v", c.MediaPaths)
	}
	if c.MinPercent != 30 || c.MaxPercent != 30 {
		t.Errorf("percent clamp: %d %d", c.MinPercent, c.MaxPercent)
	}
	if c.ThumbSuffix != "-t.jpg" || c.FFmpegPath != "/x/ffmpeg" || c.MaxPerRun != 5 || !c.DryRun || !c.OverwriteExisting || c.LogLevel != slog.LevelDebug {
		t.Errorf("%+v", c)
	}
	c = ParseEntries([]*pluginv1.ConfigEntry{entry("thumbnails", map[string]any{"min_percent": 0, "max_percent": 500})})
	if c.MinPercent != 1 || c.MaxPercent != 99 {
		t.Errorf("range clamp %d %d", c.MinPercent, c.MaxPercent)
	}
}

func TestListEpisodesSidecarsFromDirListing(t *testing.T) {
	dir := t.TempDir()
	touch := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range []string{"a.mkv", "a-thumb.jpg", "b.mkv", "b.png", "c.mkv", "d.mkv", "D-thumb.jpg", ".hidden.mkv"} {
		touch(n)
	}
	if err := os.Symlink(filepath.Join(dir, "a.mkv"), filepath.Join(dir, "c.jpg")); err != nil { // symlink to a regular file counts
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.MediaPaths = []string{dir}
	eps, _, err := ListEpisodes(context.Background(), cfg, 0)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range eps {
		got[e.Filename] = filepath.Base(e.ThumbPath)
	}
	want := map[string]string{"a.mkv": "a-thumb.jpg", "b.mkv": "b.png", "c.mkv": "c.jpg", "d.mkv": "."}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: sidecar %q, want %q (case-sensitive like FindSidecar)", k, got[k], v)
		}
	}
}

func TestParseEntriesQualityAndClip(t *testing.T) {
	if c := DefaultConfig(); !c.QualityFilter || c.ClipEndpoint != "" || c.ClipCandidates != 18 {
		t.Errorf("defaults: %+v", c)
	}
	mk := func(m map[string]any) Config {
		v, _ := structpb.NewStruct(m)
		return ParseEntries([]*pluginv1.ConfigEntry{{Key: "thumbnails", Value: v}})
	}
	if c := mk(map[string]any{"media_paths": "/a"}); !c.QualityFilter || c.ClipCandidates != 18 {
		t.Errorf("unset keeps defaults: %+v", c)
	}
	c := mk(map[string]any{"quality_filter": false, "clip_endpoint": " http://h:8099 ", "clip_candidates": 100})
	if c.QualityFilter || c.ClipEndpoint != "http://h:8099" || c.ClipCandidates != 48 {
		t.Errorf("parsed: %+v", c)
	}
	if c := mk(map[string]any{"clip_candidates": 2}); c.ClipCandidates != 9 {
		t.Errorf("min clamp: %d", c.ClipCandidates)
	}
}
