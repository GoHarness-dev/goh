package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Sanidhya14321/goh/internal/sandbox"
)

func run(t *testing.T, e *Engine, name string, args map[string]any) Result {
	t.Helper()
	raw, _ := json.Marshal(args)
	if _, _, err := e.Prepare(name, raw); err != nil {
		return failure(err)
	}
	return e.Execute(t.Context(), name, raw)
}

// A model writes its helper script with the file tools, not only the shell.
func TestFileToolsInScratchFolder(t *testing.T) {
	e, root := engine(t)
	defer e.StopJobs()
	if r := run(t, e, "write_file", map[string]any{"path": "$GOH_SCRATCH/check.py", "content": "print(1)\n"}); r.Error || !strings.Contains(r.Content, `"path":"$GOH_SCRATCH/check.py"`) {
		t.Fatal(r.Content)
	}
	real := filepath.Join(e.scratch(), "check.py")
	if b, err := os.ReadFile(real); err != nil || string(b) != "print(1)\n" {
		t.Fatal("not where shell commands look for it:", err)
	}
	for _, path := range []string{"$GOH_SCRATCH/check.py", "${GOH_SCRATCH}/check.py", "%GOH_SCRATCH%/check.py", real} {
		if r := run(t, e, "read_file", map[string]any{"path": path}); r.Error || !strings.Contains(r.Content, "print(1)") {
			t.Errorf("read %s: %s", path, r.Content)
		}
	}
	if r := run(t, e, "edit_file", map[string]any{"path": real, "old_text": "1", "new_text": "2"}); r.Error {
		t.Fatal(r.Content)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatal("scratch files in the project:", entries)
	}
	raw := json.RawMessage(`{"path":"$GOH_SCRATCH/check.py","content":""}`)
	if paths, err := e.MutationPaths("write_file", raw); err != nil || len(paths) != 0 {
		t.Fatal("scratch file counted as a project file:", paths, err)
	}
}

// A file a command wrote there is shown before it may be replaced, and one of
// the same name in the project is not taken for it.
func TestScratchFileMustBeSeen(t *testing.T) {
	e, root := engine(t)
	defer e.StopJobs()
	os.WriteFile(filepath.Join(e.scratch(), "a.py"), []byte("same"), 0o600)
	os.WriteFile(filepath.Join(root, "a.py"), []byte("same"), 0o600)
	raw := json.RawMessage(`{"path":"$GOH_SCRATCH/a.py","content":"new"}`)
	_, _, err := e.Prepare("write_file", raw)
	unseen, ok := err.(*UnseenError)
	if !ok {
		t.Fatal("replaced unread:", err)
	}
	e.MarkSeen(unseen)
	if e.WasRead("a.py") {
		t.Fatal("the project's file counts as read")
	}
	if r := e.Execute(t.Context(), "write_file", raw); r.Error {
		t.Fatal(r.Content)
	}
}

func TestScratchFolderIsABoundary(t *testing.T) {
	e, root := engine(t)
	defer e.StopJobs()
	secret := filepath.Join(t.TempDir(), "secret")
	os.WriteFile(secret, []byte("KEY"), 0o600)
	dir := e.scratch()
	if runtime.GOOS != "windows" {
		if err := os.Symlink(secret, filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Dir(secret), filepath.Join(dir, "folder")); err != nil {
			t.Fatal(err)
		}
	}
	e.DenyPath = func(rel string, _ bool) bool { return strings.HasSuffix(rel, ".env") }
	for _, path := range []string{
		"$GOH_SCRATCH/../" + filepath.Base(filepath.Dir(secret)) + "/secret", "$GOH_SCRATCH/x/../../y", "$GOH_SCRATCH", "$GOH_SCRATCH/", "$GOH_SCRATCHED/x",
		"$GOH_SCRATCH/link", "$GOH_SCRATCH/folder/secret", filepath.Join(dir, "link"), filepath.Join(dir, "folder", "secret"),
		filepath.Join(dir, "..", "y"), secret, "$GOH_SCRATCH/.git/config", "$GOH_SCRATCH/a.env", "$GOH_SCRATCH/$GOH_SCRATCH/x",
	} {
		for _, name := range []string{"read_file", "write_file", "create_file", "edit_file"} {
			args := map[string]any{"path": path}
			switch name {
			case "write_file", "create_file":
				args["content"] = "x"
			case "edit_file":
				args["old_text"], args["new_text"] = "KEY", "x"
			}
			if path == "$GOH_SCRATCHED/x" && name != "read_file" {
				continue // an ordinary, if odd, project path
			}
			if r := run(t, e, name, args); !r.Error || strings.Contains(r.Content, "KEY") {
				t.Errorf("%s %s: %s", name, path, r.Content)
			}
		}
	}
	if b, _ := os.ReadFile(secret); string(b) != "KEY" {
		t.Fatal("changed a file outside")
	}
	// The other tools stay in the project, and make no folder of that name.
	for name, args := range map[string]map[string]any{
		"glob":        {"pattern": "*", "path": "$GOH_SCRATCH"},
		"list_files":  {"path": dir},
		"apply_patch": {"patchText": "*** Begin Patch\n*** Add File: $GOH_SCRATCH/p.py\n+x\n*** End Patch"},
	} {
		if r := run(t, e, name, args); !r.Error {
			t.Errorf("%s: %s", name, r.Content)
		}
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatal(entries)
	}
}

// A container has its own files, so a script written here would not be there.
func TestNoScratchFilesWithContainer(t *testing.T) {
	e, root := engine(t)
	defer e.StopJobs()
	if d := describe(e, "write_file"); !strings.Contains(d, scratchRef) {
		t.Fatal("write_file does not say where helper scripts go:", d)
	}
	e.Sandbox = &sandbox.Policy{Container: "image"}
	if d := describe(e, "write_file"); strings.Contains(d, scratchRef) {
		t.Fatal(d)
	}
	if r := run(t, e, "write_file", map[string]any{"path": "$GOH_SCRATCH/a.py", "content": "x"}); !r.Error {
		t.Fatal(r.Content)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatal(entries)
	}
}

func describe(e *Engine, name string) string {
	for _, d := range e.Definitions() {
		if d.Name == name {
			return d.Description
		}
	}
	return ""
}
