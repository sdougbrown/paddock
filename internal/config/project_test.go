package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectValidation(t *testing.T) {
	ws := t.TempDir()
	for _, body := range []string{``, `version=2`, `version=1.0`, `version=1
mise=""`, `version=1
mise="../mise.toml"`, `version=1
mise="mise.toml"
tools.node="22"`, `version=1
hooks.run="x"`, `version=1
workspace.mode="rw"`, `version=1
egress.foo=["example.com"]`, `version=1
image.dockerfile="bad"`, `version=1
tools.""="22"`, `version=1
tools."foo bar"="22"`, `version=1
tools."foo\u0000"="22"`, `version=1
tools.node=""`, `version=1
tools.node="a\nb"`, `version=1
tools.node="a\u0000"`, `version=1
tools.node=22`, `version=1
setup.cache_key="file"`, `version=1
setup.command=["x"]
setup.cache_dir="/var/cache/paddock/../etc"`, `version=1
env."invalid!"="x"`, `version=1
env.A="env:SECRET"`, `version=1
env.A="file:SECRET"`} {
		if err := os.WriteFile(filepath.Join(ws, "paddock.toml"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadProject(ws); err == nil || !strings.Contains(err.Error(), "paddock.toml") || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%q: %v", body, err)
		}
	}
}
