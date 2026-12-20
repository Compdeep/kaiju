package workspace

import (
	"fmt"
	"path/filepath"
	"strings"
)

// Protected names the workspace's own top-level entries that a step never
// writes: kaiju's metadata folders (MetadataDir is the workspace on a server
// and .kaiju/ on the command line), and the agent's own instructions and
// skills. See workspace-plan.md.
//
// It replaced a list of the only folders a step could write, which on the
// command line, where the workspace is the user's own folder, refused the
// user's own files (src/main.go). Everything else in the workspace may be
// written; a write outside it is graded by the gate.
var Protected = []string{".kaiju", "blueprints", "sessions", "fetched", "output", "skills", "AGENTS.md", "SOUL.md", "USER.md"}

// SafeJoin resolves relPath against workspace and refuses a path outside it
// or in a Protected entry. Returns the cleaned absolute path or an error.
//
// Blocks:
//   - absolute paths (/etc/passwd)
//   - ../ escapes (project/../../etc → rejected)
//   - writes into a Protected entry (sessions/, .kaiju/, SOUL.md)
//
// The last line of defence against a step writing kaiju's own state: prompt
// rules alone did not hold (a coder step overwrote cmd/kaiju/main.go on
// 2026-04-18, when the workspace was kaiju's source tree; that is the user's
// folder on the command line now, and the gate grades a change to it).
func SafeJoin(workspace, relPath string) (string, error) {
	if filepath.IsAbs(relPath) {
		return "", fmt.Errorf("absolute paths are not allowed (got %q) — use a workspace-relative path", relPath)
	}
	if workspace == "" {
		return "", fmt.Errorf("workspace is not configured")
	}

	abs, err := Within(workspace, relPath)
	if err != nil {
		return "", fmt.Errorf("path escapes workspace: %w", err)
	}
	wsClean := filepath.Clean(workspace)

	rel, err := filepath.Rel(wsClean, abs)
	if err != nil {
		return "", fmt.Errorf("compute relative path: %w", err)
	}
	rel = filepath.ToSlash(rel)

	if rel == "." {
		return "", fmt.Errorf("%q is the workspace itself, not a file in it", relPath)
	}
	first, _, _ := strings.Cut(rel, "/")
	for _, p := range Protected {
		if first == p {
			return "", fmt.Errorf("%q is in %s, which kaiju keeps for itself; write somewhere else", relPath, p)
		}
	}
	return abs, nil
}

// Within joins relPath onto root and refuses a result outside root.
//
// A bare prefix test is not enough: root "/w" is a prefix of "/w-other", so
// "../w-other/x" would pass one. This compares whole path elements. A
// leading slash on relPath is read as relative to root, which is how a URL
// path arrives. Within applies no zone rules, which is SafeJoin's addition.
func Within(root, relPath string) (string, error) {
	if root == "" {
		return "", fmt.Errorf("no folder is configured")
	}
	rootClean := filepath.Clean(root)
	abs := filepath.Clean(filepath.Join(rootClean, relPath))
	if abs != rootClean && !strings.HasPrefix(abs, rootClean+string(filepath.Separator)) {
		return "", fmt.Errorf("%q resolves outside %s", relPath, rootClean)
	}
	return abs, nil
}

// Resolve is SafeJoin with the workspace treated as a default location rather
// than a boundary.
//
// A relative path is resolved exactly as SafeJoin resolves it: under the
// workspace, no escapes, inside an allowed zone. A path with a root is taken as
// given — but only once it is established to be outside the workspace. One that
// lands inside gets the zone rules too, so the protection that motivated them
// cannot be stepped around by writing the same file absolutely.
//
// Why the boundary moved: a request to change something that already exists
// elsewhere — a service configuration, a repository, a file the user named by
// its full path — was refused, and the refusal told the caller to write a
// workspace-relative path instead, which for that request produces a file that
// does nothing. Meanwhile bash could write the same location unexamined, so the
// rule bound the route that records what it touched and left the one that does
// not. A write outside the workspace is graded by the gate, which can see the
// intent and clearance a path rule cannot.
func Resolve(workspace, path string) (string, error) {
	if !filepath.IsAbs(path) {
		return SafeJoin(workspace, path)
	}
	abs := filepath.Clean(path)
	if workspace == "" {
		return abs, nil
	}
	wsClean := filepath.Clean(workspace)
	if abs == wsClean || strings.HasPrefix(abs, wsClean+string(filepath.Separator)) {
		// Inside the workspace: same rules as any other workspace path, so the
		// agent cannot reach its own source tree by spelling the path in full.
		rel, err := filepath.Rel(wsClean, abs)
		if err != nil {
			return "", fmt.Errorf("compute relative path: %w", err)
		}
		return SafeJoin(workspace, filepath.ToSlash(rel))
	}
	return abs, nil
}
