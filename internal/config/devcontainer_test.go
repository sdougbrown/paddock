package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeDevcontainer writes body to name under ws, creating parent directories.
func writeDevcontainer(t *testing.T, ws, name, body string) {
	t.Helper()
	p := filepath.Join(ws, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestStripJSONC(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"no comments", `{"a":1}`, `{"a":1}`},
		{"line comment", "{\n// note\n\"a\":1}", "{\n       \n\"a\":1}"},
		{"block comment", `{"a"/* x */:1}`, `{"a"       :1}`},
		{"multiline block", "{\n/* a\nb */\"a\":1}", "{\n    \n    \"a\":1}"},
		{"trailing comma", `{"a":1,}`, `{"a":1 }`},
		{"trailing comma with space", "[1, 2 , ]", "[1, 2   ]"},
		{"comment markers in a string", `{"a":"//not a comment, /* nor this */,}"}`, `{"a":"//not a comment, /* nor this */,}"}`},
		{"escaped quote before a comment", `{"a":"x\\\"//y"}`, `{"a":"x\\\"//y"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := stripJSONC([]byte(tt.in))
			if err != nil {
				t.Fatalf("stripJSONC: %v", err)
			}
			if string(got) != tt.want {
				t.Errorf("stripJSONC = %q; want %q", got, tt.want)
			}
			if len(got) != len(tt.in) {
				t.Errorf("stripped length %d; want %d, so byte offsets still name the original lines", len(got), len(tt.in))
			}
		})
	}
	if _, err := stripJSONC([]byte(`{"a":1 /* open`)); err == nil || !strings.Contains(err.Error(), "unterminated") {
		t.Errorf("unterminated block comment: err = %v", err)
	}
}

func TestLoadDevcontainerSafeSubset(t *testing.T) {
	ws := t.TempDir()
	writeDevcontainer(t, ws, DevcontainerFile, `{
  // devcontainer files are JSONC
  "name": "demo",
  "image": "mcr.microsoft.com/devcontainers/base:bookworm",
  "customizations": {"vscode": {"extensions": ["dbaeumer.vscode-eslint"]}},
  "forwardPorts": [3000],
  "remoteUser": "vscode",
  "workspaceFolder": "/workspaces/demo",
  "shutdownAction": "stopContainer",
  "postCreateCommand": "yarn install",
  "containerEnv": {"NODE_OPTIONS": "--max-old-space-size=4096"},
  "remoteEnv": {"COREPACK_ENABLE_DOWNLOAD_PROMPT": "0"},
}`)
	p, err := LoadProject(ws)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if p == nil {
		t.Fatal("LoadProject = nil; want the devcontainer project")
	}
	if p.Source() != DevcontainerFile {
		t.Errorf("Source = %q; want %q", p.Source(), DevcontainerFile)
	}
	if p.BaseImage != "mcr.microsoft.com/devcontainers/base:bookworm" {
		t.Errorf("BaseImage = %q", p.BaseImage)
	}
	if got := strings.Join(p.Setup.Command, " "); got != "sh -c yarn install" {
		t.Errorf("Setup.Command = %q", p.Setup.Command)
	}
	if p.Env["NODE_OPTIONS"] != "--max-old-space-size=4096" || p.Env["COREPACK_ENABLE_DOWNLOAD_PROMPT"] != "0" {
		t.Errorf("Env = %v", p.Env)
	}
	if string(p.Manifest) == "" || !strings.Contains(string(p.Manifest), "JSONC") {
		t.Errorf("Manifest bytes = %q; want the raw file", p.Manifest)
	}
	if p.Mise != "" || len(p.Tools) > 0 {
		t.Errorf("devcontainer project has mise %q tools %v", p.Mise, p.Tools)
	}
}

func TestLoadDevcontainerRootFallback(t *testing.T) {
	ws := t.TempDir()
	writeDevcontainer(t, ws, DevcontainerRootFile, `{"image":"alpine:3.20","postCreateCommand":["sh","-c","echo hi"]}`)
	p, err := LoadProject(ws)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if p == nil || p.Source() != DevcontainerRootFile {
		t.Fatalf("LoadProject = %+v; want the root devcontainer.json", p)
	}
	if got := strings.Join(p.Setup.Command, " "); got != "sh -c echo hi" {
		t.Errorf("Setup.Command = %q; want the argv used directly", p.Setup.Command)
	}
}

// TestLoadProjectPrefersPaddockToml pins that paddock.toml wins and the
// devcontainer file is not even parsed when it is present.
func TestLoadProjectPrefersPaddockToml(t *testing.T) {
	ws := t.TempDir()
	writeDevcontainer(t, ws, "paddock.toml", "version=1\ntools.node='22'")
	writeDevcontainer(t, ws, DevcontainerFile, "{not json")
	p, err := LoadProject(ws)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if p.Source() != "paddock.toml" || p.Tools["node"] != "22" {
		t.Fatalf("LoadProject = %+v", p)
	}
}

// TestLoadDevcontainerRefusedKeys pins that every host-escape property fails
// closed with a message naming the file and the key.
func TestLoadDevcontainerRefusedKeys(t *testing.T) {
	for _, key := range []string{
		"privileged", "capAdd", "securityOpt", "runArgs", "mounts",
		"initializeCommand", "workspaceMount", "features", "build", // build is consumed only in its safe shape
	} {
		t.Run(key, func(t *testing.T) {
			for _, value := range []string{"true", `["x"]`, `{"x":1}`, `"x"`} {
				ws := t.TempDir()
				writeDevcontainer(t, ws, DevcontainerFile, `{"image":"alpine:3.20","`+key+`":`+value+`}`)
				_, err := LoadProject(ws)
				if err == nil {
					t.Fatalf("%s=%s: loaded; want a refusal", key, value)
				}
				if !strings.Contains(err.Error(), DevcontainerFile) || !strings.Contains(err.Error(), key) {
					t.Errorf("%s=%s: err = %v; want it naming the file and %q", key, value, err, key)
				}
				if !strings.Contains(err.Error(), "not allowed by paddock trust rules") && key != "build" {
					t.Errorf("%s: err = %v; want the trust-rule refusal", key, err)
				}
			}
		})
	}
}

func TestLoadDevcontainerRefusesInterpolation(t *testing.T) {
	tests := []struct{ name, body, want string }{
		{"localEnv in containerEnv", `{"image":"alpine:3.20","containerEnv":{"TOKEN":"${localEnv:HOME}"}}`, "localEnv:HOME"},
		{"localEnv in remoteEnv", `{"image":"alpine:3.20","remoteEnv":{"TOKEN":"${localEnv:API_KEY}"}}`, "localEnv:API_KEY"},
		{"containerEnv in postCreateCommand", `{"image":"alpine:3.20","postCreateCommand":"echo ${containerEnv:HOME}"}`, "containerEnv:HOME"},
		{"devcontainerId", `{"image":"alpine:3.20","postCreateCommand":["sh","-c","echo ${devcontainerId}"]}`, "devcontainerId"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := t.TempDir()
			writeDevcontainer(t, ws, DevcontainerFile, tt.body)
			_, err := LoadProject(ws)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v; want it naming %s", err, tt.want)
			}
		})
	}
}

func TestLoadDevcontainerEnvRules(t *testing.T) {
	tests := []struct{ name, env, want string }{
		{"file source", `{"A":"file:/etc/passwd"}`, "file:"},
		{"env source", `{"A":"env:HOME"}`, "env:"},
		{"invalid name", `{"not a name":"1"}`, "invalid variable name"},
		{"non-string value", `{"A":1}`, "expected an object of literal strings"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ws := t.TempDir()
			writeDevcontainer(t, ws, DevcontainerFile, `{"image":"alpine:3.20","containerEnv":`+tt.env+`}`)
			_, err := LoadProject(ws)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v; want it naming %s", err, tt.want)
			}
		})
	}
	ws := t.TempDir()
	writeDevcontainer(t, ws, DevcontainerFile, `{"image":"alpine:3.20","containerEnv":{"A":"1"},"remoteEnv":{"A":"2"}}`)
	if _, err := LoadProject(ws); err == nil || !strings.Contains(err.Error(), "both containerEnv and remoteEnv") {
		t.Errorf("duplicate env name: err = %v", err)
	}
}

func TestLoadDevcontainerCommandForms(t *testing.T) {
	for _, tt := range []struct{ name, body, want string }{
		{"string", `{"image":"a","postCreateCommand":"yarn install"}`, "sh -c yarn install"},
		{"argv", `{"image":"a","postCreateCommand":["yarn","install"]}`, "yarn install"},
		{"empty string", `{"image":"a","postCreateCommand":"  "}`, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ws := t.TempDir()
			writeDevcontainer(t, ws, DevcontainerFile, tt.body)
			p, err := LoadProject(ws)
			if err != nil {
				t.Fatalf("LoadProject: %v", err)
			}
			if got := strings.Join(p.Setup.Command, " "); got != tt.want {
				t.Errorf("Setup.Command = %q; want %q", got, tt.want)
			}
		})
	}
	for _, body := range []string{
		`{"image":"a","postCreateCommand":{"yarn":"install"}}`,
		`{"image":"a","postCreateCommand":["yarn",""]}`,
	} {
		ws := t.TempDir()
		writeDevcontainer(t, ws, DevcontainerFile, body)
		if _, err := LoadProject(ws); err == nil || !strings.Contains(err.Error(), "postCreateCommand") {
			t.Errorf("%s: err = %v", body, err)
		}
	}
}

func TestLoadDevcontainerBuildDefaultContext(t *testing.T) {
	for _, tc := range []struct {
		name, file, df, wantRef, wantCtx string
	}{
		{"nested devcontainer.json", DevcontainerFile, ".devcontainer/Dockerfile", ".devcontainer/Dockerfile", ".devcontainer"},
		{"root devcontainer.json", DevcontainerRootFile, "Dockerfile", "Dockerfile", "."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := t.TempDir()
			writeDevcontainer(t, ws, tc.df, "FROM alpine:3.20\n")
			writeDevcontainer(t, ws, tc.file, `{"build":{"dockerfile":"Dockerfile"}}`)
			p, err := LoadProject(ws)
			if err != nil {
				t.Fatalf("LoadProject: %v", err)
			}
			if p.Build == nil || p.Build.Ref != tc.wantRef || p.Build.ContextRef != tc.wantCtx {
				t.Fatalf("Build = %+v, want ref=%q ctx=%q", p.Build, tc.wantRef, tc.wantCtx)
			}
		})
	}
}

func TestLoadDevcontainerBuild(t *testing.T) {
	ws := t.TempDir()
	writeDevcontainer(t, ws, ".devcontainer/Dockerfile", "FROM alpine:3.20\n")
	writeDevcontainer(t, ws, ".devcontainer/entry.sh", "echo hi\n")
	writeDevcontainer(t, ws, DevcontainerFile, `{
  // build on the workspace's own Dockerfile
  "build": {"dockerfile": "Dockerfile", "context": "."},
  "postCreateCommand": "true",
}`)
	p, err := LoadProject(ws)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if p.Build == nil {
		t.Fatal("Build = nil")
	}
	if p.Build.Ref != ".devcontainer/Dockerfile" || p.Build.ContextRef != ".devcontainer" {
		t.Errorf("Build refs = %q, %q", p.Build.Ref, p.Build.ContextRef)
	}
	if p.Build.Dockerfile != filepath.Join(ws, ".devcontainer", "Dockerfile") {
		t.Errorf("Build.Dockerfile = %q", p.Build.Dockerfile)
	}
	first := p.Build.Digest
	if first == "" {
		t.Fatal("Build.Digest is empty")
	}
	// Editing the context changes the digest, so a later approval is needed.
	writeDevcontainer(t, ws, ".devcontainer/entry.sh", "echo changed\n")
	q, err := LoadProject(ws)
	if err != nil {
		t.Fatalf("LoadProject: %v", err)
	}
	if q.Build.Digest == first {
		t.Error("Digest unchanged after a context edit")
	}
}

func TestLoadDevcontainerBuildRules(t *testing.T) {
	for _, tt := range []struct{ name, body, want string }{
		{"no dockerfile", `{"build":{"context":"."}}`, "build.dockerfile is required"},
		{"absolute dockerfile", `{"build":{"dockerfile":"/etc/Dockerfile"}}`, "must be relative"},
		{"escaping dockerfile", `{"build":{"dockerfile":"../../Dockerfile"}}`, "escapes the workspace"},
		{"unsupported build key", `{"build":{"dockerfile":"Dockerfile","args":{"A":"1"}}}`, "build.args is not supported"},
		{"image and build", `{"image":"alpine:3.20","build":{"dockerfile":"Dockerfile"}}`, "cannot be combined"},
		{"build not an object", `{"build":"Dockerfile"}`, "build: expected an object"},
		{"missing dockerfile", `{"build":{"dockerfile":"npm/Dockerfile"}}`, "no such file"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ws := t.TempDir()
			writeDevcontainer(t, ws, ".devcontainer/Dockerfile", "FROM alpine:3.20\n")
			writeDevcontainer(t, ws, DevcontainerFile, tt.body)
			_, err := LoadProject(ws)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v; want it naming %s", err, tt.want)
			}
		})
	}
}

func TestLoadDevcontainerRejectsUnknownKeyAndBadJSON(t *testing.T) {
	ws := t.TempDir()
	writeDevcontainer(t, ws, DevcontainerFile, `{"image":"a","somethingElse":1}`)
	if _, err := LoadProject(ws); err == nil || !strings.Contains(err.Error(), "somethingElse") {
		t.Errorf("unknown key: err = %v", err)
	}

	ws = t.TempDir()
	writeDevcontainer(t, ws, DevcontainerFile, "{\n\"image\": \"a\",\n\"postCreateCommand\" \"x\"\n}")
	_, err := LoadProject(ws)
	if err == nil || !strings.Contains(err.Error(), DevcontainerFile+":3:") {
		t.Errorf("syntax error: err = %v; want a line:column prefix", err)
	}
}

// TestLoadProjectRefusesDevcontainerSymlink pins the same regular-file rule as
// paddock.toml: a symlinked manifest is not read through.
func TestLoadProjectRefusesDevcontainerSymlink(t *testing.T) {
	ws := t.TempDir()
	outside := filepath.Join(t.TempDir(), "devcontainer.json")
	if err := os.WriteFile(outside, []byte(`{"image":"a"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(ws, DevcontainerRootFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadProject(ws); err == nil {
		t.Fatal("LoadProject followed a symlinked devcontainer.json")
	}
}

func TestDevcontainerImageRefRules(t *testing.T) {
	for _, image := range []string{"", "alpine 3.20", "alpine\n3.20", "$BASE", "a\x00b"} {
		ws := t.TempDir()
		writeDevcontainer(t, ws, DevcontainerFile, `{"image":`+quoteJSON(image)+`}`)
		if _, err := LoadProject(ws); err == nil || !strings.Contains(err.Error(), "image") {
			t.Errorf("%q: err = %v", image, err)
		}
	}
}

func quoteJSON(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"', '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case '\n':
			b.WriteString(`\n`)
		case 0:
			b.WriteString(`\u0000`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
