// Command gen-index writes the custom-repository index.json that Silo reads.
//
// Silo decodes the index with encoding/json (not protojson), so the manifest
// is re-encoded here with encoding/json: snake_case keys and numeric enums.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
	"google.golang.org/protobuf/encoding/protojson"
)

// PlatformBinary is one downloadable binary.
type PlatformBinary struct {
	URL      string `json:"url"`
	Checksum string `json:"checksum"`
}

// CatalogPackage is one plugin entry in the index.
type CatalogPackage struct {
	Manifest     *pluginv1.PluginManifest  `json:"manifest"`
	RepoURL      string                    `json:"repo_url,omitempty"`
	ChecksumsURL string                    `json:"checksums_url,omitempty"`
	Binaries     map[string]PlatformBinary `json:"binaries,omitempty"`
	Tag          string                    `json:"tag,omitempty"`
}

// RepositoryIndex is the index.json document.
type RepositoryIndex struct {
	Plugins []CatalogPackage `json:"plugins"`
}

var sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Generate builds the index from the authoring manifest and checksums file and
// writes it atomically to out.
func Generate(tag, manifestPath, checksumsPath, out, repo string) error {
	if !strings.HasPrefix(tag, "v") || len(tag) < 2 {
		return fmt.Errorf("tag %q must look like v1.2.3", tag)
	}
	data, err := os.ReadFile(manifestPath)
	if err != nil {
		return err
	}
	m := &pluginv1.PluginManifest{}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(data, m); err != nil {
		return fmt.Errorf("decode %s: %w", manifestPath, err)
	}
	m.Version = strings.TrimPrefix(tag, "v")
	m.Checksum = ""
	if err := manifest.Validate(m); err != nil {
		return fmt.Errorf("validate manifest: %w", err)
	}
	if err := manifest.ValidateCatalogPresentation(m, repo); err != nil {
		return fmt.Errorf("validate presentation: %w", err)
	}

	sums, err := parseChecksums(checksumsPath)
	if err != nil {
		return err
	}
	base := repo + "/releases/download/" + tag
	binaries := map[string]PlatformBinary{}
	for platform, file := range map[string]string{"linux/amd64": "plugin-linux-amd64", "linux/arm64": "plugin-linux-arm64"} {
		sum, ok := sums[file]
		if !ok {
			return fmt.Errorf("no valid sha256 for %s in %s", file, checksumsPath)
		}
		binaries[platform] = PlatformBinary{URL: base + "/" + file, Checksum: sum}
	}
	idx := RepositoryIndex{Plugins: []CatalogPackage{{
		Manifest: m, RepoURL: repo, ChecksumsURL: base + "/checksums.txt", Binaries: binaries,
	}}}
	body, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	// Round-trip with the decoder Silo uses before publishing anything.
	var check RepositoryIndex
	if err := json.Unmarshal(body, &check); err != nil {
		return fmt.Errorf("generated index does not decode with encoding/json: %w", err)
	}
	return writeAtomic(out, body)
}

func parseChecksums(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 || !sha256Re.MatchString(f[0]) {
			continue
		}
		out[strings.TrimPrefix(f[1], "*")] = f[0]
	}
	return out, nil
}

func writeAtomic(path string, body []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".index-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func main() {
	tag := flag.String("tag", "", "release tag, e.g. v0.2.1")
	mpath := flag.String("manifest", "manifest.json", "authoring manifest")
	sums := flag.String("checksums", "dist/checksums.txt", "sha256 checksums file")
	out := flag.String("out", "index.json", "output file")
	repo := flag.String("repo", "https://github.com/Duwaynef/Silo-Missing-Media-Plugin", "repository URL")
	flag.Parse()
	if err := Generate(*tag, *mpath, *sums, *out, *repo); err != nil {
		fmt.Fprintln(os.Stderr, "gen-index:", err)
		os.Exit(1)
	}
	fmt.Println("wrote", *out)
}
