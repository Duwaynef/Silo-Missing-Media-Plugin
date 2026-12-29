package thumb

import (
	"bytes"
	"image/jpeg"
	"math"
	"path/filepath"
	"regexp"
	"strings"
)

// Thresholds used by QualityScore.Acceptable.
const (
	minAcceptLuma = 22.0
	maxAcceptLuma = 240.0
	minAcceptStd  = 14.0
	minAcceptEdge = 2.0
	sampleTarget  = 64 // roughly sampleTarget x sampleTarget probe points
)

// QualityScore describes how usable a frame is as a thumbnail.
type QualityScore struct {
	Score      float64 // 0..1, higher is better
	MeanLuma   float64 // 0..255
	StdLuma    float64
	EdgeEnergy float64 // mean Sobel magnitude per pixel (0..~255)
	Acceptable bool    // false for dark, near-white, flat or blurry frames
}

// ScoreJPEG decodes a JPEG and scores it. Only a sparse grid of pixels is
// examined, so scoring a 320px preview takes well under a millisecond.
func ScoreJPEG(data []byte) (QualityScore, error) {
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return QualityScore{}, err
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w < 3 || h < 3 {
		return QualityScore{}, nil
	}
	luma := func(x, y int) float64 {
		r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
		return (0.299*float64(r) + 0.587*float64(g) + 0.114*float64(bl)) / 257
	}
	stepX, stepY := max(w/sampleTarget, 1), max(h/sampleTarget, 1)
	var sum, sumSq, edge float64
	var n float64
	for y := 1; y < h-1; y += stepY {
		for x := 1; x < w-1; x += stepX {
			l := luma(x, y)
			sum += l
			sumSq += l * l
			// Sobel on the full-resolution 3x3 neighbourhood.
			tl, t, tr := luma(x-1, y-1), luma(x, y-1), luma(x+1, y-1)
			ml, mr := luma(x-1, y), luma(x+1, y)
			bl, bm, br := luma(x-1, y+1), luma(x, y+1), luma(x+1, y+1)
			gx := (tr + 2*mr + br) - (tl + 2*ml + bl)
			gy := (bl + 2*bm + br) - (tl + 2*t + tr)
			edge += math.Hypot(gx, gy) / 8
			n++
		}
	}
	if n == 0 {
		return QualityScore{}, nil
	}
	mean := sum / n
	std := math.Sqrt(math.Max(sumSq/n-mean*mean, 0))
	edge /= n

	meanF := 1.0
	switch {
	case mean < minAcceptLuma:
		meanF = mean / minAcceptLuma
	case mean > maxAcceptLuma:
		meanF = (255 - mean) / (255 - maxAcceptLuma)
	}
	stdF := math.Min(1, std/50)
	edgeF := math.Min(1, edge/12)
	score := meanF * (0.4*stdF + 0.6*edgeF)
	return QualityScore{
		Score: math.Max(0, math.Min(1, score)), MeanLuma: mean, StdLuma: std, EdgeEnergy: edge,
		Acceptable: mean >= minAcceptLuma && mean <= maxAcceptLuma && std >= minAcceptStd && edge >= minAcceptEdge,
	}, nil
}

var (
	reBrackets = regexp.MustCompile(`\[[^\]]*\]|\([^)]*\)|\{[^}]*\}`)
	reEpisode  = regexp.MustCompile(`(?i)\bs\d{1,3}\s*e\d{1,4}(?:[-e]\d{1,4})*\b|\b\d{1,2}x\d{2,3}\b`)
	reRelease  = regexp.MustCompile(`(?i)\b(?:\d{3,4}[pi]|4k|uhd|web[- ]?dl|web[- ]?rip|webrip|blu[- ]?ray|bdrip|brrip|hdtv|dvdrip|remux|x26[45]|h[ .]?26[45]|hevc|avc|xvid|aac(?:\d(?: \d)?)?|ac3|eac3|ddp?\d(?: \d)?|dts(?:-hd)?|atmos|hdr10?|hdr|dv|10bit|8bit|proper|repack|internal|amzn|nf|hulu|dsnp|max|atvp)\b`)
	reSeason   = regexp.MustCompile(`(?i)^(?:season|series|staffel|specials?)[ ._-]*\d*$`)
	reSpaces   = regexp.MustCompile(`\s+`)
)

// EpisodeQuery derives a clean text query for CLIP from a video path: the
// file name without extension, episode numbers, release tags and brackets.
// An empty result falls back to the parent show folder.
func EpisodeQuery(videoPath string) string {
	if q := cleanTitle(strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath))); q != "" {
		return q
	}
	dir := filepath.Dir(videoPath)
	for range 3 {
		name := filepath.Base(dir)
		if name == "." || name == string(filepath.Separator) || name == "" {
			break
		}
		if !reSeason.MatchString(name) {
			if q := cleanTitle(name); q != "" {
				return q
			}
		}
		dir = filepath.Dir(dir)
	}
	return ""
}

func cleanTitle(s string) string {
	s = reBrackets.ReplaceAllString(s, " ")
	s = strings.NewReplacer(".", " ", "_", " ").Replace(s)
	s = reEpisode.ReplaceAllString(s, " ")
	s = reRelease.ReplaceAllString(s, " ")
	s = strings.Trim(reSpaces.ReplaceAllString(s, " "), " -–—")
	// Drop dangling separators left between removed tokens.
	words := strings.Fields(s)
	out := words[:0]
	for _, w := range words {
		if w = strings.Trim(w, "-–—"); w != "" {
			out = append(out, w)
		}
	}
	return strings.Join(out, " ")
}
