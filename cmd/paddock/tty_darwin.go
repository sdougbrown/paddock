package main

import "golang.org/x/sys/unix"

func terminalSettings(fd int) (*unix.Termios, error) { return unix.IoctlGetTermios(fd, unix.TIOCGETA) }
