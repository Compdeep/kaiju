# Service Tool

Kaiju's `service` tool manages long-running processes — servers, daemons, dev servers, watchers. It exists so the planner can start a server without blocking the investigation.

## The problem it solves

Before `service`, the planner emitted `bash("node server.js")` to start a server. `bash` waits for the command to exit. Servers don't exit. The bash node hung until the timeout fired, wall-clock expired, and the investigation aborted — even though the server had started successfully in the background.

`service(action="start", ...)` spawns the process in a detached session and returns in ~100ms. The investigation continues immediately.

## Interface

```
service({
  "action":  "start" | "stop" | "restart" | "status" | "logs" | "list" | "remove",
  "name":    "kaiju-backend",
  "command": "node server.js",       // required for start
  "workdir": "/path/to/project",     // optional, defaults to the working directory
  "port":    8080,                    // optional: health check after start, freePort
  "auto_restart": true,               // optional, for start: respawn when it dies
  "lines":   50,                      // optional, for logs
  "stream":  "out" | "err" | "both"   // optional, for logs
})
```

Seven actions, one tool, one schema.

## Actions

| Action | Effect |
|--------|--------|
| `start` | Spawns the command in a detached session. Records PID + log file paths in the registry. Returns immediately. |
| `stop` | Sends SIGTERM to the process group, waits up to 5s, then SIGKILL to anything still there. |
| `restart` | Stop + start using the registry's command, workdir, port and auto_restart. |
| `status` | Returns `{status, pid, alive, uptime_sec, command, log paths}` for a named service, plus `exit` and `exited_at` once it has ended. |
| `logs` | Tails the stdout/stderr log file by line count. Structured output for `${step.N.field}` chaining. |
| `list` | All services in the registry with live status and, for each that has ended, how. |
| `remove` | Deletes a stopped service from the registry (refuses if still running). |

## How it spawns

Native backend uses Go's `exec.Command` with `SysProcAttr{Setsid: true}`:

```go
cmd := toolapi.CommandDetached(ctx, "sh", "-c", command)
cmd.Dir = workdir
cmd.Stdout = outFile     // .services/<name>.out.log, emptied on each start
cmd.Stderr = errFile     // .services/<name>.err.log, emptied on each start
setOwnSession(cmd)       // Setsid on unix
cmd.Start()              // non-blocking
go s.waitFor(name, cmd)  // collects it when it ends, records how
```

`Setsid` makes the child its own session leader, so it survives kaiju exit. `start` returns as soon as the process is running; `waitFor` waits on it in the background. When the command ends, `waitFor` collects it, so it does not stay a zombie under the server, and writes `exit` ("exit status 1", "signal: killed") and `exited_at` on its record. No nohup, no shell tricks.

A service started by an earlier kaiju process is not this one's child and cannot be waited on: it is found dead only by its pid, and how it ended is not known.

## Registry

Services kaiju started itself are tracked in `<workspace>/.services.json`:

```json
[
  {
    "name": "kaiju-backend",
    "command": "node server.js",
    "workdir": "/path/to/backend",
    "pid": 12345,
    "started_at": "2026-04-05T07:30:00Z",
    "status": "running",
    "auto_restart": true,
    "log_out": "/path/to/workspace/.services/kaiju-backend.out.log",
    "log_err": "/path/to/workspace/.services/kaiju-backend.err.log"
  }
]
```

Once the process ends, the record also has `exit` and `exited_at`.

Registry only holds services kaiju spawned. systemd, pm2, launchd services are NOT tracked here — they have their own state and would be duplicated by tracking.

## Log files

- stdout: `<workspace>/.services/<name>.out.log`
- stderr: `<workspace>/.services/<name>.err.log`

Both are emptied on each `start` and kept at these paths for the life of the service: nothing renames them between runs. `service(action="logs", name="...")` tails them by line count. The paths are absolute and on the record and in the start result, so a command reads them from any working directory.

## Status words

One function, `ServiceRecord.state`, decides the word `status` and `list` show and `reapDead` records:

- `running`: the process is there.
- `stopped`: `stop` ended it.
- `exited`: it ended with exit status 0.
- `crashed`: it ended with another status or a signal; `exit` says which.
- `ended`: it is gone and how is not known, because an earlier kaiju process started it.

## Idempotency

`start` checks the registry first. If a service with the same name is already running (PID alive via `kill -0`), it returns without spawning a duplicate. Lets the planner retry safely without starting multiple copies.

## Planner integration

The native planner prompt has a hard rule:

> ALWAYS use the service tool for long-running processes (servers, daemons, dev servers, watchers, listeners). NEVER use bash for foreground servers — bash blocks the investigation waiting for the command to exit, which servers never do. service(action="start", name="...", command="...") spawns in the background and returns immediately.

The planner picks `service` whenever the task involves starting something that doesn't terminate.

## Self-supervision

`service` is not a fire-and-forget spawner — it supervises the processes it starts.

### Health loop

`NewService` launches a background `healthLoop` that ticks every **10 seconds** and calls `reapDead`. `reapDead` walks the registry and checks each `running` record with `processIsAlive` (signal 0 plus a `/proc/<pid>/status` zombie check). A process that's still alive clears its fast-crash counter; a dead one is either restarted or marked by how it ended (see Status words).

### Auto-restart with fast-crash backoff

A dead service started with `auto_restart: true` is respawned by `reapDead`. To keep a service that simply *can't* start (bad command, missing dependency) from looping forever, restarts are backed off: if the process died within `minUptime` (**15s**) of starting, a per-name counter increments, and after `maxFastCrashes` (**5**) fast deaths in a row kaiju gives up — it marks the service by how it ended and clears `AutoRestart`. A service that ran healthily for a while before dying resets the counter, so a genuine long-uptime crash is always restarted.

### One-instance guarantee

Two mechanisms together ensure a port is only ever served by one instance:

- **Port-skip** — if a dead auto-restart service's `port` is *still being served* (`portOpen`), kaiju does **not** respawn it: an orphan from a prior run already holds the port, and a second process would just crash-loop on the bind conflict. It's left alone — the service is effectively up via whatever answers the port.
- **`freePort` before every spawn** — `start` calls `freePort(port)` *before* launching. It stops only a process this tool started and recorded against that port, after checking that the pid still runs the recorded command, then waits briefly for the socket to be released. A port held by anything else is left alone, and the spawn that follows fails to bind, which is logged. This is what stops uvicorn-style process multiplication without killing somebody else's program.

### `StartManaged` — supervising the remote plugin host

`StartManaged(name, command, workdir, port)` is `start` with `auto_restart: true` baked in. It's the path `plugin_enable` uses to bring the out-of-process **remote plugin host** up through this same machinery — tracked in the registry, logged, health-checked, and respawned on crash — so a plugin host is never an unmanaged orphan. (See `config.md` `remote_plugin_host` / `remote_plugin_start` and `plugins.md`.)

## Health check after start

When a `service` step's result says `started` and has a port, the scheduler adds a bash step after it (`verify_<name>_health`): it curls `localhost:<port>/` and `/health` up to three times, 5 seconds apart. On success it prints the first lines of the reply; on failure it prints the last 30 lines of the absolute `log_err` from the start result and exits 1, so the reflector sees why. A service started without a port gets no check: there is nothing to ask.

## How it fits together

```
 service tool (tools/service.go), one Service per server, cmd/kaiju/main.go
   │
   ├─ start ──► .services/<name>.out.log, .err.log   (emptied on each start)
   │            sh -c <command>, own session, cwd = workdir
   │            go waitFor ──► when it ends: collect it, write exit + exited_at
   │            record → .services.json (pid, log paths, port, auto_restart)
   │
   ├─ healthLoop, every 10 s ─► reapDead
   │     pid gone + no auto_restart → status by state (exited / crashed / ended)
   │     pid gone + auto_restart    → start again (backed off after 5 fast deaths)
   │
   ├─ status / list ─ state(alive): running, stopped, exited, crashed, ended; exit and time
   ├─ logs ─ tails the record's absolute log paths
   ├─ stop  ─ killGracefully (process group)
   ├─ restart ─ stop + start from the record (command, workdir, port, auto_restart)
   └─ remove

 scheduler, after a start with a port
   verify_<name>_health: curl / and /health; on failure tail -30 <absolute log_err>
 contextgate serviceStateSource: reads .services.json (status)
```

## Still not in v1

- **Systemd / pm2 / launchd proxies** — the tool only manages processes kaiju spawned itself; it does not control existing OS-managed services.
- **Log rotation** — logs are truncated on each `start` (each start is a fresh run) but otherwise grow unbounded within a run; there's no rotation.

## Configuration

Service tool is registered unconditionally in `cmd/kaiju/main.go`:

```go
reg.Replace(kaijutools.NewService(cfg.Agent.Workspace), "builtin")
```

No config flag. Always available.

## Impact level

`service` is declared as `ImpactAffect` (operate) by default. Actions like `start`, `stop`, `restart`, `remove` all count as operate-level. Only `status`, `logs`, and `list` are observe-level. The gate enforces this like any other tool.

## Implementation

`tools/service.go` — single file, ~960 lines. Reuses existing tool infrastructure. No new packages, no new dependencies.
