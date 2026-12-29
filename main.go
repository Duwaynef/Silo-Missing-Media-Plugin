// Command plugin is the Silo Missing Media plugin.
package main

import (
	"context"
	_ "embed"
	"fmt"
	"log/slog"
	"os"
	"sync"

	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/thumb"
	"github.com/Duwaynef/Silo-Missing-Media-Plugin/internal/webui"
	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	"google.golang.org/protobuf/types/known/structpb"
)

//go:embed manifest.json
var manifestJSON []byte

var version = "0.3.0"

const taskID = "fill-missing-episode-thumbs"

type server struct {
	pluginv1.UnimplementedScheduledTaskServer
	pluginv1.UnimplementedHttpRoutesServer
	mu  sync.RWMutex
	cfg thumb.Config
	web *webui.Handler
}

func newServer() *server {
	s := &server{cfg: thumb.DefaultConfig()}
	s.web = &webui.Handler{Config: s.config}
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
		s.web = &webui.Handler{Config: s.config}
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

func (s *server) Run(ctx context.Context, req *pluginv1.RunScheduledTaskRequest) (*pluginv1.RunScheduledTaskResponse, error) {
	if key := req.GetTaskKey(); key != "" && key != taskID {
		return nil, fmt.Errorf("unknown task %q", key)
	}
	s.mu.RLock()
	cfg := s.cfg
	s.mu.RUnlock()
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	if len(cfg.MediaPaths) == 0 {
		log.Warn("no media_paths configured; nothing to do")
		return &pluginv1.RunScheduledTaskResponse{}, nil
	}
	var gen thumb.Generator
	if !cfg.DryRun {
		tools, err := thumb.ResolveTools(cfg.FFmpegPath, cfg.FFprobePath)
		if err != nil {
			return nil, err
		}
		gen = &thumb.SmartGenerator{
			FFmpegGenerator: &thumb.FFmpegGenerator{Tools: tools, MinPercent: cfg.MinPercent, MaxPercent: cfg.MaxPercent},
			QualityFilter:   cfg.QualityFilter, ClipEndpoint: cfg.ClipEndpoint, ClipCandidates: cfg.ClipCandidates, Log: log,
		}
	}
	st, err := (&thumb.Scanner{Config: cfg, Gen: gen, Log: log}).Run(ctx)
	log.Info("run finished", "scanned", st.Scanned, "skipped", st.Skipped, "created", st.Created,
		"would_create", st.WouldMake, "failed", st.Failed, "missing_roots", st.MissingRoots, "limited", st.Limited)
	if err != nil {
		return nil, err
	}
	out, _ := structpb.NewStruct(map[string]any{
		"scanned": st.Scanned, "skipped": st.Skipped, "created": st.Created,
		"would_create": st.WouldMake, "failed": st.Failed,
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
