//go:build darwin || linux

package tools

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestScratchFolder(t *testing.T) {
	e, root := engine(t)
	v := object(t, call(t, e, "shell", map[string]any{"command": `echo x >"$GOH_SCRATCH/try.py"; echo "$GOH_SCRATCH"`}))
	dir := strings.TrimSpace(v["output"].(string))
	if dir == "" || strings.HasPrefix(dir, root) {
		t.Fatalf("scratch folder %q", dir)
	}
	if v = object(t, call(t, e, "shell", map[string]any{"command": `cat "$GOH_SCRATCH/try.py"`})); v["output"] != "x\n" {
		t.Fatal("scratch files do not last between commands", v)
	}
	if r := e.Execute(t.Context(), "read_file", json.RawMessage(`{"path":"/nowhere/x.py"}`)); !r.Error || !strings.Contains(r.Content, scratchRef) {
		t.Fatal("outside path does not name the scratch folder:", r.Content)
	}
	e.StopJobs()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("scratch folder was left behind", err)
	}
}

// A pipe hides a failure in front of it; a writer cut short by head is not one.
func TestPipeFailureIsReported(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("needs bash")
	}
	e, _ := engine(t)
	for command, want := range map[string]string{
		"sh -c 'echo broken; exit 3' | head": "command 1 of 2 exited 3",
		"yes | head -1":                      "",
		"true || false":                      "",
		"echo a | tr a b | cat":              "",
	} {
		v := object(t, call(t, e, "shell", map[string]any{"command": command}))
		pipe, _ := v["pipe"].(string)
		if v["exit_code"] != float64(0) || (want == "") != (pipe == "") || !strings.Contains(pipe, want) {
			t.Errorf("%s: %v", command, v)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(e.scratch(), "*")); len(left) > 0 {
		t.Error("files left in the scratch folder", left)
	}
	e.StopJobs()
}

func TestNumbersSentAsText(t *testing.T) {
	e, root := engine(t)
	os.WriteFile(filepath.Join(root, "n.txt"), []byte("a\nb\nc\n"), 0o644)
	if r := e.Execute(t.Context(), "read_file", json.RawMessage(`{"path":"n.txt","start_line":"2","end_line":" 2 "}`)); r.Error || !strings.Contains(r.Content, `"content":"b"`) {
		t.Fatal(r)
	}
	for _, bad := range []string{`"two"`, `"-1"`, `"1.5"`} {
		if r := e.Execute(t.Context(), "read_file", json.RawMessage(`{"path":"n.txt","end_line":`+bad+`}`)); !r.Error {
			t.Errorf("end_line %s was accepted", bad)
		}
	}
}
