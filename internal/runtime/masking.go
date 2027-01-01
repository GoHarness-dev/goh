package runtime

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/GoHarness-dev/goh/internal/core"
)

// maskMinBytes leaves short tool results intact; they cost little and often
// carry the facts (hashes, exit codes) a later turn needs.
const maskMinBytes = 512

const maskPrefix = `{"masked":true`

// maskObservations returns a copy of history in which tool results before cut
// are replaced by a short placeholder. Call/result pairing is preserved, the
// full results stay in the journal, and recent groups after cut are untouched.
// This follows the observation-masking baseline in "The Complexity Trap"
// (arXiv:2508.21433); see research_notes for the evidence and its limits.
func maskObservations(history []core.Message, cut int) ([]core.Message, int) {
	names := map[string]string{}
	out := append([]core.Message(nil), history...)
	masked := 0
	for i := 1; i < cut && i < len(out); i++ {
		m := out[i]
		for _, c := range m.ToolCalls {
			names[c.ID] = c.Function.Name
		}
		if m.Role != "tool" || len(m.Content) < maskMinBytes {
			continue
		}
		if strings.HasPrefix(m.Content, maskPrefix) {
			// An excerpt of an oversized result keeps its head while the
			// result is recent; once older, it becomes a plain receipt.
			var excerpt struct {
				receipt
				Head *string `json:"head"`
			}
			if json.Unmarshal([]byte(m.Content), &excerpt) != nil || excerpt.Head == nil {
				continue
			}
			excerpt.Note = strings.TrimPrefix(excerpt.Note, excerptNote)
			b, _ := json.Marshal(excerpt.receipt)
			m.Content = string(b)
			out[i] = m
			masked++
			continue
		}
		b, _ := json.Marshal(maskReceipt(names[m.ToolCallID], m.Content))
		m.Content = string(b)
		out[i] = m
		masked++
	}
	return out, masked
}

// contentPrograms print the files named in their arguments.
var contentPrograms = map[string]bool{"cat": true, "sed": true, "head": true, "tail": true, "nl": true, "less": true,
	"awk": true, "grep": true, "egrep": true, "fgrep": true, "rg": true, "jq": true}

// readsMaskedAgain reports whether the model went back at least twice since
// the last masking for something it cleared. One look back is normal. More
// means the work needs what was cleared: masking alone would clear it again,
// and in a logged run that went on until the requests ran out.
func (a *Agent) readsMaskedAgain() bool {
	calls, cleared, again := map[string]core.Call{}, map[string]bool{}, 0
	for i, m := range a.History {
		for _, c := range m.ToolCalls {
			calls[c.ID] = c
			if fileChangeTools[c.Function.Name] {
				delete(cleared, a.relative(changedPath(c))) // new content is no second read
			}
		}
		if m.Role != "tool" {
			continue
		}
		sources := a.readSources(calls[m.ToolCallID])
		if strings.HasPrefix(m.Content, maskPrefix) {
			var r receipt
			json.Unmarshal([]byte(m.Content), &r)
			if r.ArtifactID != "" {
				sources = append(sources, r.ArtifactID)
			}
			for _, s := range sources {
				cleared[s] = true
			}
		} else if i >= a.maskedTo && len(m.Content) >= maskMinBytes && slices.ContainsFunc(sources, func(s string) bool { return cleared[s] }) {
			again++
		}
	}
	return again >= 2
}

// readSources lists what a call reads: a file, a stored output, or the files
// a command such as cat or sed prints.
func (a *Agent) readSources(c core.Call) []string {
	var args struct{ Path, ID, Command string }
	json.Unmarshal([]byte(c.Function.Arguments), &args)
	switch c.Function.Name {
	case "read_file":
		return []string{a.relative(args.Path)}
	case "read_artifact":
		return []string{args.ID}
	case "shell":
		var out []string
		for _, words := range splitShell(args.Command) {
			if len(words) == 0 || !contentPrograms[words[0]] {
				continue
			}
			for _, w := range words[1:] {
				if !strings.HasPrefix(w, "-") && strings.ContainsAny(w, "./") {
					out = append(out, a.relative(w))
				}
			}
		}
		return out
	}
	return nil
}

// relative is a path as the project names it, or p itself outside the project.
func (a *Agent) relative(p string) string {
	if rel, ok := a.inProject(p); ok {
		return rel
	}
	return p
}

// readOnlyTools can be run again safely to see their output.
var readOnlyTools = map[string]bool{"read_file": true, "grep": true, "glob": true, "list_files": true, "search": true,
	"repo_map": true, "lsp": true, "read_artifact": true, "memory_recall": true, "skill": true, "snapshot_list": true,
	"snapshot_diff": true, "formatter_status": true, "job_output": true}

// receipt replaces a masked tool result. It keeps the facts later turns
// rely on (status, exit code, path and hash, artifact id) so the model never
// needs to repeat an action just to recall what happened.
type receipt struct {
	Masked     bool   `json:"masked"` // first, for the maskPrefix check
	Tool       string `json:"tool"`
	Bytes      int    `json:"bytes"`
	Error      bool   `json:"error,omitempty"`
	Status     string `json:"status,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	Path       string `json:"path,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	ArtifactID string `json:"artifact_id,omitempty"`
	Note       string `json:"note"`
}

func maskReceipt(tool, content string) receipt {
	r := receipt{Masked: true, Tool: tool, Bytes: len(content)}
	var envelope struct {
		Content string `json:"content"`
		Error   bool   `json:"error"`
	}
	inner := content
	if json.Unmarshal([]byte(content), &envelope) == nil && envelope.Content != "" {
		r.Error, inner = envelope.Error, envelope.Content
	}
	var fields struct {
		Status     string `json:"status"`
		ExitCode   *int   `json:"exit_code"`
		Path       string `json:"path"`
		SHA256     string `json:"sha256"`
		ArtifactID string `json:"artifact_id"`
	}
	if json.Unmarshal([]byte(inner), &fields) == nil {
		r.Status, r.ExitCode, r.Path, r.SHA256, r.ArtifactID = fields.Status, fields.ExitCode, fields.Path, fields.SHA256, fields.ArtifactID
	}
	switch {
	case readOnlyTools[tool]:
		r.Note = "Older output omitted to save context; it is kept in the session journal. Run this read-only tool again if you need the details."
	case r.ArtifactID != "":
		r.Note = "Older output omitted to save context. This action already ran: do not run it again to see its output; use read_artifact with artifact_id."
	default:
		r.Note = "Older output omitted to save context. This action already ran and its effects stand: do not run it again just to see its output."
	}
	return r
}

const excerptNote = "Output too large for the context window; only the beginning is shown. "

// shrinkLargeResults replaces tool results larger than limit bytes with a
// receipt plus the first part of the output, so one oversized result cannot
// end a run. All results in history are complete (call/result pairs stay).
func shrinkLargeResults(history []core.Message, limit int) ([]core.Message, int) {
	if limit < 1024 {
		limit = 1024
	}
	names := map[string]string{}
	out := append([]core.Message(nil), history...)
	shrunk := 0
	for i, m := range out {
		for _, c := range m.ToolCalls {
			names[c.ID] = c.Function.Name
		}
		if m.Role != "tool" || len(m.Content) <= limit || strings.HasPrefix(m.Content, maskPrefix) {
			continue
		}
		if names[m.ToolCallID] == "memory_recall" {
			// An excerpt would hide the notes from revalidation and replay
			// a stale head; a plain receipt keeps pairing without the text.
			b, _ := json.Marshal(recallReceipt(m.Content))
			m.Content = string(b)
			out[i] = m
			shrunk++
			continue
		}
		r := maskReceipt(names[m.ToolCallID], m.Content)
		head := m.Content[:limit/2]
		for len(head) > 0 && !utf8.ValidString(head) {
			head = head[:len(head)-1]
		}
		r.Note = excerptNote + r.Note
		if names[m.ToolCallID] == "read_file" {
			r.Note += " Use read_file with start_line and end_line to page through the file."
		}
		b, _ := json.Marshal(struct {
			receipt
			Head string `json:"head"`
		}{r, head})
		m.Content = string(b)
		out[i] = m
		shrunk++
	}
	return out, shrunk
}

// maskKeepRecent is how many of the newest tool results masking tries to
// leave intact.
const maskKeepRecent = 10

// recentWindowCut returns the history index before which masking may act so
// that the newest keep tool results stay visible; never later than cut.
func recentWindowCut(history []core.Message, cut, keep int) int {
	seen := 0
	for i := len(history) - 1; i > 0; i-- {
		if history[i].Role == "tool" {
			if seen++; seen == keep {
				if i < cut {
					return i
				}
				return cut
			}
		}
	}
	return 1 // fewer than keep results: nothing needs masking for the window
}
