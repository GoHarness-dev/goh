package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/GoHarness-dev/goh/internal/core"
	"github.com/GoHarness-dev/goh/internal/provider"
	"github.com/GoHarness-dev/goh/internal/session"
)

func readGroups(a *Agent, n, size int) {
	for i := 0; i < n; i++ {
		call := core.Call{ID: ID(), Type: "function"}
		call.Function.Name = "read_file"
		call.Function.Arguments = `{"path":"x"}`
		a.History = append(a.History, core.Message{Role: "assistant", ToolCalls: []core.Call{call}}, core.Message{Role: "tool", ToolCallID: call.ID, Content: strings.Repeat("a", size)})
	}
}

func TestMaskingCompactsWithoutSummaryModel(t *testing.T) {
	a := contextAgent(t)
	a.History = append(a.History, core.Message{Role: "user", Content: "active task: fix the parser"})
	readGroups(a, 6, 6000)
	old := append([]core.Message(nil), a.History...)
	m := &summaryModel{summary: "unused"}
	a.Provider = m
	if e := a.compact(context.Background(), nil); e != nil {
		t.Fatal(e)
	}
	if m.seen != nil {
		t.Fatal("summary model called although masking was enough")
	}
	if len(a.History) != len(old) || a.History[1].Content != "active task: fix the parser" {
		t.Fatal("masking must keep every message and the active request")
	}
	masked := 0
	for i, msg := range a.History {
		if strings.HasPrefix(msg.Content, maskPrefix) {
			masked++
			if !strings.Contains(msg.Content, `"tool":"read_file"`) || msg.ToolCallID != old[i].ToolCallID {
				t.Fatal("placeholder lost tool identity", msg)
			}
		}
	}
	// The two most recent groups stay verbatim.
	for i := len(old) - 4; i < len(old); i++ {
		if a.History[i].Content != old[i].Content {
			t.Fatal("recent group was masked")
		}
	}
	if masked != 4 {
		t.Fatalf("masked %d results, want 4", masked)
	}
	rec := a.Store.Records()[len(a.Store.Records())-1]
	if rec.Type != "context_compacted" || !strings.Contains(string(rec.Data), `"method":"observation_masking"`) {
		t.Fatal("masking not journaled", string(rec.Data))
	}

	// The masked view must survive resume through the normal journal path.
	id, dir := a.Store.ID, a.Config.SessionDir
	a.Store.Close()
	reopened, err := session.Open(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	resumed, err := New(a.Config, reopened)
	if err != nil {
		t.Fatal(err)
	}
	if len(resumed.History) != len(a.History) || !strings.HasPrefix(resumed.History[3].Content, maskPrefix) {
		t.Fatal("resume did not restore the masked view")
	}
}

func TestMaskingFallsBackToSummaryOfMaskedView(t *testing.T) {
	a := contextAgent(t)
	// Large assistant text cannot be masked, so a summary is still required;
	// not even one of the results fits beside it.
	a.History = append(a.History, core.Message{Role: "user", Content: "older"}, core.Message{Role: "assistant", Content: strings.Repeat("x", 19000)})
	readGroups(a, 2, 20000)
	a.History = append(a.History, core.Message{Role: "user", Content: "active"})
	readGroups(a, 2, 600)
	m := &summaryModel{summary: "Earlier work summarized."}
	a.Provider = m
	if e := a.compact(context.Background(), nil); e != nil {
		t.Fatal(e)
	}
	if m.seen == nil {
		t.Fatal("expected a summary call")
	}
	if strings.Contains(m.seen[1].Content, strings.Repeat("a", 20000)) || !strings.Contains(m.seen[1].Content, "masked") {
		t.Fatal("summarizer should receive the masked view")
	}
}

// The model that writes the summary needs the results themselves: from
// receipts it can only report that something was read.
func TestSummaryReadsOriginalResults(t *testing.T) {
	setup := func() *Agent {
		a := contextAgent(t)
		// Text the model wrote cannot be masked, so a summary is required.
		a.History = append(a.History, core.Message{Role: "user", Content: "older"}, core.Message{Role: "assistant", Content: strings.Repeat("x", 22000)})
		readGroups(a, 1, 3000)
		a.History = append(a.History, core.Message{Role: "user", Content: "active"})
		readGroups(a, 2, 3000)
		return a
	}
	a := setup()
	m := &summaryModel{summary: "Earlier work summarized."}
	a.Provider = m
	if e := a.compact(context.Background(), nil); e != nil {
		t.Fatal(e)
	}
	if m.seen == nil || !strings.Contains(m.seen[1].Content, strings.Repeat("a", 3000)) {
		t.Fatal("the summary request has no original result")
	}

	// A provider that refuses the longer request gets the masked one.
	a = setup()
	var sizes []int
	a.Provider = modelFunc(func(_ context.Context, h []core.Message, _ []core.Tool, _ func(string)) (core.Reply, error) {
		if sizes = append(sizes, len(h[1].Content)); len(sizes) == 1 {
			return core.Reply{}, &provider.HTTPError{Status: 413}
		}
		return core.Reply{Message: core.Message{Role: "assistant", Content: "Earlier work summarized."}, Finish: "stop"}, nil
	})
	if e := a.compact(context.Background(), nil); e != nil || len(sizes) != 2 || sizes[1] >= sizes[0] {
		t.Fatal(e, sizes)
	}
}

// When the results do not all fit, the request takes those that do, the newest
// first, and gives up the middle of long commands before it gives up results.
func TestSummaryUsesItsRoomForOriginalResults(t *testing.T) {
	add := func(a *Agent, tool, args, result string) string {
		call := core.Call{ID: ID(), Type: "function"}
		call.Function.Name, call.Function.Arguments = tool, args
		for _, m := range []core.Message{{Role: "assistant", ToolCalls: []core.Call{call}}, {Role: "tool", ToolCallID: call.ID, Content: result}} {
			if e := a.commit(m); e != nil {
				t.Fatal(e)
			}
		}
		return call.ID
	}
	request := func(a *Agent) string {
		t.Helper()
		a.History = append(a.History, core.Message{Role: "user", Content: "active"})
		readGroups(a, 2, 3000)
		m := &summaryModel{summary: "Earlier work summarized."}
		a.Provider = m
		if e := a.compact(context.Background(), nil); e != nil {
			t.Fatal(e)
		}
		if m.seen == nil {
			t.Fatal("expected a summary request")
		}
		return m.seen[1].Content
	}
	file := func(name string) string { return `{"path":"` + name + `"}` }
	text := func(n int) core.Message { return core.Message{Role: "assistant", Content: strings.Repeat("x", n)} }

	t.Run("newest first", func(t *testing.T) {
		a := contextAgent(t)
		a.History = append(a.History, text(19000))
		for _, c := range []string{"1", "2", "3"} {
			add(a, "read_file", file(c), strings.Repeat(c, 9000))
		}
		got := request(a)
		if !strings.Contains(got, strings.Repeat("3", 9000)) || strings.Contains(got, strings.Repeat("2", 9000)) || !strings.Contains(got, "masked") {
			t.Fatal("want the newest result and receipts for the others")
		}
	})
	t.Run("long commands", func(t *testing.T) {
		a := contextAgent(t)
		command := `{"command":"tee a.py ` + strings.Repeat("y", 24000) + ` last line"}`
		add(a, "read_file", file("1"), strings.Repeat("1", 9000))
		add(a, "shell", command, strings.Repeat("2", 9000))
		calls := a.History[len(a.History)-2].ToolCalls
		got := request(a)
		if !strings.Contains(got, strings.Repeat("1", 9000)) || !strings.Contains(got, strings.Repeat("2", 9000)) {
			t.Fatal("results left out although a long command could make room")
		}
		if !strings.Contains(got, "tee a.py") || !strings.Contains(got, "last line") || !strings.Contains(got, "bytes left out") {
			t.Fatal("want both ends of the command and a note")
		}
		if calls[0].Function.Arguments != command {
			t.Fatal("the history itself was changed")
		}
	})
	t.Run("refused", func(t *testing.T) {
		a := contextAgent(t)
		add(a, "shell", `{"command":"tee a.py `+strings.Repeat("y", 24000)+`"}`, strings.Repeat("1", 9000))
		add(a, "read_file", file("2"), strings.Repeat("2", 9000))
		a.History = append(a.History, core.Message{Role: "user", Content: "active"})
		readGroups(a, 2, 3000)
		var sizes []int
		a.Provider = modelFunc(func(_ context.Context, h []core.Message, _ []core.Tool, _ func(string)) (core.Reply, error) {
			if sizes = append(sizes, len(h[1].Content)); len(sizes) == 1 {
				return core.Reply{}, &provider.HTTPError{Status: 413}
			}
			return core.Reply{Message: core.Message{Role: "assistant", Content: "Earlier work summarized."}, Finish: "stop"}, nil
		})
		if e := a.compact(context.Background(), nil); e != nil || len(sizes) != 2 || sizes[1] >= sizes[0] {
			t.Fatal(e, sizes)
		}
	})
	t.Run("masked earlier", func(t *testing.T) {
		a := contextAgent(t)
		a.History = append(a.History, text(24000))
		for _, c := range []string{"1", "2"} {
			add(a, "read_file", file(c), strings.Repeat(c, 3000))
		}
		a.Config.FileRules = []core.ShellRule{{Match: "2", Action: "deny"}}
		a.History, _ = maskObservations(a.History, len(a.History))
		add(a, "read_file", file("3"), strings.Repeat("3", 3000))
		got := request(a)
		if !strings.Contains(got, strings.Repeat("1", 3000)) || !strings.Contains(got, strings.Repeat("3", 3000)) {
			t.Fatal("a result masked earlier was not restored from the journal")
		}
		if strings.Contains(got, strings.Repeat("2", 3000)) {
			t.Fatal("restored a file that is denied now")
		}
	})
}

func TestManualCompactionDoesNotMask(t *testing.T) {
	a := contextAgent(t)
	a.History = append(a.History, core.Message{Role: "user", Content: "task"})
	readGroups(a, 6, 6000)
	m := &summaryModel{summary: "Manual summary."}
	a.Provider = m
	if e := a.compactWithMode(context.Background(), nil, true); e != nil {
		t.Fatal(e)
	}
	if m.seen == nil || !strings.Contains(a.History[1].Content, "Manual summary.") {
		t.Fatal("manual /compact must summarize")
	}
}

// TestMaskingMeasurement logs estimator sizes for the fixture. It measures
// context bytes and model calls only, not answer quality or solve rate.
func TestMaskingMeasurement(t *testing.T) {
	for _, mask := range []bool{true, false} {
		a := contextAgent(t)
		a.Config.CompactionMasking = &mask
		a.History = append(a.History, core.Message{Role: "user", Content: "active task"})
		readGroups(a, 6, 6000)
		m := &summaryModel{summary: "Summary of earlier reads."}
		a.Provider = m
		before := estimate(a.modelHistory(), nil)
		if e := a.compact(context.Background(), nil); e != nil {
			t.Fatal(e)
		}
		sent := 0
		if m.seen != nil {
			sent = estimate(m.seen, nil)
		}
		t.Logf("masking=%v before=%d after=%d summarizer_calls=%d summarizer_input=%d", mask, before, estimate(a.modelHistory(), nil), map[bool]int{true: 1, false: 0}[m.seen != nil], sent)
	}
}

// Masking alone would clear the same files again and again: a model that went
// back to what was cleared gets a summary of what it has read.
func TestRepeatedReadsOfMaskedResultsGetASummary(t *testing.T) {
	read := func(a *Agent, tool, args string) {
		call := core.Call{ID: ID(), Type: "function"}
		call.Function.Name, call.Function.Arguments = tool, args
		a.History = append(a.History, core.Message{Role: "assistant", ToolCalls: []core.Call{call}},
			core.Message{Role: "tool", ToolCallID: call.ID, Content: strings.Repeat("a", 5000)})
	}
	file := func(name string) string { return `{"path":"` + name + `"}` }
	shell := func(command string) string { return `{"command":"` + command + `"}` }
	good := core.Reply{Message: core.Message{Role: "assistant", Content: "The parser reads rows in order."}, Finish: "stop"}
	for name, tc := range map[string]struct {
		later   [][2]string // calls after the first masking
		left    int         // requests left
		reply   core.Reply
		err     error
		asked   int
		summary bool
	}{
		"same file":         {[][2]string{{"read_file", file("a.go")}, {"read_file", file("./a.go")}}, 50, good, nil, 1, true},
		"through the shell": {[][2]string{{"shell", shell("cd . && sed -n '1,9p' a.go")}, {"shell", shell("cat b.go | head")}}, 50, good, nil, 1, true},
		"one look back":     {[][2]string{{"read_file", file("a.go")}, {"read_file", file("new.go")}}, 50, good, nil, 0, false},
		"other files":       {[][2]string{{"read_file", file("new.go")}, {"shell", shell("python3 a.go; python3 b.go")}}, 50, good, nil, 0, false},
		"changed since": {[][2]string{{"edit_file", `{"path":"a.go","old_text":"x","new_text":"y"}`}, {"read_file", file("a.go")},
			{"read_file", file("a.go")}}, 50, good, nil, 0, false},
		"few requests left": {[][2]string{{"read_file", file("a.go")}, {"read_file", file("a.go")}}, 2, good, nil, 0, false},
		"summary fails":     {[][2]string{{"read_file", file("a.go")}, {"read_file", file("a.go")}}, 50, core.Reply{}, &provider.HTTPError{Status: 400}, 1, false},
		"no summary":        {[][2]string{{"read_file", file("a.go")}, {"read_file", file("a.go")}}, 50, core.Reply{Finish: "stop"}, nil, 1, false},
	} {
		t.Run(name, func(t *testing.T) {
			a := contextAgent(t)
			a.Config.MaxTurns = tc.left
			a.History = append(a.History, core.Message{Role: "user", Content: "fix the parser"})
			asked := 0
			a.Provider = modelFunc(func(context.Context, []core.Message, []core.Tool, func(string)) (core.Reply, error) {
				asked++
				return tc.reply, tc.err
			})
			// Read twice before anything was cleared: no reason for a summary.
			for _, f := range []string{"a.go", "a.go", "b.go", "c.go", "d.go", "e.go"} {
				read(a, "read_file", file(f))
			}
			if e := a.compact(context.Background(), nil); e != nil || asked != 0 {
				t.Fatal(e, asked)
			}
			for _, c := range tc.later {
				read(a, c[0], c[1])
			}
			for _, f := range []string{"f.go", "g.go"} {
				read(a, "read_file", file(f))
			}
			if e := a.compact(context.Background(), nil); e != nil {
				t.Fatal(e)
			}
			if got := strings.Contains(a.History[1].Content, "The parser reads rows in order."); asked != tc.asked || got != tc.summary {
				t.Fatalf("asked %d times, summary %v", asked, got)
			}
			if !tc.summary && !strings.HasPrefix(a.History[3].Content, maskPrefix) {
				t.Fatal("the history was not masked")
			}
		})
	}
}
