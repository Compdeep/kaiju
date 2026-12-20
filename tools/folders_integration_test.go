package tools

import (
	"archive/zip"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Compdeep/kaiju/agent/toolapi"
)

// One conversation's run on a server, end to end through the real tools and a
// real shell (workspace-plan.md): a relative path means one file to every tool
// and to the commands they run, uploads are read by the path the web client
// sends, and kaiju's own folders are refused.
//
// Before, compute put project/<session>/ in front of relative paths while the
// other tools read them from the workspace root, and bash ran in the root: a
// file one step wrote was not where the next looked (chat 554d9311,
// 2026-12-20).
func TestOneConversationsFoldersThroughTheRealTools(t *testing.T) {
	ws := t.TempDir()
	work := filepath.Join(ws, "project", "s1")
	for _, d := range []string{work, filepath.Join(ws, "uploads", "s1")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ws, "uploads", "s1", "note.txt"), []byte("from the upload"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := toolapi.WithFolders(controlStep(), toolapi.Folders{
		Work: work, Root: ws, Shared: []string{"uploads", "canvas", "media", "project"},
	})
	run := func(tool interface {
		ExecuteTyped(context.Context, map[string]any) (toolapi.ToolMessage, error)
	}, params map[string]any) toolapi.ToolMessage {
		t.Helper()
		msg, err := tool.ExecuteTyped(ctx, params)
		if err != nil {
			t.Fatalf("%v: %v", params, err)
		}
		return msg
	}

	// The upload, by the path the web client sends.
	if m := run(NewFileRead(ws), map[string]any{"path": "uploads/s1/note.txt"}); !strings.Contains(m.Content, "from the upload") {
		t.Fatalf("upload read = %+v", m)
	}

	// Written relative, it lands in the conversation's folder...
	if m := run(NewFileWrite(WorkspaceDefault(ws)), map[string]any{"path": "app/out.txt", "content": "written"}); m.Status != toolapi.StatusOK {
		t.Fatalf("write = %+v", m)
	}
	if _, err := os.Stat(filepath.Join(work, "app", "out.txt")); err != nil {
		t.Fatalf("the write is not in the working directory: %v", err)
	}
	// ...and a command started there finds it by the same path.
	if m := run(NewBash("", ws), map[string]any{"command": "cat app/out.txt && pwd"}); !strings.Contains(m.Content, "written") || !strings.Contains(m.Content, work) {
		t.Fatalf("bash did not run in the working directory or did not find the file: %+v", m)
	}
	// file_list with no path lists the working directory.
	if m := run(NewFileList(ws), map[string]any{}); !strings.Contains(m.Content+renderData(m), "app") {
		t.Fatalf("file_list of the working directory = %+v", m)
	}

	// An archive of the upload, named as given, read back by the same path.
	if m := run(NewArchive(ws), map[string]any{"action": "create", "archive_path": "bundle.zip", "format": "zip", "files": []any{"uploads/s1"}}); m.Status != toolapi.StatusOK {
		t.Fatalf("archive create = %+v", m)
	}
	zr, err := zip.OpenReader(filepath.Join(work, "bundle.zip"))
	if err != nil {
		t.Fatalf("the archive is not in the working directory: %v", err)
	}
	defer zr.Close()
	if len(zr.File) != 1 || zr.File[0].Name != "uploads/s1/note.txt" {
		t.Fatalf("archive entries = %v, want uploads/s1/note.txt", zr.File)
	}

	// kaiju's own folders at the workspace root stay refused when named in
	// full. A relative "sessions/x" is a folder of the conversation's own,
	// not kaiju's, and lands there.
	m, err := NewFileWrite(WorkspaceDefault(ws)).ExecuteTyped(ctx, map[string]any{
		"path": filepath.Join(ws, "sessions", "s1", "worklog"), "content": "x"})
	if err == nil && m.Status == toolapi.StatusOK {
		t.Error("a write to kaiju's sessions folder was allowed")
	}
	run(NewFileWrite(WorkspaceDefault(ws)), map[string]any{"path": "sessions/x.txt", "content": "mine"})
	if _, err := os.Stat(filepath.Join(work, "sessions", "x.txt")); err != nil {
		t.Errorf("a relative sessions/ path did not land in the conversation's folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(ws, "sessions", "x.txt")); err == nil {
		t.Error("a relative sessions/ path landed in kaiju's own folder")
	}
}

func renderData(m toolapi.ToolMessage) string {
	b, _ := json.Marshal(m.Data)
	return string(b)
}
