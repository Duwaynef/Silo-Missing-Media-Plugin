package thumb

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Episode is one video file found under a media root.
type Episode struct {
	Path      string `json:"path"`
	Show      string `json:"show"`
	Filename  string `json:"filename"`
	HasThumb  bool   `json:"has_thumb"`
	ThumbPath string `json:"thumb_path"`
}

// ListEpisodes walks every media root with the same rules as the scheduled
// scan and returns every video with its sidecar state. Missing roots are
// skipped. limit <= 0 means unlimited; the bool reports truncation.
func ListEpisodes(ctx context.Context, cfg Config, limit int) ([]Episode, bool, error) {
	var out []Episode
	truncated := false
	errStop := fs.SkipAll
	for _, root := range cfg.MediaPaths {
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if walkErr != nil {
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
			if limit > 0 && len(out) >= limit {
				truncated = true
				return errStop
			}
			ep := Episode{Path: path, Filename: d.Name(), Show: showName(root, path)}
			if sc := FindSidecar(path); sc != "" {
				ep.HasThumb, ep.ThumbPath = true, sc
			}
			out = append(out, ep)
			return nil
		})
		if err != nil {
			return out, truncated, err
		}
		if truncated {
			break
		}
	}
	return out, truncated, nil
}

func showName(root, path string) string {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return ""
	}
	dir := filepath.Dir(rel)
	if dir == "." {
		return filepath.Base(root)
	}
	return filepath.ToSlash(dir)
}
