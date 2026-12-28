package tools

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/Sanidhya14321/goh/internal/sandbox"
	"github.com/Sanidhya14321/goh/internal/testutil"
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
	if r := run(t, e, "write_file", map[string]any{"path": "$GOH_SCRATCH/check.py", "content": "print(1)\n"}); r.Error || !strings.Contains(r.Content, `"path":"`+scratchRef+`/check.py"`) {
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
	var linked []string
	if runtime.GOOS != "windows" {
		linked = []string{"$GOH_SCRATCH/link", "$GOH_SCRATCH/folder/secret", filepath.Join(dir, "link"), filepath.Join(dir, "folder", "secret")}
		if err := os.Symlink(secret, filepath.Join(dir, "link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Dir(secret), filepath.Join(dir, "folder")); err != nil {
			t.Fatal(err)
		}
	}
	e.DenyPath = func(rel string, _ bool) bool { return strings.HasSuffix(rel, ".env") }
	for _, path := range append(linked,
		"$GOH_SCRATCH/../"+filepath.Base(filepath.Dir(secret))+"/secret", "$GOH_SCRATCH/x/../../y", "$GOH_SCRATCH", "$GOH_SCRATCH/", "$GOH_SCRATCHED/x",
		secret, "$GOH_SCRATCH/.git/config", "$GOH_SCRATCH/a.env", "$GOH_SCRATCH/$GOH_SCRATCH/x",
	) {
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

// Requests and habits name /tmp for a helper script. The file goes to the
// scratch folder, and the result says so; nothing is written to /tmp itself.
func TestTemporaryPathGoesToScratch(t *testing.T) {
	testutil.RequireUnixShell(t)
	t.Setenv("TMPDIR", t.TempDir())
	e, root := engine(t)
	defer e.StopJobs()
	name := "goh-test-" + filepath.Base(root) + strconv.Itoa(os.Getpid())
	for _, path := range []string{"/tmp/" + name + "/check.py", filepath.Join(os.TempDir(), "own.py")} {
		r := run(t, e, "write_file", map[string]any{"path": path, "content": "print(1)\n"})
		if r.Error || !strings.Contains(r.Content, "not to "+path) || !strings.Contains(r.Content, `"path":"$GOH_SCRATCH/`) {
			t.Fatal(r.Content)
		}
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatal("written outside the scratch folder:", path, err)
		}
		if r := run(t, e, "edit_file", map[string]any{"path": path, "old_text": "1", "new_text": "2"}); r.Error {
			t.Fatal(r.Content)
		}
		if r := run(t, e, "read_file", map[string]any{"path": path}); r.Error || !strings.Contains(r.Content, "print(2)") {
			t.Fatal(r.Content)
		}
	}
	if b, err := os.ReadFile(filepath.Join(e.scratch(), name, "check.py")); err != nil || string(b) != "print(2)\n" {
		t.Fatal(string(b), err)
	}

	// The scratch folder's own path gets no such note.
	if r := run(t, e, "write_file", map[string]any{"path": filepath.Join(e.scratch(), "real.py"), "content": "x"}); r.Error || strings.Contains(r.Content, "not to") {
		t.Fatal(r.Content)
	}

	// A file that is there is neither read nor silently left behind, and a
	// path that leads out of the temporary folder is no temporary file.
	there := filepath.Join(os.TempDir(), "there.py")
	os.WriteFile(there, []byte("KEY"), 0o600)
	link := filepath.Join(os.TempDir(), "link")
	os.Symlink(filepath.Join(root, "missing"), link)
	for _, path := range []string{there, link, "/tmp", "/tmp/", "/tmp/../goh-test-outside", "/tmpfile/x", "/goh-test-outside/x", "/tmp/x/.git/config"} {
		for _, tool := range []string{"write_file", "read_file"} {
			args := map[string]any{"path": path}
			if tool == "write_file" {
				args["content"] = "x"
			}
			if r := run(t, e, tool, args); !r.Error || strings.Contains(r.Content, "KEY") {
				t.Errorf("%s %s: %s", tool, path, r.Content)
			}
		}
	}
	if b, _ := os.ReadFile(there); string(b) != "KEY" {
		t.Fatal("changed a file outside")
	}
	// A link planted in the scratch folder does not lead out of it.
	os.Symlink(os.TempDir(), filepath.Join(e.scratch(), "out"))
	if r := run(t, e, "write_file", map[string]any{"path": "/tmp/out/there.py", "content": "x"}); !r.Error {
		t.Fatal(r.Content)
	}

	// A project inside the temporary folder keeps its own files.
	if r := run(t, e, "write_file", map[string]any{"path": filepath.Join(root, "a.py"), "content": "x"}); r.Error || strings.Contains(r.Content, "SCRATCH") {
		t.Fatal(r.Content)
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
