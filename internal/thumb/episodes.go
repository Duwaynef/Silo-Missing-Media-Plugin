package thumb

import (
	"context"
	"errors"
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

// walkVideos walks root reading every directory exactly once. For each video
// it calls fn with the full path and the sidecar image found beside it (""
// when none), decided from the directory listing instead of per-file stats,
// which keeps scans fast on slow spinning disks. Ignored folders and hidden
// files are skipped. onErr (optional) is told about unreadable directories.
func walkVideos(ctx context.Context, root string, onErr func(path string, err error), fn func(path, sidecar string) error) error {
	var walk func(dir string) error
	walk = func(dir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			if onErr != nil {
				onErr(dir, err)
			}
			return nil
		}
		images := map[string]bool{}
		for _, e := range entries {
			if isImageName(e.Name()) && regularEntry(dir, e) {
				images[e.Name()] = true
			}
		}
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := e.Name()
			path := filepath.Join(dir, name)
			if e.IsDir() {
				if !IsIgnoredDir(name) {
					if err := walk(path); err != nil {
						return err
					}
				}
				continue
			}
			if strings.HasPrefix(name, ".") || !e.Type().IsRegular() || !IsVideo(name) {
				continue
			}
			base := strings.TrimSuffix(name, filepath.Ext(name))
			sidecar := ""
		find:
			for _, ext := range imageExtensions {
				for _, cand := range []string{base + "-thumb" + ext, base + ext} {
					if images[cand] {
						sidecar = filepath.Join(dir, cand)
						break find
					}
				}
			}
			if err := fn(path, sidecar); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(root)
}

func isImageName(name string) bool {
	ext := filepath.Ext(name)
	for _, e := range imageExtensions {
		if ext == e {
			return true
		}
	}
	return false
}

// regularEntry reports whether e is a regular file (following symlinks, as
// the old os.Stat based check did).
func regularEntry(dir string, e fs.DirEntry) bool {
	if e.Type().IsRegular() {
		return true
	}
	if e.Type()&fs.ModeSymlink != 0 {
		info, err := os.Stat(filepath.Join(dir, e.Name()))
		return err == nil && info.Mode().IsRegular()
	}
	return false
}

// ListEpisodes lists every video under the media roots with its sidecar state,
// using the same rules as the scheduled scan. Missing roots are skipped.
// limit <= 0 means unlimited; the bool reports truncation.
func ListEpisodes(ctx context.Context, cfg Config, limit int) ([]Episode, bool, error) {
	var out []Episode
	truncated := false
	errStop := errors.New("limit reached")
	for _, root := range cfg.MediaPaths {
		if info, err := os.Stat(root); err != nil || !info.IsDir() {
			continue
		}
		err := walkVideos(ctx, root, nil, func(path, sidecar string) error {
			if limit > 0 && len(out) >= limit {
				truncated = true
				return errStop
			}
			out = append(out, Episode{Path: path, Filename: filepath.Base(path), Show: showName(root, path),
				HasThumb: sidecar != "", ThumbPath: sidecar})
			return nil
		})
		if err != nil && !errors.Is(err, errStop) {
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
