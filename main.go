// Command plugin is the Silo Missing Media plugin.
package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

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

var version = "0.7.0"

const taskID = "fill-missing-episode-thumbs"

type server struct {
	pluginv1.UnimplementedScheduledTaskServer
	pluginv1.UnimplementedHttpRoutesServer
	mu  sync.RWMutex
	cfg thumb.Config
	web *webui.Handler
	// hist is the one history store shared by the scheduled task and the web UI.
	hist *history.Store

	// base is the parent of background runs; it is canceled on SIGINT/SIGTERM.
	base context.Context
	// newFiller builds the filler for a background run; overridden in tests.
	newFiller func(cfg thumb.Config, log *slog.Logger) (runner, error)
	// ping keeps Silo from idle-stopping the plugin during a long run; nil
	// uses the host's GetHostInfo.
	ping           func(ctx context.Context)
	keepaliveEvery time.Duration

	runMu sync.Mutex
	run   runState
}

// keepaliveInterval is how often a running fill pings Silo. Silo stops a
// non-resident plugin after 30 minutes without RPC activity (HTTP calls to
// /api/v2 do not count).
const keepaliveInterval = 5 * time.Minute

func (s *server) keepalive(ctx context.Context) {
	every := s.keepaliveEvery
	if every <= 0 {
		every = keepaliveInterval
	}
	ping := s.ping
	if ping == nil {
		ping = func(ctx context.Context) {
			if h := runtime.Host(); h != nil {
				pctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				_, _ = h.GetHostInfo(pctx)
			}
		}
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			ping(ctx)
		}
	}
}

// runTimeout is the safety cap on one background run.
const runTimeout = 4 * time.Hour

type runner interface {
	Run(ctx context.Context) (thumb.Stats, error)
}

// runState is the background scheduled run, guarded by server.runMu.
type runState struct {
	running    bool
	startedAt  time.Time
	finishedAt time.Time
	lastErr    string
	lastStats  thumb.Stats
}

func (s *server) taskStatus() webui.TaskStatusSnapshot {
	s.runMu.Lock()
	defer s.runMu.Unlock()
	st := webui.TaskStatusSnapshot{Running: s.run.running, LastError: s.run.lastErr,
		Uploaded: s.run.lastStats.Uploaded, Failed: s.run.lastStats.Failed,
		EpisodesChecked: s.run.lastStats.Checked, Limited: s.run.lastStats.Limited}
	if !s.run.startedAt.IsZero() {
		st.StartedAt = s.run.startedAt.UTC().Format(time.RFC3339)
	}
	if !s.run.finishedAt.IsZero() {
		st.FinishedAt = s.run.finishedAt.UTC().Format(time.RFC3339)
	}
	return st
}

func newServer() *server {
	s := &server{cfg: thumb.DefaultConfig(), base: context.Background()}
	s.newFiller = s.defaultFiller
	// Opened lazily so `plugin manifest` never touches /config.
	s.hist = history.Lazy(history.DefaultPath)
	s.web = &webui.Handler{Config: s.config, History: s.hist, TaskStatus: s.taskStatus}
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
		s.web = &webui.Handler{Config: s.config, History: s.hist, TaskStatus: s.taskStatus}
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

func (s *server) defaultFiller(cfg thumb.Config, log *slog.Logger) (runner, error) {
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
	return filler, nil
}

// Run starts the auto-fill in the background and returns at once: Silo cuts
// RunTask calls off after 10 seconds, far less than a library scan needs.
func (s *server) Run(_ context.Context, req *pluginv1.RunScheduledTaskRequest) (*pluginv1.RunScheduledTaskResponse, error) {
	if key := req.GetTaskKey(); key != "" && !matchesTaskID(key, taskID) {
		return nil, fmt.Errorf("unknown task %q", key)
	}
	s.mu.RLock()
	cfg := s.cfg
	s.mu.RUnlock()
	if cfg.APIKey == "" {
		return nil, errors.New("no Silo API key configured; create an admin API key in Silo and set it in the plugin's Silo API settings")
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))

	s.runMu.Lock()
	if s.run.running {
		started := s.run.startedAt
		s.runMu.Unlock()
		return runResponse("already_running", started), nil
	}
	mk := s.newFiller
	if mk == nil {
		mk = s.defaultFiller
	}
	filler, err := mk(cfg, log)
	if err != nil {
		s.runMu.Unlock()
		return nil, err
	}
	now := time.Now()
	s.run.running, s.run.startedAt = true, now
	s.runMu.Unlock()

	base := s.base
	if base == nil {
		base = context.Background()
	}
	go func() {
		ctx, cancel := context.WithTimeout(base, runTimeout)
		defer cancel()
		kaCtx, stopKA := context.WithCancel(ctx)
		kaDone := make(chan struct{})
		go func() { defer close(kaDone); s.keepalive(kaCtx) }()
		st, err := filler.Run(ctx)
		stopKA()
		<-kaDone
		s.runMu.Lock()
		s.run.running, s.run.finishedAt, s.run.lastStats, s.run.lastErr = false, time.Now(), st, ""
		if err != nil {
			s.run.lastErr = err.Error()
		}
		s.runMu.Unlock()
		log.Info("run finished", "libraries", st.Libraries, "series", st.Series, "episodes_checked", st.Checked,
			"already_had_still", st.HadStill, "uploaded", st.Uploaded, "would_upload", st.WouldMake, "failed", st.Failed,
			"unripped_skipped", st.Unripped, "rechecked", st.Rechecked, "kept", st.Kept, "limited", st.Limited, "error", err)
	}()
	return runResponse("started", now), nil
}

func runResponse(status string, started time.Time) *pluginv1.RunScheduledTaskResponse {
	out, _ := structpb.NewStruct(map[string]any{"status": status, "started_at": started.UTC().Format(time.RFC3339)})
	return &pluginv1.RunScheduledTaskResponse{Output: out}
}

func main() {
	s := newServer()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	s.base = ctx
	runtime.ServeManifestWithOptions(manifestJSON, version, runtime.CapabilityServers{
		ScheduledTask: s,
		HttpRoutes:    s,
	}, runtime.WithConfigure(s.configure))
}
