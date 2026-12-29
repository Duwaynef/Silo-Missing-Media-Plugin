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
	duration, derr := g.Duration(ctx, video)
	if derr != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	pk, err := g.pick(ctx, video, EpisodeQuery(video), duration, derr == nil, false)
	if err != nil {
		return err
	}
	return g.ExtractFrame(ctx, video, dest, pk.ts)
}

// BestFrame returns the best full-quality frame of video in memory (no file is
// written next to the media). query is the CLIP text, for example
// "Show Name Episode Title". preferAnimation (with CLIP on) keeps only cartoon
// frames unless every candidate looks live-action.
func (g *SmartGenerator) BestFrame(ctx context.Context, video, query string, preferAnimation bool) (Frame, error) {
	var pk picked
	// Probe the duration once; both the random and the CLIP/quality paths reuse it.
	duration, derr := g.Duration(ctx, video)
	if derr != nil && ctx.Err() != nil {
		return Frame{}, ctx.Err()
	}
	if derr != nil {
		duration = 0 // unknown: a safe fixed offset
	}
	if !g.QualityFilter && g.ClipEndpoint == "" {
		pk.ts = g.randomTimestamp(duration)
	} else {
		var err error
		if pk, err = g.pick(ctx, video, query, duration, derr == nil, preferAnimation); err != nil {
			return Frame{}, err
		}
	}
	img, err := g.ExtractBytes(ctx, video, pk.ts)
	if err != nil {
		return Frame{}, err
	}
	return Frame{JPEG: img, Timestamp: pk.ts, CLIPScore: pk.clip}, nil
}

// Frame is a chosen full-quality still.
type Frame struct {
	JPEG      []byte
	Timestamp float64
	CLIPScore float64 // 0 when CLIP was not used
}

type picked struct {
	ts   float64
	clip float64
}

// randomTimestamp is the plain single-random-frame choice.
func (g *SmartGenerator) randomTimestamp(duration float64) float64 {
	rnd := g.Rand
	if rnd == nil {
		rnd = rand.Float64
	}
	return RandomTimestamp(duration, g.MinPercent, g.MaxPercent, rnd())
}

// pick chooses the timestamp of the best candidate frame.
// durationKnown is false when ffprobe failed (duration is then 0).
func (g *SmartGenerator) pick(ctx context.Context, video, query string, duration float64, durationKnown, preferAnimation bool) (picked, error) {
	log := g.Log
	if log == nil {
		log = slog.Default()
	}
	if !durationKnown {
		return picked{ts: g.randomTimestamp(duration)}, nil // unknown duration: single safe frame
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
		return picked{}, err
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
		return picked{ts: g.randomTimestamp(duration)}, nil
	}
	pool := all // never skip an episode just because it is dark
	if g.QualityFilter && len(good) > 0 {
		pool = good
	}
	clipUsed := false
	if g.ClipEndpoint != "" && (len(pool) > 1 || preferAnimation) {
		jpegs := make([][]byte, len(pool))
		for i, c := range pool {
			jpegs[i] = c.img
		}
		res, err := RankFramesWithOptions(ctx, g.ClipEndpoint, query, jpegs, preferAnimation)
		if err != nil {
			if ctx.Err() != nil {
				return picked{}, ctx.Err()
			}
			log.Warn("CLIP ranking failed, using quality score", "video", video, "error", err)
		} else {
			clipUsed = true
			for i := range pool {
				pool[i].score = res.Scores[i]
			}
			if preferAnimation && len(res.IsAnimated) == len(pool) {
				var cartoon []cand
				for i, c := range pool {
					if res.IsAnimated[i] {
						cartoon = append(cartoon, c)
					}
				}
				if len(cartoon) > 0 { // all live-action: fall back to every candidate
					pool = cartoon
				}
			}
		}
	}
	best := 0
	for i := range pool {
		if pool[i].score > pool[best].score {
			best = i
		}
	}
	log.Debug("picked frame", "video", video, "timestamp", pool[best].ts, "score", pool[best].score,
		"candidates", len(all), "acceptable", len(good))
	out := picked{ts: pool[best].ts}
	if clipUsed {
		out.clip = pool[best].score
	}
	return out, nil
}
