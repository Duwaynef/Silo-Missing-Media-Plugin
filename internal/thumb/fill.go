package thumb

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/history"
	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/silo"
)

// episodeTimeout bounds the work (frame picking and upload) for one episode.
const episodeTimeout = 3 * time.Minute

// Stats summarises a run.
type Stats struct {
	Libraries int
	Series    int
	Checked   int // episodes seen
	HadStill  int // already had an episode still in Silo
	Uploaded  int
	WouldMake int // dry-run
	Failed    int
	Unripped  int  // episodes with no local file, skipped
	Attempted int  // episodes tried this run (success or failure); counts toward max_per_run
	Limited   bool // stopped because max_per_run was reached
}

// Framer produces the best full-quality JPEG for a video.
type Framer interface {
	BestFrame(ctx context.Context, video, query string, preferAnimation bool) (Frame, error)
}

// Filler finds episodes without a still through Silo's API and uploads a
// generated one. Nothing is written to the media folders.
type Filler struct {
	Config Config
	Silo   *silo.Client
	Frames Framer // may be nil in dry-run
	Log    *slog.Logger
	// History (optional) records every uploaded still.
	History *history.Store
}

// ClipQuery is the CLIP text for an episode.
func ClipQuery(seriesTitle, episodeTitle string) string {
	s, e := strings.TrimSpace(seriesTitle), strings.TrimSpace(episodeTitle)
	if s == "" || strings.Contains(strings.ToLower(e), strings.ToLower(s)) {
		return e
	}
	return strings.TrimSpace(s + " " + e)
}

// Run processes every TV library. It returns ctx.Err() if cancelled.
func (f *Filler) Run(ctx context.Context) (Stats, error) {
	var st Stats
	log := f.Log
	if log == nil {
		log = slog.Default()
	}
	crawl, errs, err := f.Silo.ListAllEpisodes(ctx, f.Config.LibraryFilter, nil)
	st.Libraries, st.Series = crawl.Libraries, crawl.Series
	for _, e := range errs {
		log.Warn("could not list a series", "error", e)
		st.Failed++
	}
	if err != nil {
		return st, err
	}
	for _, ep := range crawl.Episodes {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		if len(ep.Files) == 0 {
			st.Unripped++
			continue
		}
		st.Checked++
		if ep.HasEpisodeStill {
			st.HadStill++
			continue
		}
		if f.Config.MaxPerRun > 0 && st.Attempted >= f.Config.MaxPerRun {
			st.Limited = true
			break
		}
		st.Attempted++
		name := ep.SeriesTitle + " " + ep.Label() + " " + ep.Title
		path, err := f.Silo.ResolveFilePath(ctx, ep)
		if err != nil {
			if ctx.Err() != nil {
				return st, ctx.Err()
			}
			st.Failed++
			log.Warn("no file path", "episode", name, "error", err)
			continue
		}
		if f.Config.DryRun {
			st.WouldMake++
			log.Info("dry run: would generate and upload a still", "episode", name, "file", path)
			continue
		}
		if f.Frames == nil {
			return st, errors.New("no frame generator configured")
		}
		if _, err := os.Stat(path); err != nil {
			st.Failed++
			log.Warn("video file not readable by the plugin", "episode", name, "file", path, "error", err)
			continue
		}
		epCtx, cancel := context.WithTimeout(ctx, episodeTimeout)
		prefer := f.Config.PreferAnimation && f.Config.ClipEndpoint != "" && silo.IsAnimatedSeries(ep.SeriesGenres)
		fr, err := f.Frames.BestFrame(epCtx, path, ClipQuery(ep.SeriesTitle, ep.Title), prefer)
		if err == nil {
			_, err = f.Silo.UploadStill(epCtx, ep.ContentID, fr.JPEG)
		}
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return st, ctx.Err()
			}
			st.Failed++
			log.Warn("still failed", "episode", name, "error", err)
			continue
		}
		st.Uploaded++
		if herr := f.History.Record(history.Entry{ContentID: ep.ContentID, SeriesContentID: ep.SeriesID, SeriesTitle: ep.SeriesTitle,
			Label: ep.Label(), Title: ep.Title, Timestamp: fr.Timestamp, Source: "auto", CLIPScore: fr.CLIPScore,
			UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano)}); herr != nil {
			log.Warn("could not record history", "episode", name, "error", herr)
		}
		log.Info("still uploaded", "episode", name, "file", path)
	}
	return st, nil
}
