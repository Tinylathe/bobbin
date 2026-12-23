//go:build !windows

package main

import (
	"os"
	"os/exec"
	"syscall"
)

// runTree runs a program in a process group of its own. When its context ends, everything it
// started stops with it: yt-dlp, and the FFmpeg and JavaScript processes under it.
func runTree(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	return cmd.Run()
}

func freeBytes(path string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(uint64(st.Bavail) * uint64(st.Bsize)), nil
}

// refreshPath is about Windows, where open windows do not hear of newly installed programs.
func refreshPath() {}

// ownWindow is about Windows, where a double click opens a console just for Bobbin.
func ownWindow() bool { return false }

func openPage(string) {}

// lockFile holds a file until unlock is called or the program ends.
func lockFile(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}
