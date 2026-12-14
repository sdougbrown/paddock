// Package remote runs one-shot shell commands and transfers workspace snapshots.
package remote

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/runstage"
)

type Command struct {
	Script         string
	Args           []string
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	TTY            bool
}

type Transport interface {
	Run(context.Context, Command) (int, error)
	Target() string
}

type SSHTransport struct {
	Bin    string
	Remote *plan.RemotePlan
	Debugf func(string, ...any)
}

func (t SSHTransport) Target() string { return t.Remote.Host }
func shellQuote(s string) string      { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func ShellCommand(script string, args []string) string {
	script = "sh -c " + shellQuote(script) + " paddock"
	for _, a := range args {
		script += " " + shellQuote(a)
	}
	return script
}

func (t SSHTransport) Run(ctx context.Context, c Command) (int, error) {
	r := t.Remote
	if r.Host == "" || strings.HasPrefix(r.Host, "-") {
		return 1, fmt.Errorf("invalid SSH host")
	}
	args := []string{"-o", "BatchMode=yes", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=3"}
	if c.TTY {
		args = append(args, "-t")
	} else {
		args = append(args, "-T")
	}
	if r.Port != 0 {
		args = append(args, "-p", strconv.Itoa(r.Port))
	}
	if r.IdentityFile != "" {
		args = append(args, "-i", r.IdentityFile)
	}
	for _, o := range r.SSHOptions {
		args = append(args, "-o", o)
	}
	script := ShellCommand(c.Script, c.Args)
	bin := t.Bin
	if bin == "" {
		bin = "ssh"
	}
	argv := append(args, "--", r.Host, script)
	if t.Debugf != nil {
		t.Debugf("%s %s", bin, strings.Join(argv, " "))
	}
	cmd := exec.CommandContext(ctx, bin, argv...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.Stdin, c.Stdout, c.Stderr
	cmd.WaitDelay = 2 * time.Second
	code, err := runstage.ExitCode(cmd.Run())
	if code == 255 {
		return code, fmt.Errorf("ssh connection failed or remote command exited 255")
	}
	return code, err
}
func checked(ctx context.Context, tr Transport, c Command) error {
	code, err := tr.Run(ctx, c)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("remote command exited %d", code)
	}
	return nil
}
func CleanupRemoteDir(ctx context.Context, tr Transport, base string) error {
	if !path.IsAbs(base) || path.Clean(base) != base || base == "/" {
		return fmt.Errorf("unsafe remote cleanup path")
	}
	return checked(ctx, tr, Command{Script: `chmod -R u+w "$1" 2>/dev/null || true; rm -rf "$1"`, Args: []string{base}})
}
