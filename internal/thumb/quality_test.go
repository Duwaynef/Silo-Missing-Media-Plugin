package thumb

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
)

func makeJPEG(t *testing.T, fn func(x, y int) uint8) []byte {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 320, 180))
	for y := 0; y < 180; y++ {
		for x := 0; x < 320; x++ {
			img.SetGray(x, y, color.Gray{Y: fn(x, y)})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestScoreJPEG(t *testing.T) {
	solid := func(v uint8) func(int, int) uint8 { return func(int, int) uint8 { return v } }
	checker := func(x, y int) uint8 {
		if (x/8+y/8)%2 == 0 {
			return 255
		}
		return 0
	}
	gradient := func(x, _ int) uint8 { return uint8(x * 255 / 319) } // smooth: contrast but no edges
	cases := []struct {
		name       string
		fn         func(int, int) uint8
		acceptable bool
	}{
		{"black", solid(0), false},
		{"dark", solid(10), false},
		{"flat gray", solid(128), false},
		{"white", solid(255), false},
		{"checkerboard", checker, true},
		{"smooth gradient (blurry)", gradient, false},
	}
	scores := map[string]QualityScore{}
	for _, c := range cases {
		s, err := ScoreJPEG(makeJPEG(t, c.fn))
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		scores[c.name] = s
		if s.Acceptable != c.acceptable {
			t.Errorf("%s: acceptable=%v, want %v (%+v)", c.name, s.Acceptable, c.acceptable, s)
		}
		if s.Score < 0 || s.Score > 1 {
			t.Errorf("%s: score %v out of range", c.name, s.Score)
		}
	}
	if scores["black"].MeanLuma > 5 || scores["white"].MeanLuma < 250 {
		t.Errorf("luma: black %v white %v", scores["black"].MeanLuma, scores["white"].MeanLuma)
	}
	if scores["flat gray"].StdLuma > 3 || scores["checkerboard"].StdLuma < 100 || scores["checkerboard"].EdgeEnergy < 20 {
		t.Errorf("std/edge: %+v %+v", scores["flat gray"], scores["checkerboard"])
	}
	if scores["checkerboard"].Score <= scores["flat gray"].Score || scores["checkerboard"].Score <= scores["smooth gradient (blurry)"].Score {
		t.Error("checkerboard should outscore flat and blurry frames")
	}
	if _, err := ScoreJPEG([]byte("not a jpeg")); err == nil {
		t.Error("garbage should error")
	}
}

func TestEpisodeQuery(t *testing.T) {
	cases := map[string]string{
		"/tv/Molly of Denali/Season 1/Molly of Denali - S01E05 - Berry Picking [1080p WEB-DL].mkv": "Molly of Denali Berry Picking",
		"/tv/Show/Show.Name.S02E10.Some.Title.1080p.WEB-DL.DDP5.1.H.264-GRP.mkv":                   "Show Name Some Title GRP",
		"/tv/Show/The_Big_Episode_1x05_720p_x264.mp4":                                              "The Big Episode",
		"/tv/Bluey (2018)/Season 2/Bluey (2018) - S02E03 - Camping (1080p).mkv":                    "Bluey Camping",
		"/tv/Canoe Show/Season 3/S03E01.mkv":                                                       "Canoe Show",
		"/tv/Canoe Show/S01E01 [1080p].mkv":                                                        "Canoe Show",
	}
	for in, want := range cases {
		if got := EpisodeQuery(in); got != want {
			t.Errorf("EpisodeQuery(%q) = %q, want %q", in, got, want)
		}
	}
}
