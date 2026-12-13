package applecontainer

import (
	"slices"
	"testing"
)

func TestSharedArgv(t *testing.T) {
	e := &Engine{}
	a := runArgv(runSpec{Detach: true, TTY: true})
	if !slices.Contains(a, "-d") || slices.Contains(a, "-i") || slices.Contains(a, "-t") {
		t.Fatal(a)
	}
	for _, tty := range []bool{false, true} {
		want := append([]string{e.bin()}, "exec", "-i")
		if tty {
			want = append(want, "-t")
		}
		want = append(want, "-e", "X=y", "holder", "cmd")
		if got := e.execArgv("holder", tty, []string{"X=y"}, []string{"cmd"}); !slices.Equal(got, want) {
			t.Fatal(got)
		}
	}
}
