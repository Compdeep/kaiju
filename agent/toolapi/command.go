package toolapi

import (
	"context"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Compdeep/kaiju/sandbox"
)

// How a tool starts a program.
//
// Every program a tool starts goes through Command (or CommandDetached), never
// exec.Command, so that one place decides what it may do: the effects the
// step's level allows (package sandbox). The level is the most the step may do
// — the lower of the run's intent and the clearance — not the tool's own
// rating, which for bash comes from matching the command's text and can be
// wrong. A context that carries no level is level 0, so a path that forgets to
// set one gets the least.

type levelKey struct{}
type writableKey struct{}
type engineKey struct{}

/*
 * WithLevel returns a context carrying the most the step it runs may do.
 * param: level - an impact rank (ImpactObserve, ImpactAffect, ImpactControl).
 */
func WithLevel(ctx context.Context, level int) context.Context {
	return context.WithValue(ctx, levelKey{}, level)
}

/*
 * LevelOf returns the level WithLevel set, and false when none was.
 */
func LevelOf(ctx context.Context) (int, bool) {
	if ctx == nil {
		return 0, false
	}
	l, ok := ctx.Value(levelKey{}).(int)
	return l, ok
}

/*
 * ReadsEverything reports whether the step ctx belongs to may read what only
 * the service's own account may (every file, the Security log), and the level
 * that may. The engine's own reads may. A call with no level is held at level
 * 0, as Command and OpenForStep hold it.
 */
func ReadsEverything(ctx context.Context) (bool, int) {
	if ctx != nil && IsEngine(ctx) {
		l, _ := LevelOf(ctx)
		return true, l
	}
	return sandbox.ReadsEverything(level(ctx))
}

// level is the level programs started under ctx run at: 0 when none was set.
func level(ctx context.Context) int {
	l, _ := LevelOf(ctx)
	return l
}

/*
 * ForEngine returns a context for programs the engine starts itself, from its
 * own command rather than a step's, such as a plugin's host: they run as this
 * program, with neither a lock nor root.
 */
func ForEngine(ctx context.Context) context.Context {
	return context.WithValue(ctx, engineKey{}, true)
}

/*
 * ForFixedRead returns the context for a program a tool starts only to read,
 * whose text is fixed: on Windows it runs as this program, elsewhere under
 * ctx's lock as before.
 * desc: Windows' lock cannot read what such a tool is for: WMI answers it
 *       nothing, nor do the TCP connections, and other accounts' processes
 *       show no path. Linux's lock reads as an ordinary account does, so it is
 *       kept there.
 *
 *       Only for a fixed program or script. Nothing of the model's goes into
 *       its text: a value from the model goes in as an argument, an
 *       environment variable or a checked number. A program that runs the
 *       model's text (bash, git) keeps Command's lock.
 */
func ForFixedRead(ctx context.Context) context.Context {
	if runtime.GOOS == "windows" {
		return ForEngine(ctx)
	}
	return ctx
}

// IsEngine reports whether ctx is ForEngine's.
func IsEngine(ctx context.Context) bool {
	e, _ := ctx.Value(engineKey{}).(bool)
	return e
}

/*
 * WithWritable returns a context naming folders a program may still write
 * under when its step may not change files, such as the engine's workspace,
 * where generated code is written and run.
 */
func WithWritable(ctx context.Context, dirs ...string) context.Context {
	return context.WithValue(ctx, writableKey{}, append(Writable(ctx), dirs...))
}

// Writable returns the folders WithWritable named.
func Writable(ctx context.Context) []string {
	d, _ := ctx.Value(writableKey{}).([]string)
	return d
}

// Folders is where a run's relative paths point. One value for every tool, so
// a path means the same file to each of them and to the commands they run.
type Folders struct {
	// Work is the run's working directory: a relative path is read from it
	// and a command starts in it.
	Work string
	// Root is the workspace that holds Work.
	Root string
	// Shared names folders at Root that a relative path starting with one of
	// them means wherever Work is: uploads arrive as "uploads/<thread>/x", and
	// the web interface reads what is written to them.
	Shared []string
}

type foldersKey struct{}

// WithFolders puts the run's folders on ctx.
func WithFolders(ctx context.Context, f Folders) context.Context {
	return context.WithValue(ctx, foldersKey{}, f)
}

// FoldersOf returns the folders WithFolders put on ctx, or none.
func FoldersOf(ctx context.Context) Folders {
	if ctx == nil {
		return Folders{}
	}
	f, _ := ctx.Value(foldersKey{}).(Folders)
	return f
}

// At is path as a full path: kept when absolute, read from Root when it starts
// with a Shared folder, otherwise read from Work; "" is Work itself. With no
// folder to read from it is path cleaned, or "" for "".
func (f Folders) At(path string) string {
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	base := f.Work
	if f.Root != "" {
		first, _, _ := strings.Cut(filepath.ToSlash(filepath.Clean(path)), "/")
		for _, s := range f.Shared {
			if first == s {
				base = f.Root
				break
			}
		}
	}
	if base == "" {
		if path == "" {
			return ""
		}
		return filepath.Clean(path)
	}
	return filepath.Join(base, path)
}

// At is path read from the run's folders (Folders.At), or from fallback when
// the run names none, as for a tool used outside a run.
func At(ctx context.Context, path, fallback string) string {
	f := FoldersOf(ctx)
	if f.Work == "" {
		f = Folders{Work: fallback}
	}
	return f.At(path)
}

/*
 * Limits says what programs started under ctx may and may not do, for a tool
 * to add to the output of a command that failed.
 * return: one sentence, or "" when they may do everything.
 */
func Limits(ctx context.Context) string {
	if IsEngine(ctx) {
		return ""
	}
	return sandbox.Describe(level(ctx))
}

/*
 * Command is exec.CommandContext for a tool, with the effects ctx's level
 * allows.
 * desc: Used exactly like a command from exec.CommandContext. When a lock it
 *       needs cannot be applied, its Err is set and Start returns the reason
 *       without running anything.
 */
func Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	if IsEngine(ctx) {
		return exec.CommandContext(ctx, name, args...)
	}
	return sandbox.Command(ctx, level(ctx), Writable(ctx), name, args...)
}

/*
 * CommandDetached is Command for a program that must outlive the step, such
 * as a server a tool leaves running. ctx gives only the level; it does not end
 * the program.
 */
func CommandDetached(ctx context.Context, name string, args ...string) *exec.Cmd {
	if IsEngine(ctx) {
		return exec.Command(name, args...)
	}
	return sandbox.Detached(level(ctx), Writable(ctx), name, args...)
}
