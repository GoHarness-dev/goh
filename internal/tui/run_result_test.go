package tui

import (
	"strings"
	"testing"

	"github.com/GoHarness-dev/goh/internal/core"
)

func finished(data map[string]any) *runResult {
	r := parseRunResult(core.Event{Data: data})
	return &r
}

func TestRunCard(t *testing.T) {
	for name, tc := range map[string]struct {
		data map[string]any
		want []string
		not  []string
	}{
		"nothing changed": {data: map[string]any{"status": "completed", "outcome": "no_changes"}},
		"checked": {
			data: map[string]any{"status": "completed", "outcome": "checked", "files": map[string]any{"created": []string{"a.go", "b\nc.go"}, "modified": []string{"d.go"}},
				"verification_detail": map[string]any{"evidence": map[string]any{"command": "go test ./...", "summary": "3 project tests passed"}}},
			want: []string{"Created  a.go, b c.go\n", "Changed  d.go", "Checked  3 project tests passed (go test ./...)"},
			not:  []string{"Missing", "Stopped"},
		},
		"out of requests": {
			data: map[string]any{"status": "budget_exhausted", "requests": 64, "max_requests": 64, "missing_files": []string{"report.md"}},
			want: []string{"Stopped  all 64 model requests were used", "Missing  report.md"},
			not:  []string{"Proven"},
		},
		"unproven": {
			data: map[string]any{"status": "completed", "outcome": "unverified", "files": map[string]any{"deleted": []string{"x"}}},
			want: []string{"Deleted  x", "Proven   nothing: no check passed"},
		},
	} {
		got := finished(tc.data).card()
		if len(tc.want) == 0 && got != "" {
			t.Errorf("%s: %q", name, got)
		}
		for _, w := range tc.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: missing %q in %q", name, w, got)
			}
		}
		for _, w := range tc.not {
			if strings.Contains(got, w) {
				t.Errorf("%s: unexpected %q in %q", name, w, got)
			}
		}
	}
	long := finished(map[string]any{"status": "completed", "files": map[string]any{"created": strings.Split("f1 f2 f3 f4 f5 f6", " ")}}).card()
	if short := withDetails(long, detailsHidden); !strings.Contains(short, "and 2 more") || strings.Contains(short, "f6") {
		t.Errorf("folded: %q", short)
	}
	if full := withDetails(long, detailsShown); !strings.Contains(full, "f5, f6") {
		t.Errorf("unfolded: %q", full)
	}
}

// Run events read as sentences, never as raw JSON.
func TestRunEventLines(t *testing.T) {
	for want, e := range map[string]core.Event{
		"conversation shortened from 120k tokens to 40k tokens; older steps were summarized": {Type: "context_compacted", Data: map[string]any{"before": 120000, "after": 40100}},
		"explore subagent started":                    {Type: "subagent_started", Data: map[string]any{"agent": "explore", "id": "x"}},
		"subagent completed":                          {Type: "subagent_finished", Data: map[string]any{"status": "completed"}},
		"tool timed out":                              {Type: "tool_updated", Data: map[string]any{"result": map[string]any{"content": `{"status":"timed_out"}`}}},
		"2 images attached: a.png, b.png":             {Type: "images_attached", Data: map[string]any{"paths": []string{"a.png", "b.png"}}},
		"Going in circles: the same failure, 3 times": {Type: "going_in_circles", Data: map[string]any{"reason": "the same failure", "count": 3}},
		"your check failed":                           {Type: "verification", Data: map[string]any{"passed": false}},
	} {
		if got := runEventLine(e); !strings.Contains(got, want) || strings.Contains(got, "{") {
			t.Errorf("%s: %q", e.Type, got)
		}
	}
}

func TestBudgetInView(t *testing.T) {
	m := &model{active: true, a: nil}
	if m.budgetRows() != nil {
		t.Fatal("budget shown before it is known")
	}
	m.act.track(core.Event{Type: "run_started"})
	m.act.track(core.Event{Type: "assistant_started", Data: map[string]any{"requests": 12, "max_requests": 64}})
	if got := m.act.counts(); got != "step 12 of 64" {
		t.Fatal(got)
	}
	if got := m.budgetRows(); len(got) != 1 || got[0] != "Requests: 12 of 64" {
		t.Fatal(got)
	}
}
