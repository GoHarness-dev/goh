package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/GoHarness-dev/goh/internal/core"
	"github.com/GoHarness-dev/goh/internal/testutil"
)

func TestReadRequestFiles(t *testing.T) {
	for prompt, want := range map[string]requestFiles{
		"Read data/in.csv and write out/report.md. Use Node.js if you like.":         {named: []string{"data/in.csv", "out/report.md"}},
		"See https://example.com/spec.html, then make answer.json":                   {named: []string{"answer.json"}},
		"Do not create notes.md. Write result.txt.":                                  {named: []string{"result.txt"}},
		"Fix main.go but don't modify config.yaml or anything under vendor/":         {named: []string{"main.go"}, protected: []string{"config.yaml", "vendor"}},
		"Make the build pass. The tests must not be changed.":                        {tests: true},
		"schema.sql is read-only, and then write query.sql":                          {named: []string{"schema.sql", "query.sql"}, protected: []string{"schema.sql"}},
		"Make the parser faster, version 1.2 is too slow, e.g. on large input i.e. ": {},
	} {
		got := readRequestFiles(prompt)
		if !slices.Equal(got.named, want.named) || !slices.Equal(got.protected, want.protected) || got.tests != want.tests {
			t.Errorf("%q:\n got %+v\nwant %+v", prompt, got, want)
		}
	}
}

// toolText is the text of the last message when it is a tool result.
func toolText(h []core.Message) string {
	if m := h[len(h)-1]; m.Role == "tool" {
		return m.Content
	}
	return ""
}

// Near the end of the budget a turn that ignores a missing named file is
// refused, so what is left goes to writing it.
func TestFinishingWritesMissingFile(t *testing.T) {
	a, root := testAgent(t)
	a.Config.MaxTurns = 20
	a.Grants["create_file"] = true
	refusals, n := 0, 0
	a.Provider = modelFunc(func(_ context.Context, h []core.Message, _ []core.Tool, _ func(string)) (core.Reply, error) {
		n++
		if strings.Contains(toolText(h), "report.md") && strings.Contains(toolText(h), "Not executed") {
			refusals++
			return answer(toolCall(ID(), "create_file", map[string]any{"path": "report.md", "content": "short\n"})), nil
		}
		if _, err := os.Stat(filepath.Join(root, "report.md")); err == nil {
			return answer(), nil
		}
		return answer(toolCall(ID(), "glob", map[string]any{"pattern": strings.Repeat("*", n)})), nil
	})
	if status, err := a.Run(context.Background(), "Study this and write report.md"); status != "completed" || refusals != 1 {
		t.Fatal(status, err, refusals)
	}
	d := lastFinished(t, a)
	if b, _ := json.Marshal(d["files"]); string(b) != `{"created":["report.md"]}` || d["missing_files"] != nil {
		t.Fatalf("%v", d)
	}
}

func TestMissingFileIsReported(t *testing.T) {
	a, _ := testAgent(t)
	a.Provider = modelFunc(func(context.Context, []core.Message, []core.Tool, func(string)) (core.Reply, error) {
		return answer(), nil
	})
	a.Run(context.Background(), "Write report.md")
	if b, _ := json.Marshal(lastFinished(t, a)["missing_files"]); string(b) != `["report.md"]` {
		t.Fatalf("%s", b)
	}
}

// The first try to change a protected file is refused, a repeat is allowed.
func TestProtectedFile(t *testing.T) {
	a, root := testAgent(t)
	os.WriteFile(filepath.Join(root, "config.yaml"), []byte("a: 1\n"), 0600)
	a.Grants["write_file"] = true
	turn, first := 0, ""
	a.Provider = modelFunc(func(_ context.Context, h []core.Message, _ []core.Tool, _ func(string)) (core.Reply, error) {
		switch turn++; turn {
		case 1:
			return answer(toolCall("r", "read_file", map[string]any{"path": "config.yaml"})), nil
		case 2, 3:
			if turn == 3 {
				first = toolText(h)
				if b, _ := os.ReadFile(filepath.Join(root, "config.yaml")); string(b) != "a: 1\n" {
					t.Error("changed on the first try")
				}
			}
			return answer(toolCall(ID(), "write_file", map[string]any{"path": "config.yaml", "content": "a: 2\n"})), nil
		}
		return answer(), nil
	})
	if status, err := a.Run(context.Background(), "Fix it. Do not modify config.yaml."); status != "completed" {
		t.Fatal(status, err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "config.yaml")); string(b) != "a: 2\n" || !strings.Contains(first, "must stay as it is") {
		t.Fatalf("%q %q", b, first)
	}
}

// A shell command can change a protected file without being asked; the check
// before the end names it even though a check passed.
func TestProtectedFileChangedByShell(t *testing.T) {
	testutil.RequireUnixShell(t)
	a, root := testAgent(t)
	a.Config.CompletionCheck = nil
	os.WriteFile(filepath.Join(root, "config.yaml"), []byte("a: 1\n"), 0600)
	a.Grants["shell"] = true
	turn, asked := 0, ""
	a.Provider = modelFunc(func(_ context.Context, h []core.Message, _ []core.Tool, _ func(string)) (core.Reply, error) {
		switch turn++; turn {
		case 1:
			return answer(toolCall("s", "shell", map[string]any{"command": "echo 'a: 2' > config.yaml; echo x > helper.py"})), nil
		case 2:
			return answer(toolCall("c", "shell", map[string]any{"command": "test -s config.yaml"})), nil
		}
		if m := h[len(h)-1]; m.Role == "user" {
			asked += m.Content
		}
		return answer(), nil
	})
	if status, err := a.Run(context.Background(), "Fix it. Do not modify config.yaml."); status != "completed" {
		t.Fatal(status, err)
	}
	if !strings.Contains(asked, "config.yaml") || !strings.Contains(asked, "helper.py") || turn != 4 {
		t.Fatalf("%d turns, asked %q", turn, asked)
	}
}

// Rewording a command that keeps failing the same way is noticed; ordinary
// test-first work, whose failures differ, is not.
func TestCirclingFailures(t *testing.T) {
	testutil.RequireUnixShell(t)
	for name, tc := range map[string]struct {
		commands []string
		want     bool
	}{
		"same failure":      {[]string{"echo boom 1.2s; false", "true && echo boom 1.3s; exit 1", "echo ok", "sh -c 'echo boom 9s; exit 1'"}, true},
		"different failure": {[]string{"echo a; false", "echo b; false", "echo c; false", "echo d; false"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			a, _ := testAgent(t)
			a.Grants["shell"] = true
			noted, turn := false, 0
			a.Provider = modelFunc(func(_ context.Context, h []core.Message, _ []core.Tool, _ func(string)) (core.Reply, error) {
				noted = noted || strings.Contains(toolText(h), "failed with exactly this result")
				if turn == len(tc.commands) {
					return answer(), nil
				}
				turn++
				return answer(toolCall(ID(), "shell", map[string]any{"command": tc.commands[turn-1]})), nil
			})
			if status, err := a.Run(context.Background(), "go"); status != "completed" || noted != tc.want {
				t.Fatal(status, err, noted)
			}
		})
	}
}

func TestCirclingFileVersions(t *testing.T) {
	for name, tc := range map[string]struct {
		versions string
		want     bool
	}{"back and forth": {"ABAB", true}, "one undo": {"ABAC", false}} {
		t.Run(name, func(t *testing.T) {
			a, _ := testAgent(t)
			a.Grants["write_file"], a.Grants["create_file"] = true, true
			noted, turn := false, 0
			a.Provider = modelFunc(func(_ context.Context, h []core.Message, _ []core.Tool, _ func(string)) (core.Reply, error) {
				noted = noted || strings.Contains(toolText(h), "back and forth")
				if turn == len(tc.versions) {
					return answer(), nil
				}
				turn++
				tool := "write_file"
				if turn == 1 {
					tool = "create_file"
				}
				return answer(toolCall(ID(), tool, map[string]any{"path": "f.txt", "content": tc.versions[turn-1 : turn]})), nil
			})
			if status, err := a.Run(context.Background(), "go"); status != "completed" || noted != tc.want {
				t.Fatal(status, err, noted)
			}
		})
	}
}

// After a compaction the model still has the files it works with, and does
// not have to read them again.
func TestCompactionKeepsWorkingFiles(t *testing.T) {
	a := contextAgent(t)
	root := a.Store.Project
	os.WriteFile(filepath.Join(root, "secret.go"), []byte("unread"), 0600)
	a.Grants["create_file"] = true
	turn, carried := 0, ""
	a.Provider = modelFunc(func(_ context.Context, h []core.Message, defs []core.Tool, _ func(string)) (core.Reply, error) {
		if len(defs) == 0 {
			r := answer()
			r.Message.Content = "Summary."
			return r, nil
		}
		for _, m := range h {
			if strings.HasPrefix(m.Content, workingFilesMarker) {
				carried = m.Content
			}
		}
		if turn++; turn == 1 {
			return answer(toolCall("c", "create_file", map[string]any{"path": "work.go", "content": "package work // marker\n"})), nil
		}
		if carried != "" || turn > 30 {
			return answer(), nil
		}
		r := answer(toolCall(ID(), "glob", map[string]any{"pattern": strings.Repeat("*", turn)}))
		r.Message.Content = strings.Repeat("words ", 900)
		return r, nil
	})
	if status, err := a.Run(context.Background(), "Change work.go, see secret.go"); status != "completed" {
		t.Fatal(status, err)
	}
	if !strings.Contains(carried, "--- work.go ---\npackage work // marker") || strings.Contains(carried, "unread") {
		t.Fatalf("carried %q after %d turns", carried, turn)
	}
}

func TestCheckSummary(t *testing.T) {
	for want, in := range map[string][3]string{
		"12 project tests passed":                {"test", "full", "===== 12 passed in 0.3s ====="},
		"1 project test passed (picked by name)": {"test", "selected", "1 passed in 0.3s"},
		"3 project tests passed":                 {"test", "full", "Ran 3 tests in 0.1s\n\nOK"},
		"the tests of 2 packages passed":         {"test", "full", "ok  \ta\t0.1s\nok  \tb\t0.1s\n"},
		"project tests passed":                   {"test", "full", ""},
		"the program ran without an error":       {"run", "", "9 passed"},
		"a file or output check passed":          {"assert", "", ""},
	} {
		if got := (&Agent{}).checkSummary("", in[0], in[1], in[2]); got != want {
			t.Errorf("%v: got %q want %q", in, got, want)
		}
	}
}

// The reason beside the outcome says when the check was the model's own: a
// script typed into the command, or tests that this run wrote.
func TestEvidenceSaysWhoseCheckItWas(t *testing.T) {
	a, root := testAgent(t)
	for _, p := range []string{"tool.py", "tests/test_a.py", "build/ignored.py"} {
		os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o700)
		os.WriteFile(filepath.Join(root, p), nil, 0o600)
	}
	a.startFiles = map[string]string{"tool.py": "1", "tests/test_a.py": "1"}
	a.files = a.startFiles
	const program, own, none = "the program ran without an error", "a script that is not part of the project ran without an error", "; it has no assertion"
	for command, want := range map[string]string{
		"python3 tool.py validate":                              program,
		"cd sub && python3 -B ../tool.py":                       program,
		"python3 build/ignored.py":                              program,
		"./tool.py":                                             program,
		"go run ./cmd/x":                                        program,
		"python3 -m tool":                                       program,
		"bash -e tool.py":                                       program,
		"python3 tool.py && python3 -c 'print(1)'":              program,
		"python3 -c 'print(1)'":                                 own + none,
		"ls -la && python3 -c \"import json; print(1)\"":        own + none,
		"python3 - <<'EOF'\nprint(1)\nEOF":                      own + none,
		"python3 <<'EOF'\nprint(1)\nEOF":                        own + none,
		"python3 -B -c 'assert 1 == 1'":                         own,
		"node -e 'if (x) throw new Error()'":                    own,
		"bash -c 'ls'":                                          own + none,
		"python3 \"$GOH_SCRATCH/check.py\"":                     own,
		"cd /tmp && PYTHONDONTWRITEBYTECODE=1 python3 check.py": own,
	} {
		if got := a.checkSummary(command, "run", "", ""); got != want {
			t.Errorf("%s: got %q want %q", command, got, want)
		}
	}

	if got := a.checkSummary("pytest", "test", "full", "2 passed"); got != "2 project tests passed" {
		t.Error(got)
	}
	a.files = map[string]string{"tool.py": "2", "tests/test_a.py": "1", "tests/test_b.py": "1"}
	if got := a.checkSummary("pytest", "test", "full", "2 passed"); got != "2 project tests passed (this run changed test files)" {
		t.Error(got)
	}
	a.startFiles, a.files, a.changedPaths = nil, nil, []string{"tests/test_a.py"} // no fingerprint
	if got := a.checkSummary("pytest", "test", "full", "2 passed"); got != "2 project tests passed (this run changed test files)" {
		t.Error(got)
	}
}

// A run about to end without a file its request names is asked for it once.
func TestMissingFileIsAskedForAtTheEnd(t *testing.T) {
	testutil.RequireUnixShell(t)
	a, _ := testAgent(t)
	a.Config.CompletionCheck = nil
	a.Grants["create_file"], a.Grants["shell"] = true, true
	turn, asked := 0, 0
	a.Provider = modelFunc(func(_ context.Context, h []core.Message, _ []core.Tool, _ func(string)) (core.Reply, error) {
		if m := h[len(h)-1]; m.Role == "user" && strings.Contains(m.Content, "do not exist: b.txt") {
			asked++
		}
		switch turn++; turn {
		case 1:
			return answer(toolCall("a", "create_file", map[string]any{"path": "a.txt", "content": "a\n"})), nil
		case 2:
			return answer(toolCall("c", "shell", map[string]any{"command": "test -s a.txt"})), nil
		}
		return answer(), nil
	})
	if status, err := a.Run(context.Background(), "Write a.txt and b.txt"); status != "completed" || asked != 1 || turn != 4 {
		t.Fatal(status, err, asked, turn)
	}
}

// Before it ends, a run is asked once to compare its result with the documents
// its request points at, also when a check has passed: that check shows only
// what it covers.
func TestFinishingComparesWithNamedDocuments(t *testing.T) {
	testutil.RequireUnixShell(t)
	for name, tc := range map[string]struct {
		prompt string
		check  bool   // a check passed after the change
		edit   string // the file the run changes
		want   string // the documents it is asked about, "" for none
	}{
		"checked":              {"Follow docs/rules.md and fix app.py", true, "app.py", "docs/rules.md"},
		"unchecked":            {"Follow docs/rules.md and fix app.py", false, "app.py", "docs/rules.md"},
		"named without folder": {"Follow rules.md and fix app.py", true, "app.py", "docs/rules.md"},
		"no document named":    {"Fix app.py", true, "app.py", ""},
		"document is the work": {"Correct docs/rules.md", true, "docs/rules.md", ""},
		"document is missing":  {"Fix app.py as in other.md", true, "app.py", ""},
	} {
		t.Run(name, func(t *testing.T) {
			a, root := testAgent(t)
			a.Config.CompletionCheck = nil // default on
			a.Grants["write_file"], a.Grants["shell"] = true, true
			os.MkdirAll(filepath.Join(root, "docs"), 0o755)
			os.WriteFile(filepath.Join(root, "docs/rules.md"), []byte("Reject negative numbers.\n"), 0o600)
			os.WriteFile(filepath.Join(root, "app.py"), []byte("x = 1\n"), 0o600)
			var asked []string
			turn := 0
			a.Provider = modelFunc(func(_ context.Context, h []core.Message, _ []core.Tool, _ func(string)) (core.Reply, error) {
				turn++
				if last := h[len(h)-1]; last.Role == "user" && strings.Contains(last.Content, "[Automatic check") {
					asked = append(asked, last.Content)
				}
				switch turn {
				case 1:
					return answer(toolCall("r", "read_file", map[string]any{"path": tc.edit})), nil
				case 2:
					return answer(toolCall("w", "write_file", map[string]any{"path": tc.edit, "content": "x = 2\n"})), nil
				case 3:
					if tc.check {
						return answer(toolCall("t", "shell", map[string]any{"command": "test -f app.py"})), nil
					}
				}
				return answer(), nil
			})
			if status, err := a.Run(context.Background(), tc.prompt); status != "completed" {
				t.Fatal(status, err)
			}
			got := strings.Join(asked, "\n")
			if tc.want == "" {
				if strings.Contains(got, "refers to") {
					t.Fatalf("asked to compare with a document: %s", got)
				}
				return
			}
			if len(asked) != 1 || !strings.Contains(got, "refers to "+tc.want+".") {
				t.Fatalf("asked %d times: %s", len(asked), got)
			}
			// Asked for a script, models wrote a large one and then repaired it.
			if strings.Contains(got, "script") || !strings.Contains(got, "by reading") || !strings.Contains(got, "already checked") || !strings.Contains(got, "do not repair it") {
				t.Fatalf("the comparison is not bounded: %s", got)
			}
			if strings.Contains(got, "no test, build or other check") == tc.check {
				t.Fatalf("the reminder to run a check does not match: %s", got)
			}
		})
	}
}
