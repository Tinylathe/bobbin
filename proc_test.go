package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// growTree is this test program standing in for yt-dlp: each copy holds a file open and starts the next.
func growTree(dir string) {
	n, _ := strconv.Atoi(os.Getenv("BOBBIN_TEST_DEPTH"))
	if _, err := lockFile(filepath.Join(dir, strconv.Itoa(n)+".lock")); err != nil {
		os.Exit(1)
	}
	if n < 3 {
		time.Sleep(20 * time.Millisecond)
		next := exec.Command(os.Args[0])
		next.Env = append(os.Environ(), "BOBBIN_TEST_DEPTH="+strconv.Itoa(n+1))
		next.Start()
	}
	time.Sleep(20 * time.Second)
	os.Exit(0)
}

// A program can be starting another one at the very moment it is stopped. That one has to go too.
func TestStoppingReachesEveryProgram(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	most := 0
	for i := range 16 {
		dir := filepath.Join(t.TempDir(), "job")
		os.Mkdir(dir, 0o700)
		ctx, cancel := context.WithTimeout(t.Context(), time.Duration(20+i*25)*time.Millisecond)
		cmd := exec.CommandContext(ctx, self)
		cmd.Env = append(os.Environ(), "BOBBIN_TEST_TREE="+dir)
		cmd.WaitDelay = 5 * time.Second
		start := time.Now()
		err := runTree(cmd)
		if ctx.Err() == nil {
			t.Fatalf("round %d: the program ended by itself: %v", i, err)
		}
		cancel()
		if took := time.Since(start); took > 4*time.Second {
			t.Errorf("round %d: stopping took %v", i, took)
		}
		time.Sleep(100 * time.Millisecond) // time enough for a program that slipped through to show itself
		held, _ := filepath.Glob(filepath.Join(dir, "*.lock"))
		most = max(most, len(held))
		for _, path := range held {
			unlock, err := lockFile(path)
			for end := time.Now().Add(time.Second); err != nil && time.Now().Before(end); unlock, err = lockFile(path) {
				time.Sleep(10 * time.Millisecond)
			}
			if err != nil {
				t.Errorf("round %d: %s is still held: %v", i, filepath.Base(path), err)
				continue
			}
			unlock()
		}
	}
	if most < 2 {
		t.Errorf("the programs never started one another, so this showed nothing: %d", most)
	}
	t.Logf("at most %d programs at once", most)
}
