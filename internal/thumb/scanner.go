package thumb

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

var videoExtensions = map[string]bool{
	".mkv": true, ".mp4": true, ".m4v": true, ".avi": true,
	".mov": true, ".ts": true, ".webm": true, ".wmv": true,
}

var imageExtensions = []string{".jpg", ".jpeg", ".png", ".webp", ".tbn", ".gif"}

var ignoredDirs = map[string]bool{
	"extras": true, "featurettes": true, "trailers": true, "sample": true, "samples": true,
	"behind the scenes": true, "deleted scenes": true, "interviews": true, "scenes": true,
	"shorts": true, "other": true, "trickplay": true, "@eadir": true, "#recycle": true,
	"metadata": true,
}

// IsVideo reports whether path has a supported video extension.
func IsVideo(path string) bool {
	return videoExtensions[strings.ToLower(filepath.Ext(path))]
}

// IsIgnoredDir reports whether a directory name should not be scanned.
func IsIgnoredDir(name string) bool {
	if strings.HasPrefix(name, ".") {
		return true
	}
	return ignoredDirs[strings.ToLower(name)]
}

// FindSidecar returns the first existing local thumbnail beside video, or "".
func FindSidecar(video string) string {
	base := strings.TrimSuffix(video, filepath.Ext(video))
	for _, ext := range imageExtensions {
		for _, p := range []string{base + "-thumb" + ext, base + ext} {
			if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
				return p
			}
		}
	}
	return ""
}

// HasSidecar reports whether any recognised local thumbnail exists beside video.
func HasSidecar(video string) bool { return FindSidecar(video) != "" }

// ThumbPath returns the sidecar destination for video.
func ThumbPath(video, suffix string) string {
	if suffix == "" {
		suffix = DefaultThumbSuffix
	}
	return strings.TrimSuffix(video, filepath.Ext(video)) + suffix
}

// Stats summarises a scan.
type Stats struct {
	Scanned      int // video files seen
	Skipped      int // already had a sidecar
	Created      int
	WouldMake    int // dry-run
	Failed       int
	MissingRoots int
	Limited      bool // stopped because max_per_run was reached
}

// Scanner walks media roots and fills missing thumbnails.
type Scanner struct {
	Config Config
	Gen    Generator
	Log    *slog.Logger
}

var errLimit = errors.New("max_per_run reached")

// Run scans every configured root. It returns ctx.Err() if cancelled.
func (s *Scanner) Run(ctx context.Context) (Stats, error) {
	var st Stats
	log := s.Log
	if log == nil {
		log = slog.Default()
	}
	for _, root := range s.Config.MediaPaths {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		info, err := os.Stat(root)
		if err != nil || !info.IsDir() {
			log.Warn("media path missing or not a directory, skipping", "path", root, "error", err)
			st.MissingRoots++
			continue
		}
		err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if walkErr != nil {
				log.Warn("cannot read path", "path", path, "error", walkErr)
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				if path != root && IsIgnoredDir(d.Name()) {
					return fs.SkipDir
				}
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") || !d.Type().IsRegular() || !IsVideo(path) {
				return nil
			}
			st.Scanned++
			if !s.Config.OverwriteExisting && HasSidecar(path) {
				st.Skipped++
				log.Debug("sidecar exists, skipping", "video", path)
				return nil
			}
			if s.Config.MaxPerRun > 0 && st.Created+st.WouldMake >= s.Config.MaxPerRun {
				st.Limited = true
				return errLimit
			}
			dest := ThumbPath(path, s.Config.ThumbSuffix)
			if s.Config.DryRun {
				st.WouldMake++
				log.Info("dry run: would write thumbnail", "video", path, "thumb", dest)
				return nil
			}
			if err := s.Gen.Generate(ctx, path, dest); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				st.Failed++
				log.Warn("thumbnail failed", "video", path, "error", err)
				return nil
			}
			st.Created++
			log.Info("thumbnail written", "video", path, "thumb", dest)
			return nil
		})
		if errors.Is(err, errLimit) {
			break
		}
		if err != nil {
			return st, err
		}
	}
	return st, nil
}
