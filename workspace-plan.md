# Workspace and working directory: plan

Status: built 2026-12-20, uncommitted; tested by unit tests and one
integration test through the real tools and shell
(tools/folders_integration_test.go); not yet run against a live model.
Written after the review of the chat 554d9311 fixes.

## Why

Each tool and each model stage has its own idea of where a relative path
points. Most agree on the workspace root; `edit_file`/compute add a session
prefix on top of that; `git` uses the process's own folder; the architect's
commands run in a third place. The models are never told an absolute folder,
so they cannot tell which of these they are in. Each mismatch below costs a
failed step, a file written in the wrong place, or a refusal.

The aim is consolidation: one meaning for a relative path, one place that
resolves it, one block that tells every stage where it is. Less code than now,
not more.

## The issues, numbered

Checked against the code: 1, 2, 4. The rest come from a full read of every
stage (2026-12-20) and are checked when their step is built.

1. `edit_file`/compute prefix workspace paths a second time
   (`agent/compute.go:879`, `:1037`). Outside the command line, a relative
   path not already under `project/<session>/` gets it added:
   `project/api/server.js` becomes `project/<session>/project/api/server.js`,
   `uploads/<session>/x.md` becomes `project/<session>/uploads/<session>/x.md`.
   The coder is told the real file does not exist and writes a new one or
   refuses. Every prompt example teaches the paths that get prefixed.
2. Architect projects are written in one folder and run in another. Files go
   to `project/<session>/webapp/…`; setup, `execute`, checks and services run
   from the workspace with `cd project/webapp`. Installs and runs see none of
   the files.
3. The architect is told to give absolute paths but is never given one.
4. On the command line the write zones (`project`, `media`, `canvas`,
   `blueprints`, `uploads`; `internal/workspace/safepath.go:13`) refuse
   ordinary files in the user's folder, such as `src/main.go`.
5. `git` reads paths from the process's folder, not the workspace
   (`tools/git.go:189`). On the server that is wherever the service started.
6. No stage is told its session id, so the planner cannot name its own
   uploads or project folder, and the file tree shows every session's folders.
7. The workspace layout given to the planner names `sessions/` and
   `blueprints/` at the root; on the command line they are in `.kaiju/`.
8. The file tree leaves out images, PDFs and Office files, so an upload of
   one cannot be found after the turn it was attached on.
9. The layout and the tree are given only when compute is among the
   planner's tools.
10. Upload paths reach the stages only on the upload turn (the
    `[attached files]` lines are stripped before the message is stored), and
    preflight drops paths copied from them on a first turn
    (`agent/preflight.go:769`). In chat mode the chat model never sees them.
11. The tree depth (5) stops before the files of a project at
    `project/<session>/<app>/src/`; Holmes's depth 3 stops at the app.
12. Holmes is given an absolute blueprint path inside `.kaiju/` while its
    prompt calls `.kaiju/` out of scope.
13. No stage is given the absolute workspace or working folder.

## Terms

- **Workspace**: the folder steps may write in without extra clearance. A
  write outside it is graded by the gate, as now. Server:
  `~/.kaiju/workspace` (configurable). Command line: the folder `kaiju` was
  started in.
- **Working directory**: where this conversation's work lives. Every relative
  path in a tool parameter, in code a coder writes, and in a run command means
  a path under it, and every command runs in it. Command line: the same folder
  as the workspace. Server: `<workspace>/project/<session>/`.
- **Engine folders**: what the engine writes for itself: `blueprints/`,
  `sessions/`, `fetched/`, `output/`, the worklog and interfaces files.
  Command line: `.kaiju/`. Server: at the workspace root (today's layout,
  kept). Steps never write there; a model reaches a file in them only through
  the field of the step that produced it (`output_path`, `full_content_path`,
  a blueprint ref).
- **Uploads**: `<workspace>/uploads/<session>/`, written by the upload
  handler. Kept where they are.
- **Shared output**: `canvas/` and `media/` at the workspace root, which the
  web interface reads.

## Rules

1. **One resolver.** A path is absolute, or relative to the working
   directory. Nothing else adds a prefix or guesses a project root.
   `toolapi.At(ctx, path)` does it for every tool: file tools, `archive`,
   `office_extract`, `image_read`, `git`, service `workdir`, and the
   `edit_file`/compute destination. Then the existing boundary check.
2. **Commands run in the working directory.** bash's folder comes from the run,
   so `python3 x.py` finds `x.py` without rewriting the command.
3. **Writes.** Allowed without clearance: inside the working directory, this
   conversation's uploads, `canvas/`, `media/`. Refused: the engine folders.
   Anything else under the workspace (another conversation's folder) and
   anything outside it: graded by the gate. This replaces the zone list, and on
   the command line the user's own files become editable (issue 4), with
   `.kaiju/` protected.
4. **One environment block** for every stage that writes paths (planner,
   architect, coder, debugger, Holmes, observer), always shown, rendered by one
   function:
   - working directory, absolute;
   - "relative paths are read from here, and commands run here";
   - this conversation's uploads, absolute paths, read from the upload folder
     every turn, not from the message (issues 6, 8, 10);
   - `canvas/` and `media/`, absolute, and what they are for.
   It replaces the planner's Workspace Layout block (issues 7, 9, 13).
5. **The file tree is the working directory's**, paths relative to it, with
   every file listed by name, binary ones included (only their contents are
   skipped). Depth counted from the working directory (issue 11).
6. **Architect paths are relative to the working directory.** `project_root`,
   task files, setup, `execute`, checks and service `workdir` all mean the same
   folder, because rule 2 runs them all there (issues 1, 2, 3).

## Baseline per conversation, and finding files

The environment block (rule 4) is the conversation's baseline: built from the
graph once per run, the same for every stage, no new store. Finding a file
needs no new tool: with every command and `file_list` reading the working
directory, `file_list` (one folder) and a bash `find`/`ls -R` there search the
conversation's own files, and the tree (rule 5) shows them up front.

## Code: what goes, what comes

Goes (about 150 lines):

- `projectPrefix`, `projectName`, `rootFromTaskFiles`, `threadDir` as a path
  builder, and the two prefixing blocks in `computeCode` (`agent/compute.go`).
- `rewriteExecutePath` and `runFlagTakesValue` (rule 2 makes them
  unnecessary).
- The Workspace Layout block in `executiveSystemPrompt`.
- `Archive.at` and the workspace fields used only to resolve paths in the
  file tools, `office_extract`, `image_read` (replaced by rule 1).
- `AllowedZones` as an allow list (replaced by rule 3).

Comes (about 80 lines):

- `toolapi.WithWorkDir(ctx, dir)` and `toolapi.At(ctx, path)`, beside
  `WithWritable`. The dispatcher sets both per run. A tool with none on the
  context resolves as today, so Enbarr is unchanged.
- `workspace.Check(path)` with rule 3.
- `environmentBlock(graph)`, one function, used by the six stages.
- The working directory and the uploads list on the graph, set once per run.

Prompts: the examples in `edit_file`, the microplanner and Holmes change from
`project/myapp/…` to paths relative to the working directory; Holmes's
out-of-scope line names the engine folders, not `.kaiju/` and absolute paths
(issue 12). The architect's "real absolute path" line points at the
environment block.

## Order

Each step leaves the engine working and is committed alone.

1. `WithWorkDir`/`At`, set by the dispatcher; bash and `git` use it. On the
   command line nothing changes (working directory = workspace).
2. File tools, `archive`, `office_extract`, `image_read` use `At`; their own
   path joining is deleted.
3. Compute/`edit_file` destination uses `At`; the prefix code goes. Then
   `rewriteExecutePath` goes.
4. `workspace.Check` replaces the zone list.
5. `environmentBlock` and the tree rooted at the working directory; the
   Layout block goes; the six stages get the block.
6. Architect and prompt examples (rule 6, issue 12).

## Existing data

Conversations already under `project/<session>/` keep working: that folder is
their working directory. Files under the old shared `project/<name>/` layout
are reached by absolute path. Uploads do not move.

## Testing

- Per step: unit tests on `At`, `Check`, `environmentBlock`, and the compute
  destination.
- One scripted HTTP test with a stub model (about 80 lines): upload a file,
  plan `office_extract`/`archive` on it, then on a later turn plan `edit_file`
  on a file in the working directory and a bash run of it; check every path
  landed where the next step looked.
- One live replay of chat 554d9311 on the local server, reading the planner's
  prompt in `llm_debug` to see what it was shown.

## Decisions (2026-12-20)

1. Another conversation's folder on the server: graded by the gate.
2. Metadata folders (`MetadataDir`: `blueprints/`, `sessions/`, `fetched/`,
   `output/`) stay at the workspace root on the server; no move.
3. Working directory on the server stays each conversation's own folder,
   `project/<session>/`, as now: existing conversations keep working and
   conversations' files stay apart. The model can still work anywhere by
   absolute path; outside the workspace the gate grades it.
