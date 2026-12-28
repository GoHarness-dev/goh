package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Small models leave out or garble the 64-character hash: in a local
// benchmark that was half of all failed calls. An edit without one is checked
// against the version the session last read or wrote, never left unchecked.
func TestEditUsesLastReadVersion(t *testing.T) {
	root := t.TempDir()
	e, err := New(root, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "a.txt")
	run := func(name string, args map[string]any) Result {
		b, _ := json.Marshal(args)
		return e.Execute(context.Background(), name, b)
	}
	put := func(s string) {
		if err := os.WriteFile(file, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := func(step string, r Result, failure, content string) {
		t.Helper()
		if r.Error != (failure != "") || !strings.Contains(r.Content, failure) {
			t.Fatalf("%s: %+v, want failure %q", step, r, failure)
		}
		if b, _ := os.ReadFile(file); string(b) != content {
			t.Fatalf("%s: file is %q, want %q", step, b, content)
		}
	}
	edit := map[string]any{"path": "a.txt", "old_text": "one", "new_text": "two"}
	write := map[string]any{"path": "a.txt", "content": "three\n"}

	put("one\n")
	want("edit before reading", run("edit_file", edit), "was not read in this session", "one\n")
	want("write before reading", run("write_file", write), "was not read in this session", "one\n")

	run("read_file", map[string]any{"path": "a.txt"})
	want("edit after reading", run("edit_file", edit), "", "two\n")
	want("write after own edit", run("write_file", write), "", "three\n")

	patch := map[string]any{"patchText": "*** Begin Patch\n*** Update File: a.txt\n@@\n-three\n+one\n*** End Patch",
		"expected_sha256": map[string]string{"a.txt": hash([]byte("three\n"))}}
	want("patch", run("apply_patch", patch), "", "one\n")
	want("edit after own patch", run("edit_file", edit), "", "two\n")

	put("changed by someone else\n")
	want("edit after an outside change", run("edit_file", edit), "stale file", "changed by someone else\n")
	want("write after an outside change", run("write_file", write), "stale file", "changed by someone else\n")
	want("create over it", run("create_file", write), "already exists", "changed by someone else\n")

	run("read_file", map[string]any{"path": "a.txt"})
	write["expected_sha256"] = strings.Repeat("0", 64)
	want("wrong explicit hash", run("write_file", write), "stale file", "changed by someone else\n")
}

// A refusal carries the current text, so the next call can succeed, but only
// once the caller confirms the model got it. A file the user's rules deny is
// never quoted, nor is a long one.
func TestRefusedEditShowsContent(t *testing.T) {
	root := t.TempDir()
	e, err := New(root, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e.DenyPath = func(rel string, _ bool) bool { return rel == "secret.txt" }
	refuse := func(path, body string) *UnseenError {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, path), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(map[string]any{"path": path, "content": "new\n"})
		_, _, err := e.Prepare("write_file", raw)
		var u *UnseenError
		if !errors.As(err, &u) {
			t.Fatalf("%s: %v", path, err)
		}
		return u
	}
	u := refuse("a.txt", "current text\n")
	if !strings.Contains(u.Error(), "current text") {
		t.Fatal(u)
	}
	if _, _, err := e.Prepare("write_file", json.RawMessage(`{"path":"a.txt","content":"new\n"}`)); err == nil {
		t.Fatal("allowed before the refusal was delivered")
	}
	e.MarkSeen(u)
	if r := e.Execute(context.Background(), "write_file", json.RawMessage(`{"path":"a.txt","content":"new\n"}`)); r.Error {
		t.Fatal(r.Content)
	}
	for path, body := range map[string]string{"secret.txt": "hidden\n", "long.txt": strings.Repeat("hidden\n", 4000)} {
		u := refuse(path, body)
		e.MarkSeen(u)
		if strings.Contains(u.Error(), "hidden") || e.lastSeen(path) != "" {
			t.Fatalf("%s: %.200s", path, u.Error())
		}
	}
}
