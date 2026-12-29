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

// Generate implements Generator.
func (g *SmartGenerator) Generate(ctx context.Context, video, dest string) error {
	if !g.QualityFilter && g.ClipEndpoint == "" {
		return g.FFmpegGenerator.Generate(ctx, video, dest)
	}
	log := g.Log
	if log == nil {
		log = slog.Default()
	}
	duration, err := g.Duration(ctx, video)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return g.FFmpegGenerator.Generate(ctx, video, dest) // unknown duration: single safe frame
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
		return err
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
		return g.FFmpegGenerator.Generate(ctx, video, dest)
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
		scores, err := RankFrames(ctx, g.ClipEndpoint, EpisodeQuery(video), jpegs)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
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
	return g.ExtractFrame(ctx, video, dest, pool[best].ts)
}
