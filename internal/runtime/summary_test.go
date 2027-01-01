package runtime

import (
	"context"
	"strings"
	"testing"

	"github.com/GoHarness-dev/goh/internal/core"
)

// longSession fills a's history until compaction needs a summary: text the
// model wrote cannot be masked.
func longSession(a *Agent) {
	a.History = append(a.History,
		core.Message{Role: "user", Content: "older request"},
		core.Message{Role: "assistant", Content: "The parser drops the last row. " + strings.Repeat("x", 28000)})
	group := func(id, tool, args, result string) {
		c := core.Call{ID: id, Type: "function"}
		c.Function.Name, c.Function.Arguments = tool, args
		a.History = append(a.History, core.Message{Role: "assistant", ToolCalls: []core.Call{c}}, core.Message{Role: "tool", ToolCallID: id, Content: result})
	}
	group("1", "write_file", `{"path":"src/parser.py","content":"SECRET BODY"}`, `{"content":"{\"path\":\"src/parser.py\",\"bytes\":11}"}`)
	group("2", "shell", `{"command":"python3 -m unittest"}`, `{"content":"{\"exit_code\":1,\"output\":\"boom\"}","error":true}`)
	a.History = append(a.History, core.Message{Role: "user", Content: "active request"})
	readGroups(a, 2, 600)
}

// The session log is long and ends in the middle of the work. A model that
// sees nothing after it goes on with that work instead of summarizing.
func TestSummaryRequestEndsWithItsInstruction(t *testing.T) {
	a := contextAgent(t)
	longSession(a)
	m := &summaryModel{summary: "The parser fix is written; one test still fails."}
	a.Provider = m
	if e := a.compact(context.Background(), nil); e != nil {
		t.Fatal(e)
	}
	last := m.seen[len(m.seen)-1]
	if _, after, ok := strings.Cut(last.Content, "The session log ends here."); !ok || !strings.Contains(after, "Summarize this coding session") {
		t.Fatalf("request ends with the log: …%s", last.Content[max(0, len(last.Content)-200):])
	}
}

// A tool call written as text says nothing about the work so far. goh then
// lists what was done itself, without another request.
func TestToolCallIsNoSummary(t *testing.T) {
	for name, reply := range map[string]string{
		"markup":       "<tool_call>\n<function=shell>\n<parameter=command>\nls\n</parameter>\n</function>\n</tool_call>",
		"unclosed":     "<tool_call>\n<function=shell>\n<parameter=command>\nls",
		"one sentence": "Now I need to run the checks.\n\n<tool_call>\n<function=shell>\n<parameter=command>ls</parameter>\n</function>\n</tool_call>",
		"object":       `{"tool_name":"read_file","parameters":{"path":"a.md"}}`,
		"two objects":  "{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.md\"}}\n{\"name\":\"glob\",\"arguments\":{}}",
		"list":         `[{"function":{"name":"read_file","arguments":{"path":"a.md"}},"id":"1"}]`,
		"fenced":       "```json\n{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.md\"}}\n```",
		"empty":        "  \n",
	} {
		t.Run(name, func(t *testing.T) {
			a := contextAgent(t)
			longSession(a)
			calls := 0
			a.Provider = modelFunc(func(context.Context, []core.Message, []core.Tool, func(string)) (core.Reply, error) {
				calls++
				return core.Reply{Message: core.Message{Role: "assistant", Content: reply}, Finish: "stop"}, nil
			})
			if e := a.compact(context.Background(), nil); e != nil {
				t.Fatal(e)
			}
			state := a.History[1].Content
			if text := strings.TrimSpace(reply); calls != 1 || text != "" && strings.Contains(state, text) {
				t.Fatalf("%d requests, kept as summary: %.300s", calls, state)
			}
			for _, want := range []string{"The parser drops the last row.", "write_file src/parser.py: ok", "shell python3 -m unittest: exit 1"} {
				if !strings.Contains(state, want) {
					t.Errorf("state lacks %q: %.900s", want, state)
				}
			}
			if strings.Contains(state, "SECRET BODY") || len(state) > 9<<10 {
				t.Errorf("state is not short: %d bytes", len(state))
			}
		})
	}
}

// What an earlier summary said must survive a later one that failed.
func TestActionListKeepsEarlierSummary(t *testing.T) {
	list := actionList([]core.Message{
		{Role: "assistant", Content: summaryMarker + "Goal: fix the parser."},
		{Role: "assistant", Content: strings.Repeat("a", 50)}, {Role: "assistant", Content: "newest step"},
	}, 80)
	if !strings.Contains(list, "Goal: fix the parser.") || !strings.Contains(list, "newest step") || strings.Contains(list, "aaaa") {
		t.Fatal(list)
	}
}

func TestSummaryMayMentionTools(t *testing.T) {
	for _, reply := range []string{
		"The parser fix is written; one test still fails.",
		"## State\nThe config is now:\n```json\n{\"name\":\"app\",\"parameters\":{\"port\":1}}\n```\nTests pass.",
		"## State\n" + strings.Repeat("The parser reads each row and keeps the last one. ", 5) + "\nThe model had sent `<tool_call><function=shell></function></tool_call>` as text, which the parser now accepts.",
		`{"goal":"fix the parser","files":["src/parser.py"],"next":"run the tests"}`,
		"Used read_file on a.md, then shell to run the tests.",
	} {
		a := contextAgent(t)
		longSession(a)
		a.Provider = &summaryModel{summary: reply}
		if e := a.compact(context.Background(), nil); e != nil {
			t.Fatal(e)
		}
		if !strings.Contains(a.History[1].Content, reply) {
			t.Errorf("real summary refused: %s", reply)
		}
	}
}

// /compact can wait for a better reply: nothing forces it to shorten now.
func TestManualCompactReportsMissingSummary(t *testing.T) {
	a := contextAgent(t)
	longSession(a)
	a.Provider = &summaryModel{summary: `{"tool_name":"read_file","parameters":{"path":"a.md"}}`}
	before := len(a.History)
	if status, e := a.Compact(context.Background()); e == nil || status != "failed" || len(a.History) != before {
		t.Fatal(status, e, len(a.History), before)
	}
}
