package tui

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/GoHarness-dev/goh/internal/core"
)

// circlesNotice starts the status notice for a run that repeats itself.
const circlesNotice = "Going in circles"

// runEventLine puts a run event that is not a reply or a tool call into
// words. "" means there is nothing to tell the reader.
func runEventLine(e core.Event) string {
	b, _ := json.Marshal(e.Data)
	var d struct {
		Agent   string   `json:"agent"`
		Status  string   `json:"status"`
		Name    string   `json:"name"`
		Paths   []string `json:"paths"`
		Before  int      `json:"before"`
		After   int      `json:"after"`
		Method  string   `json:"method"`
		Reason  string   `json:"reason"`
		Count   int      `json:"count"`
		Missing []string `json:"missing"`
		Command string   `json:"command"`
		Passed  bool     `json:"passed"`
		Event   string   `json:"event"`
		Tool    string   `json:"tool"`
		Blocked bool     `json:"blocked"`
		Exit    int      `json:"exit"`
		Model   string   `json:"model"`
		Kept    string   `json:"kept"`
		Error   string   `json:"error"`
		Agents  []string `json:"agents"`
		Result  struct {
			Content string `json:"content"`
		} `json:"result"`
	}
	json.Unmarshal(b, &d)
	text := ""
	switch e.Type {
	case "subagent_started":
		text = "subagent started"
		if d.Agent != "" {
			text = d.Agent + " subagent started"
		}
	case "subagent_finished":
		text = "subagent " + strings.ReplaceAll(d.Status, "_", " ")
	case "tool_updated":
		var result struct {
			Status string `json:"status"`
		}
		json.Unmarshal([]byte(d.Result.Content), &result)
		if result.Status == "" {
			result.Status = "interrupted"
		}
		text = "tool " + strings.ReplaceAll(result.Status, "_", " ")
	case "command_expanded":
		text = "command /" + strings.TrimPrefix(d.Name, "/")
	case "images_attached":
		text = plural(len(d.Paths), "image", "images") + " attached: " + strings.Join(d.Paths, ", ")
	case "files_attached":
		text = plural(len(d.Paths), "file", "files") + " attached: " + strings.Join(d.Paths, ", ")
	case "agents_mentioned":
		text = "asked for " + plural(len(d.Agents), "subagent", "subagents") + ": " + strings.Join(d.Agents, ", ")
	case "steering_delivered":
		text = "your message reached the model"
	case "recovery_required":
		text = "a tool was interrupted and may have changed something. Check the project, then exit and resume this session with --acknowledge-uncertain"
	case "project_snapshot_failed":
		text = "no whole-project snapshot for this run: " + d.Error
	case "model_escalated":
		text = "switched to " + d.Model + ": " + d.Reason
		if d.Kept != "" {
			text = "could not switch models, staying on " + d.Kept + ": " + d.Error
		}
	case "hook":
		// A blocked call says so in its own result; a hook that passed is no news.
		if !d.Blocked && d.Exit != 0 {
			text = fmt.Sprintf("your %s hook exited with %d: %s", strings.ReplaceAll(d.Event, "_", " "), d.Exit, d.Command)
		}
	case "context_compacted":
		how := "older steps were summarized"
		switch {
		case strings.HasPrefix(d.Method, "observation_masking"):
			how = "older tool output was left out"
		case d.Method == "large_result_excerpt":
			how = "a large result was cut to an excerpt"
		case d.Method == "action_list":
			how = "the model wrote no summary, so goh listed the latest steps"
		case d.Method == "superseded_writes":
			how = "older versions of rewritten files were left out"
		}
		text = fmt.Sprintf("conversation shortened from %s to %s; %s", shortTokens(d.Before), shortTokens(d.After), how)
	case "going_in_circles":
		text = fmt.Sprintf("%s: %s, %d times. The model was told; /steer TEXT redirects it, Ctrl+C stops it", circlesNotice, d.Reason, d.Count)
	case "finishing":
		text = "almost out of budget; asked to write what is missing first: " + strings.Join(d.Missing, ", ")
	case "completion_check":
		text = "checking before the end: " + d.Reason
	case "verification_started":
		text = "running your check: " + oneLine(d.Command, 80)
	case "verification":
		text = "your check failed"
		if d.Passed {
			text = "your check passed"
		}
	}
	if text == "" {
		return ""
	}
	return "\n[" + Safe(oneLine(text, 240)) + "]\n"
}

func shortTokens(n int) string {
	if n < 1000 {
		return fmt.Sprintf("%d tokens", n)
	}
	return fmt.Sprintf("%dk tokens", (n+500)/1000)
}

// budgetRows is the sidebar's view of what the run may still use.
func (m *model) budgetRows() []string {
	if !m.active || m.act.limit <= 0 {
		return nil
	}
	rows := []string{fmt.Sprintf("Requests: %d of %d", m.act.steps, m.act.limit)}
	if m.a != nil && m.a.Config.MaxRunSeconds > 0 && !m.act.start.IsZero() {
		rows = append(rows, "Time left: "+liveDuration((time.Duration(m.a.Config.MaxRunSeconds)*time.Second-time.Since(m.act.start)).Milliseconds()))
	}
	return rows
}
