package docker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if d, err := time.ParseDuration(os.Getenv("HELPER_WATCHDOG_CLI_TIMEOUT")); err == nil {
		watchdogCLITimeout = d
	}
	if d, err := time.ParseDuration(os.Getenv("HELPER_WATCHDOG_RETRY")); err == nil {
		watchdogRetry = d
	}
	if code, handled := Dispatch(os.Args[1:]); handled {
		os.Exit(code)
	}
	os.Exit(m.Run())
}

// fakeDocker returns a fake docker CLI that logs its calls, and a function
// that returns the logged calls. The image ls output is a text file the test
// fills with the tags the fake should report.
func fakeDocker(t *testing.T, tags ...string) (bin string, calls func() [][]string) {
	t.Helper()
	dir := t.TempDir()
	lsFile := filepath.Join(dir, "image-ls.txt")
	if err := os.WriteFile(lsFile, []byte(strings.Join(tags, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nd=\"${0%/*}\"\n[ \"$1\" = __warm ] && exit 0\nmkdir -p \"$d/calls\"\nprintf '%s\\037' \"$@\" > \"$d/calls/$$.log\"\n" +
		"[ -e " + dir + "/fail-$1 ] && exit 1\n" +
		"[ -e " + dir + "/slow-$1 ] && exec sleep 30\n" +
		"[ -e " + dir + "/slow-once-$1 ] && rm " + dir + "/slow-once-$1 && exec sleep 30\n" +
		"case \"$1\" in\n image) if [ \"$2\" = ls ]; then cat " + lsFile + "; fi ;;\n" +
		" inspect) [ -e \"$d/running\" ] && echo true || echo false ;;\n" +
		" rm) rm -f \"$d/running\" ;;\n" +
		" run) want=0; nextimg=0; imgdone=0; ep=\"\"\n" +
		"  while [ $# -gt 0 ]; do\n" +
		"    a=\"$1\"\n" +
		"    if [ \"$want\" = 1 ]; then ep=$a; want=0; nextimg=1; shift; continue; fi\n" +
		"    if [ \"$a\" = --entrypoint ]; then want=1; shift; continue; fi\n" +
		"    if [ \"$nextimg\" = 1 ]; then nextimg=0; imgdone=1; shift; continue; fi\n" +
		"    if [ \"$imgdone\" = 1 ]; then break; fi\n" +
		"    shift\n" +
		"  done\n" +
		"  exec \"$ep\" \"$@\" ;;\n" +
		"esac\n"
	bin = filepath.Join(dir, "docker")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// The first exec of a new script can be slow on a loaded host. One
	// unlogged run keeps that out of the calls tests time or count.
	if err := exec.Command(bin, "__warm").Run(); err != nil {
		t.Fatal(err)
	}
	// The fake starts with its container running; rm clears the marker.
	if err := os.WriteFile(filepath.Join(dir, "running"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return bin, func() [][]string {
		files, _ := filepath.Glob(filepath.Join(dir, "calls", "*.log"))
		var out [][]string
		for _, f := range files {
			b, _ := os.ReadFile(f)
			if l := strings.TrimSuffix(string(b), "\x1f"); l != "" {
				out = append(out, strings.Split(l, "\x1f"))
			}
		}
		return out
	}
}

func TestInspectRunning(t *testing.T) {
	bin, _ := fakeDocker(t)
	e := &Engine{Bin: bin}
	if !e.isRunning("paddock-abc") {
		t.Error("isRunning = false; want true (fake inspect always says true)")
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(bin), "fail-inspect"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if e.isRunning("paddock-abc") {
		t.Error("isRunning = true; want false on inspect failure")
	}
}
