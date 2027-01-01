package runtime

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/GoHarness-dev/goh/internal/core"
	"github.com/GoHarness-dev/goh/internal/provider"
)

// A service that caps requests counts summaries too. A run must stay within
// max_turns counting them, and use its last request for a closing reply.
func TestRequestLimitCountsCompaction(t *testing.T) {
	a := contextAgent(t)
	a.Config.MaxTurns = 8
	sent, summaries, closing := 0, 0, false
	a.Provider = modelFunc(func(_ context.Context, h []core.Message, defs []core.Tool, _ func(string)) (core.Reply, error) {
		if sent++; sent > a.Config.MaxTurns {
			t.Fatalf("request %d sent, limit %d", sent, a.Config.MaxTurns)
		}
		if len(defs) == 0 {
			summaries++
			r := answer()
			r.Message.Content = "Summary of earlier work."
			return r, nil
		}
		if h[len(h)-1].Content == lastRequestPrompt {
			closing = true
			r := answer()
			r.Message.Content = "Done: a. Missing: b."
			return r, nil
		}
		r := answer(toolCall(ID(), "glob", map[string]any{"pattern": strings.Repeat("*", sent)}))
		r.Message.Content = strings.Repeat("words ", 900)
		return r, nil
	})
	status, err := a.Run(context.Background(), "look")
	if status != "budget_exhausted" || !errors.Is(err, errTurnLimit) {
		t.Fatal(status, err)
	}
	if summaries == 0 || !closing || sent != a.Config.MaxTurns {
		t.Fatalf("%d summaries, closing reply %v, %d requests", summaries, closing, sent)
	}
	if last := a.History[len(a.History)-1]; last.Role != "assistant" || last.Content != "Done: a. Missing: b." {
		t.Fatalf("last message %+v", last)
	}
}

// A provider's own resends count as well, and stop at the limit.
func TestRequestLimitCountsResends(t *testing.T) {
	a, _ := testAgent(t)
	a.Config.MaxTurns = 2
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(500)
	}))
	defer srv.Close()
	cfg := a.Config
	cfg.Endpoint, cfg.Model = srv.URL, "m"
	a.Provider = provider.New(cfg)
	if status, err := a.Run(context.Background(), "look"); status == "completed" || err == nil {
		t.Fatal(status, err)
	}
	if hits != 2 {
		t.Fatalf("%d requests sent, limit 2", hits)
	}
}
