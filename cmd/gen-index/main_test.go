package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGenerateDecodesWithEncodingJSON(t *testing.T) {
	dir := t.TempDir()
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	sums := filepath.Join(dir, "checksums.txt")
	if err := os.WriteFile(sums, []byte(a+"  plugin-linux-amd64\n"+b+"  plugin-linux-arm64\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "index.json")
	repo := "https://github.com/Duwaynef/Silo-Missing-Media-Plugin"
	if err := Generate("v9.8.7", "../../manifest.json", sums, out, repo); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var idx RepositoryIndex
	if err := json.Unmarshal(data, &idx); err != nil {
		t.Fatalf("encoding/json.Unmarshal: %v", err)
	}
	if len(idx.Plugins) != 1 {
		t.Fatalf("plugins: %d", len(idx.Plugins))
	}
	p := idx.Plugins[0]
	m := p.Manifest
	if m.GetPluginId() != "community.silo-missing-media" || m.GetVersion() != "9.8.7" || m.GetSiloApiVersion() != "v1" {
		t.Errorf("identity: %s %s %s", m.GetPluginId(), m.GetVersion(), m.GetSiloApiVersion())
	}
	if m.GetChecksum() != "" {
		t.Errorf("checksum must be empty, got %q", m.GetChecksum())
	}
	var types []string
	for _, c := range m.GetCapabilities() {
		types = append(types, c.GetType())
	}
	if strings.Join(types, ",") != "scheduled_task.v1,http_routes.v1" {
		t.Errorf("capabilities: %v", types)
	}
	if len(m.GetHttpRoutes()) != 6 {
		t.Errorf("http_routes: %d", len(m.GetHttpRoutes()))
	}
	if m.GetPresentation().GetDisplayName() == "" {
		t.Error("presentation missing")
	}
	if len(p.Binaries) != 2 || p.Binaries["linux/amd64"].Checksum != a || p.Binaries["linux/arm64"].Checksum != b ||
		p.Binaries["linux/amd64"].URL != repo+"/releases/download/v9.8.7/plugin-linux-amd64" {
		t.Errorf("binaries: %+v", p.Binaries)
	}
	if p.ChecksumsURL != repo+"/releases/download/v9.8.7/checksums.txt" || p.RepoURL != repo {
		t.Errorf("urls: %s %s", p.RepoURL, p.ChecksumsURL)
	}
	// Enums must be numeric, keys snake_case.
	if strings.Contains(string(data), "ADMIN_FORM_CONTROL") || !strings.Contains(string(data), `"plugin_id"`) {
		t.Error("index must use numeric enums and snake_case keys")
	}
}

func TestGenerateRejectsBadInput(t *testing.T) {
	dir := t.TempDir()
	sums := filepath.Join(dir, "c.txt")
	_ = os.WriteFile(sums, []byte("nothex  plugin-linux-amd64\n"), 0o644)
	out := filepath.Join(dir, "i.json")
	if err := Generate("v1.0.0", "../../manifest.json", sums, out, "https://github.com/Duwaynef/Silo-Missing-Media-Plugin"); err == nil {
		t.Error("bad checksums should fail")
	}
	if err := Generate("1.0.0", "../../manifest.json", sums, out, "x"); err == nil {
		t.Error("tag without v should fail")
	}
	if _, err := os.Stat(out); err == nil {
		t.Error("no output on failure")
	}
}
