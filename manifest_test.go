package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestManifestValid(t *testing.T) {
	m, err := manifest.LoadWithChecksum(manifestJSON, version)
	if err != nil {
		t.Fatal(err)
	}
	if m.GetPluginId() != "community.silo-missing-media" || m.GetVersion() != version {
		t.Errorf("identity: %s %s", m.GetPluginId(), m.GetVersion())
	}
	if len(m.GetSupportedPlatforms()) != 2 {
		t.Errorf("platforms: %v", m.GetSupportedPlatforms())
	}
	caps := m.GetCapabilities()
	if len(caps) != 2 || caps[0].GetType() != "scheduled_task.v1" || caps[0].GetId() != taskID {
		t.Fatalf("capabilities: %v", caps)
	}
	if caps[1].GetType() != "http_routes.v1" || caps[1].GetId() != "missing-media-admin" {
		t.Fatalf("http_routes capability: %v", caps[1])
	}
	if caps[0].GetScheduledTask().GetDefaultTrigger().GetType() != "daily" {
		t.Error("default trigger should be daily")
	}
}

func TestConfigSchemaValidation(t *testing.T) {
	m, err := manifest.LoadWithChecksum(manifestJSON, version)
	if err != nil {
		t.Fatal(err)
	}
	ok := map[string]any{"min_percent": 20, "max_percent": 75, "max_per_run": 0, "dry_run": false, "quality_filter": true}
	if err := config.ValidateManifestGlobalValue(m, "thumbnails", ok); err != nil {
		t.Errorf("valid config rejected: %v", err)
	}
	if err := config.ValidateManifestGlobalValue(m, "thumbnails", map[string]any{"min_percent": 0}); err == nil {
		t.Error("min_percent 0 should be rejected")
	}
	if err := config.ValidateManifestGlobalValue(m, "thumbnails", map[string]any{"max_percent": 100}); err == nil {
		t.Error("max_percent 100 should be rejected")
	}
	if err := config.ValidateManifestGlobalValue(m, "silo", map[string]any{"api_origin": "http://localhost:8080", "api_key": "sa_x", "library_filter": "TV"}); err != nil {
		t.Errorf("valid silo config rejected: %v", err)
	}
	if err := config.ValidateManifestGlobalValue(m, "silo", map[string]any{"media_paths": "/x"}); err == nil {
		t.Error("unknown silo key should be rejected")
	}
	if err := config.ValidateManifestGlobalValue(m, "logging", map[string]any{"level": "warn"}); err != nil {
		t.Error(err)
	}
	if err := config.ValidateManifestGlobalValue(m, "logging", map[string]any{"level": "trace"}); err == nil {
		t.Error("bad level should be rejected")
	}
}

func TestConfigureDefaultsAndParsing(t *testing.T) {
	s := &server{}
	if err := s.configure(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if s.cfg.MinPercent != 20 || s.cfg.MaxPercent != 75 || s.cfg.SiloOrigin != "http://localhost:8080" {
		t.Errorf("defaults: %+v", s.cfg)
	}
	v, _ := structpb.NewStruct(map[string]any{"dry_run": true})
	sv, _ := structpb.NewStruct(map[string]any{"api_key": "sa_k", "library_filter": "TV,Anime"})
	_ = s.configure(context.Background(), []*pluginv1.ConfigEntry{{Key: "thumbnails", Value: v}, {Key: "silo", Value: sv}})
	if len(s.cfg.LibraryFilter) != 2 || s.cfg.APIKey != "sa_k" || !s.cfg.DryRun {
		t.Errorf("parsed: %+v", s.cfg)
	}
}

func TestRunDryRunAndUnknownTask(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v2/libraries":
			_, _ = w.Write([]byte(`{"items":[{"id":"L","name":"TV","type":"series","enabled":true}]}`))
		case "/api/v2/profiles":
			_, _ = w.Write([]byte(`{"items":[{"id":"p","is_primary":true}]}`))
		case "/api/v2/catalog":
			_, _ = w.Write([]byte(`{"items":[{"content_id":"s","title":"Show"}]}`))
		case "/api/v2/catalog/series/s/seasons":
			_, _ = w.Write([]byte(`{"items":[{"content_id":"sn","season_number":1,"title":"S1","episode_count":1}]}`))
		case "/api/v2/catalog/series/s/seasons/1/episodes":
			_, _ = w.Write([]byte(`{"items":[{"content_id":"e1","season_number":1,"episode_number":1,"title":"One","files":[{"file_id":"f1"}]}]}`))
		case "/api/v2/admin/items/s/files":
			_, _ = w.Write([]byte(`{"items":[{"id":"f1","file_path":"/tv/Show/one.mkv"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s := &server{}
	if _, err := s.Run(context.Background(), &pluginv1.RunScheduledTaskRequest{TaskKey: taskID}); err == nil {
		t.Error("missing API key should error")
	}
	v, _ := structpb.NewStruct(map[string]any{"dry_run": true})
	sv, _ := structpb.NewStruct(map[string]any{"api_origin": srv.URL, "api_key": "sa_k"})
	_ = s.configure(context.Background(), []*pluginv1.ConfigEntry{{Key: "thumbnails", Value: v}, {Key: "silo", Value: sv}})
	resp, err := s.Run(context.Background(), &pluginv1.RunScheduledTaskRequest{TaskKey: taskID})
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetOutput().GetFields()["status"].GetStringValue(); got != "started" {
		t.Errorf("status = %q, output %v", got, resp.GetOutput())
	}
	for i := 0; i < 400 && s.taskStatus().Running; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if st := s.taskStatus(); st.Running || st.FinishedAt == "" || st.LastError != "" || st.EpisodesChecked != 1 {
		t.Errorf("background run status = %+v", st)
	}
	if _, err := s.Run(context.Background(), &pluginv1.RunScheduledTaskRequest{TaskKey: "nope"}); err == nil {
		t.Error("unknown task should error")
	}
}

func TestCatalogPresentation(t *testing.T) {
	m, err := manifest.LoadWithChecksum(manifestJSON, version)
	if err != nil {
		t.Fatal(err)
	}
	if err := manifest.ValidateCatalogPresentation(m, "https://github.com/Duwaynef/Silo-Missing-Media-Plugin"); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPRoutes(t *testing.T) {
	m, err := manifest.LoadWithChecksum(manifestJSON, version)
	if err != nil {
		t.Fatal(err)
	}
	if version != "0.7.0" {
		t.Errorf("version = %q", version)
	}
	want := map[string]string{
		"/missing-media":              "GET",
		"/missing-media/api/episodes": "GET",
		"/missing-media/api/save":     "POST",
		"/missing-media/api/probe":    "POST",
		"/missing-media/api/frame":    "POST",
		"/missing-media/api/rank":     "POST",
	}
	routes := m.GetHttpRoutes()
	if len(routes) != len(want) {
		t.Fatalf("routes: %v", routes)
	}
	for _, r := range routes {
		if want[r.GetPath()] != r.GetMethod() {
			t.Errorf("unexpected route %s %s", r.GetMethod(), r.GetPath())
		}
		if r.GetAccess() != "admin" {
			t.Errorf("route %s must be admin-only, got %v", r.GetPath(), r.GetAccess())
		}
		delete(want, r.GetPath())
		if r.GetPath() == "/missing-media" && (!r.GetNavigable() || r.GetNavigationLabel() == "") {
			t.Errorf("page route must be navigable: %v", r)
		}
	}
	if len(want) != 0 {
		t.Errorf("missing routes: %v", want)
	}
	if err := manifest.Validate(m); err != nil {
		t.Fatal(err)
	}
}

func TestMatchesTaskID(t *testing.T) {
	for _, ok := range []string{"fill-missing-episode-thumbs", "plugin:8:fill-missing-episode-thumbs"} {
		if !matchesTaskID(ok, taskID) {
			t.Errorf("%q should match", ok)
		}
	}
	if matchesTaskID("plugin:8:other", taskID) {
		t.Error("plugin:8:other should be rejected")
	}
}

func TestServerSharesOneHistoryStore(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s := newServer()
	if s.hist == nil || s.web == nil || s.web.History != s.hist {
		t.Fatalf("web handler and scheduled task must share one history store: %p %p", s.hist, s.web.History)
	}
}
