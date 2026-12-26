package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Sanidhya14321/goh/internal/platform"
)

// scratchEnv names a temporary folder outside the project. Without one,
// models left helper scripts and trial output among the user's files.
const scratchEnv = "GOH_SCRATCH"

// scratchRef is how a command refers to it.
var scratchRef = func() string {
	if runtime.GOOS == "windows" {
		return "%" + scratchEnv + "%"
	}
	return "$" + scratchEnv
}()

var scratchNote = " Put helper scripts and trial output in " + scratchRef + ", a temporary folder outside the project."

// scratch returns the scratch folder, created on first use and removed by
// StopJobs. It is shared like the background jobs.
func (e *Engine) scratch() string {
	e.jobs.mu.Lock()
	defer e.jobs.mu.Unlock()
	if e.jobs.scratch == "" {
		e.jobs.scratch, _ = os.MkdirTemp("", "goh-scratch-")
	} else {
		os.MkdirAll(e.jobs.scratch, 0o700) // a command may have deleted it
	}
	return e.jobs.scratch
}

// childEnv is the environment of a command the model runs.
func (e *Engine) childEnv() []string {
	env := platform.ChildEnv()
	if dir := e.scratch(); dir != "" {
		env = append(env, scratchEnv+"="+dir)
	}
	return env
}

// pipeStatusFile is where a pipeline leaves the exit codes of its commands.
const pipeStatusFile = ".pipestatus"

// withPipeStatus makes a piped command record each command's exit code: the
// shell reports only the last one, so "make | tail" passed whatever make did.
// Only bash can tell; elsewhere the trap is not set.
func withPipeStatus(command string) string {
	return `[ -n "$BASH_VERSION" ] && trap 'echo "${PIPESTATUS[*]}" >"$` + scratchEnv + `/` + pipeStatusFile + `" 2>/dev/null' EXIT` + "\n" + command
}

// earlierPipeFailure describes failures before the last command of the
// command's final pipeline, or "". A writer stopped because its reader had
// enough (SIGPIPE, "yes | head") did not fail.
func (e *Engine) earlierPipeFailure() string {
	path := filepath.Join(e.scratch(), pipeStatusFile)
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	os.Remove(path)
	codes := strings.Fields(string(b))
	var failed []string
	for i, c := range codes[:max(0, len(codes)-1)] {
		if c != "0" && c != "141" {
			failed = append(failed, fmt.Sprintf("command %d of %d exited %s", i+1, len(codes), c))
		}
	}
	return strings.Join(failed, ", ")
}

func memoryNote(limit uint64) string {
	return fmt.Sprintf("Stopped by goh: it used more than %.1f GB of memory, three quarters of what this machine has. Process the data in smaller parts.", float64(limit)/(1<<30))
}
