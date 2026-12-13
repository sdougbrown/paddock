package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sdougbrown/paddock/internal/resolve"
	"golang.org/x/sys/unix"
)

func TestProjectPTYHelper(t *testing.T) {
	ws := os.Getenv("PADDOCK_TEST_PTY")
	if ws == "" {
		return
	}
	mode := os.Getenv("PADDOCK_TEST_PTY_MODE")
	if strings.HasPrefix(mode, "run") {
		os.Exit(run([]string{"run", "--no-prompt", "--profile", "fixer", "--workspace", ws, "--", "true"}, os.Stdout, os.Stderr))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	o := resolve.Options{Profile: "fixer", Workspace: ws}
	p, err := resolvePlan(o)
	if err == nil {
		err = consent(ctx, p, o, mode == "no-prompt", os.Stdin, os.Stdout, os.Stderr, func() error {
			line, err := bufio.NewReader(os.Stdin).ReadString('\n')
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stdout, "worker received: %s", line)
			return nil
		})
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(37)
}

func openTestPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	fd, err := unix.Open("/dev/ptmx", unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	master := os.NewFile(uintptr(fd), "pty master")
	t.Cleanup(func() { master.Close() })
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slave.Close() })
	settings, err := unix.IoctlGetTermios(int(slave.Fd()), unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	settings.Lflag &^= unix.ECHO
	settings.Lflag |= unix.ICANON | unix.ISIG
	settings.Cc[unix.VEOF] = 4
	settings.Cc[unix.VINTR] = 3
	if err := unix.IoctlSetTermios(int(slave.Fd()), unix.TCSETS, settings); err != nil {
		t.Fatal(err)
	}
	return master, slave
}

func TestProjectCLIStreams(t *testing.T) {
	for _, tc := range []struct {
		name, mode, input, diag string
		redirect                int
		prompt                  bool
		code                    int
	}{
		{"approve", "consent", "yes\nleft-over\n", "worker received: left-over", -1, true, 37},
		{"decline", "consent", "no\n", "declined", -1, true, 1},
		{"EOF", "consent", "\x04", "declined", -1, true, 1},
		{"Ctrl-C", "consent", "\x03", "canceled", -1, true, 1},
		{"redirect stdin", "consent", "", "consent is missing", 0, false, 1},
		{"redirect stdout", "consent", "", "consent is missing", 1, false, 1},
		{"redirect stderr", "consent", "", "consent is missing", 2, false, 1},
		{"supervised no-prompt", "no-prompt", "", "consent is missing", -1, false, 1},
		{"actual unwired run", "run", "", "not wired", -1, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws, home, _ := trustFixture(t)
			if tc.mode == "run" {
				putProject(t, ws, "[tools]\n")
			}
			master, slave := openTestPTY(t)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestProjectPTYHelper$")
			cmd.Env = append(os.Environ(), "PADDOCK_TEST_PTY="+ws, "PADDOCK_TEST_PTY_MODE="+tc.mode)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
			var redirected bytes.Buffer
			switch tc.redirect {
			case 0:
				cmd.Stdin = strings.NewReader("yes\n")
				cmd.SysProcAttr.Ctty = 1
			case 1:
				cmd.Stdout = &redirected
			case 2:
				cmd.Stderr = &redirected
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer cmd.Wait()
			slave.Close()
			done := make(chan struct{})
			go func() {
				select {
				case <-ctx.Done():
					master.Close()
				case <-done:
				}
			}()
			defer close(done)
			var output bytes.Buffer
			if tc.prompt {
				for !strings.Contains(output.String(), "[y/N] ") {
					var buf [256]byte
					n, err := master.Read(buf[:])
					output.Write(buf[:n])
					if err != nil {
						t.Fatalf("prompt not reached: %v, %q", err, &output)
					}
				}
				if _, err := io.WriteString(master, tc.input); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := io.Copy(&output, master); err != nil && !errors.Is(err, unix.EIO) {
				t.Fatal(err)
			}
			var exit *exec.ExitError
			if err := cmd.Wait(); !errors.As(err, &exit) || exit.ExitCode() != tc.code {
				t.Fatalf("wait=%v want=%d, tty=%q redirection=%q", err, tc.code, &output, &redirected)
			}
			got := output.String() + redirected.String()
			if !strings.Contains(got, tc.diag) || strings.Contains(got, "[y/N]") != tc.prompt {
				t.Fatalf("tty=%q redirected=%q", &output, &redirected)
			}
			_, stateErr := os.Stat(filepath.Join(resolve.StateRoot(home), "trust"))
			if tc.code == 37 {
				if stateErr != nil {
					t.Fatal(stateErr)
				}
			} else if !os.IsNotExist(stateErr) {
				t.Fatalf("refusal created state: %v", stateErr)
			}
		})
	}
}
