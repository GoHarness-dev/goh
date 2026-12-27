package tools

import (
	"encoding/json"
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

var writeScratchNote = " For a helper script or trial output use a path under " + scratchRef + "/, a temporary folder outside the project that shell commands and read_file reach the same way."

// scratchFileTools are the tools that work in the scratch folder too.
var scratchFileTools = map[string]bool{"read_file": true, "write_file": true, "create_file": true, "edit_file": true}

// cutScratch returns the part of path below the scratch folder when path
// names that folder as a command does.
func cutScratch(path string) (rel string, ok bool) {
	for _, ref := range []string{"$" + scratchEnv, "${" + scratchEnv + "}", "%" + scratchEnv + "%"} {
		if rest, found := strings.CutPrefix(path, ref); found && (rest == "" || rest[0] == '/' || rest[0] == filepath.Separator) {
			return strings.TrimLeft(rest, `/`+string(filepath.Separator)), true
		}
	}
	return "", false
}

// scratchCall recognizes a file call on the scratch folder. It returns an
// engine rooted there, with the project engine's checks, and the call's
// arguments relative to it.
func (e *Engine) scratchCall(name string, raw json.RawMessage) (*Engine, json.RawMessage, bool) {
	if e == nil || !scratchFileTools[name] || e.shownRoot != "" || e.Sandbox != nil && e.Sandbox.Container != "" {
		return nil, nil, false
	}
	var obj map[string]json.RawMessage
	var path string
	if json.Unmarshal(raw, &obj) != nil || json.Unmarshal(obj["path"], &path) != nil {
		return nil, nil, false
	}
	rel, ok := cutScratch(path)
	if !ok {
		if !filepath.IsAbs(path) {
			return nil, nil, false
		}
		e.jobs.mu.Lock()
		dir := e.jobs.scratch
		e.jobs.mu.Unlock()
		if dir == "" {
			return nil, nil, false
		}
	}
	s := e.scratchFiles()
	if s == nil {
		return nil, nil, false
	}
	if !ok {
		var err error
		if rel, err = projectRelative(s.root, path); err != nil {
			return nil, nil, false
		}
	}
	obj["path"], _ = json.Marshal(rel)
	raw, _ = json.Marshal(obj)
	return s, raw, true
}

// InScratch reports whether a call changes or reads a file of the scratch
// folder, which is none of the project's.
func (e *Engine) InScratch(name string, raw json.RawMessage) bool {
	_, _, ok := e.scratchCall(name, raw)
	return ok
}

// scratchFiles is the engine for files in the scratch folder, or nil when
// there is none or it lies in the project, whose own rules then apply.
func (e *Engine) scratchFiles() *Engine {
	dir, err := filepath.EvalSymlinks(e.scratch())
	if err != nil || !filepath.IsAbs(dir) {
		return nil
	}
	if _, err := projectRelative(e.root, dir); err == nil {
		return nil
	}
	e.seenMu.Lock()
	defer e.seenMu.Unlock()
	if e.scratchEngine == nil || e.scratchEngine.root != dir {
		e.scratchEngine = &Engine{root: dir, artifacts: e.artifacts, jobs: e.jobs, DenyPath: e.DenyPath, AllowGeneratedEdits: true, LineEdits: e.LineEdits, shownRoot: scratchRef + "/"}
	}
	return e.scratchEngine
}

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
