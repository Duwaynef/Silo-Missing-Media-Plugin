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
	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
	"google.golang.org/protobuf/types/known/structpb"
)

//go:embed manifest.json
var manifestJSON []byte

var version = "0.1.0"

const taskID = "fill-missing-episode-thumbs"

type server struct {
	pluginv1.UnimplementedScheduledTaskServer
	mu  sync.RWMutex
	cfg thumb.Config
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
		gen = &thumb.FFmpegGenerator{Tools: tools, MinPercent: cfg.MinPercent, MaxPercent: cfg.MaxPercent}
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
	s := &server{cfg: thumb.DefaultConfig()}
	runtime.ServeManifestWithOptions(manifestJSON, version, runtime.CapabilityServers{
		ScheduledTask: s,
	}, runtime.WithConfigure(s.configure))
}
