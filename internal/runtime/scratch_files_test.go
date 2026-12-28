package runtime

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sanidhya14321/goh/internal/core"
)

// A script in the scratch folder is no change to the project: it gets no
// checkpoint, is not listed as a changed file and leaves an earlier check valid.
func TestScratchFileIsNoProjectChange(t *testing.T) {
	a, root := testAgent(t)
	a.Config.Snapshots = true
	a.Approve = func(context.Context, core.Permission) (core.Decision, error) { return core.Decision{Allow: true}, nil }
	defer a.Tools.StopJobs()
	steps := [][]core.Call{
		{toolCall("1", "write_file", map[string]any{"path": "a.txt", "content": "x\n"})},
		{toolCall("2", "shell", map[string]any{"command": "test -f a.txt"})},
		{toolCall("3", "write_file", map[string]any{"path": "$GOH_SCRATCH/check.py", "content": "print(1)\n"})},
	}
	a.Provider = scripted(steps...)
	status, err := a.Run(context.Background(), "write a.txt")
	if status != "completed" || err != nil {
		t.Fatal(status, err)
	}
	for _, m := range a.History {
		if m.ToolCallID == "3" && (strings.Contains(m.Content, "snapshot_id") || strings.Contains(m.Content, `"error":true`) || !strings.Contains(m.Content, "GOH_SCRATCH") || !strings.Contains(m.Content, "/check.py")) {
			t.Error("scratch result:", m.Content)
		}
	}
	if len(a.changedPaths) != 1 || a.changedPaths[0] != "a.txt" {
		t.Error("changed files:", a.changedPaths)
	}
	if !a.verifiedAfterChange {
		t.Error("the scratch file undid the check of a.txt")
	}
	if entries, _ := os.ReadDir(root); len(entries) != 1 {
		t.Error("project files:", entries)
	}
	if points, err := a.Checkpoints(); err != nil || len(points) != 1 {
		t.Error("checkpoints:", points, err)
	}
}

func TestScratchFileAccess(t *testing.T) {
	a, _, ask := accessHarness(t)
	defer a.Tools.StopJobs()
	// A temporary path stands for the scratch folder and needs the same level.
	paths := []string{"$GOH_SCRATCH/check.py", filepath.Join(os.TempDir(), "elsewhere.py")}
	for _, path := range paths {
		if asked, _ := ask("write_file", map[string]string{"path": path, "content": "x"}); !asked {
			t.Error("written without asking at the ask level:", path)
		}
	}
	a.SetSessionAccess(core.AccessEdits)
	for _, path := range paths {
		if asked, _ := ask("write_file", map[string]string{"path": path, "content": "x"}); asked {
			t.Error("asked although edits are allowed:", path)
		}
	}
	out := map[string]string{"path": filepath.Join(filepath.VolumeName(a.Store.Project)+string(os.PathSeparator), "goh-outside", "x.py"), "content": "x"}
	if asked, _ := ask("write_file", out); !asked {
		t.Error("a path outside both folders was allowed")
	}
}

// A file written into a new folder gets a checkpoint like any other.
func TestNewFolderFileHasCheckpoint(t *testing.T) {
	a, root := testAgent(t)
	a.Config.Snapshots, a.Config.SnapshotsStrict = true, true
	a.Approve = func(context.Context, core.Permission) (core.Decision, error) { return core.Decision{Allow: true}, nil }
	a.Provider = scripted([]core.Call{toolCall("1", "write_file", map[string]any{"path": "out/sub/a.txt", "content": "x\n"})})
	if status, err := a.Run(context.Background(), "write it"); status != "completed" || err != nil {
		t.Fatal(status, err)
	}
	if _, err := os.Stat(filepath.Join(root, "out/sub/a.txt")); err != nil {
		t.Fatal(err)
	}
	if points, err := a.Checkpoints(); err != nil || len(points) != 1 || filepath.ToSlash(points[0].Files[0]) != "out/sub/a.txt" {
		t.Fatal(points, err)
	}
}
