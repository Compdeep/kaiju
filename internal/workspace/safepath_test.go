package workspace

import (
	"strings"
	"testing"
)

func TestSafeJoin(t *testing.T) {
	ws := "/home/user/kaiju"
	tests := []struct {
		rel     string
		wantErr string // substring; "" = success
	}{
		{"project/myapp/server.js", ""},
		{"media/video.mp4", ""},
		{"canvas/chart.png", ""},
		// The workspace is the user's own folder on the command line: its files
		// are written, and the gate grades the change.
		{"src/main.go", ""},
		{"README.md", ""},
		{"blueprints/plan.md", "keeps for itself"},
		{"project/../sessions/x/worklog", "keeps for itself"},
		{".kaiju/sessions/x", "keeps for itself"},
		{"SOUL.md", "keeps for itself"},
		{"skills/x/SKILL.md", "keeps for itself"},
		{"/etc/passwd", "absolute paths"},
		{"../../../etc/passwd", "escapes workspace"},
		{"project", ""},
		{"", "the workspace itself"},
	}
	for _, tc := range tests {
		t.Run(tc.rel, func(t *testing.T) {
			got, err := SafeJoin(ws, tc.rel)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error for %q: %v", tc.rel, err)
				}
				if !strings.HasPrefix(got, ws) {
					t.Fatalf("path %q not under workspace: got %q", tc.rel, got)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error for %q, got path %q", tc.rel, got)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %q", tc.wantErr, err.Error())
			}
		})
	}
}
