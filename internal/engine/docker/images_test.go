package docker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/plan"
)

// buildAwareDocker returns a fake docker that tracks built tags in local
// storage: the image ls output reflects every `build -t` it has served.
func buildAwareDocker(t *testing.T) (bin string, calls func() [][]string) {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	names := filepath.Join(dir, "names")
	if err := os.WriteFile(names, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nd=\"${0%/*}\"\n[ \"$1\" = __warm ] && exit 0\nprintf '%s\\037' \"$@\" >> " + log + "\necho >> " + log + "\n" +
		"case \"$1\" in\n image) if [ \"$2\" = ls ]; then cat \"$d/names\"; fi ;;\n" +
		" build) prev=\"\"; for a in \"$@\"; do if [ \"$prev\" = -t ]; then echo \"$a\" >> \"$d/names\"; fi; prev=\"$a\"; done ;;\n" +
		"esac\n"
	bin = filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command(bin, "__warm").Run(); err != nil {
		t.Fatal(err)
	}
	return bin, func() [][]string {
		b, _ := os.ReadFile(log)
		var out [][]string
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if l != "" {
				out = append(out, strings.Split(strings.TrimSuffix(l, "\x1f"), "\x1f"))
			}
		}
		return out
	}
}

func TestListImageTagsSkipsEmptyAndDangling(t *testing.T) {
	got := listImageTags([]byte("paddock/base:abc123\n\n   \ndocker.io/library/alpine:3.20\nalpine:<none>\n<none>:<none>\n"))
	want := []string{"paddock/base:abc123", "docker.io/library/alpine:3.20"}
	if len(got) != len(want) {
		t.Fatalf("listImageTags = %q; want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("listImageTags[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestImageExistsMatchesDockerHubForms pins that a tag imgtag hashes in its
// short form matches the fully-qualified names `docker image ls` prints for
// official and namespaced Docker Hub images, so an existing image is reused
// instead of rebuilt.
func TestImageExistsMatchesDockerHubForms(t *testing.T) {
	bin, _ := fakeDocker(t, "paddock/base:abc123", "docker.io/library/alpine:3.20", "docker.io/team/app:1")
	e := &Engine{Bin: bin}
	for _, tag := range []string{"paddock/base:abc123", "alpine:3.20", "team/app:1"} {
		if have, err := e.imageExists(t.Context(), tag); err != nil || !have {
			t.Errorf("imageExists(%q) = %v, %v; want true, nil", tag, have, err)
		}
	}
	if have, err := e.imageExists(t.Context(), "paddock/base:other"); err != nil || have {
		t.Errorf("imageExists = %v, %v; want false, nil", have, err)
	}
}

func TestPruneSupersededKeepsChainAndOtherRepos(t *testing.T) {
	bin, calls := fakeDocker(t, "paddock/base:old", "paddock/afresh-scanner-app-deadbeef:old", "other/repo:1")
	e := &Engine{Bin: bin}
	e.pruneSuperseded(t.Context(), []string{"paddock/base:new", "paddock/afresh-scanner-app-deadbeef:new"})
	var removed []string
	for _, c := range calls() {
		if c[0] == "image" && c[1] == "rm" {
			removed = append(removed, c[2])
		}
	}
	if len(removed) != 2 {
		t.Fatalf("removed %q; want the two superseded chain tags", removed)
	}
	for _, r := range removed {
		if !strings.Contains(r, "paddock/") {
			t.Errorf("removed %q; other repositories must never be touched", r)
		}
	}
}

func TestClaudeAndNeutralImagesCoexist(t *testing.T) {
	bin, calls := buildAwareDocker(t)
	e := &Engine{Bin: bin}
	df := filepath.Join(t.TempDir(), "Dockerfile")
	if err := os.WriteFile(df, []byte("ARG PADDOCK_PARENT\nFROM ${PADDOCK_PARENT}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := &plan.Plan{Image: plan.ImagePlan{Layers: []plan.ImageLayer{{Spec: "shared", Dockerfile: df}}}}
	tags := map[bool]string{}
	for _, enabled := range []bool{false, true, false, true} {
		p.Claude.Enabled = enabled
		before := len(calls())
		tag, err := e.ensureImages(t.Context(), p)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range calls()[before:] {
			if c[0] == "image" && c[1] == "rm" {
				t.Fatalf("pruned the other variant: %v", c)
			}
			if c[0] == "build" && tags[enabled] != "" {
				t.Fatalf("rebuilt cached variant: %v", c)
			}
		}
		if tag == tags[!enabled] {
			t.Fatalf("same image for both variants: %s", tag)
		}
		tags[enabled] = tag
	}
}

// TestEnsureImagesBuildsChainOnce runs the chain twice against a fake docker
// whose storage reflects its builds: the first pass builds the base and each
// layer in order, the second pass builds nothing, and the returned tag is
// the last layer's.
func TestEnsureImagesBuildsChainOnce(t *testing.T) {
	bin, calls := buildAwareDocker(t)
	e := &Engine{Bin: bin}
	dfs := t.TempDir()
	baseDf := filepath.Join(dfs, "Dockerfile")
	if err := os.WriteFile(baseDf, []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	layerA := filepath.Join(dfs, "df-a")
	if err := os.WriteFile(layerA, []byte("FROM paddock-base\nRUN a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	layerB := filepath.Join(dfs, "df-b")
	if err := os.WriteFile(layerB, []byte("FROM paddock-a\nRUN b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := &plan.Plan{Image: plan.ImagePlan{Layers: []plan.ImageLayer{
		{Spec: "team/app-a", Dockerfile: layerA},
		{Spec: "team/app-b", Dockerfile: layerB, Context: filepath.Dir(layerB)},
	}}}

	tag, err := e.ensureImages(t.Context(), p)
	if err != nil {
		t.Fatalf("ensureImages: %v", err)
	}
	if !strings.HasPrefix(tag, "paddock/team-app-b-") {
		t.Errorf("last tag = %q; want a team/app layer tag", tag)
	}
	builds := 0
	for _, c := range calls() {
		if c[0] == "build" {
			builds++
		}
	}
	if builds != 3 {
		t.Errorf("build calls = %d; want 3 (base + two layers): %q", builds, calls())
	}
	// The second pass reuses every tag: no new build calls.
	tag2, err := e.ensureImages(t.Context(), p)
	if err != nil || tag2 != tag {
		t.Fatalf("second ensureImages = %q, %v; want %q, nil", tag2, err, tag)
	}
	builds = 0
	for _, c := range calls() {
		if c[0] == "build" {
			builds++
		}
	}
	if builds != 3 {
		t.Errorf("build calls after reuse = %d; want 3 (the log is cumulative)", builds)
	}
}

// TestBuildPassesParentBuildArg pins that a layer build forwards its parent
// tag as the PADDOCK_PARENT build arg and bounds nothing else: the
// Dockerfile chain builds parent-first through it.
func TestBuildPassesParentBuildArg(t *testing.T) {
	bin, calls := buildAwareDocker(t)
	e := &Engine{Bin: bin}
	if err := e.build(t.Context(), "paddock/layer:h", "/tmp/Dockerfile", "/tmp/ctx", "paddock/base:p"); err != nil {
		t.Fatalf("build: %v", err)
	}
	var build []string
	for _, c := range calls() {
		if c[0] == "build" {
			build = c
		}
	}
	want := []string{"build", "-f", "/tmp/Dockerfile", "-t", "paddock/layer:h", "--build-arg", "PADDOCK_PARENT=paddock/base:p", "/tmp/ctx"}
	if len(build) != len(want) {
		t.Fatalf("build argv = %q; want %q", build, want)
	}
	for i := range want {
		if build[i] != want[i] {
			t.Errorf("build argv[%d] = %q, want %q (full: %q)", i, build[i], want[i], build)
		}
	}
}
