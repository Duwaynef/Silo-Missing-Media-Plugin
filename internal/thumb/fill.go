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

// maxFailuresPerRun stops a run once this many episodes failed, so broken
// files cannot keep it busy (and its max_per_run budget is only spent on uploads).
const maxFailuresPerRun = 25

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
	Attempted int  // episodes tried this run (success or failure)
	Kept      int  // recheck: existing still kept because the new frame did not score higher
	Rechecked int  // recheck: episodes whose existing plugin still was re-evaluated
	Skipped   int  // episodes left alone because the user picked a still by hand meanwhile
	Limited   bool // stopped because max_per_run was reached or too many episodes failed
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
	startedAt := time.Now()
	epFailures := 0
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
		var old history.Entry
		recheck := false
		if ep.HasEpisodeStill {
			// A still from TMDB/TVDB (no plugin history) is never touched; the
			// second pass only revisits stills this plugin chose itself.
			e, ok := f.History.Get(ep.ContentID)
			if !f.Config.RecheckAuto || !ok || !(e.Source == "auto" || (e.Source == "manual" && f.Config.OverwriteManual)) {
				st.HadStill++
				continue
			}
			old, recheck = e, true
		}
		if f.Config.MaxPerRun > 0 && st.Uploaded+st.WouldMake >= f.Config.MaxPerRun {
			st.Limited = true
			break
		}
		if epFailures >= maxFailuresPerRun {
			log.Warn("stopping the run: too many episodes failed", "failures", epFailures)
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
			epFailures++
			log.Warn("no file path", "episode", name, "error", err)
			continue
		}
		if f.Config.DryRun {
			if recheck {
				st.Rechecked++
				if old.CLIPScore > 0 {
					log.Info("dry run: would re-evaluate and replace the still only if the new CLIP score is higher", "episode", name, "file", path, "current_score", old.CLIPScore)
				} else {
					st.WouldMake++
					log.Info("dry run: would replace the existing still (no CLIP score recorded)", "episode", name, "file", path)
				}
				continue
			}
			st.WouldMake++
			log.Info("dry run: would generate and upload a still", "episode", name, "file", path)
			continue
		}
		if f.Frames == nil {
			return st, errors.New("no frame generator configured")
		}
		if _, err := os.Stat(path); err != nil {
			st.Failed++
			epFailures++
			log.Warn("video file not readable by the plugin", "episode", name, "file", path, "error", err)
			continue
		}
		if f.pickedByHand(ep.ContentID, startedAt) {
			st.Skipped++
			continue
		}
		epCtx, cancel := context.WithTimeout(ctx, episodeTimeout)
		prefer := f.Config.PreferAnimation && f.Config.ClipEndpoint != "" && silo.IsAnimatedSeries(ep.SeriesGenres)
		fr, err := f.Frames.BestFrame(epCtx, path, ClipQuery(ep.SeriesTitle, ep.Title), prefer)
		if err == nil && recheck {
			st.Rechecked++
			if fr.CLIPScore > 0 && old.CLIPScore > 0 && !(fr.CLIPScore > old.CLIPScore) {
				cancel()
				st.Kept++
				log.Info("kept existing still (new score not higher)", "episode", name, "old_score", old.CLIPScore, "new_score", fr.CLIPScore)
				continue
			}
		}
		if err == nil {
			if f.pickedByHand(ep.ContentID, startedAt) { // picked while the frame was being chosen
				cancel()
				st.Skipped++
				continue
			}
			_, err = f.Silo.UploadStill(epCtx, ep.ContentID, fr.JPEG)
		}
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return st, ctx.Err()
			}
			var ae *silo.APIError
			if errors.As(err, &ae) && (ae.Status == 401 || ae.Status == 403) {
				st.Failed++
				log.Error("Silo refused the upload; stopping the run", "episode", name, "error", err)
				return st, err
			}
			st.Failed++
			epFailures++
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

// pickedByHand reports whether the user saved a still for the episode in the
// picker after startedAt; a long background run must not overwrite it.
func (f *Filler) pickedByHand(contentID string, startedAt time.Time) bool {
	e, ok := f.History.Get(contentID)
	if !ok || e.Source != "manual" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, e.UpdatedAt)
	return err == nil && t.After(startedAt)
}
