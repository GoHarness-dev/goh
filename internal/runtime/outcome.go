package runtime

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GoHarness-dev/goh/internal/core"
	"github.com/GoHarness-dev/goh/internal/tools"
)

// Run outcomes recorded with a completed run. "completed" only says the model
// stopped; the outcome says whether its file changes were checked.
const (
	OutcomeNoChanges  = "no_changes" // no file was changed
	OutcomeVerified   = "verified"   // the check the user configured passed after the last change
	OutcomeChecked    = "checked"    // a check the model chose passed after the last change; Evidence.Summary says what
	OutcomeUnverified = "unverified" // files changed and nothing but perhaps a build or lint checked them afterwards
)

// Change tracking states reported with a run's verification detail.
const (
	TrackingKnown   = "known"   // the project fingerprint covered every change
	TrackingUnknown = "unknown" // the project could not be fingerprinted (too large or unreadable)
)

var fileChangeTools = map[string]bool{"create_file": true, "write_file": true, "edit_file": true, "apply_patch": true}

// effectTools can change files outside the edit tools: shell commands, child
// agents and background jobs. After each, the project is compared with its
// last known state.
var effectTools = map[string]bool{"shell": true, "task": true, "job_start": true, "job_stop": true, "job_output": true}

// Evidence is the check that last established a run's verification outcome.
// It is reported in run_finished (as "verification") so a consumer can tell
// what was checked: a recognized test or build command the model ran, or the
// user's configured verify command.
type Evidence struct {
	Source   string `json:"source"`            // "shell" (model ran it) or "configured" (verify.command)
	Command  string `json:"command"`           // the command that ran
	Kind     string `json:"kind"`              // test, build, assert, run or custom
	Scope    string `json:"scope,omitempty"`   // for tests: selected or full
	Summary  string `json:"summary,omitempty"` // what it showed, in words
	Passed   bool   `json:"passed"`
	ExitCode *int   `json:"exit_code,omitempty"`
	// Revision is the project fingerprint the check saw; empty when the
	// change tracking is unknown.
	Revision string `json:"revision,omitempty"`
	// RepairAttempt is the number of repairs used before this check
	// (configured checks only).
	RepairAttempt int    `json:"repair_attempt,omitempty"`
	ArtifactID    string `json:"artifact_id,omitempty"`
	// FailedBefore: this same command failed earlier in the run, before the
	// change it now passes on (fail-to-pass, the strongest evidence a fix
	// works; Agentless, SWT-Bench).
	FailedBefore bool `json:"failed_before,omitempty"`
}

// resetOutcome clears the per-operation verification state. Every Run,
// RunShell and Compact starts from it, so an operation never reports a
// result left by an earlier one.
func (a *Agent) resetOutcome(fingerprint bool) {
	a.changedFiles, a.verifiedAfterChange, a.changeUnknown = false, false, false
	a.repairsUsed, a.verifyFailed, a.completionChecked, a.wroteTestDouble = 0, false, false, false
	a.recited, a.dataChecked, a.cutOffs, a.emptyReplies, a.redirects, a.runStart = false, false, 0, 0, 0, time.Now()
	a.narrowTestPassed, a.fullTestPassed = false, false
	a.evidence, a.failedChecks, a.changedPaths, a.reviewed, a.tainted = nil, nil, nil, false, false
	a.escalatedModel, a.escalatedConfig = nil, core.Config{}
	a.circles, a.finishBlocks, a.protectedAsked, a.startFiles = circles{}, 0, nil, nil
	a.runCommands, a.evidenceSubmitted, a.evidenceRevision = nil, false, ""
	a.fingerprint, a.files, a.uncounted, a.noFingerprint, a.pendingFingerprint = "", nil, false, true, nil
	if a.Tools != nil && fingerprint {
		// Walking a large project takes a noticeable time (about 0.15 s for
		// 6,000 files), so it runs beside the first model request; nothing
		// reads or changes the project before that reply (settleFingerprint).
		p := &pendingFingerprint{done: make(chan struct{})}
		go func(t *tools.Engine) {
			if p.files, p.sum, p.ok = t.Survey(); !p.ok {
				p.files = nil
			}
			close(p.done)
		}(a.Tools)
		a.pendingFingerprint = p
	}
}

// pendingFingerprint is the project fingerprint being taken at the start of
// an operation.
type pendingFingerprint struct {
	done  chan struct{}
	sum   string
	files map[string]string
	ok    bool
}

// settleFingerprint waits for the start-of-operation fingerprint. It is
// called once a model reply arrives, before any tool runs or the outcome is
// read, and before a user shell command.
func (a *Agent) settleFingerprint() {
	p := a.pendingFingerprint
	if p == nil {
		return
	}
	a.pendingFingerprint = nil
	<-p.done
	a.fingerprint, a.noFingerprint, a.startFiles, a.files = p.sum, !p.ok, p.files, p.files
}

// markChanged records a file change: earlier checks no longer cover the
// project.
func (a *Agent) markChanged() {
	a.changedFiles, a.verifiedAfterChange = true, false
	a.narrowTestPassed, a.fullTestPassed, a.uncounted = false, false, false
	a.evidence = nil
}

// trackOutcome updates the run outcome from a finished tool call. Only a
// recognized check (a test runner, an explicit assertion such as test or
// diff, or running the program) counts as verification. A build, lint or type
// check is recorded as evidence but does not show the change works; inspecting
// the project (pwd, ls, git status) is no check at all.
func (a *Agent) trackOutcome(c core.Call, r tools.Result) {
	if fileChangeTools[c.Function.Name] {
		if a.Tools.InScratch(c.Function.Name, json.RawMessage(c.Function.Arguments)) {
			return // not a project file
		}
		var done struct {
			Unchanged bool `json:"unchanged"`
		}
		if r.Error || json.Unmarshal([]byte(r.Content), &done) == nil && done.Unchanged {
			return
		}
		a.markChanged()
		if paths, err := a.Tools.MutationPaths(c.Function.Name, json.RawMessage(c.Function.Arguments)); err == nil {
			for _, p := range paths {
				if len(a.changedPaths) < 50 && !slices.Contains(a.changedPaths, p) {
					a.changedPaths = append(a.changedPaths, p)
				}
			}
		}
		if writesTestDouble(c) {
			a.wroteTestDouble = true
		}
		if !a.noFingerprint {
			a.files, a.fingerprint, _ = a.Tools.Survey()
		}
		return
	}
	if !effectTools[c.Function.Name] {
		return
	}
	var args struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal([]byte(c.Function.Arguments), &args)
	if c.Function.Name == "shell" && !r.Error && len(a.runCommands) < 500 {
		a.runCommands = append(a.runCommands, args.Command)
	}
	before, counts := a.files, true
	if a.noFingerprint {
		// Changes cannot be detected, so any command that may write leaves
		// the coverage unknown, and later checks still run.
		if c.Function.Name != "shell" || (!readOnlyCommand(args.Command) && checkKind(args.Command) == "") {
			a.changeUnknown = true
			a.verifiedAfterChange = false
			a.evidence = nil
		}
	} else if !(c.Function.Name == "shell" && readOnlyCommand(args.Command)) && a.noticeUntrackedChanges() {
		// A command recognized as read-only (the recognizer that also lets
		// it run without asking) skips the project walk; changes from
		// background jobs are still noticed at the next writing command and
		// when the run ends.
		// The command changed files, so it did not check them, unless the
		// check ran after the changes (gofmt -w x.go && go test ./...) or
		// the changes are only output of a program that ran after the tests.
		counts = checksAfterChanges(args.Command) || testsThenProgram(args.Command) && a.onlyOutputChanged(before)
	}
	if c.Function.Name != "shell" {
		return
	}
	var out struct {
		ExitCode *int   `json:"exit_code"`
		Output   string `json:"output"`
	}
	if json.Unmarshal([]byte(r.Content), &out) != nil || out.ExitCode == nil {
		return
	}
	if r.Error || *out.ExitCode != 0 {
		if counts && *out.ExitCode != 0 && checkKind(args.Command) != "" && checkStatusAttributable(args.Command) {
			if a.failedChecks == nil {
				a.failedChecks = map[string]bool{}
			}
			a.failedChecks[strings.TrimSpace(args.Command)] = true
		}
		return
	}
	if !(a.changedFiles || a.changeUnknown) {
		return
	}
	kind := checkKind(args.Command)
	if kind == "" {
		return // ran fine, but checked nothing
	}
	if kind == "test" && ranNoTests(out.Output) {
		return // the runner found no tests: nothing was checked
	}
	if !counts || !checkStatusAttributable(args.Command) {
		// The shell may have handled a failing check (|| true, a later
		// command after ;, a pipe): exit 0 is not evidence it passed.
		a.uncounted = true
		return
	}
	if kind == "build" && a.verifiedAfterChange {
		return // keep the stronger evidence
	}
	a.verifiedAfterChange = kind != "build"
	scope := ""
	if kind == "test" {
		scope = testScope(args.Command)
		switch scope {
		case "selected":
			a.narrowTestPassed = true
		case "full":
			a.fullTestPassed = true
		}
	}
	code := 0
	a.evidence = &Evidence{Source: "shell", Command: truncateRunes(args.Command, 500), Kind: kind, Scope: scope, Summary: a.checkSummary(args.Command, kind, scope, out.Output), Passed: true, ExitCode: &code, Revision: a.fingerprint, FailedBefore: a.failedChecks[strings.TrimSpace(args.Command)]}
}

// Test runners' own counts of passed tests.
var (
	passedRe  = regexp.MustCompile(`(?m)\b(\d+) pass(?:ed|ing)\b`) // pytest, jest, vitest, mocha, cargo
	unittests = regexp.MustCompile(`(?m)^Ran (\d+) tests? in`)
)

// checkSummary says in words what a passing check showed, and no more.
func (a *Agent) checkSummary(command, kind, scope, output string) string {
	switch kind {
	case "assert":
		return "a file or output check passed"
	case "run":
		return a.runSummary(command)
	case "build":
		return "it builds; nothing tested it"
	}
	n := 0
	for _, re := range []*regexp.Regexp{passedRe, unittests} {
		for _, m := range re.FindAllStringSubmatch(output, -1) {
			v, _ := strconv.Atoi(m[1])
			n = max(n, v) // jest counts suites and tests; cargo one line per target
		}
	}
	s := "project tests passed"
	if packages := len(goPassedRe.FindAllString(output, -1)); n > 1 {
		s = fmt.Sprintf("%d project tests passed", n)
	} else if n == 1 {
		s = "1 project test passed"
	} else if packages == 1 {
		s = "the tests of 1 package passed"
	} else if packages > 1 {
		s = fmt.Sprintf("the tests of %d packages passed", packages)
	}
	if scope == "selected" {
		s += " (picked by name)"
	}
	if a.changedTests() {
		s += " (this run changed test files)"
	}
	return s
}

// changedTests reports whether this run wrote or changed a test file.
func (a *Agent) changedTests() bool {
	if slices.ContainsFunc(a.changedPaths, isTestPath) {
		return true
	}
	for p, stamp := range a.files {
		if a.startFiles != nil && a.startFiles[p] != stamp && isTestPath(p) {
			return true
		}
	}
	return false
}

// failsOnPurpose finds code that can end a script because a value is wrong.
var failsOnPurpose = regexp.MustCompile(`(?i)assert|raise|throw|exit|expect|\bdie\b`)

// runSummary says whether a command ran a program of the project or only a
// script of the model's own. In 28 logged benchmark runs 8 of 12 such results
// were only that, some of them printing a file, which shows no more than cat.
func (a *Agent) runSummary(command string) string {
	own, typed := false, false
	for _, seg := range programs(command) {
		if checkKind(seg) != "run" {
			continue
		}
		file, inline := scriptOf(strings.Fields(seg))
		if !inline && a.isProjectScript(file) {
			own = false
			break
		}
		own, typed = true, typed || inline
	}
	if !own {
		return "the program ran without an error"
	}
	s := "a script that is not part of the project ran without an error"
	if typed && !failsOnPurpose.MatchString(command) {
		s += "; it has no assertion"
	}
	return s
}

// scriptOf returns the script file an interpreter runs, or inline when its
// code is in the command. Both are empty when neither can be told.
func scriptOf(words []string) (file string, inline bool) {
	code := "ce" // python -c, node -e, perl -ne
	switch words[0] {
	case "bash", "sh", "zsh":
		code = "c" // -e is errexit
	case "python", "python3", "node", "ruby", "perl", "php":
	default:
		return "", false
	}
	for _, w := range words[1:] {
		switch {
		case w == "-" || strings.HasPrefix(w, "<<"):
			return "", true
		case w == "-m":
			return "", false
		case strings.HasPrefix(w, "--"):
		case strings.HasPrefix(w, "-"):
			if strings.ContainsRune(code, rune(w[len(w)-1])) {
				return "", true
			}
		default:
			return strings.Trim(w, `"'`), false
		}
	}
	return "", false
}

// isProjectScript reports whether file is one of the project's. A command may
// have changed the folder first, so the end of the path decides.
func (a *Agent) isProjectScript(file string) bool {
	if file == "" || a.files == nil {
		return true // cannot be told
	}
	if rel, ok := a.inProject(file); ok {
		if _, err := os.Stat(filepath.Join(a.projectRoot(), rel)); err == nil {
			return true // also a file the project ignores
		}
	}
	name := "/" + strings.TrimLeft(filepath.ToSlash(filepath.Clean(file)), "./")
	for p := range a.files {
		if strings.HasSuffix("/"+p, name) {
			return true
		}
	}
	return false
}

// noticeUntrackedChanges compares the project with the state after the last
// known change. Files changed by a shell command or background job count as
// a change like an edit: the outcome and the configured verify then cover
// them. Ignored files and build or test caches do not count.
func (a *Agent) noticeUntrackedChanges() bool {
	if a.Tools == nil || a.noFingerprint {
		return false
	}
	files, now, ok := a.Tools.Survey()
	if !ok {
		// The project became unreadable or too large during the run.
		a.noFingerprint, a.changeUnknown = true, true
		a.verifiedAfterChange, a.evidence = false, nil
		return true
	}
	a.files = files
	if a.fingerprint == "" || now == a.fingerprint {
		if a.fingerprint == "" {
			a.fingerprint = now
		}
		return false
	}
	a.fingerprint = now
	a.markChanged()
	return true
}

// outputTypes are data files a program writes as its result, not source.
var outputTypes = map[string]bool{".json": true, ".jsonl": true, ".csv": true, ".tsv": true, ".txt": true, ".log": true,
	".md": true, ".xml": true, ".png": true, ".svg": true, ".pdf": true}

// onlyOutputChanged reports whether every change since before is a data file
// that was not there when the run began and that no edit tool wrote. Source,
// configuration, fixtures and removed files may be what the tests covered.
func (a *Agent) onlyOutputChanged(before map[string]string) bool {
	if a.startFiles == nil || before == nil || len(a.changedPaths) >= 50 { // the list of edits is cut at 50
		return false
	}
	for p, stamp := range a.files {
		if before[p] == stamp {
			continue
		}
		if _, existed := a.startFiles[p]; existed || !outputTypes[strings.ToLower(filepath.Ext(p))] ||
			slices.ContainsFunc(a.changedPaths, func(c string) bool { return filepath.ToSlash(filepath.Clean(c)) == p }) {
			return false
		}
	}
	for p := range before {
		if _, exists := a.files[p]; !exists {
			return false
		}
	}
	return true
}

// mayHaveChanged reports whether the configured verifier must run: files
// changed, or a command that may have changed them ran while changes could
// not be tracked.
func (a *Agent) mayHaveChanged() bool { return a.changedFiles || a.changeUnknown }

func (a *Agent) outcome() string {
	switch {
	case a.verifyFailed:
		return OutcomeFailedVerification
	case !a.mayHaveChanged():
		return OutcomeNoChanges
	case a.verifiedAfterChange && a.evidence != nil && a.evidence.Source != "configured":
		// In benchmark runs 21 of 25 results called verified on the model's
		// own checks were wrong: a passing public test proves only itself.
		return OutcomeChecked
	case a.verifiedAfterChange:
		return OutcomeVerified
	}
	return OutcomeUnverified
}

// outcomeDetail is the additive verification detail recorded beside the
// outcome in run_finished.
func (a *Agent) outcomeDetail() map[string]any {
	d := map[string]any{"change_tracking": TrackingKnown}
	if a.noFingerprint {
		d["change_tracking"] = TrackingUnknown
	}
	if a.evidence != nil {
		d["evidence"] = a.evidence
	}
	return d
}

// testDoubleRe finds a stand-in the model defines for code it did not write.
// It matches named doubles (FakeX, mockY), stand-ins named after an external
// role (a class or struct ending in Gateway, Client, Service and so on), and
// common mocking libraries.
var testDoubleRe = regexp.MustCompile(`(?i)\b(class|type|struct|def|func|function|const|let|var)\s+\w*(fake|mock|stub|dummy|spy)\w*` +
	`|(?m)^\s*(class\s+\w*|type\s+\w*)(gateway|client|service|repository|repo|api|server|store|provider|backend|processor)\b` +
	`|\bunittest\.mock\b|\bMagicMock\b|\bMock\(|\bmonkeypatch\b|\bjest\.(fn|mock)\b|\bsinon\.|\bgomock\b|\bmockito\b`)

// isTestPath reports whether path looks like a test file in common layouts.
func isTestPath(path string) bool {
	p := strings.ToLower(filepath.ToSlash(path))
	base := filepath.Base(p)
	return strings.HasSuffix(base, "_test.go") || strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py") ||
		strings.Contains(base, ".test.") || strings.Contains(base, ".spec.") || base == "conftest.py" ||
		strings.Contains(p, "/tests/") || strings.HasPrefix(p, "tests/") || strings.Contains(p, "/test/") || strings.HasPrefix(p, "test/")
}

// writesTestDouble reports whether a file change adds a fake, mock or stub to a
// test file. Checks that pass against such a stand-in can hide a change that
// misuses the real dependency (an invented parameter, say); benchmark runs
// showed exactly this false completion.
func writesTestDouble(c core.Call) bool {
	var args struct {
		Path      string `json:"path"`
		Content   string `json:"content"`
		NewText   string `json:"new_text"`
		PatchText string `json:"patchText"`
	}
	if json.Unmarshal([]byte(c.Function.Arguments), &args) != nil {
		return false
	}
	if args.PatchText != "" {
		file := ""
		for _, line := range strings.Split(args.PatchText, "\n") {
			for _, h := range []string{"*** Add File: ", "*** Update File: "} {
				if strings.HasPrefix(line, h) {
					file = strings.TrimSpace(strings.TrimPrefix(line, h))
				}
			}
			if strings.HasPrefix(line, "+") && isTestPath(file) && testDoubleRe.MatchString(line) {
				return true
			}
		}
		return false
	}
	return isTestPath(args.Path) && testDoubleRe.MatchString(args.Content+"\n"+args.NewText)
}

const testDoubleCheckPrompt = "[Automatic check, not a new request] Your checks in this run use a fake, mock or stub you wrote. A passing check against your own stand-in does not show the change works with the real code. Open the real definitions your change calls (functions, methods, constructors and their parameter names) and confirm every call matches them exactly; do not add parameters the real code does not accept. Run the project's existing tests too. Fix any mismatch, then finish."

const selectedTestsCheckPrompt = "[Automatic check, not a new request] The tests that passed since your last change were picked by name (-run, -k, ::, -t or similar). Run the full tests of every package or module you changed, without the name filter, and fix any failure, including existing tests your change broke. Then finish."

const buildOnlyCheckPrompt = "[Automatic check, not a new request] You changed files in this run, and only a build, lint or type check has passed since. That shows the code compiles, not that it does what was asked. Run the tests that cover your change, or if there are none, run the changed code on the case from the request, and fix any failure. If that is not possible, say why in one sentence. Then finish: your next reply is the final one, so state what you changed in a sentence or two and the check's result."

const completionCheckPrompt = "[Automatic check, not a new request] You changed files in this run but no test, build or other check has succeeded since your last change. Run the tests that cover your change now, or if there are none, run the changed code on the case from the request, and fix any failure. A build alone does not show it works. If no check applies, say why in one sentence. Then finish: your next reply is the final one, so state what you changed in a sentence or two and the check's result."

const uncountedCheckPrompt = "[Automatic check, not a new request] A check ran after your last change, but goh could not count it: the same command also changed files, or its exit status can hide a failure (a pipe, ; or ||). If its output shows that the tests covering your change ran on the final files and passed, do not run them again. Otherwise run them now as a command of their own, and fix any failure. Then finish: your next reply is the final one, so state what you changed in a sentence or two and the check's result."

const checkTag = "[Automatic check, not a new request]"

// documentsCheckPrompt asks for what a rerun of the project's tests cannot
// show. In 28 logged runs of a 27B model the check before finishing ran 21
// times and led to no change: the model ran the same passing tests again,
// while rules of the document it was given were broken. Asked for a script
// with a case per rule, it then spent up to 11 minutes writing and repairing
// one, so it is asked to read, and to run only what reading cannot settle.
const documentsCheckPrompt = " The request refers to %s. Passing checks show only what they cover, so compare your result with what is written there before you finish, by reading: for each rule, find the code or the entry that follows it. Mind values and fields that must be there, limits, which rule goes first, what counts as invalid input, and whether the entries of a file you wrote match their source. Read a file again only if you no longer have its text, and skip rules this run has already checked. Run something only for a rule that reading cannot settle: one short command for that one case. If the command itself is wrong, do not repair it; decide by reading. Fix only what contradicts the document's words, and leave what it does not settle as it is. Keep the comparison out of your reply."

// outputLimitRetries is how often a run goes on after a reply longer than the
// output limit; past it, the run ends as budget_exhausted.
const outputLimitRetries = 2

const outputLimitPrompt = "[Automatic note, not a new request] Your last reply was longer than the output limit, so it was cut off and discarded: none of it was run or saved. Continue the task with short replies. Do not work through the data in your reply: write a script that computes the result and run it. Write a long file in parts, over several calls."

// outputLimitKeptPrompt is outputLimitPrompt for a reply whose text was kept.
const outputLimitKeptPrompt = "[Automatic note, not a new request] Your last reply was longer than the output limit and was cut off. Its text above is kept; a tool call it was writing was not run. Go on from there with short replies: do not repeat that text, and write a long file in parts, over several calls."

// emptyReplyRetries is how many empty replies in a row a run survives.
const emptyReplyRetries = 2

const emptyReplyPrompt = "[Automatic note, not a new request] Your last reply had no visible text and no tool call; text in your thinking is not shown to anyone. If work remains, make the next tool call now. If the task is done, say in a sentence or two what you did."

const dataCheckPrompt = "[Automatic check, not a new request] These data files, changed in this run, cannot be read as their format, so whatever reads them next will fail. Fix the file, or the script that writes it and run it again. If one is broken on purpose, leave it and say so.\n"

// dataProblems lists, once per run, the changed data files that do not parse.
func (a *Agent) dataProblems() string {
	if a.dataChecked || a.depth > 0 || a.isPlan() || !a.mayHaveChanged() || a.Config.CompletionCheck != nil && !*a.Config.CompletionCheck {
		return ""
	}
	return strings.Join(a.Tools.DataProblems(a.runStart), "\n")
}

// finalCheck returns what to ask the model before the run ends, at most once
// per run: to check its changes, to compare them with the documents the
// request names, and to clean up what the request did not ask for. A named file that is missing or a protected file that changed
// is reason enough on its own; extra files are only mentioned when it is asked anyway.
func (a *Agent) finalCheck() (prompt, reason string) {
	if a.completionChecked || a.depth > 0 || a.isPlan() || !a.mayHaveChanged() || a.Config.CompletionCheck != nil && !*a.Config.CompletionCheck {
		return "", ""
	}
	if !a.Config.Experiment(core.ExperimentSubmissionEvidence) && a.needsCompletionCheck() {
		prompt, reason = a.completionCheck()
	}
	if docs := a.namedDocuments(); len(docs) > 0 && a.Config.Verify == nil && !a.Config.Experiment(core.ExperimentSubmissionEvidence) {
		compare := checkTag + fmt.Sprintf(documentsCheckPrompt, shortList(docs))
		if prompt == "" {
			prompt, reason = compare+" Then finish: a reply without a tool call is the final one, so state what you changed and checked in a sentence or two.", "the request names documents to compare with"
		} else {
			prompt, reason = compare+strings.TrimPrefix(prompt, checkTag), reason+"; the request names documents to compare with"
		}
	}
	notes, extra := a.fileNotes()
	why := "files the request protects were changed"
	if missing := a.missingFiles(); len(missing) > 0 {
		notes += "\nThe request names files that do not exist: " + shortList(missing) + ". Write the ones it asks for."
		why = "files the request names do not exist"
	}
	switch {
	case prompt != "":
		return prompt + notes + extra, reason
	case notes != "":
		return checkTag + notes + extra + "\nThen finish: your next reply is the final one.", why
	}
	return "", ""
}

// needsCompletionCheck reports whether to remind the model, once per run, to
// check its changes before finishing. Completion gated on evidence improves
// solve rates (ECLoop, arXiv:2607.28815), and weaker models often submit
// without running any test (DeepSWE, arXiv:2607.07946). A configured verify
// command already enforces checking, so the reminder is skipped then.
func (a *Agent) needsCompletionCheck() bool {
	if a.completionChecked || a.depth > 0 || a.isPlan() || a.Config.Verify != nil {
		return false
	}
	if a.Config.CompletionCheck != nil && !*a.Config.CompletionCheck {
		return false
	}
	return a.changedFiles && (!a.verifiedAfterChange || a.wroteTestDouble || a.onlySelectedTests())
}

// onlySelectedTests reports whether the passing tests since the last change
// ran only tests picked by name. In the real-project benchmark every miss
// was a fix the model's own passing checks called done, including one that
// broke an existing test in the same package; a name-filtered run cannot
// see such breakage.
func (a *Agent) onlySelectedTests() bool {
	return a.verifiedAfterChange && a.narrowTestPassed && !a.fullTestPassed
}

var (
	// testCommandRe finds a test runner invocation in a shell command.
	testCommandRe = regexp.MustCompile(`(^|[\s;&|(/])(go\s+test|pytest|py\.test|python3?(\s+-[bBdEIOqsSuvx]+)*\s+-m\s+(pytest|unittest)|jest|vitest|mocha|cargo\s+(nextest\s+run|test)|npm\s+(run\s+)?test|yarn\s+test|pnpm\s+(run\s+)?test|rspec|phpunit|dotnet\s+test|mvn\s+(test|verify|package)|gradlew?\s+(test|check|build)|make\s+(test|check)|ctest)\b`)
	// selectedTestRe finds options that run only tests picked by name.
	selectedTestRe = regexp.MustCompile(`(\s-run[=\s]|\s-k\s|\s-k=|::|\s-t\s|--testNamePattern|--grep\s|\s--filter[=\s]|\s-Dtest=|--tests\s)`)
	// skipsTestsRe finds a build told to leave its tests out.
	skipsTestsRe = regexp.MustCompile(`\s(-DskipTests|-Dmaven\.test\.skip|-x\s+test)\b`)
	// cargoNamedRe is cargo test given a test name before any option.
	cargoNamedRe = regexp.MustCompile(`cargo\s+test\s+[^-\s]`)
)

// testScope classifies a shell command: "selected" when it runs tests picked
// by name, "full" when it runs a test suite, "" when it runs no tests. Only
// the programs the command executes count (see programs), so text that
// merely mentions a test command is not a test run.
func testScope(command string) string {
	scope := ""
	for _, seg := range programs(command) {
		if !startsWith(testCommandRe, seg) || skipsTestsRe.MatchString(seg) {
			continue
		}
		if selectedTestRe.MatchString(" "+seg) || cargoNamedRe.MatchString(seg) {
			if scope == "" {
				scope = "selected"
			}
			continue
		}
		scope = "full"
	}
	return scope
}

// startsWith reports whether re matches seg at its start; the program is
// matched by its base name, so ./gradlew and node_modules/.bin/jest count.
func startsWith(re *regexp.Regexp, seg string) bool {
	program, rest, _ := strings.Cut(seg, " ")
	if i := strings.LastIndex(program, "/"); i >= 0 {
		program = program[i+1:]
	}
	seg = strings.TrimSpace(program + " " + rest)
	loc := re.FindStringIndex(seg)
	return loc != nil && loc[0] == 0
}

// nonPrograms only print, change directory or set state: their arguments
// are text, never a check.
var nonPrograms = map[string]bool{"echo": true, "printf": true, "cd": true, "pushd": true, "popd": true, "true": true, ":": true,
	"export": true, "set": true, "unset": true, "sleep": true, "pwd": true, "ls": true, "cat": true, "tee": true, "head": true, "tail": true}

// wrappers run the rest of their words as the program.
var wrappers = map[string]int{"timeout": 1, "time": 0, "nice": 0, "env": 0, "npx": 0, "xvfb-run": 0, "command": 0, "exec": 0}

// programs returns each simple command of a shell command line as the
// program it runs with its arguments, after environment assignments and
// wrappers (timeout 60, npx, uv run, poetry run…), skipping commands that
// only print or move around. An unparseable command yields nothing, so it
// is never counted as a check.
func programs(command string) []string {
	var out []string
	if stripped, ok := stripHeredocs(command); ok {
		command = stripped // a here-document body is input, not commands
	}
	for _, words := range splitShell(strings.TrimSpace(command)) {
		for {
			for len(words) > 0 && strings.Contains(words[0], "=") && !strings.HasPrefix(words[0], "=") && !strings.HasPrefix(words[0], "-") {
				words = words[1:] // FOO=1 cmd
			}
			if len(words) == 0 {
				break
			}
			if skip, ok := wrappers[words[0]]; ok {
				words = words[1:]
				for len(words) > 0 && strings.HasPrefix(words[0], "-") {
					words = words[1:] // wrapper options (timeout -s KILL)
				}
				if skip > 0 && len(words) > 0 {
					words = words[skip:]
				}
				continue
			}
			if len(words) >= 2 && (words[0] == "uv" || words[0] == "poetry" || words[0] == "pipenv" || words[0] == "pdm" || words[0] == "hatch") && words[1] == "run" {
				words = words[2:]
				continue
			}
			if len(words) >= 2 && words[0] == "bundle" && words[1] == "exec" {
				words = words[2:]
				continue
			}
			break
		}
		if len(words) == 0 || nonPrograms[words[0]] {
			continue
		}
		out = append(out, strings.Join(words, " "))
	}
	return out
}

// zeroTestsRe finds a test runner's report that it ran no tests.
var zeroTestsRe = regexp.MustCompile(`(?m)(^Ran 0 tests\b|\bno tests ran\b|\bcollected 0 items\b|^No tests found|\brunning 0 tests\b|\[no tests to run\]|\[no test files\])`)

// goPassedRe is a Go package that ran tests and passed, timed or "(cached)":
// a cached pass is the recorded result of these exact sources and tests.
var goPassedRe = regexp.MustCompile(`(?m)^ok\s+\S+\s+([\d.]+s|\(cached\))(\s|$)`)

// ranNoTests reports whether a test command's output says it executed no
// tests: such a run passes without checking anything. Go output counts as
// a run when any package passed with tests (not "[no tests to run]").
func ranNoTests(output string) bool {
	if !zeroTestsRe.MatchString(output) {
		return false
	}
	if goPassedRe.MatchString(output) {
		for _, line := range strings.Split(output, "\n") {
			if goPassedRe.MatchString(line) && !strings.Contains(line, "[no tests to run]") {
				return false // some package really ran tests
			}
		}
	}
	return true
}

// completionCheck returns the reminder to send and the reason recorded with it.
func (a *Agent) completionCheck() (prompt, reason string) {
	if a.verifiedAfterChange && a.wroteTestDouble {
		return testDoubleCheckPrompt, "checks used a test double written in this run"
	}
	if a.onlySelectedTests() {
		return selectedTestsCheckPrompt, "only tests selected by name passed after the last change"
	}
	if a.evidence != nil && a.evidence.Kind == "build" {
		return buildOnlyCheckPrompt, "only a build, lint or type check passed after the last change"
	}
	if a.uncounted {
		return uncountedCheckPrompt, "the last check does not show that it passed"
	}
	return completionCheckPrompt, "files changed without a passing check"
}

var (
	// buildCheckRe finds a build, compile, lint or type check.
	buildCheckRe = regexp.MustCompile(`(^|[\s;&|(/])(go\s+(build|vet)|gofmt\s+-l|staticcheck|golangci-lint|cargo\s+(build|check|clippy)|tsc|eslint|mypy|pyright|ruff(\s+check)?|flake8|pylint|python3?\s+-m\s+(py_compile|compileall|mypy|ruff|flake8)|javac|gcc|g\+\+|clang|cc|make|cmake\s+--build|ninja|npm\s+run\s+(build|lint|typecheck|check)|yarn\s+(build|lint|tsc)|pnpm\s+(run\s+)?(build|lint|typecheck)|dotnet\s+build|mvn\s+(compile|verify|package)|gradlew?\s+(build|check|assemble)|swift\s+build|zig\s+build)\b`)
	// assertCheckRe finds an explicit assertion about files or output.
	assertCheckRe = regexp.MustCompile(`^(test|\[|\[\[|diff|cmp)$`)
	// runCheckRe finds a command that runs the program or a script.
	runCheckRe = regexp.MustCompile(`(^|[\s;&|(/])(go\s+run|cargo\s+run|deno\s+run|bun\s+run|npm\s+(start|run\s+\S+)|swift\s+run|dotnet\s+run)\b`)
)

// checkKind classifies a successful shell command as verification evidence:
// "test" (a test runner), "build" (build, lint or type check), "assert"
// (test, [, diff, cmp, grep -q) or "run" (running the program or a script).
// It returns "" for commands that only inspect the project (pwd, ls, cat,
// git status, echo), which prove nothing about a change.
func checkKind(command string) string {
	segs := programs(command)
	if testScope(command) != "" {
		return "test"
	}
	for _, seg := range segs {
		if startsWith(buildCheckRe, seg) {
			return "build"
		}
	}
	for _, seg := range segs {
		if startsWith(runCheckRe, seg) {
			return "run"
		}
	}
	for _, seg := range segs {
		words := strings.Fields(seg)
		name, args := words[0], words[1:]
		switch {
		case assertCheckRe.MatchString(name):
			return "assert"
		case name == "grep" || name == "rg":
			for _, a := range args {
				if a == "-q" || a == "--quiet" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "q")) {
					return "assert"
				}
			}
		case name == "python" || name == "python3" || name == "node" || name == "ruby" || name == "perl" || name == "php" || name == "bash" || name == "sh" || name == "zsh":
			if len(args) > 0 && args[0] != "--version" && args[0] != "-v" && args[0] != "-V" {
				return "run"
			}
		case strings.HasPrefix(name, "./") || (strings.Contains(name, "/") && !strings.HasPrefix(name, "/")):
			return "run" // a project script or binary
		}
	}
	return ""
}
