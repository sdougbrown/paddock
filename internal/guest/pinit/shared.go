package pinit

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/sdougbrown/paddock/internal/initcfg"
)

func validWorker(id string) bool { return filepath.IsLocal(id) && filepath.Base(id) == id && id != "." }

func sharedMain(args []string) error {
	if args[0] == initcfg.HoldRole && len(args) == 1 {
		return hold()
	}
	if len(args) < 2 || !validWorker(args[1]) {
		return errors.New("invalid worker ID")
	}
	dir := filepath.Join(initcfg.WorkersDir, args[1])
	if args[0] == initcfg.ExecRole && len(args) == 2 {
		return execWorker(dir)
	}
	if args[0] != initcfg.SignalRole || len(args) != 3 {
		return errors.New("invalid worker arguments")
	}
	sig, ok := map[string]syscall.Signal{"TERM": syscall.SIGTERM, "HUP": syscall.SIGHUP, "INT": syscall.SIGINT, "KILL": syscall.SIGKILL}[args[2]]
	if !ok {
		return errors.New("invalid worker signal")
	}
	cfg, err := initcfg.Read(initcfg.ConfigPath)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(filepath.Join(dir, "pid"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	pid, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 32)
	if err != nil || pid <= 1 || cfg.User.UID == cfg.ProxyUID {
		return errors.New("invalid worker signal target")
	}
	return signalWorker(int(pid), cfg.User.UID, sig)
}

func hold() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	cfg, err := initcfg.Read(initcfg.ConfigPath)
	if err != nil {
		return err
	}
	if err := ensureAccounts("/", cfg); err != nil {
		return err
	}
	if err := initcfg.NewHomeFS("/", cfg).WriteManagedSettings(cfg.Claude.ManagedSettings); err != nil {
		return err
	}
	net, err := commitNetwork(context.Background(), cfg)
	if err != nil {
		return err
	}
	defer net.stop()
	if err := initcfg.WriteFileAtomic(filepath.Join(initcfg.WorkersDir, initcfg.WorkersReadyName), nil, 0644); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}

func prepareWorker(dir string, cfg *initcfg.Config) ([]string, error) {
	secrets, err := takeSecrets(cfg.Secrets)
	if err != nil {
		return nil, err
	}
	if slices.Contains(cfg.Claude.SeedFiles, "settings.json") {
		if _, err := os.Stat(initcfg.ManagedSettingsPath); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("settings.json conflicts with managed settings")
		}
	}
	fs := initcfg.NewHomeFS("/", cfg)
	fs.SeedDir = filepath.Join(dir, "seed")
	fs.HomeOverlayDir = filepath.Join(dir, "home-overlay")
	if err := initcfg.PrepareHome(fs, cfg); err != nil {
		return nil, err
	}
	return initcfg.AgentEnv(os.Environ(), cfg.User, cfg.Env, secrets, cfg.ExtraPath...)
}

func execWorker(dir string) error {
	cfg, err := initcfg.Read(filepath.Join(dir, "init.json"))
	if err != nil {
		return err
	}
	holder, err := initcfg.Read(initcfg.ConfigPath)
	if err != nil {
		return err
	}
	holder.User.Home = filepath.Join(dir, "home")
	if cfg.User != holder.User || cfg.Verify || len(cfg.Claude.ManagedSettings) > 0 || cfg.Secrets != "" && cfg.Secrets != filepath.Join(dir, "secrets.env") {
		return errors.New("invalid worker config")
	}
	env, err := prepareWorker(dir, cfg)
	if err != nil {
		return err
	}
	argv, path, err := agentCommand(cfg, &network{}, env)
	if err != nil {
		return err
	}
	if err := workerGroup(); err != nil {
		return err
	}
	if err := initcfg.WriteFileAtomic(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0644); err != nil {
		return err
	}
	runtime.LockOSThread()
	return dropAndExec(cfg.User.UID, cfg.User.GID, cfg.Workdir, path, argv, env)
}

func workerUID(status string, uid int) bool {
	want := strconv.Itoa(uid)
	for line := range strings.Lines(status) {
		if strings.HasPrefix(line, "Uid:") {
			f := strings.Fields(line)
			return uid > 0 && len(f) >= 3 && f[1] == want && f[2] == want
		}
	}
	return false
}
