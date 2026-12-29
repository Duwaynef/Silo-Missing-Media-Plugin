// Command plugin is the Silo Missing Media plugin.
package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"

	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/history"
	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/silo"
	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/thumb"
	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/webui"
	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	"google.golang.org/protobuf/types/known/structpb"
)

//go:embed manifest.json
var manifestJSON []byte

var version = "0.6.0"

const taskID = "fill-missing-episode-thumbs"

type server struct {
	pluginv1.UnimplementedScheduledTaskServer
	pluginv1.UnimplementedHttpRoutesServer
	mu  sync.RWMutex
	cfg thumb.Config
	web *webui.Handler
	// hist is the one history store shared by the scheduled task and the web UI.
	hist *history.Store
}

func newServer() *server {
	s := &server{cfg: thumb.DefaultConfig()}
	hist, err := history.Open(history.DefaultPath())
	if err != nil {
		slog.Warn("could not read update history", "error", err)
	}
	s.hist = hist
	s.web = &webui.Handler{Config: s.config, History: s.hist}
	return s
}

func (s *server) config() thumb.Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.cfg
}

// Handle serves the admin UI and API routes (http_routes.v1).
func (s *server) Handle(ctx context.Context, req *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	if s.web == nil {
		s.web = &webui.Handler{Config: s.config, History: s.hist}
	}
	return s.web.Handle(ctx, req), nil
}

func (s *server) configure(_ context.Context, entries []*pluginv1.ConfigEntry) error {
	cfg := thumb.ParseEntries(entries)
	s.mu.Lock()
	s.cfg = cfg
	s.mu.Unlock()
	return nil
}

// matchesTaskID accepts the bare task ID and Silo's "plugin:<id>:<task>" form.
func matchesTaskID(got, want string) bool {
	return got == want || strings.HasSuffix(got, ":"+want)
}

func (s *server) Run(ctx context.Context, req *pluginv1.RunScheduledTaskRequest) (*pluginv1.RunScheduledTaskResponse, error) {
	if key := req.GetTaskKey(); key != "" && !matchesTaskID(key, taskID) {
		return nil, fmt.Errorf("unknown task %q", key)
	}
	s.mu.RLock()
	cfg := s.cfg
	s.mu.RUnlock()
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	if cfg.APIKey == "" {
		return nil, errors.New("no Silo API key configured; create an admin API key in Silo and set it in the plugin's Silo API settings")
	}
	filler := &thumb.Filler{Config: cfg, Silo: silo.New(cfg.SiloOrigin, cfg.APIKey), Log: log, History: s.hist}
	if !cfg.DryRun {
		tools, err := thumb.ResolveTools(cfg.FFmpegPath, cfg.FFprobePath)
		if err != nil {
			return nil, err
		}
		filler.Frames = &thumb.SmartGenerator{
			FFmpegGenerator: &thumb.FFmpegGenerator{Tools: tools, MinPercent: cfg.MinPercent, MaxPercent: cfg.MaxPercent},
			QualityFilter:   cfg.QualityFilter, ClipEndpoint: cfg.ClipEndpoint, ClipCandidates: cfg.ClipCandidates, Log: log,
		}
	}
	st, err := filler.Run(ctx)
	log.Info("run finished", "libraries", st.Libraries, "series", st.Series, "episodes_checked", st.Checked,
		"already_had_still", st.HadStill, "uploaded", st.Uploaded, "would_upload", st.WouldMake, "failed", st.Failed, "unripped_skipped", st.Unripped, "limited", st.Limited)
	if err != nil {
		return nil, err
	}
	out, _ := structpb.NewStruct(map[string]any{
		"libraries": st.Libraries, "episodes_checked": st.Checked, "already_had_still": st.HadStill,
		"uploaded": st.Uploaded, "would_upload": st.WouldMake, "failed": st.Failed,
	})
	return &pluginv1.RunScheduledTaskResponse{Output: out}, nil
}

func main() {
	s := newServer()
	runtime.ServeManifestWithOptions(manifestJSON, version, runtime.CapabilityServers{
		ScheduledTask: s,
		HttpRoutes:    s,
	}, runtime.WithConfigure(s.configure))
}
