package tui

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Sanidhya14321/goh/internal/core"
	"github.com/Sanidhya14321/goh/internal/session"
)

// lastRunFromRecords returns the journal's latest settled run, or nil when
// the latest run never finished (or there is none).
func lastRunFromRecords(records []session.Record) *runResult {
	var last *runResult
	for _, r := range records {
		switch r.Type {
		case "run_started":
			last = nil
		case "run_finished":
			var data map[string]any
			if json.Unmarshal(r.Data, &data) != nil {
				continue
			}
			id, _ := data["run_id"].(string)
			rr := parseRunResult(core.Event{RunID: id, Data: data})
			last = &rr
		}
	}
	return last
}

// runResult is a run's settled terminal record (its run_finished event). The
// status line, the transcript and the queue decision all read it, so they
// agree on how the run ended and what its checks established.
type runResult struct {
	RunID     string
	Status    string
	Outcome   string
	Operation string
	Tracking  string
	Command   string // the check behind the outcome
	ExitCode  *int
	Source    string
	Kind      string
	Summary   string // what the check showed, in words

	Created, Modified, Deleted []string // the run's files, whatever changed them
	Missing                    []string // files the request names that do not exist
	Requests, MaxRequests      int
}

func parseRunResult(e core.Event) runResult {
	b, _ := json.Marshal(e.Data)
	var d struct {
		Status    string `json:"status"`
		Outcome   string `json:"outcome"`
		Operation string `json:"operation"`
		Requests  int    `json:"requests"`
		Max       int    `json:"max_requests"`
		Files     struct {
			Created  []string `json:"created"`
			Modified []string `json:"modified"`
			Deleted  []string `json:"deleted"`
		} `json:"files"`
		Missing []string `json:"missing_files"`
		Detail  struct {
			ChangeTracking string `json:"change_tracking"`
			Evidence       *struct {
				Source   string `json:"source"`
				Command  string `json:"command"`
				ExitCode *int   `json:"exit_code"`
				Kind     string `json:"kind"`
				Summary  string `json:"summary"`
			} `json:"evidence"`
		} `json:"verification_detail"`
	}
	json.Unmarshal(b, &d)
	r := runResult{RunID: e.RunID, Status: d.Status, Outcome: d.Outcome, Operation: d.Operation, Tracking: d.Detail.ChangeTracking,
		Created: d.Files.Created, Modified: d.Files.Modified, Deleted: d.Files.Deleted, Missing: d.Missing, Requests: d.Requests, MaxRequests: d.Max}
	if ev := d.Detail.Evidence; ev != nil {
		r.Command, r.ExitCode, r.Source, r.Kind, r.Summary = ev.Command, ev.ExitCode, ev.Source, ev.Kind, ev.Summary
	}
	return r
}

// failedVerification reports whether the configured check still failed.
func (r *runResult) failedVerification() bool {
	return r != nil && r.Outcome == "failed_verification"
}

// label is the status text for a settled run: the status plus, for a
// completed run, what its checks established, in words (not only color).
func (r *runResult) label() string {
	if r == nil {
		return ""
	}
	if r.Status == "budget_exhausted" {
		return "stopped: out of budget"
	}
	if r.Status != "completed" {
		return r.Status
	}
	switch r.Outcome {
	case "failed_verification":
		s := "Verification failed"
		if r.Command != "" {
			s += ": " + Safe(oneLine(r.Command, 60))
		}
		if r.ExitCode != nil {
			s += fmt.Sprintf(" (exit %d)", *r.ExitCode)
		}
		return s
	case "verified":
		if r.Source == "configured" {
			return "completed · verified by your check"
		}
		return "completed · verified"
	case "checked":
		if r.Summary == "" {
			return "completed · checked by the model"
		}
		return "completed · checked: " + Safe(r.Summary)
	case "unverified":
		if r.Tracking == "unknown" {
			return "completed · unverified (changes could not be tracked)"
		}
		if r.Kind == "build" {
			return "completed · unverified: only a build or lint passed, nothing tested it"
		}
		return "completed · unverified: no check passed after the changes"
	case "no_changes":
		if r.Tracking == "unknown" {
			return "completed · change tracking unavailable"
		}
		return "completed"
	}
	return "completed"
}

// card sums a run up where the reader looks when it ends: its files, what
// was proven, what is missing and why it stopped. A run that changed nothing
// and finished needs none.
func (r *runResult) card() string {
	changed := len(r.Created)+len(r.Modified)+len(r.Deleted) > 0
	if !changed && len(r.Missing) == 0 && r.Status != "budget_exhausted" {
		return ""
	}
	var b strings.Builder
	row := func(head, text string) {
		b.WriteString(verbatimMark + fmt.Sprintf("%-9s", head) + Safe(oneLine(text, 400)) + "\n")
	}
	b.WriteString(verbatimMark + "── Run summary ──\n")
	if r.Status == "budget_exhausted" {
		why := "the time or token limit was reached"
		if r.MaxRequests > 0 && r.Requests >= r.MaxRequests {
			why = fmt.Sprintf("all %d model requests were used", r.MaxRequests)
		}
		row("Stopped", why+"; send a message to go on")
	}
	for _, group := range []struct {
		head  string
		paths []string
	}{{"Created", r.Created}, {"Changed", r.Modified}, {"Deleted", r.Deleted}} {
		const show = 4
		switch n := len(group.paths); {
		case n > show:
			b.WriteString(summaryMark + fmt.Sprintf("%-9s", group.head) + Safe(oneLine(strings.Join(group.paths[:show], ", "), 400)) + fmt.Sprintf(" and %d more · /details lists them\n", n-show))
			b.WriteString(detailMark + fmt.Sprintf("%-9s", group.head) + Safe(oneLine(strings.Join(group.paths, ", "), 8000)) + "\n")
		case n > 0:
			row(group.head, strings.Join(group.paths, ", "))
		}
	}
	if changed {
		head, proven := "Proven", "nothing: no check passed after the last change"
		switch {
		case r.failedVerification():
			proven = "nothing: your check still fails"
		case r.Outcome == "verified":
			proven = "your check passed (" + oneLine(r.Command, 60) + ")"
		case r.Outcome == "checked":
			head, proven = "Checked", r.Summary+" ("+oneLine(r.Command, 60)+")"
		case r.Kind == "build":
			proven = "it builds; nothing tested it"
		}
		row(head, proven)
	}
	if len(r.Missing) > 0 {
		row("Missing", strings.Join(r.Missing, ", ")+" (named in your request)")
	}
	return b.String()
}

// failureLine is the transcript line kept after a failed configured check.
func (r *runResult) failureLine() string {
	return "\n[" + r.label() + ". The changes were kept; review them, then ask for a fix or run the check again.]\n"
}

// restoreLastRun shows, in a reopened chat, how its latest run ended. The
// result stays tied to that run: the next turn's run_started clears it.
func (m *model) restoreLastRun() {
	if m.a == nil || m.a.Store == nil {
		return
	}
	// Only the latest run record matters: a reverse lookup, not a copy of
	// the whole journal.
	record, ok := m.a.Store.Last("run_started", "run_finished")
	if !ok {
		return
	}
	if r := lastRunFromRecords([]session.Record{record}); r != nil && r.Outcome != "" {
		m.lastRun = r
		m.status = "Last run: " + r.label()
		m.log += r.card()
		if r.failedVerification() {
			m.log += r.failureLine()
		}
	}
}
