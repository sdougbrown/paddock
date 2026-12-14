package remote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"syscall"
	"time"

	"github.com/sdougbrown/paddock/internal/initcfg"
	"github.com/sdougbrown/paddock/internal/plan"
	"github.com/sdougbrown/paddock/internal/runstage"
)

type WorkerOptions struct {
	Stdin                  *os.File
	Stdout, Stderr         io.Writer
	Getenv                 func(string) string
	Debugf                 func(string, ...any)
	CancelGrace, StopGrace time.Duration
	Signals                <-chan os.Signal // optional test override for OS signals
}

func stageHome(ctx context.Context, tr Transport, p *plan.Plan, dir string, getenv func(string) string) ([]string, error) {
	tmp, err := os.MkdirTemp("", "paddock-home-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	dirs, err := runstage.CreateRunDirs(tmp, "worker")
	if err != nil {
		return nil, err
	}
	u, err := runstage.HostUser()
	if err != nil {
		return nil, err
	}
	u.Home = path.Join(dir, "home")
	st, err := runstage.Stage(p, u, getenv, "", dirs, nil, false)
	if err != nil {
		return nil, err
	}
	// Stage expanded any botfiles {HOME} tokens for the remote worker's home;
	// materialize the tree locally under tmp before tarring it across SSH.
	localHome := filepath.Join(tmp, "home")
	st.Cfg.User.Home = localHome
	// Never write to the local machine's system settings path.
	st.Cfg.Claude.ManagedSettings = nil
	fs := initcfg.NewHomeFS("/", st.Cfg)
	fs.SeedDir = runstage.StagedSeedDir(dirs)
	fs.HomeOverlayDir = runstage.StagedHomeOverlayDir(dirs)
	if err = initcfg.PrepareHome(fs, st.Cfg); err != nil {
		return nil, err
	}
	if st.Settings != "" {
		file := runstage.UserSettingsPath(localHome)
		if err = os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			return nil, err
		}
		if err = initcfg.WriteFileAtomic(file, p.Claude.ManagedSettings, 0600); err != nil {
			return nil, err
		}
	}
	names, err := treeFiles(localHome)
	if err != nil {
		return nil, err
	}
	err = sendTar(ctx, tr, Command{Script: `set -eu
umask 077
mkdir -p "$1/workers"
mkdir "$2" "$2/home"
tar -xf - -C "$2/home"`, Args: []string{path.Dir(path.Dir(dir)), dir}}, localHome, names)
	return st.Cfg.Env, err
}

const bootstrap = `set -eu
umask 077
printf '%s\n' "$$" > "$1/pid"
[ ! -f "$1/cancel" ] || exit 143
cd "$2"
export HOME="$1/home"
if [ -f "$1/secrets.env" ]; then
 while IFS= read -r paddock_line; do export "$paddock_line"; done < "$1/secrets.env"
 /bin/rm -f "$1/secrets.env"
fi
shift 2
exec "$@"`

func RunWorker(ctx context.Context, tr Transport, p *plan.Plan, base, id string, o WorkerOptions) (code int, err error) {
	rel, err := filepath.Rel(p.Workspace, p.Workdir)
	if err != nil || !filepath.IsLocal(rel) || !filepath.IsLocal(id) || id == "." || path.Base(id) != id || len(p.Argv) == 0 {
		return 1, fmt.Errorf("invalid remote worker, workdir or command")
	}
	sigs := o.Signals
	if sigs == nil {
		ch := make(chan os.Signal, 4)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		defer signal.Stop(ch)
		sigs = ch
	}
	dir := path.Join(base, "workers", id)
	defer func() {
		clean, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		err = errors.Join(err, CleanupRemoteDir(clean, tr, dir))
	}()
	lookup := os.LookupEnv
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	} else {
		lookup = func(k string) (string, bool) { v := o.Getenv(k); return v, v != "" }
	}
	data, err := runstage.ResolveSecrets(p.Env, lookup)
	if err != nil {
		return 1, err
	}
	if _, err = initcfg.ParseSecrets(data); err != nil {
		return 1, err
	}
	env, err := stageHome(ctx, tr, p, dir, o.Getenv)
	if err != nil {
		return 1, fmt.Errorf("stage remote home: %w", err)
	}
	if len(data) > 0 {
		if err = Checked(ctx, tr, Command{Script: `umask 077; cat > "$1/secrets.env"`, Args: []string{dir}, Stdin: bytes.NewReader(data)}); err != nil {
			return 1, fmt.Errorf("stage remote secrets: %w", err)
		}
	}
	script := ""
	for _, line := range env {
		script += "export " + shellQuote(line) + "\n"
	}
	script += bootstrap
	// Keep the SSH session attached until the new process group exits.
	launch := `if command -v setsid >/dev/null && [ ! -t 0 ]; then exec setsid -w sh -c "$@"; fi; exec sh -c "$@"`
	c := Command{Script: launch, Args: append([]string{script, "paddock", dir, path.Join(base, "ws", rel)}, p.Argv...), Stdout: o.Stdout, Stderr: o.Stderr}
	if o.Stdin != nil {
		c.Stdin = o.Stdin
		c.TTY = runstage.IsTTY(o.Stdin)
	}
	o.Signals = sigs
	return Supervise(ctx, tr, c, id, o, func(sig string, force bool) Command {
		script := deliverSignal
		if force {
			script = signalWorker
		}
		return Command{Script: script, Args: []string{dir, sig}}
	})
}

// deliverSignal sends sig to the worker's remote process group once its PID
// file exists; exiting 1 while booting lets runstage.Supervisor queue and retry.
const deliverSignal = `[ -f "$1/pid" ] || exit 1
read -r pid < "$1/pid" || exit 1
case "$pid" in ''|0*|1|*[!0-9]*) exit 1;; esac
kill "-$2" "-$pid" 2>/dev/null || kill "-$2" "$pid" 2>/dev/null || true`

const signalWorker = `[ -d "$1" ] || exit 0
: > "$1/cancel"
read -r pid < "$1/pid" || exit 0
case "$pid" in ''|0*|1|*[!0-9]*) exit 1;; esac
kill "-$2" "-$pid" 2>/dev/null || kill "-$2" "$pid" 2>/dev/null || true`

// Supervise keeps the SSH session alive while signals travel over separate
// connections. The final escalation cancels the session if delivery fails.
func Supervise(ctx context.Context, tr Transport, c Command, id string, o WorkerOptions, signalCommand func(string, bool) Command) (int, error) {
	if o.CancelGrace <= 0 {
		o.CancelGrace = 3 * time.Second
	}
	if o.StopGrace <= 0 {
		o.StopGrace = 3 * time.Second
	}
	session, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	var code int
	var err error
	done := make(chan struct{})
	go func() { defer close(done); code, err = tr.Run(session, c) }()
	send := func(sig string, force bool) bool {
		timeout, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		return Checked(timeout, tr, signalCommand(sig, force)) == nil
	}
	stopGraceSecs := int(o.StopGrace / time.Second)
	sup := runstage.NewSupervisor(runstage.SupervisorConfig{
		CancelGrace: o.CancelGrace,
		StopGrace:   stopGraceSecs,
		Debugf:      o.Debugf,
		Send: func(_ string, sig os.Signal) bool {
			name, ok := runstage.SignalName(sig)
			return ok && send(name, false)
		},
		Stop: func(_ string, grace int) error {
			send("TERM", true)
			if grace > 0 {
				select {
				case <-done:
					return nil
				case <-time.After(time.Duration(grace) * time.Second):
				}
			}
			send("KILL", true)
			select {
			case <-done:
				return nil
			case <-time.After(o.StopGrace):
			}
			cancel()
			return nil
		},
	})
	joined := make(chan struct{})
	go func() { defer close(joined); sup.ForwardSignals(ctx, id, o.Signals, done) }()
	<-done
	<-joined
	if err == nil && ctx.Err() != nil {
		return code, ctx.Err()
	}
	return code, err
}
