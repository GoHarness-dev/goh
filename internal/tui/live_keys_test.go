package tui

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/GoHarness-dev/goh/internal/core"
	"github.com/charmbracelet/x/ansi"
)

func pressKey(m *model, code rune, mod tea.KeyMod) tea.Cmd {
	_, cmd := m.Update(tea.KeyPressMsg{Code: code, Mod: mod})
	return cmd
}

func activeModel(t *testing.T) *model {
	m := fuzzModel(t)
	m.active, m.status, m.cancel = true, "running", func() {}
	m.act.track(core.Event{Type: "run_started"})
	return m
}

// Every event the runtime can emit is either shown or listed here with the
// reason it is not, so a new one cannot be dropped without a decision.
func TestEveryRuntimeEventIsHandled(t *testing.T) {
	quiet := map[string]string{
		"tool_requested": "tool_started shows the call", "permission_requested": "the approval panel shows it",
		"permission_resolved": "the answer was the user's own", "question_requested": "the question panel shows it",
		"question_resolved": "the answer was the user's own", "model_route": "journal record; failover has its own line",
		"tools_changed": "internal", "run_phases": "timing data", "submission_evidence": "internal",
		"snapshot_recorded": "listed by /changes", "snapshot_captured": "listed by /changes", "project_snapshot": "listed by /snapshots",
	}
	handled := ""
	for _, name := range []string{"tui.go", "activity.go"} {
		b, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		handled += string(b)
	}
	files, _ := filepath.Glob("../runtime/*.go")
	emitted := regexp.MustCompile(`\.event\("([a-z_]+)"`)
	seen := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		b, _ := os.ReadFile(file)
		for _, match := range emitted.FindAllStringSubmatch(string(b), -1) {
			seen++
			if quiet[match[1]] == "" && !strings.Contains(handled, `"`+match[1]+`"`) {
				t.Errorf("%s emits %q, which the terminal ignores", filepath.Base(file), match[1])
			}
		}
	}
	if seen < 30 {
		t.Fatalf("found only %d events: the pattern no longer matches the runtime", seen)
	}
}

// Every command in the palette does something of its own: none is sent to
// the model as a prompt, except /compact, which the runtime carries out.
func TestEveryPaletteCommandHasAHandler(t *testing.T) {
	for _, entry := range paletteEntries {
		m := fuzzModel(t)
		m.input, m.inputCursor = entry.command, len(entry.command)
		before := ansi.Strip(m.View().Content)
		cmd := pressKey(m, tea.KeyEnter, 0)
		if m.active != (entry.command == "/compact") {
			t.Errorf("%s: sent to the model = %v", entry.command, m.active)
		}
		if m.active {
			<-m.runDone
			continue
		}
		if cmd == nil && ansi.Strip(m.View().Content) == strings.Replace(before, entry.command, "", 1) {
			t.Errorf("%s: nothing happened", entry.command)
		}
	}
}

func TestViewCommandsAndKeysWorkDuringARun(t *testing.T) {
	m := activeModel(t)
	for _, entry := range liveEntries {
		if entry.command == "/steer" {
			continue // TestSteer covers it
		}
		m.input = entry.command
		if entry.command == "/find" {
			m.input += " hello"
		}
		m.inputCursor = len(m.input)
		pressKey(m, tea.KeyEnter, 0)
		if m.input != "" || strings.Contains(m.status, "finished") {
			t.Errorf("%s did not run: input %q status %q", entry.command, m.input, m.status)
		}
		if m.find != nil {
			pressKey(m, tea.KeyEscape, 0)
			if !m.active || m.cancelling || m.status != "running" {
				t.Fatal("Esc must end the search, not the run")
			}
		}
	}
	hidden := m.hideSidebar
	pressKey(m, 'b', tea.ModCtrl)
	if m.hideSidebar == hidden {
		t.Error("Ctrl+B ignored during a run")
	}
	pressKey(m, 'p', tea.ModCtrl)
	if m.palette || !strings.Contains(m.status, "when this run has finished") {
		t.Errorf("Ctrl+P during a run must say why it waits: %q", m.status)
	}
	typeText(m, "/st")
	pressKey(m, tea.KeyTab, 0)
	if m.input != "/steer" {
		t.Errorf("Tab completed %q", m.input)
	}
}

// A prompt that opens while the user is typing must not read the next
// letter as its answer.
func TestTypingIsNotAnApproval(t *testing.T) {
	m := activeModel(t)
	typeText(m, "tr")
	response := make(chan core.Decision, 1)
	m.Update(permissionMsg{request: core.Permission{Tool: "shell", Preview: "Command: rm x"}, response: response})
	m.View()
	typeText(m, "y again")
	if len(response) != 0 || m.input != "try again" {
		t.Fatalf("typed text answered the approval: %d answers, draft %q", len(response), m.input)
	}
	m.typedAt = time.Now().Add(-typingPause)
	typeText(m, "y")
	if len(response) != 1 || !(<-response).Allow {
		t.Fatal("y after a pause must allow")
	}

	typeText(m, "o")
	answers := make(chan questionResponse, 1)
	m.Update(questionMsg{request: core.QuestionRequest{Questions: []core.Question{{Question: "Q?", Options: []core.QuestionOption{{Label: "A"}}}}}, response: answers})
	m.View()
	pressKey(m, tea.KeyEnter, 0)
	if len(answers) != 0 {
		t.Fatal("Enter for the draft answered the question")
	}
}

func TestPromptIsWithdrawnWhenNobodyWaits(t *testing.T) {
	m := activeModel(t)
	response := make(chan core.Decision, 1)
	m.Update(permissionMsg{request: core.Permission{Tool: "child:shell"}, response: response})
	typeText(m, "r")
	typeText(m, "too risky")
	go m.withdraw(response)
	m.Update(<-m.events)
	if m.pending != nil || m.denying || m.denyReason != "" {
		t.Fatal("a prompt whose run timed out stayed on screen")
	}
	// Another prompt's withdrawal leaves the current one alone.
	m.Update(permissionMsg{request: core.Permission{Tool: "shell"}, response: make(chan core.Decision, 1)})
	m.Update(promptWithdrawnMsg{response})
	if m.pending == nil {
		t.Fatal("the wrong prompt was withdrawn")
	}
}

func TestSteerWithoutARunKeepsTheWords(t *testing.T) {
	m := fuzzModel(t)
	typeText(m, "/steer use make")
	pressKey(m, tea.KeyEnter, 0)
	if m.active || m.input != "use make" {
		t.Fatalf("active %v input %q", m.active, m.input)
	}
}

func TestPasteIntoDenyReasonAndFind(t *testing.T) {
	m := activeModel(t)
	m.Update(permissionMsg{request: core.Permission{Tool: "shell"}, response: make(chan core.Decision, 1)})
	typeText(m, "r")
	m.Update(tea.PasteMsg{Content: "use\nmake"})
	if m.denyReason != "use make" {
		t.Fatalf("pasted reason %q", m.denyReason)
	}
	m = fuzzModel(t)
	m.startFind("hello")
	m.Update(tea.PasteMsg{Content: "stray"})
	if m.input != "" {
		t.Fatal("a paste during /find went into the hidden draft")
	}
}

func TestCancelAndExitAreAcknowledged(t *testing.T) {
	m := activeModel(t)
	pressKey(m, tea.KeyEscape, 0)
	if !strings.Contains(m.statusLine(), "Cancelling") {
		t.Fatalf("no sign of the cancel: %q", m.statusLine())
	}
	m.Update(core.Event{Type: "error", Data: map[string]any{"message": "context canceled"}})
	m.Update(doneMsg{status: "cancelled", err: context.Canceled})
	if strings.Contains(m.log, "context canceled") {
		t.Fatal("the user's own cancel was reported as an error")
	}
	if m.cancelling {
		t.Fatal("still cancelling after the run ended")
	}
	m = activeModel(t)
	pressKey(m, 'd', tea.ModCtrl)
	if !strings.Contains(m.statusLine(), "then exiting") {
		t.Fatalf("%q", m.statusLine())
	}
	if _, cmd := m.Update(doneMsg{status: "cancelled"}); !isQuit(cmd) {
		t.Fatal("Ctrl+D during a run must exit once it has ended")
	}
}

func TestBlockedCommandKeepsTheConversation(t *testing.T) {
	m := fuzzModel(t)
	m.blocked = "Provider rejected the API key."
	typeText(m, "/compact")
	pressKey(m, tea.KeyEnter, 0)
	if !strings.Contains(m.log, "You: hello") || !strings.Contains(m.log, "can't run yet") || m.input != "" {
		t.Fatalf("log %q input %q", m.log, m.input)
	}
}

func TestCompactLayoutSaysWhatMatters(t *testing.T) {
	m := fuzzModel(t)
	m.width, m.height = 50, 14
	pressKey(m, 'c', tea.ModCtrl)
	if !strings.Contains(m.View().Content, "Press Ctrl+C again to exit") {
		t.Fatal("small terminals exit on the second Ctrl+C without having said so")
	}
}

func TestMotionChangesColorsOnly(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	m := activeModel(t)
	m.width, m.height = 120, 30
	m.todos = []core.Todo{{Content: "step", Status: "in_progress"}}
	frames := map[string]bool{}
	for m.spinFrame = 0; m.spinFrame < 60; m.spinFrame++ {
		row := shimmer("Running go test ./... 界", 40, blue, "", m.spinFrame)
		if got := ansi.Strip(row); got != ansi.Strip(cell("Running go test ./... 界", 40, blue, "")) {
			t.Fatalf("frame %d changed the text: %q", m.spinFrame, got)
		}
		frames[row] = true
	}
	if len(frames) < 10 {
		t.Fatalf("only %d distinct frames", len(frames))
	}
	t.Setenv("NO_COLOR", "1")
	if strings.Contains(shimmer("x", 4, blue, "", 3), "\x1b") {
		t.Fatal("NO_COLOR must turn the band off")
	}
}

func TestRetryCountsDown(t *testing.T) {
	m := activeModel(t)
	m.Update(core.Event{Type: "provider_retry", Data: core.RetryNotice{Attempt: 2, Max: 3, DelayMS: 28_000, Reason: "provider HTTP 429"}})
	m.retrySince = time.Now().Add(-8 * time.Second)
	if got := m.statusLine(); !strings.Contains(got, "waiting 20s") {
		t.Fatalf("%q", got)
	}
}

func TestParallelToolsStayRunning(t *testing.T) {
	var a activity
	started := func() { a.track(core.Event{Type: "tool_started", Data: map[string]any{"name": "read_file"}}) }
	a.track(core.Event{Type: "run_started"})
	started()
	started()
	if got := a.label(""); got != "Running 2 tools" {
		t.Fatalf("%q", got)
	}
	a.track(core.Event{Type: "tool_finished"})
	if got := a.label(""); !strings.HasPrefix(got, "Running read_file") {
		t.Fatalf("%q", got)
	}
}

func TestProgressScreenMoves(t *testing.T) {
	p := &progressScreen{title: "Loading models", width: 80, height: 24, cancel: func() {}, run: func() error { return context.Canceled }}
	first := p.View().Content
	p.Update(progressTick{})
	if p.View().Content == first {
		t.Fatal("the loading screen does not move")
	}
}
