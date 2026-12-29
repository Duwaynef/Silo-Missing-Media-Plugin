// Package history remembers which episode stills the plugin uploaded.
package history

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Entry is one still uploaded by the plugin.
type Entry struct {
	ContentID       string  `json:"content_id"`
	SeriesContentID string  `json:"series_content_id"`
	SeriesTitle     string  `json:"series_title"`
	Label           string  `json:"label"`
	Title           string  `json:"title"`
	Timestamp       float64 `json:"timestamp"`
	Source          string  `json:"source"` // "auto" or "manual"
	CLIPScore       float64 `json:"clip_score,omitempty"`
	UpdatedAt       string  `json:"updated_at"` // RFC3339
}

// Store is a small, goroutine-safe JSON file of entries keyed by content id.
// All methods are safe on a nil *Store (they do nothing).
type Store struct {
	path string
	mu   sync.Mutex
	m    map[string]Entry
	lazy func() string // set until the file is first read
}

// pluginDir is where Silo mounts plugin data when /config exists.
const pluginSubdir = "plugins/community.silo-missing-media"

// DefaultPath is /config/plugins/community.silo-missing-media/history.json
// when /config exists and is writable, otherwise
// <user config dir>/silo-missing-media/history.json.
func DefaultPath() string {
	if fi, err := os.Stat("/config"); err == nil && fi.IsDir() {
		dir := filepath.Join("/config", pluginSubdir)
		if os.MkdirAll(dir, 0o755) == nil {
			if f, err := os.CreateTemp(dir, ".probe-*"); err == nil {
				name := f.Name()
				_ = f.Close()
				_ = os.Remove(name)
				return filepath.Join(dir, "history.json")
			}
		}
	}
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "silo-missing-media", "history.json")
}

// Lazy returns a store that resolves its path and reads the file only on first
// use, so merely starting (or printing the manifest) touches no directories.
func Lazy(pathFn func() string) *Store {
	return &Store{m: map[string]Entry{}, lazy: pathFn}
}

// ensureLocked performs the deferred load. The caller holds s.mu.
func (s *Store) ensureLocked() {
	if s.lazy == nil {
		return
	}
	fn := s.lazy
	s.lazy = nil
	loaded, err := Open(fn())
	if err != nil {
		slog.Warn("could not read update history", "error", err)
	}
	s.path, s.m = loaded.path, loaded.m
}

// Open loads the store at path (a missing file is an empty store). A corrupt
// file is renamed to history.json.corrupt-<unix> and an empty store is
// returned together with the error.
func Open(path string) (*Store, error) {
	s := &Store{path: path, m: map[string]Entry{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	var list []Entry
	if err := json.Unmarshal(data, &list); err != nil {
		backup := fmt.Sprintf("%s.corrupt-%d", path, time.Now().Unix())
		if rerr := os.Rename(path, backup); rerr != nil {
			slog.Warn("history file is corrupt and could not be backed up", "path", path, "error", rerr)
		} else {
			slog.Warn("history file is corrupt; moved aside and starting fresh", "path", path, "backup", backup)
		}
		return s, err
	}
	for _, e := range list {
		if e.ContentID != "" {
			s.m[e.ContentID] = e
		}
	}
	return s, nil
}

// Record stores (or overwrites) the entry for e.ContentID and saves the file.
func (s *Store) Record(e Entry) error {
	if s == nil {
		return nil
	}
	if e.ContentID == "" {
		return errors.New("history: empty content id")
	}
	if e.UpdatedAt == "" {
		e.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	s.m[e.ContentID] = e
	return s.saveLocked()
}

// Get returns the entry for contentID.
func (s *Store) Get(contentID string) (Entry, bool) {
	if s == nil {
		return Entry{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensureLocked()
	e, ok := s.m[contentID]
	return e, ok
}

// List returns every entry, newest UpdatedAt first.
func (s *Store) List() []Entry {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	s.ensureLocked()
	out := make([]Entry, 0, len(s.m))
	for _, e := range s.m {
		out = append(out, e)
	}
	s.mu.Unlock()
	SortNewestFirst(out)
	return out
}

func parse(ts string) time.Time {
	t, _ := time.Parse(time.RFC3339Nano, ts)
	return t
}

// SortNewestFirst orders entries by UpdatedAt, newest first.
func SortNewestFirst(list []Entry) {
	sort.SliceStable(list, func(i, j int) bool {
		a, b := parse(list[i].UpdatedAt), parse(list[j].UpdatedAt)
		if !a.Equal(b) {
			return a.After(b)
		}
		return list[i].ContentID < list[j].ContentID
	})
}

func (s *Store) saveLocked() error {
	list := make([]Entry, 0, len(s.m))
	for _, e := range s.m {
		list = append(list, e)
	}
	SortNewestFirst(list)
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".history-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, s.path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}
