package trust

import (
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/config"
)

func TestHashRequiresLoadedManifest(t *testing.T) {
	if _, err := Hash(nil); err == nil {
		t.Fatal("Hash(nil) succeeded, want error")
	}
	if _, err := Hash(&config.Project{}); err == nil {
		t.Fatal("Hash with nil Manifest succeeded, want error")
	}
}

func TestSummaryFormattingAndBuildHash(t *testing.T) {
	p := &config.Project{
		Manifest: []byte("version = 1\n"),
		Tools:    map[string]string{"node": "22", "bun": "1.3.12"},
		Setup:    config.SpecSetup{Command: []string{"yarn", "install", "--immutable"}, CacheDir: "/var/cache/paddock/yarn", CacheKey: "yarn.lock"},
		Env:      map[string]string{"TURBO_TELEMETRY_DISABLED": "1"},
	}
	got := Summary(p)
	if strings.Contains(got, "map[") {
		t.Fatalf("Summary contains raw Go map syntax: %s", got)
	}
	for _, want := range []string{"paddock.toml:", "tools=[bun=1.3.12, node=22]", "setup=[yarn install --immutable]", "env=[TURBO_TELEMETRY_DISABLED]"} {
		if !strings.Contains(got, want) {
			t.Errorf("Summary = %q, missing %q", got, want)
		}
	}

	dc := &config.Project{
		ManifestPath: config.DevcontainerFile,
		Manifest:     []byte(`{"build":{"dockerfile":"Dockerfile"}}`),
		Build:        &config.ProjectBuild{Ref: ".devcontainer/Dockerfile", ContextRef: ".devcontainer", Digest: "sha256:aaa"},
	}
	if s := Summary(dc); !strings.HasPrefix(s, ".devcontainer/devcontainer.json:") || !strings.Contains(s, "image=[.devcontainer/Dockerfile (context .devcontainer)]") {
		t.Errorf("devcontainer Summary = %q", s)
	}
	h1, err := Hash(dc)
	if err != nil {
		t.Fatal(err)
	}
	dc.Build.Digest = "sha256:bbb"
	h2, err := Hash(dc)
	if err != nil {
		t.Fatal(err)
	}
	if h1 == h2 {
		t.Errorf("changing build digest did not change trust.Hash (%s)", h1)
	}
}
