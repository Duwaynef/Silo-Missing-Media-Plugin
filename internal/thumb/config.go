package thumb

import (
	"log/slog"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

// DefaultSiloOrigin is the default Silo API origin.
const DefaultSiloOrigin = "http://localhost:8080"

// DefaultClipCandidates is the default number of candidate frames when CLIP is enabled.
const DefaultClipCandidates = 18

// Config is the parsed plugin configuration.
type Config struct {
	SiloOrigin      string   // Silo API origin, e.g. http://localhost:8080
	APIKey          string   // admin API key created in Silo
	LibraryFilter   []string // library names or IDs; empty = every TV library
	MinPercent      int
	MaxPercent      int
	FFmpegPath      string
	FFprobePath     string
	MaxPerRun       int
	DryRun          bool
	QualityFilter   bool   // skip dark / flat / blurry frames
	ClipEndpoint    string // optional CLIP sidecar URL
	ClipCandidates  int    // candidate frames scored when CLIP is on
	PreferAnimation bool   // for animated series, prefer cartoon frames over live-action ones (needs CLIP)
	RecheckAuto     bool   // re-evaluate stills the plugin set automatically, replacing only with a better frame
	OverwriteManual bool   // with RecheckAuto, also re-evaluate manually picked stills
	LogLevel        slog.Level
}

// DefaultConfig returns the documented defaults.
func DefaultConfig() Config {
	return Config{SiloOrigin: DefaultSiloOrigin, MinPercent: 20, MaxPercent: 75, QualityFilter: true, ClipCandidates: DefaultClipCandidates, PreferAnimation: true, LogLevel: slog.LevelInfo}
}

// ParseEntries builds a Config from Silo config entries, applying defaults and
// clamping out-of-range values.
func ParseEntries(entries []*pluginv1.ConfigEntry) Config {
	cfg := DefaultConfig()
	for _, e := range entries {
		if e == nil || e.GetValue() == nil {
			continue
		}
		f := e.GetValue().GetFields()
		switch e.GetKey() {
		case "silo":
			if o := strings.TrimSpace(str(f["api_origin"])); o != "" {
				cfg.SiloOrigin = o
			}
			cfg.APIKey = strings.TrimSpace(str(f["api_key"]))
			cfg.LibraryFilter = SplitList(str(f["library_filter"]))
		case "thumbnails":
			if v, ok := num(f["min_percent"]); ok {
				cfg.MinPercent = v
			}
			if v, ok := num(f["max_percent"]); ok {
				cfg.MaxPercent = v
			}
			cfg.FFmpegPath = strings.TrimSpace(str(f["ffmpeg_path"]))
			cfg.FFprobePath = strings.TrimSpace(str(f["ffprobe_path"]))
			if v, ok := num(f["max_per_run"]); ok && v > 0 {
				cfg.MaxPerRun = v
			}
			cfg.DryRun = boolean(f["dry_run"])
			cfg.RecheckAuto = boolean(f["recheck_auto"])
			cfg.OverwriteManual = boolean(f["overwrite_manual"])
			if v, ok := f["quality_filter"]; ok && v != nil {
				cfg.QualityFilter = boolean(v)
			}
			cfg.ClipEndpoint = strings.TrimSpace(str(f["clip_endpoint"]))
			if v, ok := f["prefer_animation"]; ok && v != nil {
				cfg.PreferAnimation = boolean(v)
			}
			if v, ok := num(f["clip_candidates"]); ok {
				cfg.ClipCandidates = v
			}
		case "logging":
			switch strings.ToLower(strings.TrimSpace(str(f["level"]))) {
			case "debug":
				cfg.LogLevel = slog.LevelDebug
			case "warn", "warning":
				cfg.LogLevel = slog.LevelWarn
			case "error":
				cfg.LogLevel = slog.LevelError
			}
		}
	}
	cfg.ClipCandidates = clamp(cfg.ClipCandidates, 9, 48)
	cfg.MinPercent = clamp(cfg.MinPercent, 1, 95)
	cfg.MaxPercent = clamp(cfg.MaxPercent, 5, 99)
	if cfg.MaxPercent < cfg.MinPercent {
		cfg.MaxPercent = cfg.MinPercent
	}
	return cfg
}

// SplitList splits a comma- or newline-separated list, trimming blanks.
func SplitList(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func clamp(v, lo, hi int) int { return min(max(v, lo), hi) }

func str(v *structpb.Value) string {
	if v == nil {
		return ""
	}
	return v.GetStringValue()
}

func num(v *structpb.Value) (int, bool) {
	if v == nil {
		return 0, false
	}
	if _, ok := v.GetKind().(*structpb.Value_NumberValue); !ok {
		return 0, false
	}
	return int(v.GetNumberValue()), true
}

func boolean(v *structpb.Value) bool { return v != nil && v.GetBoolValue() }
