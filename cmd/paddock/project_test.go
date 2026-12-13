package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sdougbrown/paddock/internal/engine"
)

func TestPrepareRequiresConsentBeforeEngine(t *testing.T) {
	_, _, flags := trustFixture(t)
	orig := newEngine
	defer func() { newEngine = orig }()
	newEngine = func(string) (engine.Engine, error) {
		t.Fatal("engine created without consent")
		return nil, nil
	}
	for _, args := range [][]string{{"prepare", "--refresh"}, {"prepare"}, {"run"}} {
		args = append(append(args, flags...), "--no-prompt")
		if args[0] == "run" {
			args = append(args, "--", "true")
		}
		var out, diag bytes.Buffer
		if code := run(args, &out, &diag); code != 1 || out.Len() != 0 || !strings.Contains(diag.String(), "consent is missing") {
			t.Fatalf("%v: exit=%d stdout=%q stderr=%q", args, code, &out, &diag)
		}
	}
}

func TestProjectRunRefusesBeforeEngine(t *testing.T) {
	ws := planFixture(t)
	t.Setenv("HOME", t.TempDir())
	if out, err := exec.Command("git", "-C", ws, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	f := filepath.Join(ws, "paddock.toml")
	put := func(body string) {
		t.Helper()
		if err := os.WriteFile(f, []byte("version = 1\n"+body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	rec := &recordingEngine{}
	calls := 0
	defer func(f func(string) (engine.Engine, error)) { newEngine = f }(newEngine)
	newEngine = func(string) (engine.Engine, error) { calls++; return rec, nil }
	flags := []string{"--profile", "fixer", "--workspace", ws}
	tools := "[tools]\n"
	setup := "[setup]\ncommand=['true']\ninputs=[]\n"
	bundle := "[botfiles]\nbundle='starter'\n"
	for name, body := range map[string]string{"tools": tools, "setup": setup, "botfiles": bundle, "mixed": tools + setup + bundle} {
		t.Run(name, func(t *testing.T) {
			put(body)
			var stdout, stderr bytes.Buffer
			code := run(append(append([]string{"run"}, flags...), "--", "true"), &stdout, &stderr)
			if code != 1 || calls != 0 || stdout.Len() != 0 || stderr.Len() == 0 {
				t.Fatalf("exit=%d engine=%d stdout=%q stderr=%q", code, calls, &stdout, &stderr)
			}
			for _, p := range []string{".cache", ".local"} {
				if _, err := os.Lstat(filepath.Join(os.Getenv("HOME"), p)); !os.IsNotExist(err) {
					t.Fatalf("state %s: %v", p, err)
				}
			}
		})
	}
	if err := os.WriteFile(filepath.Join(ws, "yarn.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	put("bad = true\n")
	for _, tc := range []struct {
		args   []string
		verify bool
	}{{[]string{"run", "--verify"}, true}, {[]string{"setup", "--spec", "afresh/scanner"}, false}} {
		var stdout, stderr bytes.Buffer
		if code := run(append(tc.args, flags...), &stdout, &stderr); code != 0 || rec.opts.Verify != tc.verify {
			t.Fatalf("%v exit=%d stderr=%q", tc.args, code, &stderr)
		}
	}
	if err := os.Remove(f); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run(append(append([]string{"run"}, flags...), "--", "true"), &stdout, &stderr); code != 0 || calls != 3 {
		t.Fatalf("legacy: exit=%d engine=%d stderr=%q", code, calls, &stderr)
	}
}
