// Stands in for yt-dlp, FFmpeg, ffprobe and Deno in the set-up tests. It answers what Bobbin asks at
// start-up, with the version written in version.txt next to it. Only for tests.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func main() {
	self, err := os.Executable()
	if err != nil {
		os.Exit(1)
	}
	b, err := os.ReadFile(filepath.Join(filepath.Dir(self), "version.txt"))
	if err != nil {
		os.Exit(1)
	}
	version := strings.TrimSpace(string(b))
	name := strings.TrimSuffix(filepath.Base(self), ".exe")
	switch {
	case slices.Contains(os.Args, "-encoders"):
		fmt.Println(" A....D libmp3lame  libmp3lame MP3")
	case strings.HasPrefix(name, "ff"):
		fmt.Println(name, "version", version)
	case name == "deno":
		fmt.Println("deno", version)
	default:
		fmt.Println(version)
	}
}
