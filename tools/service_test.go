package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/Compdeep/kaiju/agent/toolapi"
	"os"
	"strings"
	"testing"
	"time"
)

// Stopping a service stops the process it started.
//
// start runs the command through `sh -c` in a session of its own, so the pid on
// the record is the shell's and the command runs as its child. Signalling that
// one pid killed the shell and left the command running — reparented to init,
// still bound to whatever port it had, and no longer named in any registry,
// while the tool reported "stopped".
//
// Those are the orphans freePort exists to clear, and this is where they came
// from: every stop made one, and the next start on the same port killed it by
// searching for whatever held the port. The two covered for each other, which is
// why nothing looked wrong. A service with no port declared was simply left
// running.
//
// The tool had no tests of its own before this one.

func TestStoppingAServiceStopsTheProcess(t *testing.T) {
	s, ws := newTestService(t)

	// The plainest command there is. /bin/sh forks it rather than execing it —
	// measured, not assumed — so the shell the tool records is not the process
	// doing the work. Nothing here is arranged to make that true.
	msg, err := s.start(context.Background(), map[string]any{
		"name": "web", "command": "sleep 300", "workdir": ws,
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	var started struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(msg.Data, &started); err != nil {
		t.Fatalf("read start payload: %v", err)
	}

	// The fork is not instant. Wait for it rather than reading /proc once and
	// concluding there is no child to strand.
	var children []int
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if children = childrenOf(started.PID); len(children) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(children) == 0 {
		t.Fatal("the shell never started the command")
	}
	// Kept so a failure does not leave the process behind, which is the whole
	// subject of the test.
	t.Cleanup(func() {
		for _, pid := range children {
			_ = killProcessTree(pid)
		}
	})

	if _, err := s.stop(map[string]any{"name": "web"}); err != nil {
		t.Fatalf("stop: %v", err)
	}

	for _, pid := range children {
		if processIsAlive(pid) {
			t.Errorf("stop reported the service stopped and pid %d is still running. "+
				"It is the command itself: the shell was signalled and the process it "+
				"started outlived it, still holding whatever port it bound", pid)
		}
	}
}

// A service that has already gone is not an error to stop, and stopping it does
// not go looking for a process group that is no longer there.
func TestStoppingAServiceThatHasAlreadyDiedIsQuiet(t *testing.T) {
	s, ws := newTestService(t)

	msg, err := s.start(context.Background(), map[string]any{
		"name": "web", "command": "sleep 300", "workdir": ws,
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	var started struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(msg.Data, &started); err != nil {
		t.Fatalf("read start payload: %v", err)
	}

	if _, err := s.stop(map[string]any{"name": "web"}); err != nil {
		t.Fatalf("first stop: %v", err)
	}
	if _, err := s.stop(map[string]any{"name": "web"}); err != nil {
		t.Errorf("stopping an already-stopped service reported an error: %v", err)
	}
}

// ── helpers ────────────────────────────────────────────────────────────────

// newTestService builds a service manager over a temporary workspace, stops its
// health loop when the test ends, and kills anything it started. The loop is the
// only thing the manager starts on its own and nothing else stops it.
func newTestService(t *testing.T) (*Service, string) {
	t.Helper()
	ws := t.TempDir()
	s := NewService(ws)
	t.Cleanup(s.StopPolling)
	t.Cleanup(func() {
		recs, err := s.loadRegistry()
		if err != nil {
			return
		}
		for _, r := range recs {
			if r.PID > 1 {
				_ = killProcessTree(r.PID)
			}
		}
		// waitFor writes the registry when each process ends. Let it finish
		// before the workspace is removed, or the removal races the write.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			recs, _ := s.loadRegistry()
			pending := false
			for _, r := range recs {
				if r.PID > 1 && r.Exit == "" {
					pending = true
				}
			}
			if !pending {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
	return s, ws
}

// childrenOf lists the immediate children of pid, or nothing when it is gone.
func childrenOf(pid int) []int {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", pid, pid))
	if err != nil {
		return nil
	}
	var out []int
	for _, f := range strings.Fields(string(data)) {
		var child int
		if _, err := fmt.Sscanf(f, "%d", &child); err == nil {
			out = append(out, child)
		}
	}
	return out
}

// A service nobody registered is an answer, not a failure.
//
// Asking about one is how a caller finds out whether it is there, and every action
// that names a service raised a Go error instead — which ends the step and takes the
// answer with it.
func TestServiceOnANameThatIsNotRegistered(t *testing.T) {
	svc := NewService(t.TempDir())
	for _, action := range []string{"status", "logs", "stop", "restart", "remove"} {
		msg, err := svc.ExecuteTyped(context.Background(),
			map[string]any{"action": action, "name": "no-such-service"})
		if err != nil {
			t.Errorf("%s returned a Go error rather than a result: %v", action, err)
			continue
		}
		if msg.Status != toolapi.StatusEmpty {
			t.Errorf("%s = %q, want empty", action, msg.Status)
		}
		if !strings.Contains(msg.Detail, "no-such-service") {
			t.Errorf("%s does not name the service: %q", action, msg.Detail)
		}
	}
}

// A service that ends is collected, and how it ended is on its record.
//
// start used to release the process and never wait on it, so a command that
// ended stayed a zombie under the server and its exit code was never read:
// status said "crashed" and nothing more. A run asked why a sender stopped had
// nothing to go on.
func TestAServiceThatEndsSaysHowItEnded(t *testing.T) {
	s, ws := newTestService(t)

	msg, err := s.start(context.Background(), map[string]any{
		"name": "sender", "command": "exit 3", "workdir": ws,
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	var started struct {
		PID int `json:"pid"`
	}
	if err := json.Unmarshal(msg.Data, &started); err != nil {
		t.Fatalf("read start payload: %v", err)
	}

	var status struct {
		Status   string `json:"status"`
		Exit     string `json:"exit"`
		ExitedAt string `json:"exited_at"`
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err := s.status(map[string]any{"name": "sender"})
		if err != nil {
			t.Fatalf("status: %v", err)
		}
		if err := json.Unmarshal(got.Data, &status); err != nil {
			t.Fatalf("read status payload: %v", err)
		}
		if status.Exit != "" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if status.Status != "crashed" {
		t.Errorf("status word is %q, want crashed for a non-zero exit", status.Status)
	}
	if status.Exit != "exit status 3" {
		t.Errorf("status says the service ended with %q, want %q", status.Exit, "exit status 3")
	}
	if status.ExitedAt == "" {
		t.Error("status gives no time the service ended")
	}
	if _, err := os.Stat(fmt.Sprintf("/proc/%d", started.PID)); err == nil {
		t.Errorf("pid %d is still in the process table: the service was never collected "+
			"and is a zombie under the server", started.PID)
	}
}

// The status word says how a service ended, not only that its pid is gone.
//
// Every end read "crashed": a script that finished, one that failed and one
// that was killed looked the same.
func TestTheStatusWordSaysHowAServiceEnded(t *testing.T) {
	cases := []struct {
		rec   ServiceRecord
		alive bool
		want  string
	}{
		{ServiceRecord{Status: "running"}, true, "running"},
		{ServiceRecord{Status: "stopped", Exit: "signal: terminated"}, false, "stopped"},
		{ServiceRecord{Status: "running", Exit: "exit status 0"}, false, "exited"},
		{ServiceRecord{Status: "running", Exit: "exit status 1"}, false, "crashed"},
		{ServiceRecord{Status: "running", Exit: "signal: killed"}, false, "crashed"},
		// Started by an earlier server: nothing here could wait on it.
		{ServiceRecord{Status: "running"}, false, "ended"},
		// reapDead saved a word before waitFor wrote the exit; the exit wins.
		{ServiceRecord{Status: "ended", Exit: "exit status 0"}, false, "exited"},
	}
	for _, c := range cases {
		if got := c.rec.state(c.alive); got != c.want {
			t.Errorf("status %q, exit %q, alive %v: got %q, want %q",
				c.rec.Status, c.rec.Exit, c.alive, got, c.want)
		}
	}
}

// A restart keeps a service's auto_restart.
//
// restart started the service again from its command, workdir and port and
// left auto_restart out, so after one restart the health loop no longer
// brought the service back when it died.
func TestARestartKeepsAutoRestart(t *testing.T) {
	s, ws := newTestService(t)

	if _, err := s.start(context.Background(), map[string]any{
		"name": "web", "command": "sleep 300", "workdir": ws, "auto_restart": true,
	}); err != nil {
		t.Fatalf("start: %v", err)
	}
	if _, err := s.restart(context.Background(), map[string]any{"name": "web"}); err != nil {
		t.Fatalf("restart: %v", err)
	}
	rec, _, _, err := s.findRecord("web")
	if err != nil || rec == nil {
		t.Fatalf("no record after restart: %v", err)
	}
	if !rec.AutoRestart {
		t.Error("the restarted service lost auto_restart, so the health loop will not bring it back when it dies")
	}
	if _, err := s.stop(map[string]any{"name": "web"}); err != nil {
		t.Fatalf("stop: %v", err)
	}
}
