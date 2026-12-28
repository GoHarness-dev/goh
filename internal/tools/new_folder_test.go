package tools

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWriteFileCreatesMissingFolders(t *testing.T) {
	e, root := engine(t)
	defer e.StopJobs()
	if r := run(t, e, "write_file", map[string]any{"path": "out/2026/report.json", "content": "{}\n"}); r.Error {
		t.Fatal(r.Content)
	}
	if b, err := os.ReadFile(filepath.Join(root, "out/2026/report.json")); err != nil || string(b) != "{}\n" {
		t.Fatal(string(b), err)
	}
	if r := run(t, e, "write_file", map[string]any{"path": "$GOH_SCRATCH/lib/a.py", "content": "x"}); r.Error {
		t.Error(r.Content)
	}
}

// The folders are made inside the boundary only, and only for a new file.
func TestNewFoldersKeepTheBoundary(t *testing.T) {
	e, root := engine(t)
	outside := t.TempDir()
	os.WriteFile(filepath.Join(root, "file"), []byte("x"), 0o600)
	os.Mkdir(filepath.Join(root, "real"), 0o700)
	if runtime.GOOS != "windows" {
		for link, target := range map[string]string{"link": outside, "inner": "real"} {
			if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
				t.Fatal(err)
			}
		}
	}
	e.DenyPath = func(rel string, _ bool) bool { return path.Dir(rel) == "denied/new" }
	calls := []map[string]any{
		{"path": "../new/a.txt"}, {"path": "new/../../a.txt"}, {"path": filepath.Join(filepath.VolumeName(root)+string(os.PathSeparator), "goh-outside", "new", "a.txt")},
		{"path": "file/new/a.txt"},
		{"path": "sub/.git/hooks/pre-commit"}, {"path": "denied/new/a.txt"},
		{"path": "gone/a.txt", "expected_sha256": hash(nil)},
	}
	for _, link := range links() {
		calls = append(calls, map[string]any{"path": link + "/new/a.txt"})
	}
	for _, args := range calls {
		args["content"] = "x"
		raw, _ := json.Marshal(args)
		if r := e.Execute(t.Context(), "write_file", raw); !r.Error {
			t.Errorf("%v: %s", args["path"], r.Content)
		}
	}
	if r := run(t, e, "create_file", map[string]any{"path": "gone/a.txt", "content": "x"}); !r.Error {
		t.Error("create_file promises that the folder must exist")
	}
	for dir, want := range map[string]int{outside: 0, filepath.Join(root, "real"): 0, root: 2 + len(links())} {
		if entries, _ := os.ReadDir(dir); len(entries) != want {
			t.Errorf("%s: %v", dir, entries)
		}
	}
}

func links() []string {
	if runtime.GOOS == "windows" {
		return nil
	}
	return []string{"link", "inner"}
}

// A write that fails leaves no empty folders behind.
func TestFailedWriteRemovesItsFolders(t *testing.T) {
	_, root := engine(t)
	r, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	os.Mkdir(filepath.Join(root, "kept"), 0o700)
	made, err := makeFolders(r, "kept/a/b")
	if err != nil || len(made) != 2 {
		t.Fatal(made, err)
	}
	removeFolders(r, made)
	if entries, _ := os.ReadDir(filepath.Join(root, "kept")); len(entries) != 0 {
		t.Fatal(entries)
	}
	if _, err := os.Stat(filepath.Join(root, "kept")); err != nil {
		t.Fatal("removed a folder that was there before")
	}
}

// File tools expand no shell path, so "$TMPDIR/x" must not become a project
// folder of that name. Web frameworks do name route folders "$id".
func TestUnexpandedPathMakesNoFolder(t *testing.T) {
	e, root := engine(t)
	write := func(path string) Result {
		return run(t, e, "write_file", map[string]any{"path": path, "content": "x"})
	}
	for _, path := range []string{"$TMPDIR/a", "${HOME}/a/b", "~/a", "./~/a", "$GOH_SCRATCHX/a", "$MY_DIR2/a", filepath.Join(root, "$HOME", "a")} {
		if r := write(path); !r.Error || !strings.Contains(r.Content, "not expanded") || !strings.Contains(r.Content, scratchRef+"/") {
			t.Errorf("%s: %s", path, r.Content)
		}
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatal(entries)
	}
	os.Mkdir(filepath.Join(root, "$HOME"), 0o700)
	for _, path := range []string{"$HOME/a", "$HOME/new/a", "$id/a", "$userId/a", "${id}/a", "routes/$ID/a", "~draft/a", "$/a"} {
		if r := write(path); r.Error {
			t.Errorf("%s: %s", path, r.Content)
		}
	}
}
