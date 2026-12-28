package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Sanidhya14321/goh/internal/core"
	"github.com/Sanidhya14321/goh/internal/provider"
	"github.com/Sanidhya14321/goh/internal/tui"
)

// TestMain lets this test binary stand in for the ollama program.
func TestMain(m *testing.M) {
	switch os.Getenv("GOH_FAKE_OLLAMA") {
	case "serve":
		if len(os.Args) != 2 || os.Args[1] != "serve" || os.Getenv("OLLAMA_CONTEXT_LENGTH") != "32768" {
			os.Exit(2)
		}
		time.AfterFunc(20*time.Second, func() { os.Exit(0) })
		_ = http.ListenAndServe(os.Getenv("OLLAMA_HOST"), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/quit" {
				os.Exit(0)
			}
			w.Write([]byte(`{"object":"list","data":[]}`))
		}))
		os.Exit(1)
	case "fail":
		os.Stderr.WriteString("starting\nError: no space left\n")
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func ollamaAt(host string) core.ProviderPreset {
	p, _ := core.FindPreset("ollama")
	p.BaseURL = "http://" + host + "/v1"
	return p
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

// An Ollama that is off is started at the address goh connects to, whatever
// OLLAMA_HOST says; one without models is told apart from one that is off.
func TestStartOllama(t *testing.T) {
	isolateHome(t)
	t.Setenv("OLLAMA_HOST", "127.0.0.1:1")
	t.Setenv("OLLAMA_CONTEXT_LENGTH", "")
	p := ollamaAt(freeAddress(t))
	ctx := context.Background()
	var off ollamaOff
	if _, err := checkRoute(ctx, p.Apply(core.Config{}), "", p); !errors.As(err, &off) {
		t.Fatal(err)
	}
	t.Setenv("GOH_FAKE_OLLAMA", "serve")
	if err := startOllama(ctx, os.Args[0], p); err != nil {
		t.Fatal(err)
	}
	defer http.Get(strings.TrimSuffix(p.BaseURL, "/v1") + "/quit")
	var empty ollamaEmpty
	if _, err := checkRoute(ctx, p.Apply(core.Config{}), "", p); !errors.As(err, &empty) || strings.Contains(err.Error(), "key") {
		t.Fatal(err)
	}
}

func TestStartOllamaReportsWhyItStopped(t *testing.T) {
	isolateHome(t)
	t.Setenv("GOH_FAKE_OLLAMA", "fail")
	err := startOllama(context.Background(), os.Args[0], ollamaAt(freeAddress(t)))
	if err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Fatal(err)
	}
}

func TestPullModel(t *testing.T) {
	reply := ""
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/pull" || r.Method != http.MethodPost {
			t.Error(r.Method, r.URL.Path)
		}
		w.Write([]byte(reply))
	}))
	defer s.Close()
	p := ollamaAt(strings.TrimPrefix(s.URL, "http://"))
	last := ""
	pull := func() error { return pullModel(context.Background(), p, "m:1b", func(s string) { last = s }) }
	first := `{"status":"pulling manifest"}
{"status":"pulling a","digest":"a","total":3000000000,"completed":1000000000}
{"status":"pulling b","digest":"b","total":1000000000,"completed":500000000}
`
	reply = first + `{"status":"success"}`
	if err := pull(); err != nil || last != "1.5 of 4.0 GB" {
		t.Fatal(err, last)
	}
	reply = first
	if err := pull(); err == nil || !strings.Contains(err.Error(), "resume") {
		t.Fatal("a cut-off download passed as complete:", err)
	}
	reply = `{"error":"pull model manifest: file does not exist"}`
	if err := pull(); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatal(err)
	}
}

// Work that needs nothing from Ollama runs once and keeps its error.
func TestWithOllamaPassesOtherErrors(t *testing.T) {
	calls := 0
	err := withOllama("", func() error { calls++; return tui.ErrCancelled })
	if !errors.Is(err, tui.ErrCancelled) || calls != 1 {
		t.Fatal(err, calls)
	}
}

func TestMissingModel(t *testing.T) {
	have := []provider.ModelInfo{{ID: "a:1b"}}
	if s := missingModel("a:1b", have, nil); s != "" {
		t.Error(s)
	}
	if s := missingModel("b:1b", have, nil); !strings.Contains(s, "no longer has b:1b") {
		t.Error(s)
	}
	if s := missingModel("b:1b", nil, ollamaEmpty("x")); !strings.Contains(s, "no models") {
		t.Error(s)
	}
	if s := missingModel("b:1b", nil, errors.New("timeout")); s != "" {
		t.Error("guessed after a failed listing:", s)
	}
}
