package main

import (
	"context"
	"testing"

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
	if len(caps) != 1 || caps[0].GetType() != "scheduled_task.v1" || caps[0].GetId() != taskID {
		t.Fatalf("capabilities: %v", caps)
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
	ok := map[string]any{"media_paths": "/mnt/tv", "min_percent": 20, "max_percent": 75, "thumb_suffix": "-thumb.jpg",
		"max_per_run": 0, "dry_run": false, "overwrite_existing": false}
	if err := config.ValidateManifestGlobalValue(m, "thumbnails", ok); err != nil {
		t.Errorf("valid config rejected: %v", err)
	}
	if err := config.ValidateManifestGlobalValue(m, "thumbnails", map[string]any{"min_percent": 0}); err == nil {
		t.Error("min_percent 0 should be rejected")
	}
	if err := config.ValidateManifestGlobalValue(m, "thumbnails", map[string]any{"max_percent": 100}); err == nil {
		t.Error("max_percent 100 should be rejected")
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
	if s.cfg.MinPercent != 20 || s.cfg.MaxPercent != 75 || s.cfg.ThumbSuffix != "-thumb.jpg" {
		t.Errorf("defaults: %+v", s.cfg)
	}
	v, _ := structpb.NewStruct(map[string]any{"media_paths": "/a,/b", "dry_run": true})
	_ = s.configure(context.Background(), []*pluginv1.ConfigEntry{{Key: "thumbnails", Value: v}})
	if len(s.cfg.MediaPaths) != 2 || !s.cfg.DryRun {
		t.Errorf("parsed: %+v", s.cfg)
	}
}

func TestRunDryRunAndUnknownTask(t *testing.T) {
	s := &server{}
	dir := t.TempDir()
	v, _ := structpb.NewStruct(map[string]any{"media_paths": dir, "dry_run": true})
	_ = s.configure(context.Background(), []*pluginv1.ConfigEntry{{Key: "thumbnails", Value: v}})
	if _, err := s.Run(context.Background(), &pluginv1.RunScheduledTaskRequest{TaskKey: taskID}); err != nil {
		t.Fatal(err)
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
