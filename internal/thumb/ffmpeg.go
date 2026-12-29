// Package thumb finds TV episodes without a local thumbnail and fills them
// with a random mid-episode frame extracted by ffmpeg.
package thumb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// toolTimeout bounds a single ffprobe/ffmpeg run.
const toolTimeout = 60 * time.Second

// withToolTimeout applies toolTimeout unless ctx already has a tighter deadline.
func withToolTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= toolTimeout {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, toolTimeout)
}

// FallbackOffsetSeconds is used when the duration is unknown or too short.
const FallbackOffsetSeconds = 10.0

// Candidate install locations, in priority order (after explicit overrides).
var (
	ffmpegCandidates = []string{
		"/opt/silo-ffmpeg/bin/ffmpeg",
		"/usr/lib/jellyfin-ffmpeg/bin/ffmpeg",
		"/usr/lib/jellyfin-ffmpeg/ffmpeg",
	}
	ffprobeCandidates = []string{
		"/opt/silo-ffmpeg/bin/ffprobe",
		"/usr/lib/jellyfin-ffmpeg/bin/ffprobe",
		"/usr/lib/jellyfin-ffmpeg/ffprobe",
	}
	lookPath = exec.LookPath
)

// Tools holds the resolved ffmpeg and ffprobe executables.
type Tools struct {
	FFmpeg  string
	FFprobe string
}

// ResolveTools finds ffmpeg and ffprobe: explicit override, Silo's bundled
// paths, jellyfin-ffmpeg paths, then PATH.
func ResolveTools(ffmpegOverride, ffprobeOverride string) (Tools, error) {
	ffmpeg, err := resolveBinary("ffmpeg", ffmpegOverride, ffmpegCandidates)
	if err != nil {
		return Tools{}, err
	}
	ffprobe, err := resolveBinary("ffprobe", ffprobeOverride, ffprobeCandidates)
	if err != nil {
		return Tools{}, err
	}
	return Tools{FFmpeg: ffmpeg, FFprobe: ffprobe}, nil
}

func resolveBinary(name, override string, candidates []string) (string, error) {
	if override = strings.TrimSpace(override); override != "" {
		if !isExecutableFile(override) {
			return "", fmt.Errorf("configured %s_path %q is not an executable file", name, override)
		}
		return override, nil
	}
	for _, candidate := range candidates {
		if isExecutableFile(candidate) {
			return candidate, nil
		}
	}
	if found, err := lookPath(name); err == nil {
		return found, nil
	}
	return "", fmt.Errorf("%s not found: set %s_path in the plugin settings, or install it at %s or on PATH",
		name, name, strings.Join(candidates, ", "))
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

// Generator creates a thumbnail image for a video at dest.
type Generator interface {
	Generate(ctx context.Context, video, dest string) error
}

// FFmpegGenerator extracts frames using ffprobe and ffmpeg.
type FFmpegGenerator struct {
	Tools      Tools
	MinPercent int
	MaxPercent int
	// Rand returns a float in [0,1). Defaults to math/rand/v2.
	Rand func() float64
}

// Duration returns the video duration in seconds via ffprobe.
func (g *FFmpegGenerator) Duration(parent context.Context, video string) (float64, error) {
	ctx, cancel := withToolTimeout(parent)
	defer cancel()
	cmd := exec.CommandContext(ctx, g.Tools.FFprobe, "-v", "error", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", video)
	var out, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &stderr
	if err := cmd.Run(); err != nil {
		if parent.Err() != nil {
			return 0, parent.Err()
		}
		if ctx.Err() != nil {
			return 0, fmt.Errorf("ffprobe timed out after %s", toolTimeout)
		}
		return 0, fmt.Errorf("ffprobe: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return parseDuration(out.String())
}

func parseDuration(s string) (float64, error) {
	s = strings.TrimSpace(s)
	d, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(d) || math.IsInf(d, 0) || d < 0 {
		return 0, fmt.Errorf("unreadable duration %q", s)
	}
	return d, nil
}

// RandomTimestamp picks a point between minPercent% and maxPercent% of
// duration. Unknown or very short durations fall back to a safe offset.
func RandomTimestamp(duration float64, minPercent, maxPercent int, r float64) float64 {
	if duration <= 0 || duration < 2*FallbackOffsetSeconds {
		if duration > 0 {
			return duration / 2
		}
		return FallbackOffsetSeconds
	}
	if minPercent < 1 {
		minPercent = 1
	}
	if maxPercent > 99 {
		maxPercent = 99
	}
	if maxPercent < minPercent {
		maxPercent = minPercent
	}
	if r < 0 {
		r = 0
	}
	if r >= 1 {
		r = 0.999999
	}
	lo := duration * float64(minPercent) / 100
	hi := duration * float64(maxPercent) / 100
	return lo + (hi-lo)*r
}

// Generate extracts one frame to dest atomically (temp file + rename).
func (g *FFmpegGenerator) Generate(ctx context.Context, video, dest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	duration, err := g.Duration(ctx, video)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		duration = 0 // fall back to a safe offset
	}
	rnd := g.Rand
	if rnd == nil {
		rnd = rand.Float64
	}
	ts := RandomTimestamp(duration, g.MinPercent, g.MaxPercent, rnd())
	return g.extract(ctx, video, dest, ts)
}

// ExtractFrame writes a full-quality frame at ts seconds to dest atomically
// (temp file + rename).
func (g *FFmpegGenerator) ExtractFrame(ctx context.Context, video, dest string, ts float64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return g.extract(ctx, video, dest, ts)
}

// ExtractBytes returns a full-quality JPEG of the frame at ts seconds. The
// temp file lives in the system temp directory, never next to the media.
func (g *FFmpegGenerator) ExtractBytes(ctx context.Context, video string, ts float64) ([]byte, error) {
	dir, err := os.MkdirTemp("", "silo-still-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	dest := filepath.Join(dir, "still.jpg")
	if err := g.ExtractFrame(ctx, video, dest, ts); err != nil {
		return nil, err
	}
	return os.ReadFile(dest)
}

// PreviewFrame returns a compact JPEG (320px wide) of the frame at ts seconds.
// It uses fast input seeking and a temp file in the system temp directory
// (never next to the media, which may be read-only).
func (g *FFmpegGenerator) PreviewFrame(parent context.Context, video string, ts float64) ([]byte, error) {
	ctx, cancel := withToolTimeout(parent)
	defer cancel()
	tmp, err := os.CreateTemp("", "silo-preview-*.jpg")
	if err != nil {
		return nil, err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpPath)

	cmd := exec.CommandContext(ctx, g.Tools.FFmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
		"-ss", strconv.FormatFloat(ts, 'f', 3, 64), "-i", video, "-map", "0:V:0",
		"-frames:v", "1", "-vf", "scale=trunc(iw*sar/2)*2:ih,setsar=1,scale=320:-2", "-q:v", "5", "-f", "image2", "-y", tmpPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Run(); err != nil {
		if parent.Err() != nil {
			return nil, parent.Err()
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("ffmpeg timed out after %s", toolTimeout)
		}
		return nil, fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	data, err := os.ReadFile(tmpPath)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, errors.New("ffmpeg produced an empty image")
	}
	return data, nil
}

func (g *FFmpegGenerator) extract(parent context.Context, video, dest string, ts float64) error {
	ctx, cancel := withToolTimeout(parent)
	defer cancel()
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".thumb-*"+filepath.Ext(dest))
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	defer os.Remove(tmpPath) // no-op after a successful rename

	cmd := exec.CommandContext(ctx, g.Tools.FFmpeg, "-nostdin", "-hide_banner", "-loglevel", "error",
		"-ss", strconv.FormatFloat(ts, 'f', 3, 64), "-i", video, "-map", "0:V:0",
		"-frames:v", "1", "-vf", "scale=trunc(iw*sar/2)*2:ih,setsar=1", "-q:v", "2", "-y", tmpPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		if parent.Err() != nil {
			return parent.Err()
		}
		if ctx.Err() != nil {
			return fmt.Errorf("ffmpeg timed out after %s", toolTimeout)
		}
		return fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	info, err := os.Stat(tmpPath)
	if err != nil {
		return err
	}
	if info.Size() == 0 {
		return errors.New("ffmpeg produced an empty image")
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return err
	}
	return os.Rename(tmpPath, dest)
}
