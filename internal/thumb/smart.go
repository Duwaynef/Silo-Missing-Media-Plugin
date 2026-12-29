package thumb

import (
	"context"
	"log/slog"
	"math/rand/v2"
	"sync"
)

// SmartGenerator picks the best frame instead of a single random one: it
// extracts several compact candidates, drops dark/flat/blurry ones (quality
// filter), optionally ranks the rest with a CLIP sidecar, and then writes the
// winner at full quality. With neither feature enabled it behaves exactly like
// the plain FFmpegGenerator.
type SmartGenerator struct {
	*FFmpegGenerator
	QualityFilter  bool
	ClipEndpoint   string
	ClipCandidates int
	Log            *slog.Logger
}

const (
	qualityOnlyCandidates = 6
	candidateWorkers      = 4
)

// Generate implements Generator: it writes the best frame to dest.
func (g *SmartGenerator) Generate(ctx context.Context, video, dest string) error {
	if !g.QualityFilter && g.ClipEndpoint == "" {
		return g.FFmpegGenerator.Generate(ctx, video, dest)
	}
	ts, err := g.pick(ctx, video, EpisodeQuery(video))
	if err != nil {
		return err
	}
	return g.ExtractFrame(ctx, video, dest, ts)
}

// BestFrame returns the best full-quality JPEG of video in memory (no file is
// written next to the media). query is the CLIP text, for example
// "Show Name Episode Title".
func (g *SmartGenerator) BestFrame(ctx context.Context, video, query string) ([]byte, error) {
	var ts float64
	if !g.QualityFilter && g.ClipEndpoint == "" {
		ts = g.randomTimestamp(ctx, video)
	} else {
		var err error
		if ts, err = g.pick(ctx, video, query); err != nil {
			return nil, err
		}
	}
	return g.ExtractBytes(ctx, video, ts)
}

// randomTimestamp is the plain single-random-frame choice.
func (g *SmartGenerator) randomTimestamp(ctx context.Context, video string) float64 {
	duration, err := g.Duration(ctx, video)
	if err != nil {
		duration = 0 // unknown: a safe fixed offset
	}
	rnd := g.Rand
	if rnd == nil {
		rnd = rand.Float64
	}
	return RandomTimestamp(duration, g.MinPercent, g.MaxPercent, rnd())
}

// pick chooses the timestamp of the best candidate frame.
func (g *SmartGenerator) pick(ctx context.Context, video, query string) (float64, error) {
	log := g.Log
	if log == nil {
		log = slog.Default()
	}
	duration, err := g.Duration(ctx, video)
	if err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		return g.randomTimestamp(ctx, video), nil // unknown duration: single safe frame
	}
	n := qualityOnlyCandidates
	if g.ClipEndpoint != "" {
		n = clamp(g.ClipCandidates, 9, 48)
	}
	rnd := g.Rand
	if rnd == nil {
		rnd = rand.Float64
	}
	times := make([]float64, n)
	for i := range times {
		// One random point per equal slice of [min%, max%]: spread out and sorted.
		r := (float64(i) + rnd()) / float64(n)
		times[i] = RandomTimestamp(duration, g.MinPercent, g.MaxPercent, r)
	}
	images := make([][]byte, n)
	var wg sync.WaitGroup
	sem := make(chan struct{}, candidateWorkers)
	for i := range times {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				return
			}
			if img, err := g.PreviewFrame(ctx, video, times[i]); err == nil {
				images[i] = img
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	type cand struct {
		ts    float64
		img   []byte
		q     QualityScore
		score float64
	}
	var all, good []cand
	for i, img := range images {
		if img == nil {
			continue
		}
		q, err := ScoreJPEG(img)
		if err != nil {
			continue
		}
		c := cand{ts: times[i], img: img, q: q, score: q.Score}
		all = append(all, c)
		if q.Acceptable {
			good = append(good, c)
		}
	}
	if len(all) == 0 {
		return g.randomTimestamp(ctx, video), nil
	}
	pool := all // never skip an episode just because it is dark
	if g.QualityFilter && len(good) > 0 {
		pool = good
	}
	best := 0
	if g.ClipEndpoint != "" && len(pool) > 1 {
		jpegs := make([][]byte, len(pool))
		for i, c := range pool {
			jpegs[i] = c.img
		}
		scores, err := RankFrames(ctx, g.ClipEndpoint, query, jpegs)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			log.Warn("CLIP ranking failed, using quality score", "video", video, "error", err)
		} else {
			for i := range pool {
				pool[i].score = scores[i]
			}
		}
	}
	for i := range pool {
		if pool[i].score > pool[best].score {
			best = i
		}
	}
	log.Debug("picked frame", "video", video, "timestamp", pool[best].ts, "score", pool[best].score,
		"candidates", len(all), "acceptable", len(good))
	return pool[best].ts, nil
}
