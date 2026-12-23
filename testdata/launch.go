// Runs shim.py on Windows, where a script cannot stand in for a program. Only for tests.
package main

import (
	"errors"
	"os"
	"os/exec"
)

func main() {
	cmd := exec.Command("python", append([]string{os.Getenv("BOBBIN_SHIM_SCRIPT")}, os.Args[1:]...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		os.Exit(exit.ExitCode())
	}
	if err != nil {
		os.Stderr.WriteString(err.Error())
		os.Exit(1)
	}
}
