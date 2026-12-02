# Process Managers

This package provides process manager implementations for managing game server lifecycles. Each process manager implements the `contracts.ProcessManager` interface.

## Available Process Managers

| Name      | Platforms    | Description                                    |
|-----------|--------------|------------------------------------------------|
| `tmux`    | Linux, macOS | Terminal multiplexer-based process management  |
| `systemd` | Linux        | Systemd service-based process management       |
| `simple`  | All          | Basic script-based process management          |
| `winsw`   | Windows      | Windows Service Wrapper                        |
| `shawl`   | Windows      | Windows service wrapper for arbitrary programs |
| `docker`  | All          | Docker container-based process management      |
| `podman`  | Linux, macOS | Podman container-based process management      |

## Who restarts a crashed server

A game server that dies can be brought back either by the process manager or by
the daemon's own servers loop, and exactly one of them must own that decision.
Both honour the server's `autostart` setting from the panel: a server the
operator asked to stay down is never resurrected.

| Process manager                      | Restarted by        | Mechanism when `autostart` is on                   | When it is off |
|--------------------------------------|---------------------|----------------------------------------------------|----------------|
| `systemd`                            | the unit            | `Restart=always`, `RestartSec`, raised start limit | `Restart=no`   |
| `shawl`                              | the supervisor      | `--restart`                                        | `--no-restart` |
| `winsw`                              | the service manager | `onfailure` restart actions                        | no actions     |
| `tmux`, `simple`, `docker`, `podman` | the daemon          | the servers loop, with a growing delay             | never started  |

The restart policy is written from the persistent `autostart` setting, never from
`autostart_current`. The latter also tracks whether the server is *currently*
meant to be running and is 0 for the whole duration of a deliberate stop, so
reading it would strip supervision from the unit on every stop/start cycle.

Where the process manager supervises restarts, the daemon stays out of the way
while the supervisor is working: `Status` reports a systemd unit in
`activating`/`auto-restart` as running, so the loop does not race it. The loop
takes over only once the supervisor has given up and left the unit inactive or
failed — and because a unit that exhausted its start limit refuses every further
start, the daemon runs `systemctl reset-failed` before starting one.

A server suspended in the panel (`blocked`) is never started by the daemon: start
and restart commands are refused, the servers loop does not bring it back, a
scheduled start, restart, update or reinstall is skipped, and an installation or
update does not start it again afterwards. A copy that runs anyway — a `shawl` or
`winsw` service starting with Windows, a stop task that failed — is stopped by the
servers loop once it has been seen running for 30 seconds. The delay leaves the
stop task the panel sends with the suspension to do it first.

A status check that cannot be evaluated — a probe killed by its own deadline, an
unreachable container runtime — is reported as undetermined rather than as a
stopped server. The loop leaves such a server alone: treating an unreadable probe
as "down" would restart a healthy server.

## How the start command's program is found

A start command names its program relative to the directory the game server
process runs in — `./srcds_run` on Linux, `srcds.exe` on Windows. That is the
server directory joined with the configured `work_dir` (see the root README),
and the server directory itself when no `work_dir` is set. The supervisor that
launches the command does not run from there. systemd expands `ExecStart=` before it
applies `WorkingDirectory=`, and Windows resolves a program that contains a path
separator against the directory of the process that asked for the start, never
against the one the service is given. A command written as `.\server.exe` or
`bin\srcds.exe` therefore names a path that does not exist, and the launch fails
with nothing but the supervisor's own "file not found" to explain it.

`systemd`, `shawl` and `winsw` all resolve the program before the command is
written into a unit or registered as a service. That process working directory is
searched first, PATH second, so `powershell` or `java` stays reachable while a
binary shipped with the server always wins over a same-named one elsewhere on the
host. What is registered is the absolute path whenever the program was found,
which means the same file for every supervisor.

The daemon's own working directory is not searched at all, and only absolute PATH
entries are searched. Windows looks in the calling process's directory before
PATH, which would let a file dropped next to the daemon binary stand in for the
interpreter a game server asked for.

The two Windows managers keep an unresolved command as it stands instead of
refusing to register the service: shawl searches its own `--cwd` for a name that
carries no path separator, and a game server whose files are downloaded on the
first start would otherwise never get to run. `systemd` fails instead, because a
unit is written once and a wrong `ExecStart=` would keep failing silently.

Because the registered command line changes from a relative path to an absolute
one, Windows services registered by an older daemon differ from the ones the
config now describes and are registered again on the next start.

## Metrics support

The `Metrics(ctx, server)` method returns Prometheus-style samples (see
`internal/app/metrics`) that the daemon's metrics collector aggregates and
forwards to the panel via gRPC.

| PM                                    | `gameap_server_up` | `gameap_server_cpu_usage_percent` | `gameap_server_memory_*` | `gameap_server_network_*_bytes_total` | `gameap_server_block_io_*_bytes_total` | `gameap_server_process_pids` |
|---------------------------------------|:------------------:|:---------------------------------:|:------------------------:|:-------------------------------------:|:--------------------------------------:|:----------------------------:|
| `docker`                              |        yes         |                yes                |           yes            |                  yes                  |              yes (Linux)               |             yes              |
| `podman`                              |        yes         |                yes                |           yes            |                  yes                  |                  yes                   |             yes              |
| `systemd`                             |        yes         |                yes                |           yes            |                  yes                  |                  yes                   |             yes              |
| `shawl`                               |        yes         |                yes                |        usage only        |                   —                   |           yes (logical I/O)            |        yes (threads)         |
| `tmux` / `simple` / `winsw`           |        yes         |                 —                 |            —             |                   —                   |                   —                    |              —               |

Container-backed managers tag their metrics with `{server_id, server_uuid, container}`.
The systemd and shawl managers tag their metrics with `{server_id, server_uuid, service}`.

The systemd manager reads metrics from `systemctl show` and relies on the
`CPUAccounting=yes`, `MemoryAccounting=yes`, `IOAccounting=yes`,
`IPAccounting=yes` and `TasksAccounting=yes` directives that the daemon
writes into every generated unit file. Game servers running on units
created before these directives existed will report zeros (and a suppressed
CPU%) until the next start/restart regenerates the unit. Metrics are also
suppressed for the first sample after each restart, since the cumulative
CPU counter has no baseline yet.

PID-based stats for `tmux` / `simple` / `winsw` are tracked as a follow-up.

## SystemD scopes

The `systemd` backend supports two scopes selected via
`process_manager.config.scope`:

- `system` (default): writes units to `/etc/systemd/system` and calls
  `systemctl <action>`. Requires the daemon to run as root or to have
  polkit rules permitting unit management. A daemon that does not run as
  root also needs write access to `/etc/systemd/system` and a `state_path`
  it can write to, see [Directories](../../README.md#directories). Each
  generated `.service` carries `User=` / `Group=` derived from the
  panel-side `server.user` field, so the daemon can host multiple servers
  under different identities. `[Install] WantedBy=multi-user.target`.

- `user`: writes units to `~/.config/systemd/user/` and calls
  `systemctl --user <action>`. The daemon must run as a non-root regular
  user; **all game servers run under that same user** — user-mode
  systemd cannot switch identities. The user must have lingering enabled
  (`sudo loginctl enable-linger <user>`) so units survive logout, and
  `XDG_RUNTIME_DIR` (typically `/run/user/<uid>`) must be accessible. The
  daemon resolves it automatically from the process environment or
  `/run/user/<uid>` and passes it to every `systemctl --user` call. If a
  panel-side server has a `user` field that does not match the daemon's
  OS user, start/restart/uninstall fail with `ErrUserMismatch`. The
  generated unit omits `User=` / `Group=` (systemd rejects them in user
  units) and uses `[Install] WantedBy=default.target`.

The metrics suppression note above (units predating the `*Accounting=yes`
directives report zeros until restart) applies to both scopes equally.

Configuration example:

```yaml
process_manager:
  name: systemd
  config:
    scope: user      # default: system
```

PID-based stats and metric collection paths are identical in both scopes.

### Console files

The console of a game server is a log the service unit appends its output to
and a FIFO the socket unit hands to it as standard input. systemd opens the log
as root on every start of the service, before it switches to `User=`, and
creates the FIFO as root; the daemon reads the one and writes the other as root.

- `system` scope: both live in `<state_path>/systemd/<xid>.log|.stdin`, a
  directory only root can write to (`0700`), or only the daemon's own user on a
  daemon that does not run as root. Every open refuses a symbolic link
  and checks what it got: the log must be a regular file, the input a FIFO, owned
  by root or the daemon and with a single name. The input opens without waiting,
  so a command sent while no socket listens fails at once with
  `ErrServiceNotRunning`.
- `user` scope: unchanged, `<work_path>/.systemd-services/`.

A game server that reopens its output or error by name, `/dev/stdout` or
`/dev/stderr`, goes through `/proc/self/fd`, and Linux checks that open against
the log itself: on a log of root's alone it failed with "permission denied". So
for each restart through the daemon, and each start through the daemon of a
server that is not running, the daemon puts a new, empty log with the
permissions `0600` in place of the old one, and a daemon
that runs as root gives it to the user the unit runs the game server as
(`User=`, with its primary group as `Group=`), through the descriptor it holds.
In the state directory the log may therefore also belong to that user. A
restart makes the new log once the units are loaded, right before
`systemctl restart`.

A start of a server that is already running leaves its log alone, as the game
server goes on writing to it, and `systemctl start` does nothing to the
service. The units are written anew all the same, and systemd uses them the
next time it starts the game server on its own, after a crash or once the game
server ends. So when the units now run the game server as another user than
before, or the log is not a file with one name of root, of the daemon or of the
user of the unit, such a start also puts a new log in place, once the units
are loaded. The running game server goes on writing to the old one until it
ends, and the console shows the output of the next run only. A log that is
missing, as for a server whose units an older daemon wrote, is left for systemd
to make.

The old log is removed without being opened. The user it belonged to may have
given it a second name through `/proc/<pid>/fd`, may keep it open, or may hold
a lease on it, which would make an open for writing fail. None of that reaches
the new log, so a user the server ran as before its `su_user` changed can
neither read nor write the output of the new one, nor keep it from starting.
Until the next start or restart, the console refuses a log of anybody else,
such as the one of that previous user, and a log with a second name. The
directory stays root's alone, the FIFO stays root's, as systemd makes it, and
the files of older units in the work directory have to be root's or the
daemon's as before. A log the daemon cannot give away stays root's with a
warning in the daemon log, and the server starts all the same.

Each restart, and each start of a server that is not running, therefore
begins with an empty console log: the console shows the output of the current
run only, and what a game server printed before, how it stopped included, is
not kept. A console the panel is
attached to during a restart shows what the game server prints while it stops,
as it writes that to the log it was started with, and goes on with the new log
once the game server of the next run writes to it.

systemd makes a log itself, as root with the permissions `0644`, when it starts
a unit on its own, at boot or after a crash, and finds no log: after an upgrade
the units point at the state directory before the daemon has made a log there.
Such a log stays root's until the next restart through the daemon, or the next
start through the daemon once the server has stopped.

Units written by older daemons kept both files in `<work_path>/.systemd-services/`,
where a tenant who can write to the work directory could replace them with links.
When the daemon starts it points the `StandardOutput=`/`StandardError=` of those
units at `<state_path>/systemd/` and runs one `daemon-reload`, so the restarts
systemd makes on its own no longer open a file in the work directory. It logs
each unit it moved, where it logs its other checks at startup, once that
`daemon-reload` has succeeded. Where `state_path` cannot be used, it leaves the
units as they are and logs an error that names them. Where `daemon-reload`
fails, the error names the units it rewrote, and systemd goes on with the work
directory until a `daemon-reload` succeeds. A running
service keeps the log it has until it is started again: by a restart through
the daemon, by a start through the daemon once it has stopped, or by systemd on
its own, as at boot or after a crash. A start through the daemon while it runs
leaves its log where it is. It keeps the FIFO until the socket
unit is written anew, at a start or a restart through the daemon while the
socket does not listen, as after a stop. Until then the console reads them
from the work directory, through
the work directory as an `os.Root`, with the same checks, and never creates
anything there. The socket unit is only rewritten while it does not listen:
systemd drops the FIFO of a listening socket whose `ListenFIFO=` changed on a
`daemon-reload`.

A file in the work directory is also used only if it is as open as the ones
older daemons and systemd made there: a log that its group and everyone else
may read, as the `0644` of `os.Create` and of systemd's `append:` is, and an
input that its group and everyone else may write to, as the `0666` of
`ListenFIFO=` is, and either only with no access control list. A tenant who
owns the work directory can give a file of root a name in `.systemd-services`,
which the console refuses while the file has another name. Once root renames a
new file over that other name, as `passwd` does with `/etc/shadow`, or removes
it, as log rotation does with an old log, the name of the tenant is the only
one, and nothing else tells such a file from the log of an older unit. Linux
checks a user of the group of a file against the permissions of the group
alone, so a file of `0604` is one the users of its group may not read although
the others may, and an access control list can refuse a user what the
permissions allow. A tenant can make such a link only where
`fs.protected_hardlinks` is `0`; systemd sets it to `1`. A console file in the
work directory that is not open to everyone is refused until the console of
the server moves to the state directory, as described above.

### Values in the units

systemd ends a unit line at a carriage return or a NUL as well as at a newline.
A unit whose values (variables, start command arguments, working directory,
user, console paths) contain any control character is refused with
`ErrUnitControlCharacter`, naming the variable or setting, and neither unit is
written. A newline in `Environment=` and `ExecStart=` values is still written
as `\n`, and a tab in `Environment=` as `\t`; an `ExecStart=` argument with a
tab is put in double quotes, and the tab kept as it is. `%` in paths and
`User=` is written as `%%`, and an
`ExecStart=` argument with `;` is quoted.

## Who the commands of a game server run as

On a daemon that runs as root, `tmux` and `simple` run the start, stop,
restart, status, console and input commands of a game server as its user
(`server.user`), and as the daemon, that is as root, when the server has no
user. `simple` used to run them as the daemon, root included. Scripts
configured for `simple` that need root have to get it some other way, for
example through sudo rules for that user. `su`, which `tmux` starts its shared
server with as root, is looked up in PATH only and runs in `/`.

`tmux` needs a daemon that runs as root. It switches every command to the user
of the server, or to the user of the daemon when the server has none, and only
root may switch users: on a daemon that is not root every `tmux` command fails
with "operation not permitted", whatever user the server has, as it did before.
The `su` that starts the shared tmux server would ask such a daemon for a
password as well. `simple` works either way: on a daemon that is not root it
runs the commands as the daemon, whatever user the server has. Use `simple`, or
`systemd` in the `user` scope, where the daemon cannot run as root.

The daemon reads the output of these commands from a pipe. On Linux a daemon
that runs as root gives that pipe to the user a command runs as, so that its
scripts can open `/dev/stdout` and `/dev/stderr` by name as well as write to
the descriptors they are given. A process a command leaves running in the
background, such as a game server that a `simple` start script starts with
`./server &`, holds that output: it is read for 10 more seconds once the
command has exited and no longer after that, and the process gets SIGPIPE when
it writes to it again. Redirect the output of such a process, for example
`./server > server.log 2>&1 &`.

The console of a `tmux` server is what `tmux capture-pane` prints, and the
console of a `simple` server is what `scripts.get_console` prints. The tenant
of the game server decides what they print and for how long: the tmux server
that `capture-pane` asks for the pane runs as the user of the game server, and
a `get_console` script may be a file of the server directory or read one, such
as a log that the game server makes as long as it likes. So the daemon keeps
the end of what such a command prints, its last 4 MiB, which is more than a
console request of the panel asks for. It reads 256 MiB of it at most, and
gives reading it 10 seconds, the `tmux has-session` that looks for the session
first included, whose output is not kept. A command that prints more is
stopped, and the console, the end of what the command printed until then, ends
with a line that says it was cut. A command that takes longer is stopped, and
reading the console fails, also when the command has exited but a process it
left running still holds its output.

While the panel is attached to the console of a `simple` server, the daemon
reads the console every 200 ms and streams what `get_console` printed beyond
what it printed the time before. A script that prints a whole log, such as
`cat server.log`, keeps the attached console streaming, but the whole log is
read each time: rotate such a log and keep it well below 256 MiB, where its
console is cut and the attached console stops, after the line that says so. A
script that prints only the end of a log, such as `tail -c 65536 server.log`,
costs less for each console request of the panel, but an attached console then
streams nothing after its first read, since what the script prints no longer
grows.

A read that takes longer than 10 seconds is skipped, and the attach goes on.
That is a read whose `get_console` has not ended by then, or has ended but left
a process running that still holds its output, see above. The attached console
says so once, with the line "The console was not read within 10s: it is read
again", until a read ends in time again. That read streams what `get_console`
printed beyond what it printed at the last read that ended in time, as far as
the last 4 MiB of its output reach back. Three reads in a row that take longer
end the attach, and the daemon tells the panel why it closed, with a reason
that begins with "failed to get output in 3 reads in a row: the console was not
read within 10s". A `get_console` that asks the game server over the network,
such as an RCON query, can be slow while the game server is busy, during a map
change for example.

While the panel is attached to the console of a `tmux` server, the daemon
relays the console through a file in the temporary directory, which the tmux
server appends to as the user of the game server. The file keeps the
permissions `0600` it is created with, a daemon that runs as root gives it to
that user through its descriptor, and it is removed when the attach ends. It
used to be made `0666`: every user of the host could read the console from it
and put lines of their own into what the panel shows.

A game server that an older daemon started with `simple` keeps running as root
after an upgrade, out of reach of its status and stop commands, which now run as
its user. Stop such servers before upgrading, see
[Upgrading a node that uses `simple`](../../README.md#upgrading-a-node-that-uses-simple).

On Windows `simple` has no way to run a game server as another account: the
game servers run as the account of the daemon, LocalSystem, and the daemon
warns about it at startup. `shawl` runs them as `NT AUTHORITY\NetworkService`
or as the accounts of the `users` section.

## Shawl (Windows)

`shawl` is the default process manager on Windows. Each game server becomes a Windows
service named `gameapServer<serverID>`, whose binary is the `shawl` supervisor wrapping the
server's start command. The daemon talks to the service control manager through its API
rather than through `sc.exe`, so service state is read as a number and failures carry a Win32
error code instead of a sentence in the system language.

### Service account

With `use_network_service_user: true` every service runs as
`NT AUTHORITY\NetworkService`; otherwise it runs as the panel-supplied `server.user`, whose
password is taken from the `users:` map.

That account name is spelled the way the service control manager requires, and only that
spelling works. Windows localizes the display names of the well-known accounts — on a
Norwegian system the Network Service account shows up as `NT AUTHORITY\NETTVERKSTJENESTE` —
and while such a name still resolves to the right SID, `CreateService` will not accept it.
Neither will the English display form `NT AUTHORITY\NETWORK SERVICE`. Account names are
therefore normalized through `oscore.NormalizeWindowsServiceAccount` before they reach the
service control manager, and converted to the well-known SID (`*S-1-5-20`) by
`oscore.Grant` before they reach `icacls`.

### Permissions

The service account is granted Modify on the server directory when the service is
registered, and on `C:\gameap\services\logs` on every start. The grant is recursive, so it
also covers a `work_dir` subdirectory the service starts in (passed to shawl as `--cwd`). shawl writes its log as the
service account, so without the second grant the supervisor cannot open its log file and the
service dies during startup — which the service control manager reports only as an opaque
start failure.

### Registering and re-registering

`C:\gameap\services\gameapServer<ID>.yaml` records how a service was set up. It is
informational: the daemon compares against the registered service itself, never against this
file, because the file says nothing about a service that was removed or reconfigured behind
the daemon's back. (The `.yaml` extension is historical; the content is not YAML.)

A service is registered again when it is missing, when its `ServiceStartName` is not the
account the config asks for, or when its `BinaryPathName` is not the command line the config
produces. Anything else leaves a running server alone. This is what repairs an installation
whose services were registered by an older daemon under a name the service control manager
will not start.

A start that fails with `ERROR_SERVICE_LOGON_FAILED` triggers one re-registration and retry,
which recovers a password that was rotated in the daemon config alone. No password is written
to the marker file.

### Diagnostics

`Start` waits for the service to reach `RUNNING` rather than reporting success as soon as the
service control manager accepts the request, and tails the shawl log when a service stops
immediately. Because shawl restarts the game process itself, a running service proves the
supervisor came up, not that the game stayed up.

All shawl writes about a program it could not launch is `program not found`, which names
neither the file it wanted nor the directories it searched. When a service stops immediately
and the start command's program is in neither the working directory nor PATH, the daemon says
so before the log tail, naming both — the difference between an archive that unpacked into a
subdirectory and a game that crashed on startup, which are fixed in entirely different places.

### Metrics

The metrics describe the processes shawl started for the server: the game server and anything it
runs through or starts, such as `cmd.exe` for a `.bat` or `.cmd` start command. shawl itself is not
counted, just as systemd and container runtimes stay out of a unit's or a container's accounting.
The shawl process is the one the service control manager reports for the service, and a single
`NtQuerySystemInformation(SystemProcessInformation)` call per metrics tick reads every process on
the host. No process has to be opened, so the account a server runs under does not matter.

- `gameap_server_cpu_usage_percent` is a percentage of one core, as for docker and systemd. Task
  Manager divides by the number of cores instead.
- `gameap_server_memory_usage_bytes` is the private working set, the "Memory" column of Task
  Manager. Shared DLL pages are left out, so the sum over several processes is not inflated. A
  service has no memory limit, so `gameap_server_memory_limit_bytes` and
  `gameap_server_memory_usage_percent` are not reported.
- `gameap_server_block_io_*_bytes_total` count the bytes the processes read and wrote through files
  and pipes, including reads served from the file cache: the I/O the game asked for, not what
  reached the disk.
- `gameap_server_process_pids` is the number of threads, the unit `pids.current` counts on Linux.
- Windows keeps no per-process network counters, only ETW traces carry them, so no network metrics
  are reported.

A process counts as a child only when it is not older than its parent: Windows keeps the parent ID
of a process whose parent has exited and hands that ID to the next process that starts. CPU time and
I/O are tracked per process, so the counters keep growing when shawl restarts a crashed game, and
CPU is reported from the second sample after a start. What a process used between the last sample
and its exit is not counted.

### Changing the restart policy

The `--restart` / `--no-restart` flag is part of the service command line, so
toggling `autostart` in the panel makes the registered service differ from the
one the config describes. The service is then registered again on the server's
next start, which is when the change takes effect.

## Configuration

Process manager is configured in the daemon configuration file:

```yaml
process_manager:
  name: docker  # or: tmux, systemd, simple, winsw, shawl, podman
  config:
    # Process manager specific configuration
    image: "debian:bookworm-slim"
```

---

## Docker Process Manager

The Docker process manager runs game servers inside Docker containers using the Docker SDK.

### Features

- Container lifecycle management (create, start, stop, remove)
- Automatic image pulling
- Port mapping for game server ports
- Resource limits (memory, CPU)
- Volume mounting
- Custom installation scripts
- Log streaming
- Input sending via container attach

### Configuration Priority

Configuration values are resolved in the following priority order:

1. **Server Variables** (`server.Vars()`) - Highest priority
2. **GameMod Metadata** (`server.GameMod().Metadata`)
3. **Game Metadata** (`server.Game().Metadata`)
4. **ProcessManager Config** (`process_manager.config`) - Lowest priority

### Metadata Keys

#### Runtime Configuration

| Key                     | Description                                        | Example               | Default                |
|-------------------------|----------------------------------------------------|-----------------------|------------------------|
| `docker_image`          | Docker image for running the server                | `gameap/csgo:latest`  | `debian:bookworm-slim` |
| `docker_container_name` | Custom container name                              | `my-cs-server`        | Server UUID            |
| `docker_memory_limit`   | Memory limit                                       | `2g`, `512m`, `1024k` | No limit               |
| `docker_cpu_limit`      | CPU limit (cores)                                  | `2.0`, `0.5`          | No limit               |
| `docker_network_mode`   | Network mode                                       | `bridge`, `host`      | `bridge`               |
| `docker_capabilities`   | Linux capabilities (comma-separated)               | `NET_RAW,SYS_NICE`    | None                   |
| `docker_privileged`     | Run in privileged mode                             | `true`, `false`       | `false`                |
| `docker_volumes`        | Additional volumes (JSON array or comma-separated) | `["/data:/data:ro"]`  | None                   |
| `docker_dns`            | Custom DNS servers (comma-separated)               | `8.8.8.8,8.8.4.4`     | System default         |
| `docker_workdir`        | Mount path of the server directory (see below)     | `/home/container`     | `/server`              |

The server directory is always mounted at `docker_workdir`, which is also the
container working directory by default. When the server has a process work
directory (`work_dir`, `work_dir_linux`, `work_dir_windows`, `work_dir_macos`; see
the root README), the container working directory becomes `docker_workdir` joined
with that relative path, e.g. `/server/GroundBranch/Binaries/Linux`. In the start
command `{dir}` expands to `docker_workdir` and `{work_dir}` to that container
working directory, not to the host paths.

A configured home directory (`home_dir`, `home_dir_linux`, `home_dir_windows`,
`home_dir_macos`; see the root README) is resolved the same way: `HOME` is set to
`docker_workdir` joined with that relative path, so a `home_dir` of `.` gives
`HOME=/server`. During installation the server directory is mounted at
`/mnt/server` instead, and `HOME` follows it there. Without a configured
`home_dir` the container keeps whatever `HOME` its image sets.

#### Installation Configuration

| Key                              | Description                       | Example                 | Default                |
|----------------------------------|-----------------------------------|-------------------------|------------------------|
| `docker_installation_image`      | Image for installation phase      | `node:18-bookworm-slim` | None                   |
| `docker_installation_script`     | Script to run during installation | See example below       | None                   |
| `docker_installation_entrypoint` | Shell interpreter for the script  | `ash`, `/bin/sh`        | Auto-detected          |
| `docker_installation_user`       | User to run installation as       | `1000:1000`, `root`     | The game server's user |

> **Note:** If `docker_installation_entrypoint` is not set, the shell is auto-detected from the script's shebang line (e.g., `#!/bin/ash` → `/bin/ash`). Falls back to `/bin/sh` if no shebang is found.

#### Installation Container

The installation container runs as the user the game server container runs as:
`uid:gid` of the server's system user, or of the daemon's user when the server has
none. `docker_installation_user` names another user, and is passed to the
container engine as written. A script that installs packages (apt, yum, apk)
needs `docker_installation_user` set to `root`, and runs only where the layout
below allows root. Games imported from Pelican eggs set it to `root` in the game
mod metadata, which an empty server variable does not override: on a work
directory that belongs to the game server user, as gameapctl lays it out, their
installation is refused until the work directory and `servers/` belong to root.
The refusal gives the command that does it. The work directory is also the home
directory of the game server user there: stop its game servers and give it
another home first, see [Startup warnings](../../README.md#startup-warnings).

- The script is copied into the container as `/tmp/gameap_install.sh` before the
  container starts. Nothing is written to the server directory, and a
  `.gameap_install.sh` an earlier daemon left there is removed.
- A daemon that runs as root hands the server directory itself, not what it
  holds, to the game server user before the container starts: a container
  that runs as that user could write nothing into a directory of root. A
  container that runs as root gets it locked instead, see below.
- On Linux, a server directory that belongs to root is not handed over at
  once. The daemon creates it as root for a new server and for one a
  reinstall removed, and an installation that ran as root leaves it to root
  where its check failed or its container may have run on, with what root
  left in it unchecked. It is locked as below until the container has been
  created, as the container of an earlier installation of the server may
  write into it until then and the engine creates no container under the name
  of one that is still there. What it holds is then checked as after an
  installation, see below, and it is handed over with the mode it had before
  the container starts. One that holds nothing is handed over without a word;
  for any other, the output tells that it was locked, what the check did, and
  that it was unlocked. Where the check fails, it stays locked and the
  installation fails; where the installation ends before the container has
  been created, it stays as it was, and the output says so.
- On Linux, a daemon that runs as root locks the server directory for a
  container that runs as root: from before the container is created until the
  check below is over, the directory itself belongs to `root:root` with mode
  `0700`, and is locked again before the check, as root in the container may
  have changed it. Otherwise the game server user owns it, and as its owner can
  rename whatever it holds, the directories of root included: a directory
  renamed, or exchanged with a symlink, just as the check reaches it would be
  passed over with the set-user-ID files of root it holds. Locked, nobody but
  root enters it, runs what root left in it or renames what it holds. Once the
  check is over, the directory is handed to the game server user with the mode
  it had before the lock. Where the check fails, or a container that failed
  could not be removed and may still be running, it stays locked: the game
  server cannot use it until an installation container checks it again, or
  until an operator checks what it holds and gives it back with the command
  the installation output prints. The output names the installation container
  first, for the operator to make sure that it no longer runs: until it stops,
  it may write into the directory, and nothing checks what it writes there
  once the directory is given back. The command acts on `.`, in the directory
  the shell has gone to with `cd -P` and `/bin/pwd -P` has shown, and only
  where `test` finds the shell in the server directory, by its path, see
  [The directory of a game server](../../README.md#the-directory-of-a-game-server):
  given the path, it would act on whatever a tenant who can write to the
  directory that holds the server directory has put in its place, and without
  the test, on the directory the shell is still in where `cd -P` failed, root's
  home say. The next
  installation container checks it, whoever it runs as, before the game
  server user gets it, see above, and hands it over with mode `0700`, the mode
  it found. An installation that ends
  before its container could start, as one whose container could not be
  created or that was cancelled meanwhile, gives the directory back the owner
  and the mode it had, a lock an earlier installation left included. The
  output tells when the directory is locked, unlocked, or stays locked and
  why.
- An installation or update of a game with installation rules, files from a
  remote or local repository or from Steam, does not wait for that check:
  the daemon unpacks the files into the server directory and hands it, with
  what it holds, to the game server user before the installation container
  is created, by the rules of [Installation](../../README.md#installation).
  That hand-over gives the directory itself last, and the mode a tar has for
  it, as `./` or by the name of a symlink in it that leads back to it, only
  after that, so a locked one stays locked until everything below it has been
  handed over or kept. A change of owner clears the
  set-user-ID bit, the set-group-ID bit of a file its group may run, and the
  file capabilities of a regular file it gives; a file it keeps, as one with
  more names than one that is not the game server user's, is removed by that
  name where it has any of them, and device nodes stay as they are. No
  installation container of this daemon can make a device node, see below,
  but one an earlier daemon left may still be there. A container that may
  still run goes on writing into the directory, set-user-ID files of root
  included, until the next installation in a container removes it.
  Before such an installation, check a server directory that stays locked,
  and make sure that the installation container of the server,
  `gameap-install-<xid>`, runs no more: the output of the installation that
  left the directory locked tells why it stays locked, and names that
  container.
- A container that runs as a user given by name runs with every capability
  dropped. Where the image gives that user uid 0, it still runs as root of the
  node: it can write into a directory the game server user opened to others,
  and what it writes there belongs to root, set-user-ID bits included. Once the
  container has been created, before anything is copied into it, a daemon that
  runs as root reads `/etc/passwd` through the archive endpoint of the engine,
  where the engine reads it when it starts the container: in the filesystem of
  the container, without its mounts. Podman answers so for the container
  itself, which has not started, but for a volume the image declares: Podman
  creates such a volume empty with the container, and fills it from the image
  only when it starts the container. For an image that declares `/etc` a
  volume, Podman has no `/etc/passwd` to send before that, and a user given by
  name is refused, with that reason. Docker answers with the
  mounts in place, and mounts the server directory wherever the path to
  `/mnt/server` leads in the image, so an image that makes `/mnt/server` a
  symlink to `/etc` would have the daemon read the `passwd` of the tenant; the
  daemon reads Docker's through a container of the same image, created by its
  id, that mounts nothing, is never started, and is removed with its volumes
  once the file has been read (`gameap-install-<xid>-image`, named after the
  installation container `gameap-install-<xid>`; one an earlier installation
  left is removed first). Docker fills the volumes the image declares when it
  creates that container, so it reads an `/etc/passwd` in one as any other.
  Docker makes `/etc` of every container a directory of its
  own, so an image that makes `/etc` itself a symlink has no `/etc/passwd`
  there, and a user given by name is refused for it. The daemon looks the user
  up as Docker and Podman do (their shared `moby/sys/user`): each line trimmed,
  the fields split at colons, the first entry of the name taken, a uid field
  that is no number read as 0, and the uid passed on as 32 bits. A user of uid
  0 gets the server directory locked from then on, as root does, and the
  output warns of it; any other gets it handed over, and the output tells its
  uid. A user the image has no entry for, an image without `/etc/passwd`, an
  `/etc/passwd` that is not a regular file, is larger than 16 MiB or has a line
  longer than the engines read, and an image Docker fails to create the
  container of, are refused before the container starts: a numeric `uid:gid`
  in `docker_installation_user` runs without the lookup. Docker sends a symlink
  in the place of `/etc/passwd` as it is, and the daemon refuses it; Podman
  follows it within the filesystem of the container, as it does when it starts
  the container, and sends the file it leads to. Podman looks the user up
  itself before it answers, and refuses with an error of its own a user the
  image has no entry for.
- Every installation container runs with `no-new-privileges`. One that does not
  run as root drops all capabilities. One that runs as root drops `CAP_MKNOD`
  and `CAP_SETFCAP`, and keeps what package managers need. The check comes
  only once the container is gone, and a container that could not be removed
  may still run after it: a device node it made in the server directory would
  give the tenant the device once the directory is handed over, as an
  installation of game files from a repository or from Steam hands it over
  with device nodes as they are, and a file capability it set there would be
  gained by whoever runs the file.
- The container engine is given the path of the server directory and resolves it
  itself. Before the container is created and again before it starts, the daemon
  checks that the path still leads to the server directory it opened, and
  refuses the installation otherwise. The engine resolves the path once more
  as it starts the container, after the last check: a process of the game
  server user on the node itself that replaces a directory on the path just
  then has the engine mount whatever the path leads to by then. A container
  that may run as root runs only where nobody but root can change the path,
  see below. On Linux, one that runs as the game server user reaches nothing
  that way it could not reach as itself, and one that runs as a numeric
  `uid:gid` of another user, as `docker_installation_user` set to
  `1000:1000`, is not held to that layout: led so into a directory of the
  node, it reads and writes there whatever that uid may. On macOS, the
  virtual machine the containers run in, as Docker Desktop runs them, reaches
  the directories of the node it shares with the access of the user that runs
  it, whatever user the container runs as: led so into one of them, every
  installation container that is not held to that layout, the one of the game
  server user included, reads and writes there whatever that user may. The
  check after the container walks the directory the installation opened, and
  hands nothing of the other one over.
- From before the container is created until the server directory has been
  checked, the daemon changes nothing in it on request of the panel: file
  writes, uploads, deletes, moves, copies, mode and owner changes, new files and
  directories, and archives packed into it or unpacked into it are refused with
  an error that the game server directory is being installed, and so is such
  a change to a directory that holds it. The panel answers it with 409, but
  for an archive, which it accepts with 202 and reports refused in the
  `archive.complete` event of the operation, and for the completion of a
  chunked upload, which it answers with 500. The daemon works there as root,
  and a file it moved from a directory the check had not reached yet into one
  it had passed would stay unchecked. A change
  that began before the installation is waited for, and the installation
  output tells it waits. Nor does the file manager of the panel read there
  meanwhile by a path that leads into it: a listing, a read, a download, a
  hash, or an archive packed from the directory, or from one that holds it, is
  refused the same way, before the owner of the directory is looked at. The
  directory may be locked to root, see above, and the refusal of a directory
  that does not belong to the game server user, see
  [The directory of a game server](../../README.md#the-directory-of-a-game-server),
  would advise to give it to that user while the installation goes on. A
  request confined to the directory of another game server is refused as
  outside its root there, as at any other time. A copy of a directory that
  holds the server directory still reads it, by the rules of the node: it
  changes nothing there, and the files it writes carry no set-user-ID or
  set-group-ID bit. A read that began before the installation is not waited
  for. Once the installation is over, the rule of the owner applies again: for
  a game server that does not run as root, a directory that stays locked is
  refused as one of root's, and the refusal sends the operator to the output
  of the installation first, see above.
- A container that runs as root (`root`, `0` or `0:<gid>` set explicitly, a
  number the engines pass on as uid 0 such as `4294967296` included, a server
  whose user is root, or a server without a user on a daemon that runs as
  root) prints a warning. On
  Linux and macOS it is refused unless nobody but root can change where that
  path leads: the work directory and every directory above the server
  directory must belong to root and be writable by no one else. On Windows,
  where files have no owning uid to check, it is not refused. The daemon's own user counts as root here, as
  it reaches the container engine already. A sticky directory such as `/tmp` is
  accepted only for an entry that belongs to root. The server directory itself
  may belong to the game server user. A user given by name, `steam` for
  example, is held to the same condition without the warning: only the image
  knows its uid, and an image can give any name uid 0. A numeric `uid:gid`
  other than root is not: such a container reads and writes what that uid could
  on Linux, and on macOS what the user that runs the virtual machine could, see
  above, and to have its mount lead elsewhere, a process of the game
  server user would have to replace a directory on the path just as the
  container starts, which takes such a process on the node itself, not in a
  game server container. The refusal names the setting that asked for root and
  where it was found, every directory to give to root and why, and the command
  that does it as root, with each path quoted for the shell. That command does
  not give `chown` and `chmod` the paths: they would look the names up again
  when it runs, and the game server user may have put a symlink in place of
  one of the directories by then. For each directory in turn, the shell goes
  there with `cd -P`, `/bin/pwd -P` makes sure it is the directory named, and
  `chown 0:0 .` and `chmod go-w,go+x .` act on it from there, see
  [The directory of a game server](../../README.md#the-directory-of-a-game-server);
  a step that fails ends the command. `go+x` gives group and others search
  permission, which the game server user needs to reach its server directory,
  and `steamcmd_path` where it lies in the work directory: gameapctl makes the
  work directory the home of that user with `useradd -m`, which leaves it
  `0700` on Debian 13 and the Red Hat family (CentOS, AlmaLinux, Rocky Linux,
  Fedora, Amazon Linux) and `0750` on Ubuntu 22.04 and later. Where the work
  directory is among them, the refusal also says to stop the game servers of
  the game server user and give that user another home first, as gameapctl
  makes the work directory its home, see
  [Startup warnings](../../README.md#startup-warnings). Past the first directory
  another user can change, the check follows no symlink and goes by the
  directory it holds open rather than by name: a symlink there, or an entry it
  cannot check, ends the check, the refusal says so, and it names no command,
  as what lies past that point is unknown.
- On Linux, a daemon that does not run as root also refuses such a container
  where root of a container is root of the node, as with Docker or Podman that
  runs as root: the daemon could neither clear what root leaves in the server
  directory nor remove it, nor lock the server directory. The installation
  runs once the daemon runs as root. Without that, a user given by name runs
  once `docker_installation_user` is a numeric `uid:gid`, a script that needs
  no root runs as the game server user once `docker_installation_user` that
  asks for root is removed from where it was found, and a server whose user
  is root runs once it has another one; the refusal tells which applies, and
  names the setting and where it was found. A server without a user runs as
  the daemon's own user there, and is not refused.
- Docker's `userns-remap` is not supported: the server directories belong to
  plain uids of the node, and a remapped container runs its users, the game
  server user included, as other uids. On Linux, a daemon that runs as root
  asks the engine before it creates the installation container, and where
  Docker tells that it remaps the users of containers, refuses the
  installation with that reason, whoever the container would run as. A user
  namespace that `containers.conf` of Podman gives every container (`userns`)
  is not supported either; the daemon does not check for it.

After the container exits, whether the script succeeded, failed, timed out or
was cancelled, the daemon removes the container and checks the server directory
without following symlinks. A container that exited with success and could not
be removed fails nothing: it runs no more, a warning tells, and the next
installation removes it. The check:

- set-user-ID and set-group-ID bits are cleared and file capabilities removed,
  every other mode bit is kept;
- character and block device nodes are removed;
- a regular file, a symlink, a named pipe or a socket with more than one name
  that does not belong to the game server user may be one of the node linked
  into the server directory, as a pipe a process of root reads or a socket it
  listens on, and is not changed. If it is a regular file that is
  set-user-ID or set-group-ID or carries capabilities, its name in the server
  directory is removed;
- on Linux, where `fs.protected_hardlinks` is not 1, after a container that
  did not run as root, a daemon that runs as root does the same with every
  such file of a user other than the game server user and the user the
  container ran as, whatever its number of names: that container, with every
  capability dropped, could not have made it, so it was there before, and it
  may be a file of the node linked into the server directory whose other names
  are gone, as one the node replaced by a rename, which a process of the node
  may still have open. The output lists these files, and tells how an operator
  gives the game server user the ones that are its own; until then neither the
  game server nor an installation script that rewrites them in place can write
  them. The game server, in its container as well, can replace any directory
  below the server directory by a symlink to a directory of the node, and a
  `chown` of the path of such a file, `-h` or not, would then change the file
  of the node under that name, whatever a look at the path showed. The output
  gives `find` commands instead, which follow no symlink: one lists these
  files with their inode numbers, the other hands over the file of an inode
  number, running `chown -h` in the directory it holds. They are run with the
  game server stopped, so that it renames no other file into the place of the
  one `find` found. Where `fs.protected_hardlinks` is 1, as distributions
  set it, the game server user can give a name only to a file it owns or may
  read and write, and these files are handed over as any other: what an
  earlier daemon or an installation that ran as root and failed left to root,
  copies the file manager made as root, and files of a user the server ran as
  before. After a container that ran as root, which can make a file of any
  user, and in a server directory of root checked before the container
  starts, only a file with more names keeps its owner;
- on macOS, containers run in a virtual machine, as Docker Desktop and
  Podman's machine run them, and what they make in the server directory
  belongs to the user that runs the virtual machine, which the daemon does not
  know: it cannot tell what the container made from what was there before,
  and the rule above does not apply. Only a file with more names keeps its
  owner, as macOS protects no hard links, and a daemon that runs as root hands
  every file with one name over to the game server user, one of root or of
  another user included. A file of the node gets such a name in the server
  directory only from a process of the game server user on the node itself,
  as a hard link does not cross the mount of a container, and on a node that
  runs its game servers in containers, what the tenant runs runs in them: a
  game server container sees its own server directory alone. A file a process
  on the node linked there, as one of a game server the node ran otherwise
  before, and that has lost its other names since, is handed over all the
  same. macOS does not let a socket be opened: the check leaves every socket
  as it is, one of root or of another user included, and lists the ones it
  would have handed over or kept among the entries the system does not let it
  open. The same virtual machine serves the mount of the server directory with
  the access of the user that runs it, whoever the container runs as, see
  above;
- a daemon that runs as root hands every other entry over to the game server
  user, and lists the files it left to their owners. A locked server directory
  is left locked by the check, and handed over once it is over, see above. A
  daemon that does not run as root leaves owners as the container set them;
- a directory 1024 levels below the server directory is not checked: it is
  removed with everything it holds, and the installation fails, as the file
  manager of the daemon reaches any depth once the installation is over.

The check holds every entry by a descriptor and follows no symlink. An entry
that is gone by the time the check gets to it is passed over, and fails
nothing: what was moved into a part of the tree the check had passed stays
unchecked. The daemon itself moves nothing meanwhile, see above. Processes of
the game server user can move whatever stands in a directory they may write,
and the owner of a directory may write it: the server directory itself, unless
it is locked, see above, and the directories below it the game server user
owns, such as those an earlier installation handed over. The lock keeps them
from the server directory, and so from everything below it, but not from a
directory below it that a process of the game server user still holds open,
as its working directory or by a descriptor, from before the lock, or from
while root in the container opened the server directory to others: where that
directory is the process's own, or root in the container made it writable, the
process can still rename what it holds while the check runs.

The installation output reports what was changed, removed or left alone: how
many entries of each kind, and the paths of the first 20. A path longer than
256 characters is told by its last name and how many levels down it lies.

### Examples

#### Basic Game Configuration (Game Metadata)

```json
{
  "docker_image": "gameap/srcds:latest",
  "docker_memory_limit": "4g",
  "docker_cpu_limit": "2.0"
}
```

#### Server-Specific Override (Server Variables)

```json
{
  "docker_image": "gameap/csgo:latest",
  "docker_memory_limit": "8g",
  "docker_container_name": "csgo-competitive-server"
}
```

#### Installation Script Example

The image ships `curl`, so the script needs no package manager and runs as the
game server user:

```json
{
  "docker_installation_image": "ghcr.io/parkervcp/installers:alpine",
  "docker_installation_script": "#!/bin/ash\nset -e\ncd /mnt/server\ncurl -fsSL -o install.sh https://example.com/install.sh\nash install.sh\nrm install.sh\n"
}
```

The download goes to a file, so `set -e` stops the script when it fails, which
`curl ... | ash` would not.

A script that installs packages runs as root:

```json
{
  "docker_installation_image": "debian:bookworm-slim",
  "docker_installation_user": "root",
  "docker_installation_script": "#!/bin/bash\nset -e\napt-get update\napt-get install -y --no-install-recommends ca-certificates curl\ncd /mnt/server\ncurl -fsSL -o server.tar.gz https://example.com/server.tar.gz\ntar -xzf server.tar.gz\nrm server.tar.gz\n"
}
```

It runs only where the work directory and every directory above the server
directory belong to root and are writable by no one else, and is refused
otherwise, on gameapctl's layout where the work directory belongs to the game
server user included; see [Installation Container](#installation-container). A
daemon that runs as root hands the files and the directory to the game server
user afterwards, so the script needs no `chown`; on Linux it keeps the server
directory locked to root while the script runs.

The shell is auto-detected from the shebang (`#!/bin/ash`). To override explicitly:

```json
{
  "docker_installation_image": "ghcr.io/parkervcp/installers:alpine",
  "docker_installation_script": "...",
  "docker_installation_entrypoint": "ash"
}
```

#### Additional Volumes

JSON array format:
```json
{
  "docker_volumes": "[\"/shared/maps:/server/maps:ro\", \"/shared/configs:/server/configs\"]"
}
```

Comma-separated format:
```json
{
  "docker_volumes": "/shared/maps:/server/maps:ro,/shared/configs:/server/configs"
}
```

#### Capabilities and Privileged Mode

```json
{
  "docker_capabilities": "NET_RAW,NET_ADMIN,SYS_NICE",
  "docker_privileged": "false"
}
```

### Port Mapping

Ports are automatically mapped based on server configuration:

| Server Port  | Container Mapping                                              |
|--------------|----------------------------------------------------------------|
| Connect Port | `{IP}:{ConnectPort}:{ConnectPort}/tcp` and `/udp`              |
| Query Port   | `{IP}:{QueryPort}:{QueryPort}/udp` (if different from Connect) |
| RCON Port    | `{IP}:{RCONPort}:{RCONPort}/tcp` (if different from Connect)   |

### Container Lifecycle

```
Install:
  └─> If docker_installation_image && docker_installation_script:
      └─> Pull installation image
      └─> Hold the server directory: until the end, the panel changes nothing
          in it and reads nothing by a path that leads into it
      └─> Open the server directory, remove a legacy .gameap_install.sh
      └─> On a daemon that runs as root on Linux: refuse where Docker remaps the
          users of containers (userns-remap)
      └─> As root: print a warning
      └─> As root or as a user given by name: refuse unless only root can change
          the path of the server directory, and, on a daemon that is not root,
          unless the engine runs root of the container as another user
      └─> On a daemon that runs as root: lock the server directory to root for a
          container that runs as root on Linux, hand it to the server user for
          any other
      └─> Check the path still leads to the server directory
      └─> Create temp container, server.WorkDir mounted at /mnt/server
      └─> Copy the script to /tmp/gameap_install.sh in the container
      └─> Check the path again, run container, wait for completion
      └─> Remove temp container with its anonymous volumes
      └─> Lock a locked server directory again, check the server directory,
          hand it over to the server user
      └─> Unlock a locked one, unless the check failed or the container may
          still run; give it back as it was if the container never started
      └─> Release the server directory
  └─> Else: Pull docker_image (optional)

Start:
  └─> Remove existing container (if any) with its anonymous volumes
  └─> Pull image (if missing)
  └─> Create container
  └─> Start container

Stop:
  └─> Stop container (30s timeout)
  └─> Remove container with its anonymous volumes

Uninstall (the server is deleted):
  └─> Stop container (30s timeout)
  └─> Remove container with its anonymous volumes

Status:
  └─> Inspect container
  └─> Return Running/NotRunning

GetOutput:
  └─> Get container logs (last 500 lines)

SendInput:
  └─> Attach to container stdin
  └─> Write input
```

### Anonymous Volumes

For a volume the image declares (`VOLUME` in its Dockerfile) at a path where
nothing is mounted, the engine creates an anonymous volume with the container.
Every container the daemon removes goes with its anonymous volumes, with Docker
and with Podman alike: the installation container, one an earlier installation
left under its name, the container Docker reads `/etc/passwd` of the image
through (`gameap-install-<xid>-image`, see
[Installation Container](#installation-container)), and the container of a game
server once the server stops, before the server starts, and when the server is
deleted. The daemon starts no container it removed again, and the next
container gets new volumes, filled from the image again, so nothing reached the
old ones any more. Nothing mounted into the container is removed: the server
directory and the directories of `docker_volumes` stay, and neither engine
removes a named volume.

What a game server writes into a volume its image declares lasts only as long
as its container, until the server stops or restarts. Keep what must last in
the server directory: set `docker_workdir` to the path the image declares, or
mount a directory there with `docker_volumes`.

Earlier versions of the daemon removed containers without their anonymous
volumes, and left them on the node each time they removed the container of an
installation or of a game server whose image declares a volume. To find them,
list the volumes no container uses:
`docker volume ls -f dangling=true` or `podman volume ls -f dangling=true`.
The list holds the named volumes no container uses at the moment as well; an
anonymous volume is named with 64 hexadecimal digits. Look into one before you
remove it with `docker volume rm` or `podman volume rm`: it holds what the
container that used it wrote there last.

### Process Manager Config Options

```yaml
process_manager:
  name: docker
  config:
    image: "debian:bookworm-slim"      # Default base image
    memory_limit: "2g"                  # Default memory limit
    cpu_limit: "1.0"                    # Default CPU limit
    host: "tcp://remote-docker:2376"   # Docker daemon address (DOCKER_HOST)
    cert_path: "/path/to/certs"        # TLS certificates directory (DOCKER_CERT_PATH)
    api_version: "1.41"                # Docker API version (DOCKER_API_VERSION)
```

#### Docker Connection Options

| Config Key    | Env Var Equivalent   | Description                                                                      |
|---------------|----------------------|----------------------------------------------------------------------------------|
| `host`        | `DOCKER_HOST`        | Docker daemon address (e.g., `tcp://remote:2376`, `unix:///var/run/docker.sock`) |
| `cert_path`   | `DOCKER_CERT_PATH`   | Directory containing `ca.pem`, `cert.pem`, `key.pem` for TLS                     |
| `api_version` | `DOCKER_API_VERSION` | Docker API version to use                                                        |

If none of these keys are set, the client falls back to `client.FromEnv` (reads from environment variables).

---

## Podman Process Manager

The Podman process manager runs game servers inside Podman containers using the Podman REST API.

### Features

- Compatible with Docker metadata keys (uses same `docker_*` prefix)
- Container lifecycle management
- Automatic image pulling
- Port mapping
- Resource limits
- Volume mounting
- Rootless container support

### Prerequisites

Podman socket must be running:

```bash
# For rootless Podman
systemctl --user start podman.socket

# For root Podman
sudo systemctl start podman.socket
```

### Configuration Priority

Same as Docker - see [Configuration Priority](#configuration-priority) above.

### Metadata Keys

Podman uses the same metadata keys as Docker for compatibility:

| Key                              | Description                   | Example              | Default                    |
|----------------------------------|-------------------------------|----------------------|----------------------------|
| `docker_image`                   | Container image               | `gameap/csgo:latest` | `debian:bookworm-slim`     |
| `docker_container_name`          | Custom container name         | `my-server`          | Server UUID                |
| `docker_memory_limit`            | Memory limit                  | `2g`, `512m`         | No limit                   |
| `docker_cpu_limit`               | CPU limit (cores)             | `2.0`, `0.5`         | No limit                   |
| `docker_network_mode`            | Network mode                  | `bridge`, `host`     | `bridge`                   |
| `docker_capabilities`            | Linux capabilities            | `NET_RAW,SYS_NICE`   | None                       |
| `docker_privileged`              | Privileged mode               | `true`, `false`      | `false`                    |
| `docker_volumes`                 | Additional volumes            | `["/data:/data:ro"]` | None                       |
| `docker_dns`                     | DNS servers                   | `8.8.8.8,8.8.4.4`    | System default             |
| `docker_workdir`                 | Server directory mount path   | `/home/container`    | `/server`                  |
| `docker_installation_image`      | Installation image            | `node:18`            | None                       |
| `docker_installation_script`     | Installation script           | `#!/bin/bash\n...`   | None                       |
| `docker_installation_entrypoint` | Shell for installation script | `ash`, `/bin/sh`     | Auto-detected from shebang |
| `docker_installation_user`       | User to run installation as   | `1000:1000`, `root`  | The game server's user     |

As with Docker, the server directory is mounted at `docker_workdir`, which is the
container working directory by default; a configured process work directory
(`work_dir*` keys, see the root README) is joined onto it. `{dir}` and `{work_dir}`
in the start command expand to those container paths. A configured `home_dir*`
is joined onto `docker_workdir` as well and exported as `HOME`, and installation
uses the `/mnt/server` mount for both.

The installation container works as described in
[Installation Container](#installation-container) for Docker. Podman gives the
copied script to the user the container runs as, and rootless Podman maps the
users of the container to the subordinate ids of the user it runs as. The wait
for the installation container and the pull of an image last as long as they
take, bounded by the timeout of the installation task alone, not by the five
minutes the other requests to Podman get. The output of the script is written
however the wait ends. Containers go with their anonymous volumes as with
Docker, see [Anonymous Volumes](#anonymous-volumes).

The logs endpoint of Podman puts a header of 8 bytes before every chunk of the
output, telling whether it came from stdout or stderr, whatever the log driver
and whether the container has a terminal. The daemon takes the headers out:
the output of the installation and of the console is plain text, both streams
in the order they came. Output that does not start with such a header is
passed on as it is.

The daemon passes the output on as it reads it and does not gather it first:
it copies every chunk through a buffer of 32 KiB, however long the engine made
the chunk, for the console and the installation output alike, with Podman and
with Docker. Podman answers with the last lines of the output (500 for the
console, 5000 for the installation) and counts lines by their newlines, so a
line the container never ends is one line however long it grows, and the
container decides how much the answer holds. How Podman sends such a line
depends on the log driver and on the version of Podman. With `journald`, and
with `k8s-file` from Podman 4.7 on, it sends the pieces conmon cut the line
into: at most 8 KiB with `k8s-file` and about 16 KiB with `journald` (Podman
6.2). Podman 4.6 and older join the pieces of a `k8s-file` line and send the
line in one chunk; they build that chunk in their own memory first, in a time
that grows with the square of its length (a 64 MiB line took Podman 4.3.1 over
half a minute), and go on with it after the daemon stops waiting. Docker
answers the console with its last 500 log messages, and with the `json-file`
and `local` log drivers a message holds at most 16 KiB of a line (Docker 29).
An engine that answers in the API of Docker need not: Podman's
Docker-compatible socket sends a line as its own logs endpoint does.

The daemon answers a console log request of the panel apart from the other
requests, so a console that takes long to read holds up none of them. One read
of the console of a server runs at a time, and the next request of that server
waits for it. A request is answered within 25 seconds, with an error when its
console was not read in time. The read itself goes on for up to 5 minutes and
keeps the console of its server until it ends, so that the engine is never
asked for the same console twice at once.

### Socket Configuration

```yaml
process_manager:
  name: podman
  config:
    socket_path: "unix:///run/user/1000/podman/podman.sock"
```

Default socket paths:
- Rootless: `unix:///run/user/{UID}/podman/podman.sock`
- Root: `unix:///run/podman/podman.sock`

### Examples

#### Basic Configuration

```yaml
process_manager:
  name: podman
  config:
    image: "debian:bookworm-slim"
```

#### Game Metadata Example

```json
{
  "docker_image": "gameap/minecraft:latest",
  "docker_memory_limit": "4g",
  "docker_cpu_limit": "2.0",
  "docker_dns": "8.8.8.8,1.1.1.1"
}
```

---

## Comparison: Docker vs Podman

| Feature         | Docker                 | Podman                    |
|-----------------|------------------------|---------------------------|
| Windows Support | Yes                    | No                        |
| macOS Support   | Yes                    | Yes                       |
| Linux Support   | Yes                    | Yes                       |
| Rootless        | Requires setup         | Native                    |
| Daemon          | Required               | Daemonless                |
| SDK             | Docker Go SDK          | REST API                  |
| Socket          | `/var/run/docker.sock` | `/run/podman/podman.sock` |

---

## Error Handling

Both Docker and Podman process managers implement:

- **Retry logic**: Connection errors are retried with exponential backoff (100ms to 5s, max 3 retries)
- **Graceful container removal**: On stop and uninstall a container is stopped first, then removed with its anonymous volumes (see [Anonymous Volumes](#anonymous-volumes))
- **Image auto-pull**: Missing images are automatically pulled on start
- **Stop timeout**: 30 seconds default timeout for graceful container stop

---

## Troubleshooting

### Docker

**Connection refused**
```bash
# Check Docker daemon is running
sudo systemctl status docker

# Check socket permissions
ls -la /var/run/docker.sock
```

**Permission denied**
```bash
# Add user to docker group
sudo usermod -aG docker $USER
# Re-login required
```

### Podman

**Socket not found**
```bash
# Start Podman socket (rootless)
systemctl --user enable --now podman.socket

# Verify socket exists
ls -la /run/user/$(id -u)/podman/podman.sock
```

**Connection refused**
```bash
# Check Podman socket status
systemctl --user status podman.socket

# Test socket
curl --unix-socket /run/user/$(id -u)/podman/podman.sock http://d/v4.0.0/libpod/info
```
