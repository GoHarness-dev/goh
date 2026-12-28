//go:build darwin || linux

package tools

import (
	"os/exec"
	"sync"
)

func shellCommand(command string) *exec.Cmd { return exec.Command("/bin/sh", "-c", command) }

var bashPath = sync.OnceValue(func() string { p, _ := exec.LookPath("bash"); return p })

// pipeCommand runs a command that contains a pipe in bash, when there is one,
// so that its exit codes can be read. Named sh, bash follows sh's rules.
func pipeCommand(command string) *exec.Cmd {
	cmd := shellCommand(withPipeStatus(command))
	if p := bashPath(); p != "" {
		cmd.Path, cmd.Args[0] = p, "sh"
	}
	return cmd
}
