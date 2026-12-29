package thumb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// smartFixture builds fake ffmpeg/ffprobe: previews (-vf) copy a dark JPEG for
// timestamps below 400 and a checkerboard JPEG otherwise; full-quality
// extractions write "FULL-<ss>".
func smartFixture(t *testing.T) (g *SmartGenerator, video, dest string) {
	t.Helper()
	dir := t.TempDir()
	dark := filepath.Join(dir, "dark.jpg")
	good := filepath.Join(dir, "good.jpg")
	if err := os.WriteFile(dark, makeJPEG(t, func(int, int) uint8 { return 5 }), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(good, makeJPEG(t, func(x, y int) uint8 {
		if (x/8+y/8)%2 == 0 {
			return 255
		}
		return 0
	}), 0o644); err != nil {
		t.Fatal(err)
	}
	probe := fakeExe(t, dir, "ffprobe", `echo 1000`)
	ffmpeg := fakeExe(t, dir, "ffmpeg", `ss=""; prev=""; vf=""; for a; do [ "$prev" = "-ss" ] && ss="$a"; case "$a" in *scale=320*) vf=1;; esac; prev="$a"; out="$a"; done
if [ -n "$vf" ]; then
  if [ "${ss%%.*}" -lt 400 ]; then cp `+dark+` "$out"; else cp `+good+` "$out"; fi
else
  printf 'FULL-%s' "$ss" > "$out"
fi`)
	video = filepath.Join(dir, "Show - S01E01 - Canoe.mkv")
	touch(t, video)
	g = &SmartGenerator{
		FFmpegGenerator: &FFmpegGenerator{Tools: Tools{ffmpeg, probe}, MinPercent: 20, MaxPercent: 75, Rand: func() float64 { return 0 }},
		QualityFilter:   true, ClipCandidates: 9,
	}
	return g, video, filepath.Join(dir, "Show - S01E01 - Canoe-thumb.jpg")
}

func readDest(t *testing.T, dest string) string {
	t.Helper()
	b, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSmartGeneratorPlainWhenDisabled(t *testing.T) {
	g, video, dest := smartFixture(t)
	g.QualityFilter = false
	if err := g.Generate(context.Background(), video, dest); err != nil {
		t.Fatal(err)
	}
	if got := readDest(t, dest); got != "FULL-200.000" { // Rand=0 -> min percent, single frame
		t.Errorf("plain path wrote %q", got)
	}
}

func TestSmartGeneratorQualityFilterSkipsDarkFrames(t *testing.T) {
	g, video, dest := smartFixture(t)
	if err := g.Generate(context.Background(), video, dest); err != nil {
		t.Fatal(err)
	}
	// 6 candidates at 200,291.7,383.3 (dark) and 475,566.7,658.3 (good): first good wins.
	if got := readDest(t, dest); got != "FULL-475.000" {
		t.Errorf("quality pick wrote %q", got)
	}
}

func TestSmartGeneratorKeepsAllWhenEverythingDark(t *testing.T) {
	g, video, dest := smartFixture(t)
	g.MinPercent, g.MaxPercent = 1, 30 // every candidate < 400 => all dark
	if err := g.Generate(context.Background(), video, dest); err != nil {
		t.Fatalf("an all-dark episode must still get a thumbnail: %v", err)
	}
	if got := readDest(t, dest); got == "" {
		t.Error("empty thumbnail")
	}
}

func TestSmartGeneratorClipRankingAndFallback(t *testing.T) {
	g, video, dest := smartFixture(t)
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query  string   `json:"query"`
			Images []string `json:"images"`
		}
		_ = decodeJSON(r, &req)
		query = req.Query
		out := `{"scores":[`
		for i := range req.Images {
			if i > 0 {
				out += ","
			}
			out += string(rune('0'+i)) + ".5" // favour the last image
		}
		_, _ = w.Write([]byte(out + `]}`))
	}))
	defer srv.Close()
	g.ClipEndpoint = srv.URL
	if err := g.Generate(context.Background(), video, dest); err != nil {
		t.Fatal(err)
	}
	// 9 candidates, i=4..8 acceptable; the last (i=8, 688.889) has the top CLIP score.
	if got := readDest(t, dest); got != "FULL-688.889" || query != "Show Canoe" {
		t.Errorf("clip pick wrote %q with query %q", got, query)
	}

	// CLIP down: warn and fall back to the best quality frame (first good one).
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", 500) }))
	defer bad.Close()
	g.ClipEndpoint = bad.URL
	_ = os.Remove(dest)
	if err := g.Generate(context.Background(), video, dest); err != nil {
		t.Fatal(err)
	}
	if got := readDest(t, dest); got != "FULL-444.444" {
		t.Errorf("fallback wrote %q", got)
	}
}
