package tools

import (
	"archive/zip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Compdeep/kaiju/agent/toolapi"
)

// Below control archive writes only into its step's workspace, a symlink in it
// included: no lock holds its own code, and extraction is a way to put files
// anywhere. At control it extracts anywhere.
func TestArchiveWritesOnlyIntoTheWorkspaceBelowControl(t *testing.T) {
	work, elsewhere := t.TempDir(), t.TempDir()
	zipPath := filepath.Join(work, "x.zip")
	f, err := os.Create(zipPath)
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("f.txt")
	w.Write([]byte("x"))
	zw.Close()
	f.Close()
	if err := os.Symlink(elsewhere, filepath.Join(work, "link")); err != nil {
		t.Fatal(err)
	}

	step := toolapi.WithWritable(toolapi.WithLevel(context.Background(), toolapi.ImpactAffect), work)
	extract := func(ctx context.Context, dest string) toolapi.ToolMessage {
		msg, err := NewArchive("").ExecuteTyped(ctx, map[string]any{"action": "extract", "archive_path": zipPath, "dest": dest})
		if err != nil {
			t.Fatalf("extract into %s: %v", dest, err)
		}
		return msg
	}
	if msg := extract(step, filepath.Join(work, "out")); msg.Status != toolapi.StatusOK {
		t.Errorf("into the workspace: %s", msg.Status)
	}
	for _, dest := range []string{elsewhere, filepath.Join(work, "link")} {
		if msg := extract(step, dest); msg.Status != toolapi.StatusError {
			t.Errorf("into %s at 100: %s, want refused", dest, msg.Status)
		}
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
		t.Fatalf("extracted outside the workspace at 100: %v", entries)
	}
	if msg := extract(toolapi.WithLevel(context.Background(), toolapi.ImpactControl), elsewhere); msg.Status != toolapi.StatusOK {
		t.Errorf("at control: %s", msg.Status)
	}
}

// A relative archive_path is read from the workspace, as the file tools read
// one, not from the directory the process started in.
func TestArchiveReadsARelativePathFromTheWorkspace(t *testing.T) {
	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, "uploads", "t1"), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(work, "uploads", "t1", "x.zip"))
	if err != nil {
		t.Fatal(err)
	}
	zw := zip.NewWriter(f)
	w, _ := zw.Create("inside.txt")
	w.Write([]byte("x"))
	zw.Close()
	f.Close()

	msg, err := NewArchive(work).ExecuteTyped(context.Background(), map[string]any{
		"action": "list", "archive_path": "uploads/t1/x.zip",
	})
	if err != nil || msg.Status != toolapi.StatusOK {
		t.Fatalf("list: %v %+v", err, msg)
	}
}

// A relative name in the file list is read from the workspace, as archive_path
// is, and the entry keeps the name given: an archive made from an upload does
// not carry the server's directory layout (chat 554d9311, 2026-12-20).
func TestArchiveCreateReadsTheWorkspaceAndNamesEntriesAsGiven(t *testing.T) {
	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, "uploads", "t"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "uploads", "t", "x.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	step := toolapi.WithWritable(toolapi.WithLevel(context.Background(), toolapi.ImpactAffect), work)
	for _, format := range []string{"zip", "tar.gz"} {
		out := "out." + format
		msg, err := NewArchive(work).ExecuteTyped(step, map[string]any{
			"action": "create", "archive_path": out, "format": format, "files": []any{"uploads/t"}})
		if err != nil || msg.Status != toolapi.StatusOK {
			t.Fatalf("%s: create = %+v, %v", format, msg, err)
		}
		list, err := NewArchive(work).ExecuteTyped(step, map[string]any{
			"action": "list", "archive_path": out, "format": format})
		if err != nil {
			t.Fatalf("%s: list: %v", format, err)
		}
		listed := fmt.Sprint(list.Content, list.Data)
		if !strings.Contains(listed, "uploads/t/x.txt") || strings.Contains(listed, work) {
			t.Errorf("%s: entries = %s, want uploads/t/x.txt and no workspace path", format, listed)
		}
	}
}
