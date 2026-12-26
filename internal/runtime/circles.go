package runtime

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/Sanidhya14321/goh/internal/core"
	"github.com/Sanidhya14321/goh/internal/tools"
)

// checkRepeat sees the same call several times in a row. A model can also go
// in circles with other calls in between: it rewords a command that keeps
// failing the same way, or puts a file back and forth between two versions.
// Results show that, calls do not.

// circles remembers one run's failures and file versions.
type circles struct {
	failures map[[32]byte]int
	versions map[string]map[string]bool // path -> sha256 of the versions it had
	current  map[string]string
	returns  map[string]int // path -> times it went back to an earlier version
}

// durationRe is a time taken, which differs between equal test failures.
var durationRe = regexp.MustCompile(`\b\d+(\.\d+)?\s?(ms|s|seconds|sec)\b`)

// circling returns a note for the model when r shows no progress: the same
// failure for the third time, or a file back at an earlier version for the
// second. Going back once is an ordinary undo.
func (a *Agent) circling(c core.Call, r tools.Result) string {
	reason, count := "", 0
	if key, ok := failureKey(c, r); ok {
		if a.circles.failures == nil {
			a.circles.failures = map[[32]byte]int{}
		}
		a.circles.failures[key]++
		if n := a.circles.failures[key]; n >= repeatLimit {
			reason, count = "the same failure", n
		}
	}
	if fileChangeTools[c.Function.Name] && !r.Error {
		if p, n := a.fileReturned(c); n >= 2 {
			reason, count = "changing "+p+" back and forth", n
		}
	}
	if reason == "" {
		return ""
	}
	a.event("going_in_circles", map[string]any{"reason": reason, "count": count, "tool": c.Function.Name})
	if reason == "the same failure" {
		return fmt.Sprintf("This is time %d in this run that a call failed with exactly this result. Wording it differently will not help: change what causes it, or leave this step, finish the rest of the task and say what is still wrong.", count)
	}
	return fmt.Sprintf("You are %s: it is again exactly as it was earlier in this run. Decide which version is right, keep it, and go on with what is still missing.", reason)
}

// failureKey identifies a failure by its output. Another tool's error text
// can be the same for different mistakes, so there the call counts too.
func failureKey(c core.Call, r tools.Result) ([32]byte, bool) {
	if c.Function.Name != "shell" {
		return sha256.Sum256([]byte(callKey(c) + "\x00" + r.Content)), r.Error
	}
	var out struct {
		ExitCode int    `json:"exit_code"`
		Output   string `json:"output"`
	}
	if json.Unmarshal([]byte(r.Content), &out) != nil || out.ExitCode == 0 || out.Output == "" {
		return [32]byte{}, false
	}
	return sha256.Sum256(fmt.Appendf(nil, "%d\x00%s", out.ExitCode, durationRe.ReplaceAllString(out.Output, ""))), true
}

// fileReturned notes the version of each file c changed and returns the one
// that most often went back to an earlier version.
func (a *Agent) fileReturned(c core.Call) (path string, times int) {
	paths, err := a.Tools.MutationPaths(c.Function.Name, json.RawMessage(c.Function.Arguments))
	if err != nil {
		return "", 0
	}
	s := &a.circles
	if s.versions == nil {
		s.versions, s.current, s.returns = map[string]map[string]bool{}, map[string]string{}, map[string]int{}
	}
	for _, p := range paths {
		d, err := a.Tools.FileDigest(p)
		if err != nil {
			continue
		}
		sum, _ := d["sha256"].(string) // "" for a deleted file
		if s.versions[p] == nil {
			s.versions[p] = map[string]bool{}
		} else if s.current[p] != sum && s.versions[p][sum] {
			s.returns[p]++
			if s.returns[p] > times {
				path, times = p, s.returns[p]
			}
		}
		s.versions[p][sum], s.current[p] = true, sum
	}
	return path, times
}
