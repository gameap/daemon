# GameAP Daemon

[![Coverage Status](https://coveralls.io/repos/github/gameap/daemon/badge.svg?branch=master)](https://coveralls.io/github/gameap/daemon?branch=master)

The server management daemon

The daemon communicates with the GameAP panel over gRPC only: it opens an
outbound connection to the panel and keeps a bidirectional stream for tasks,
server statuses, file transfers, console access and metrics. The daemon does
not listen for incoming connections from the panel.

## Enrollment

The easiest way to connect a node is the enroll command. It contacts the
panel with a setup key, downloads the TLS certificates and writes a ready
config file:

```bash
gameap-daemon enroll --connect grpc://panel.example.com:31718/<setup-key>
```

| Flag            | Default                                  | Info
|-----------------|------------------------------------------|------------
| --connect       | (required)                               | Connect URL (grpc://host:port/setupKey)
| --config-path   | /etc/gameap-daemon/gameap-daemon.yaml    | Path to write the config file
| --certs-dir     | /etc/gameap-daemon/certs                 | Directory to save TLS certificates
| --listen-ip     | 0.0.0.0 (auto-detected outbound IP)      | Node IP reported to the panel
| --listen-port   | 31717                                    | Node port reported to the panel
| --work-path     | /srv/gameap                              | Working directory for game servers

## Configuration

Configuration file: gameap-daemon.yaml

### Base parameters

| Parameter                 | Required              | Type      | Info
|---------------------------|-----------------------|-----------|------------
| ds_id                     | yes                   | integer   | Dedicated Server ID
| api_key                   | yes                   | string    | API Key (sent in the gRPC registration)
| api_host                  | deprecated            | string    | Fallback source for the gRPC address (host:31718) and insecure transport detection (`http://` prefix). Prefer `grpc.address` / `grpc.insecure`
| log_level                 | no                    | string    | Logging level (trace, debug, info, warning, error, fatal)

### Directories

| Parameter                 | Required              | Type      | Info
|---------------------------|-----------------------|-----------|------------
| work_path                 | yes                   | string    | Base directory of the game servers. A server directory is `work_path` + the server `dir` from the panel
| tools_path                | no                    | string    | Directory of the tools plugins download with `get-tool`, appended to PATH. Default: `<state_path>/tools` for a daemon running as root on Linux or macOS, `<work_path>/tools` otherwise. Such a daemon does not use a `tools_path` inside `work_path` either, and keeps the tools in `<state_path>/tools` with a warning, see [The tools directory](#the-tools-directory)
| state_path                | no                    | string    | Absolute path of the directory the daemon keeps its own files in. Default: see below
| steamcmd_path             | no                    | string    | Directory that contains steamcmd, see [Steam](#steam)

`state_path` holds nothing of the game servers. The daemon creates it, with the
permissions `0755`, when it first needs it.

| OS      | Default `state_path`
|---------|------------
| Linux   | `/var/lib/gameap-daemon`
| macOS   | `/Library/Application Support/gameap-daemon`
| Windows | `%ProgramData%\gameap-daemon` (nothing is kept there yet)

What the daemon keeps in it:

- `systemd/` (`0700`): the console logs and the console input FIFOs of the game
  servers the `systemd` process manager runs in the `system` scope. They used to
  be kept in `<work_path>/.systemd-services/`, see
  [Console files](internal/processmanager/README.md#console-files).
- `tools/` (`0755`): the tools of a daemon that runs as root and has no
  `tools_path`, or cannot use the one it has, see
  [The tools directory](#the-tools-directory).

On a daemon that runs as root, `state_path` and the directories in it must be
root's alone, in the sense of [Programs the daemon runs](#programs-the-daemon-runs):
the daemon acts on what it keeps there as root. When they are not, the daemon
refuses to use them, and the error names the directory. Nobody else may even
add an entry to `state_path`, which a sticky directory such as `/tmp` lets
others do, and a missing `state_path` is created only below a directory nobody
else can add an entry to: others could put a symbolic link where the daemon is
about to create a directory.

A daemon that does not run as root uses `state_path` only for the `systemd`
process manager in the `system` scope, and cannot create the default in a
directory of root. Set `state_path` to a directory its own user owns and the
game servers cannot write to, or create the default for it, for example with
`install -d -o <daemon user> -m 0755 /var/lib/gameap-daemon`. Otherwise
starting a game server, restarting it and its console fail with
"state_path ... cannot be used: a daemon that does not run as root needs
state_path set to a directory it can write to".

### gRPC connection

Either `grpc.address` or the deprecated `api_host` must be set.

| Parameter                     | Required              | Type      | Info
|-------------------------------|-----------------------|-----------|------------
| grpc.address                  | yes*                  | string    | Panel gRPC endpoint (host:port)
| grpc.insecure                 | no (default false)    | boolean   | Disable TLS (plaintext connection)
| grpc.heartbeat_interval       | no (default 30s)      | duration  | Heartbeat period
| grpc.connect_timeout          | no (default 30s)      | duration  | Dial timeout
| grpc.initial_reconnect_delay  | no (default 1s)       | duration  | First reconnect delay
| grpc.max_reconnect_delay      | no (default 60s)      | duration  | Reconnect delay cap

\* If `grpc.address` is empty, the address is derived from `api_host` as host:31718.

### SSL/TLS (mTLS for the gRPC connection)

Certificates can be specified either as file paths or as inline PEM values.
If both are set, inline values take precedence over file paths.

#### File paths

| Parameter                 | Required              | Type      | Info
|---------------------------|-----------------------|-----------|------------
| ca_certificate_file       | yes*                  | string    | Path to CA Certificate file
| certificate_chain_file    | yes*                  | string    | Path to Server Certificate file
| private_key_file          | yes*                  | string    | Path to Server Private Key file
| private_key_password      | no                    | string    | Server Private Key Password

#### Inline PEM values

| Parameter                 | Required              | Type      | Info
|---------------------------|-----------------------|-----------|------------
| ca_certificate            | yes*                  | string    | CA Certificate PEM
| certificate_chain         | yes*                  | string    | Server Certificate PEM
| private_key               | yes*                  | string    | Server Private Key PEM

\* For each certificate, either the file path or the inline PEM value must be
provided. Not required when the connection is insecure (`grpc.insecure: true`
or an `http://` `api_host`).

Inline PEM example:
```yaml
ca_certificate: |
  -----BEGIN CERTIFICATE-----
  MIIDPTCCAiWgAwIBAgIRAIy/eAu45373SY5SxmS8HsowDQYJKoZIhvcNAQELBQAw
  ...
  -----END CERTIFICATE-----
certificate_chain: |
  -----BEGIN CERTIFICATE-----
  MIIDPTCCAiWgAwIBAgIRAIy/eAu45373SY5SxmS8HsowDQYJKoZIhvcNAQELBQAw
  ...
  -----END CERTIFICATE-----
private_key: |
  -----BEGIN PRIVATE KEY-----
  MIIEvgIBADANBgkqhkiG9w0BAQEFAASCBKgwggSkAgEAAoIBAQCaJGeZltblsjgD
  ...
  -----END PRIVATE KEY-----
```

### Metrics filters

| Parameter                 | Required              | Type      | Info
|---------------------------|-----------------------|-----------|------------
| if_list                   | no                    | list      | Network interfaces to report. Empty/unset = physical, non-loopback interfaces only
| drives_list               | no                    | list      | Disk mounts to report. Empty/unset = root `/` plus the work_path drive

### Steam

| Parameter                 | Required              | Type      | Info
|---------------------------|-----------------------|-----------|------------
| steamcmd_path             | no                    | string    | Path to the directory that contains steamcmd
| steam_config.login        | no                    | string    | Steam account login (anonymous when empty)
| steam_config.password     | no                    | string    | Steam account password
| steam_config.group        | no                    | string    | Shared OS group for the steamcmd directory (see below)

When the daemon runs as `root` and a game server has its own `su_user`, steamcmd is
executed under that unprivileged user (least privilege; files end up owned correctly
for both install and updates). Because `steamcmd.sh` self-updates and writes into its
own directory, that directory must be writable by every `su_user`.

A daemon that runs as `root` does not run steamcmd for a game server without
`su_user`, or with an `su_user` that has uid 0: the installation fails with an
error. steamcmd would run as root from a directory the game servers write to.

Before running steamcmd the daemon applies, recursively, the setgid bit plus group
`rwx`/`rw` to `steamcmd_path`, changing only the group (the owner is preserved). The
group is taken from `steam_config.group`, falling back to the `su_user` primary group
when empty.

Everything below `steamcmd_path` is shared with that group, whatever stands under that
name. The daemon therefore shares the directory only when nobody but root can have
put it there:

- there is no symlink on the way to it: configure the path with its links resolved,
  as `realpath` prints it;
- every directory above it belongs to root, and is writable neither by a group other
  than root's nor by every user. A directory with the sticky bit, such as `/tmp`, is
  passed on the way, but not as the one that holds steamcmd. The steamcmd directory
  itself may belong to a `su_user`;
- it is not the `work_path` itself or a directory above it.

Otherwise the daemon leaves the permissions as they are: whoever can change a
directory above `steamcmd_path` can put another directory in its place, that of
another game server or the one all of them lie in, and sharing it would make those
files writable for the group. The installation output carries a warning then, and
steamcmd runs with whatever access its directory already gives the `su_user`.

Keep steamcmd in a directory of its own that only root can change, for example
`/opt/gameap/steamcmd`. A `<work_path>/steamcmd` is not shared where the `work_path`
belongs to the user the game servers run as, as on a Linux node gameapctl has set up.
That is harmless while every server runs as that one user, which owns steamcmd
already. A node with several `su_user`s needs `steamcmd_path` out of such a
`work_path`, and the directory the game servers lie in owned by root as well: the
steamcmd directory is writable for the group once shared, and a user who owns the
directory of the game servers can move it, with every game server in it, into
steamcmd on the same file system.

The share goes through the tree as the hand-over of a server directory does, see
[Installation](#installation), with the same bounds. Where the hand-over fails, the
share goes on: a directory 1024 levels down and an entry it cannot open are left as
they are, with all that lies in them, and so is a directory below `steamcmd_path`
it cannot list to its end, with what it had not listed yet: what it listed before
is shared, as the share lists a batch of names at a time and goes through them
before the next. The output names each as a warning, as it names a file left alone:

```
Warning: "deep/d/d/.../d (1024 levels down)" in the steamcmd directory /opt/gameap/steamcmd was not shared with the game server group: the tree is nested too deep: no directory 1024 levels down is listed
```

The rest of the tree is shared, and the installation goes on. Every member of the
group can write to the shared directory: with a tree nested too deep, one of them
could otherwise stop every installation from Steam on the node. What is left as it
is keeps the group and the mode it had, which gives the group nothing a share would
not. The share still fails the installation where it cannot change an entry, cannot
list the steamcmd directory itself to its end, or cannot look up the group. What it
shared before stays shared.

The share gives the group every entry below `steamcmd_path` that has one name, and
leaves a file with more names than one as it is. Unlike the installation, see
[Installation](#installation), it does not tell a file of the node from one of
steamcmd. On a node that does not protect hard links, macOS among them, a member of
the group can give a file of the node a name in the shared directory, and once the
node has put a new file in place of its own, as it does with `/etc/shadow` on every
change of a user, that name is the only one of the file: the next share gives it to
the group, which can read and write it then. On Linux, keep `fs.protected_hardlinks`
on where steamcmd is shared.

On a node with several different `su_user`s, set `steam_config.group` to a shared
group and add every `su_user` to it (e.g. `usermod -aG <group> <su_user>`). The
daemon then keeps the steamcmd directory consistently group-shared so self-updates
succeed regardless of which server triggers them. `steam_config` is read from the
yaml config only (it is not pushed from the API). This whole step is a no-op when
the daemon does not run as `root`.

### Other

#### Only on Windows

| Parameter                 | Required              | Type      | Info
|---------------------------|-----------------------|-----------|------------
| path_7zip                 | no                    | string    | Path to 7zip file archiver. Example: "C:\Program Files\7-Zip\7z.exe"
| path_starter              | no                    | string    | Path to GameAP Starter. Example: "C:\gameap\gameap-starter.exe"

### Removed configuration keys

The legacy protocols (the inbound binn/TLS listener and the HTTP REST API
client) have been removed, the daemon is gRPC-only now. The following keys
are ignored if present in a config file (unknown keys do not cause errors):

`listen_ip`, `listen_port`, `daemon_login`, `daemon_password`,
`password_authentication`, `dh_file`, `stats_update_period`,
`stats_db_update_period`, `grpc.enabled`, `task_manager.update_period`

## Local repositories

The local repository of a game or a game mod is a path on the node, to an archive or
to a directory, that the daemon installs from. On Linux and macOS the daemon reads it
without following a symlink in any component of the path: it reads with its own
privileges, and whoever could put a link on the way would have it read, and hand to a
game server, any file of the node. A path through a link is refused. The installation
output names the link, and the installation goes on to the next source (the remote
repository, then Steam); it fails only when no source is left. With a source after
it the task succeeds, and only its output tells that the local repository was passed
over.

Configure the path with its links resolved, as `realpath` prints it:

- on macOS, `/var`, `/tmp` and `/etc` are links into `/private`;
- on OSTree systems (Fedora CoreOS, Silverblue), `/srv`, `/home`, `/opt` and `/mnt`
  are links into `/var`;
- a directory moved to another disk and linked back counts as well. A `work_path`
  may stay such a link, a repository path may not.

A daemon running as `root` also warns when the repository, or a directory on the way
to it, can be changed by a user other than root: whatever that user puts there is
installed into the game servers. A repository below a `work_path` that belongs to the
user the game servers run as, such as `/srv/gameap/repo` on a node gameapctl has set
up, is one. Keep local repositories in a directory only root can change, out of the
`work_path`.

On Windows the path is followed as it is written, links included: keep a repository
out of the directories the game servers can write to.

## Remote repository links

The remote repository of a game or a game mod is a direct `http://` or `https://`
link to one file. The daemon downloads the file and installs it into the server
directory: an archive is unpacked, any other file is stored under its own name.
Whether a file is an archive is read off the name the link gives it (`.zip`,
`.tar.gz`, `.tar.xz`, `.7z`, `.rar` and the like), so a `.jar` or a `.pk3` is kept
as it is.

Nothing but such a link is understood. A link with `//` in its path, such as
`https://files.example.com/hlds.tar.gz//cstrike`, is refused with an error that
says so: the library the daemon used to download with (go-getter) took what follows
`//` for a directory inside the archive, to install that directory alone, and the
daemon does not. Link the file itself, and keep in the archive only what is to be
installed. The same holds for the `git::`, `s3::` and other prefixes of that
library, and for schemes other than `http` and `https`.

Two parameters of the query are addressed to the daemon. They are taken out of
the link before it is requested, and the rest of the query is sent to the server
as it is written.

| Parameter               | Meaning                                                                          |
|-------------------------|----------------------------------------------------------------------------------|
| `checksum=<hex>`        | The file has to hash to this sum. Its type is told by its length                 |
| `checksum=<type>:<hex>` | The same with the type named: `md5`, `sha1`, `sha256` or `sha512`                |
| `checksum=file:<link>`  | The sum is looked up in the checksum file behind an `http://` or `https://` link |
| `archive=<format>`      | The file is unpacked as an archive of this format, whatever it is called         |
| `archive=true`          | The file is unpacked, and its format is read off its content                     |
| `archive=false`         | The file is stored as it is, also under the name of an archive                   |

```
https://files.example.com/hlds.tar.xz?checksum=sha256:9f2c...e1
https://files.example.com/hlds.tar.xz?checksum=file:https://files.example.com/SHA256SUMS
https://files.example.com/download?id=42&archive=zip
https://files.example.com/maps.zip?archive=false
```

A file that does not hash to its checksum is not installed. It is one more source
that failed, and the installation goes on to the next one, as it does after a
download that broke off. The parameters stay in the link when its host is replaced
through `remote_repository_replacements`, so a mirror is held to the checksum of
the original.

A checksum file is what `sha256sum`, `md5sum` and their kin write
(`<hex>  hlds.tar.xz`), the BSD notation of `sha256sum --tag`
(`SHA256 (hlds.tar.xz) = <hex>`), or the sum alone. The file is looked up in it by
its name, or by its path from the directory of the checksum file. A checksum file
larger than 4 MiB is refused.

The output of an installation and the errors of a download name a link without
its password and without its query: either may be all it takes to get the file,
and a signed link keeps its token in the query.

The formats `archive` knows are `zip`, `tar`, `tar.gz` (`tgz`), `tar.bz2` (`tbz2`,
`tbz`), `tar.xz` (`txz`), `tar.zst` (`tzst`), `7z`, `rar`, and `gz`, `bz2`, `xz`,
`zst` for a single compressed file. Any other value fails the source before
anything is downloaded.

The source of the `get-tool` command is a link of the same kind. A tool is always
stored as it is served: `checksum` is verified, and `archive` with anything but
`false` is refused.

## A server directory that is a symlink

An operator may keep the directory of a game server elsewhere in the `work_path` and
put a symlink in its place. Whoever can write to the directory the game servers lie
in can put one there as well, and the installation unpacks into what the link leads
to with the privileges of the daemon, then gives that tree to the user of the game
server. The daemon therefore refuses a server directory that a symlink in its place,
or one on the way to it, leads

- to the `work_path`, or to a directory that holds it;
- back to the directory that holds the link, or to one above it: that directory holds
  the directories of the other game servers, whatever names they have by then;
- to the steamcmd or the tools directory, or into one of them;
- to the directory of another game server, or into it;
- to a directory, or into one, that belongs to another user than root and the user
  the game server runs as. The directory of another game server renamed aside, so
  that the name the daemon knows it by leads nowhere, still belongs to the user of
  that game server.

The steamcmd and the tools directory are known by what their paths led to when the
daemon started, as well as by their paths: renamed aside, they are refused all the
same. One created after the daemon started is known by its path only.

Installing and updating the game server, by the daemon or by the installation
container of Docker or Podman, fail then with the reason:

```
directory "servers/a": a symlink stands in its place and leads into the directory of another game server, "servers/b": refused as the directory of a game server
```

Starting the game server does not look at its directory: the process manager runs it
in the path of the directory, and Docker and Podman mount that path, through whatever
symlink stands there when the game server starts.

A game server the operator configures inside another one by its path, without a
link, is not refused. Removing a game server whose directory is a symlink takes away
the link only.

A delete script, `scripts.delete` in the configuration of the node, is run without
these checks: the daemon does not look at the directory, and the script gets its
path, through whatever symlink stands in its place or on the way to it by then. A
reinstallation looks at the directory before it runs the delete script only where
`scripts.install` is empty: an install script installs into a directory the daemon
does not open. A delete script has to tell such a symlink apart itself.

These checks look at what a symlink leads to. A user who owns both the `work_path`
and the directory the game servers lie in can also move that directory, with the
directories of the other game servers in it, into the directory of its own game
server, where no symlink is involved, and the installation then hands what lies there
to that user, see [Installation](#installation). Where game servers run as different
users, keep both directories root's.

On Windows a junction in place of the directory is refused whatever it leads to. A
symlink there is refused when it leads to one of those directories, but not when it
leads into one, and the owner of the directory it leads to is not looked at.

## File manager

The file manager of the panel reads and changes the files of a game server with
the privileges of the daemon. A request confined to the directory of a game server
is made for the user the game server runs as: its `su_user`, or the user of the
daemon for a server without one. A daemon that is not root runs every game server
as its own user. On Windows such a request is confined to the directory of the game
server as well, but the file manager does not look at who owns a file or a directory
there: what this section tells of owners holds on Linux and macOS.

### The directory of a game server

The installation gives the directory of a game server to that user, and the file
manager works in it only while it belongs to that user. Where the directories of the
game servers lie in one the user they run as can write to, as on a Linux node
gameapctl has set up, a tenant can put another directory in place of its own: one of
root's, with files of the node in it. A request into the directory of a game server
that belongs to anyone else is refused, and the refusal says how to set it right:

```
permission denied: the game server directory does not belong to the user the game server runs as: "servers/a" belongs to uid 0, and the game server runs as gameap, uid 1000. Where the output of an installation in a container says that it stays locked to root, make sure that container no longer runs, check what the directory holds, and give it back with the command that output gives. Otherwise, make sure it is the directory of this game server: cd -P /srv/gameap/servers/a && /bin/pwd -P goes to it and prints where that is. That rules out a symlink only: a directory of another game server moved here under this name prints the same path. Where uid 0 runs another game server, compare with ls -ld /srv/gameap/servers/* first. Then install the game server again, or, from there, see what in it is not of uid 1000 with: find . ! -user 1000, and run: test "$(/bin/pwd -P)" = /srv/gameap/servers/a && chown -R 1000:1000 .
```

The directory may be that of another game server the tenant has renamed to this
name, and `/bin/pwd -P` prints the same path for it, see below: where the owner the
refusal names runs another game server, compare the directory with those of the
other game servers before anything else, `ls -ld <work_path>/servers/*` and what is
in them. `find` shows what `chown -R` would hand to the user besides. Installing the
game server again is advised for a directory of root's only: one of another user
would be removed by a reinstallation, or handed to this game server's user by an
update. For a server without a `su_user` the refusal names the user of the daemon,
and `chown` is the way to set it right. The paths in the refusal are quoted for the
shell where they need it. A directory of root's may also be one an installation in a
container left locked, see below: the refusal sends the operator to the output of that
installation first.

A game server that runs as root has a directory of root's. The user is looked up on
the node for every request: one the node does not have fails the request, and so do
game servers that share one directory and run as different users. Requests outside
the directories of the game servers, and what the daemon does to a game server
directory as a whole (installing, updating and removing it), keep the rules of the
node.

While an installation in a Docker or Podman container holds the directory of a game
server, a request whose path leads into it is refused before its owner is looked at,
reading included, and so are a change to a directory that holds it and an archive
packed from one: the installation may lock the directory to root meanwhile, see
[the process manager](internal/processmanager/README.md#installation-container).
The daemon refuses it with:

```
servers/a: the game server directory is being installed, try again once the installation is over
```

The panel answers such a refusal with 409, `file is busy`, except for two requests.
It accepts packing and unpacking an archive with 202 and tells of the refusal in
the `archive.complete` event of that operation, and it answers the completion of a
chunked upload with 500, as 409 means missing chunks there.

A request confined to the directory of another game server whose path leads there
is refused as outside its root instead, as it is at any other time. A copy of a
directory that holds the one being installed still reads it, by the rules of the
node: the copy changes nothing there, and the files it writes elsewhere carry no
set-user-ID or set-group-ID bit. A read that began before the installation is not
waited for.

Once the installation is over, the rule of the owner applies again. For a game server
that does not run as root, a directory the installation leaves locked to root is
refused as one of root's, and the output of the installation tells why it stays
locked. The refusal therefore puts that output first: installing the game server
again or running `chown -R`, which it advises otherwise, would hand such a directory
to the game server user while the installation container may still write into it,
as an installation of the game files from a repository or from Steam runs before
that container is removed. Make sure that the installation container of the server,
`gameap-install-<xid>`, runs no more, check what the directory holds, and give it
back with the command the output of the installation gives. That output names the
container, and, like the refusal, has the shell go to the directory with `cd -P`
first, and the command act on `.` from there, only where `test` finds the shell in
the directory of the game server. Its first line reads:

```
The server directory stays locked to root, as the installation container may still be running: the game server cannot use it until an installation container checks it again, or until an operator checks what it holds and gives it back as root. First make sure that the installation container, gameap-install-3d72hehfk78t421v00b0, no longer runs: it may write into the directory until it stops. Make sure it is the directory of this game server: cd -P /srv/gameap/servers/a && /bin/pwd -P goes to it and prints where that is. From there, give it back: test "$(/bin/pwd -P)" = /srv/gameap/servers/a && chown 1000:1000 . && chmod 0750 .
```

The refusal has the shell go to the directory with `cd -P` and has `find` and
`chown -R` act on `.` from there, rather than be given its path. A command given the
path looks up the names on the way to it again, and acts on what stands under them
by then: whoever can write to the `work_path` or to its `servers` directory, as the
tenant can on a Linux node gameapctl has set up, can put a symlink in place of the
server directory, or another directory in place of `servers`, once the directory was
looked at. `cd -P` puts the shell in a directory, the one a symlink the operator
keeps in place of the server directory leads to included, and `/bin/pwd -P` asks the
system which directory the shell is in. `chown -R` runs only where `test` finds the
shell in the directory of the game server: that keeps it in the directory that was
checked, whatever the names lead to afterwards. Without the test, `chown -R` would
hand over whatever directory the shell is in: the one it was in before, `/root` say,
where `cd -P` failed, on a typo or on whatever the tenant left in place of the
directory, and the one a symlink in its place led to. The refusal compares with the
path the daemon knows the directory by: where the operator keeps a symlink in its
place, or the `work_path` lies under a symlink, the test fails until that path is
replaced with the one the directory has, see [Upgrading](#upgrading). It has to be
`/bin/pwd`, not the `pwd` built into the shell: the `cd -P` of bash looks the names
up once to tell where it goes and once more to go there, and its own `pwd -P` prints
what the first found, looked up yet again, rather than ask the system. A tenant who
swaps the names meanwhile has it print the server directory while the shell is in
`/etc`. `chown -R` follows no symlink below it.

What `/bin/pwd -P` prints rules out a symlink only. Whoever can write to the
directory that holds the server directories, as the tenant can on a Linux node
gameapctl has set up, can also rename the directory of another game server to the
name of its own, and `/bin/pwd -P` prints the same path for it: `find` then lists the
files of that game server, and `chown -R` would hand them to the tenant. Where the
owner the refusal names runs another game server, compare with the directories of
the other game servers first, `ls -ld <work_path>/servers/*` and what is in them. Where
the `su_user` can write to `servers`, set the layout right before anything else:
where game servers run as different users, keep the `work_path` and `servers` root's,
see [Startup warnings](#startup-warnings).

Where hard links are not protected, see [Files of other users](#files-of-other-users),
a file of root's in the directory may be a file of the node the tenant has given a
name there, and `chown -R` would hand it over: stop every process of the `su_user`
first (`pgrep -u <su_user>` prints nothing), and take away what `find` lists that is
not the game server's before running it.

What a symlink the operator keeps in place of the server directory leads to is held
against the same directories as for the installation, see
[A server directory that is a symlink](#a-server-directory-that-is-a-symlink),
and a request into it is refused with the reason, which the panel answers with 403:

```
permission denied: game server directory "servers/a": a symlink stands in its place and leads to where another game server, "servers/b", lies: refused as the directory of a game server
```

A request below the directory of a game server that is not there fails as one for a
file that is not there, which the panel answers with 404, and the question whether a
file is there is answered with no. It is not resolved from the `work_path` instead,
through whatever stands under the name of the directory by then.

Creating a folder there fails the same way, with 404: the file manager no longer
makes the directory of a game server, as it did for a server that was never installed
or whose directory was removed. Install the game server: an installation from a
repository or with steamcmd, and one in a Docker or Podman installation container,
make the directory through the `work_path`, without following a symlink in its place
or on the way to it, see [A server directory that is a symlink](#a-server-directory-that-is-a-symlink).
The daemon gives the directory it made to the `su_user`; the process manager hands
over what its installation container made by rules of its own. An install script,
`scripts.install`, makes the directory as the script does. For a game without
installation rules, have the `su_user` make the directory:

```
sudo -u <su_user> mkdir -m 0750 <work_path>/<server directory>
```

Root makes it only where every directory on the way to it is root's and only root
can write to it, as `namei -l <work_path>/<server directory>` shows on Linux; macOS
has no `namei`, run `ls -ld` there for `/` and for every directory on the way. There,
make it with:

```
mkdir -m 0750 <work_path>/<server directory> && chown -h <su_user>:<its group> <work_path>/<server directory>
```

`mkdir` refuses a name where anything stands already, a symlink left there included;
nobody but root can put anything there in between; and `chown -h` acts on the name
itself. Not `install -d`: it follows a symlink at the name, and one the tenant left
there while it could still write to `servers`, before only root could, stays where it
is. List such links with `find <work_path>/servers -maxdepth 1 -type l -ls`, and take
away one you did not put there with `unlink <work_path>/servers/<name>`, which does
not follow it. Elsewhere, as on a Linux node gameapctl has set up, where the
`su_user` owns the `work_path` and its `servers` directory, the tenant can put a
symlink where the directory is to be made: `install -d` follows it and gives what it
leads to, `/etc` for one, to the `su_user`. `mkdir` followed by `chown -h` does not
follow a symlink there, but the tenant can put another directory in place of
`servers` in between, and, where hard links are not protected, a hard link to a file
of the node in place of the new directory, which `chown -h` then gives away. What
the `su_user` makes itself it makes with its own rights alone: a symlink in the way
leads it nowhere it could not have gone anyway.

On a daemon that is root, the directories that a copy, or the creation of an archive,
makes in the directory of a game server belong to the user that game server runs as.
So does the file a copy writes there for a file of the game server user it copies
from, also where the node copies from the directory of one game server into that of
another: a new file goes to the user of the directory it is written in, never to the
owner of the file it copies. A copy of a file of root, and a new file a copy writes
out of the directories of the game servers or into that of a game server that runs
as root, stays root's. In the directory of a game server, a file a copy puts in place
of one that is the game server user's own, see [Files of other users](#files-of-other-users),
keeps the owner and the group of that one, as writing into it did. In place of
anything else, a symlink or a file of another user among them, it is owned as a new
file is.

A copy, a listing of a tree and the packing of an archive look up every entry by its
path, and keep the path of every directory on the way. They read no directory 1024
levels below where they start, nor one with a path longer than 4096 bytes, and fail
there with its path, shortened past 256 bytes:

```
directory "d/d/d/.../d (1024 levels down)": the tree is nested too deep: no directory 1024 levels below where the walk starts, or with a path longer than 4096 bytes, is read
```

They read a directory whole, and sorted, before they go into it, and hold what they
have read of every directory they are in until they are done with it: at most 100000
entries in all, about 28 MiB on Linux, 51 MiB with names of 255 bytes. A directory
whose entries would take them past that is not read either, and they fail there:

```
directory "d/d/d": the tree is too wide: no directory is read whose entries, with those of the directories the walk is in, are more than 100000
```

A listing of one directory reads it whole as well, whatever the pattern of the
request: a directory of more than 100000 entries is not listed, and the listing fails
with the error above. A listing of a tree answers with at most 100000 entries, and
fails at the entry that would take it past them with
`the listing has more than 100000 entries, at "<path>"`. A listing of either kind
answers with paths and names no longer than 64 MiB in all, and fails at the entry
that would take it past that with
`the paths of the listing are longer than 64 MiB in all, at "<path>"`. The panel
takes a message of 10 MiB at most unless its `GRPC_MAX_RECV_MSG_SIZE` is raised, and
a listing near these bounds is larger than that. The packing also fails once the
paths of what it is to pack are longer than 64 MiB in all, and unpacking refuses an
archive with an entry more than 1024 levels down or with a path longer than 4096
bytes.

A recursive delete goes through the tree by descriptors, never by a path, as the
removal of a game server does, and so does every other removal of a tree a tenant can
shape, such as that of a directory an unpack with the `overwrite` policy replaces
with a file of the archive. They read a directory one name at a time: they hold an
open descriptor and 8 KiB on every level they are down, two descriptors on macOS, and
go no more than 1024 levels down. A directory 1024 levels below the one being removed
is moved up into it, under a name that starts with `.gameap-removed-`, and removed
from there: a removal that fails may leave such a directory behind. On Windows, they
remove the tree as Go does, holding a batch of up to 1024 names on every level.

A removal reads a directory again from its start while its reading before took
something away, as a reading can skip names when others are taken away meanwhile,
but no more than 4 times in a row. Only the directory being removed is read for as
long as directories are moved up into it. A directory that a process of the tenant
keeps putting entries into is left with them, and the removal fails there with
`directory not empty`, as Go's own removal does where it finds a directory filled
again. A process that puts entries into a directory faster than the removal takes
them away keeps a reading going, as it does with Go's removal.

A removal stops once the work it is part of is canceled or runs out of time: a task
of a game server, such as its removal, or an unpack. It fails then, and what it has
not reached yet stays; a name that is not a directory is removed all the same. A
recursive delete through the file manager stops only when the daemon shuts down. On
Windows, only the removal of a game server stops this way, between two of the
entries its directory holds.

### Files of other users

In the directory of a game server, a file of another user than the one the game
server runs as may be a file of the node. Where hard links are not protected, a
tenant can give one a name there, and the node can leave that name the only one of
the file when it puts a new file in place of its own, as it does with `/etc/shadow`
on every change of a user. Such a file:

- is never changed. Chmod, chown and touch are refused. A write or an upload puts a
  new file in its place rather than write into it, and an upload that broke off
  starts anew rather than resume into it;
- is read, hashed, downloaded and packed into an archive only when every user may
  read it (`o+r`);
- is refused for everything when it has more names than one.

An archive of a directory that holds a file it may not read fails as a whole, rather
than leave the file out. A file of the game server user is its own by any number of
names, and so is every file with one name in the directory of a game server that runs
as root.

The refusals read, with the path of the request in place of `<name>`:

| Case | Text |
|---|---|
| A file of another user | `"<name>" is refused: permission denied: it does not belong to the game server user, it may be a file of the node` |
| The same, with more names than one | `"<name>" is refused: permission denied: it has more names than this one and does not belong to the game server user, it may be a hard link to a file of the node` |
| A FIFO, a socket or a device | `"<name>" is a FIFO: not a regular file: operation not permitted`, with `a socket` or `a device` in place of `a FIFO` |
| A directory, where a file is asked for | `"<name>" is a directory: not a regular file: operation not permitted` |

The panel answers a directory with 400, "path is a directory", and all the others, and
the refusal of the directory of a game server, with 403. The tenant sees "permission
denied" only for those; the full text, with the path, goes to the log of the panel.

### Installation

What follows holds for the installation the daemon runs itself, from a repository or
with steamcmd. An installation in a Docker or Podman container leaves the files it
makes to the process manager, which hands them over by rules of its own, see
[the process manager](internal/processmanager/README.md#installation-container).

The installation gives the server directory to the `su_user`. Where hard links are
protected, on Linux with `fs.protected_hardlinks = 1` (the default of most
distributions), it gives every entry with one name, as before, unless a process of the
user races it, see below. Elsewhere, on macOS
always and on Linux with the protection off, it gives the directories and symlinks,
the files it has written itself and the ones that are the user's already, and leaves
any other file as it is, with a warning in the installation output:

```
Warning: "cstrike/banned.cfg" in the server directory was not given to gameap: it belongs to another user and was not written by the daemon now, and with hard links not protected on this node it may be a file of the node that has no other name left
```

A file with more names than one that is not the user's is left as it is everywhere,
with the warning `it has more names than this one, it may be a hard link to a file of
the node`, and so is a device node, with `it is a device node`.

A file left as it is keeps its mode, while the directory it lies in goes to the
`su_user`, who can run it from then on, also where a directory of root's kept the user
from it before. One that runs with privileges, set-user-ID, set-group-ID with group
execute, or with file capabilities, is removed from the server directory instead, by
its name there alone: any other name it has keeps the file as it is. The output says
so:

```
Warning: "bin/su" in the server directory was removed: it is set-user-ID and is not given away, as it belongs to another user and was not written by the daemon now, and with hard links not protected on this node it may be a file of the node that has no other name left. The directory it lies in goes to the user, who could run it: only this name of it is removed
```

A file given to the `su_user` loses such privileges on the way: `chown` takes the
set-user-ID bit, the set-group-ID bit of a file its group may run, and the file
capabilities.

The hand-over goes through the tree by descriptors, never by a path, and deals with
a directory after everything in it. It reads the directories in batches and goes no
deeper than 1024 levels below the server directory, so it holds at most one open
descriptor per level, two on macOS, and about 20 MiB. It stops, and the installation
fails with the path in the output, at a directory 1024 levels down, at an entry it
cannot open for another reason than that it is gone or was replaced since the
hand-over looked at it, at a directory it cannot list, and where more than 256
entries of the directories it is listing wait to be removed: an entry is removed
once the directory it lies in is listed to the end. An entry replaced between the
look at it and its open, a directory swapped for a symlink say, is left as it is, with
a warning as for a file left alone, and the hand-over goes on: only whoever can write
to the directory that holds it can replace it, and nothing that stands under its name
now is changed. A replacement made before the look goes unseen, see below. The
directories that hold the place where it stopped stay as they were, and so does what
it did not reach: a server directory of root's that the `su_user` could not enter
stays closed, and a set-user-ID file below the place where it stopped stays out of
the user's reach. What it handed over before it stopped stays handed over. The
output names the first 20 entries left as they were or removed, and counts the rest.

A process of the `su_user` that runs during the installation, one that outlived the
stop of the server say, can keep directories of its own out of the hand-over. A
directory it keeps swapping with a symlink, while the hand-over lists the directory
that holds both, may be met as the symlink under both names: it is then neither
entered nor told of. In a test with 1500 such pairs, 514 to 626 entries stayed as they
were, with a warning for at most 2. What lies in such a directory keeps its owner and
its mode: a file of root's stays root's, and a set-user-ID file of root's, such as an
installation container that runs as root leaves, stays one the user can run once the
server directory is theirs. That process could run such a file during the installation
already, through a directory it opened before. Stop every process of the `su_user`
before an installation that runs as root to rule this out.

The server directory itself is handed over last, after everything in it, and only
then takes the mode a tar has for it, as `./` or by the name of a symlink in it that
leads back to it: a directory closed to the other users of the node, as one an
installation in a container left locked to root, stays closed until the hand-over has
dealt with everything it holds.

A daemon that is not root owns the server directory and writes into it as its owner,
on every update and from every source. An installation of such a daemon opens a server
directory its owner may not write into, as one a tar listed with `0555`, to its owner
alone before it puts anything into it, and the directory keeps that access: it takes
the mode a tar has for it with the access of its owner added, `0755` for `0555`. The
game servers run as that user as well, and taking the access away would close the
directory to nobody but the next update. A server directory its owner may not list or
enter, as one an earlier daemon left with the mode `0444` or `0311` of its tar, cannot
be opened at all, and the installation fails with `permission denied`: open it to its
owner once, as the user of the daemon, with `chmod u+rwx <work_path>/<server directory>`.

The steamcmd directory is shared with the group of the game servers by rules of its
own, see [Steam](#steam).

### Upgrading

Earlier daemons ran the after-install script as root, and so did the hooks of FiveM
and TeamSpeak 3; some setups ran the game servers themselves as root, whatever the
process manager. The files they left are root's. On Linux and macOS the file manager
no longer changes their mode, owner or times for the tenant, and reads them only where
every user may; a write or an upload puts a new file in place of one rather than being
refused, see [Files of other users](#files-of-other-users). Give every server directory
to its `su_user` where that has happened. An update from the panel does so only in
part:

- an update the daemon runs itself, from a repository or with steamcmd, gives the
  `su_user` every entry with one name on Linux with `fs.protected_hardlinks = 1`,
  see [Installation](#installation). Elsewhere it gives back none of the files of
  root it did not write itself;
- with `scripts.install` set in the configuration of the node, the update runs that
  script instead and hands nothing over. The daemon ends the output of a script that
  exits with 0 with `Executing install script successfully completed`, and that of
  one that exits with another code with `Executing script ended with an error`. A
  script that cannot be started, or is cancelled, gets neither line, and the update
  fails;
- for a game without installation rules, the update fails with
  `could not determine the rules for installing the game`;
- on Docker or Podman with an installation container, that container runs after the
  update, after a script that ran to its end as well, and the process manager hands
  over the files by rules of its own, see [the process manager](internal/processmanager/README.md#installation-container).
  A game without installation rules is updated that way alone.

In the other cases give the directory over as root, from inside it:

```
cd -P <work_path>/<server directory> && /bin/pwd -P && find . ! -user <su_user>
test "$(/bin/pwd -P)" = <the directory of this game server> && chown -R <su_user>:<its group> .
```

The first line goes to the directory, prints where that is, and lists what in it is
not the user's. Run the second only where the first printed the directory of this
game server, the one a symlink in its place leads to included, and once you have
looked at what `find` listed: `chown -R` hands it to the user along with the rest.
After the `=` goes the path you expect the directory to have:
`<work_path>/<server directory>`; where you keep a symlink in place of the server
directory, the directory that link leads to; and where the `work_path` lies under a
symlink, its path with that symlink resolved, such as `/private/var/...` for
`/var/...` on macOS. Never put there what the first line printed: that may be where
a symlink of the tenant leads. The test keeps `chown -R` in that directory. Where
`cd -P` failed, on a typo, on a server directory that is not on this node, or on
whatever the tenant left in its place, the shell is still where it was, `/root`
say, and where a symlink of the tenant led elsewhere, the shell is there: `chown -R`
would hand that directory to the user.

`/bin/pwd -P` rules out a symlink only: a `su_user` that can write to `servers` can
also rename the directory of another game server to this name, and `/bin/pwd -P`
prints the same path for that one. Where game servers run as different users, root
among them, compare with the directories of the other game servers before
`chown -R`, `ls -ld <work_path>/servers/*` and what is in them; where the `su_user`
can write to `servers`, set the layout right before anything else, see
[Startup warnings](#startup-warnings). Where hard links are not protected, stop
every process of the `su_user` first.
[The directory of a game server](#the-directory-of-a-game-server) tells why, why the
commands act on `.` rather than on the path, and why `pwd` is the one in `/bin`.

On Windows the file manager does not look at who owns a file, and none of this
applies there.

## Command placeholders and server variables

The daemon renders the game mod start command and the `scripts.*` wrappers
itself. Every `{placeholder}` is replaced once, in a single pass, so a
substituted value is never expanded again.

### Built-in placeholders

| Placeholder                             | Value
|-----------------------------------------|------------
| `{dir}`                                 | Absolute server directory (`work_path` + the server `dir`)
| `{work_dir}`                            | Absolute process working directory (see below)
| `{uuid}`, `{uuid_short}`, `{id}`        | Server identifiers from the panel
| `{ip}`, `{host}`                        | Server IP
| `{port}`, `{SERVER_PORT}`, `{PORT}`     | Connect port
| `{query_port}`, `{rcon_port}`           | Query and RCON ports
| `{rcon_password}`                       | RCON password
| `{user}`                                | System user the server runs as
| `{game}`                                | Game start code; a mod variable named `game` wins (see below)
| `{node_work_path}`, `{node_tools_path}` | Daemon `work_path` and the tools directory the daemon uses (see [The tools directory](#the-tools-directory))
| `{command}`                             | Wrapper templates only: the tokens of the server command

Node commands, the `cmdexec` tasks of the panel and of plugins, know only
`{node_work_path}` and `{node_tools_path}`. They are split into arguments before
the two are substituted as well, so each stays one argument whether it is quoted
or not, also with a space in it, such as the tools directory of a daemon that
runs as root on macOS: `/Library/Application Support/gameap-daemon/tools`.
A `cmdexec` task that is a `server-command` to a `simple` server is the
exception. Its text is a line sent to the console, so every placeholder of the
server is substituted in it (see below). The two node paths are put into that
text before it is split into arguments again, so a path with a space in it
becomes several arguments unless it is quoted inside the text as well, as in
`server-command 1 'exec "{node_tools_path}/x.cfg"'`.

The daemon substitutes placeholders in the `scripts.*` wrappers, in the server
command that fills the `{command}` of a wrapper, and in the `cmdexec` tasks.
The start command of a game server fills `scripts.start` under every process
manager. Only `simple` runs `scripts.stop`, `scripts.restart` and
`scripts.send_command`: the stop and restart commands of the server fill the
first two, and each line sent to the console of the server fills the third,
whether it is typed while the panel is attached to the console or is the text
of a `server-command` that the panel or a plugin has the daemon run, directly
or as a `cmdexec` task. Such a line is split into arguments and its
placeholders are substituted, as in any server command: with
`scripts.send_command` set to `./send.sh {command}`, the line `say {port}` runs
`./send.sh say 27015`. The other process managers substitute nothing in a line
sent to the console. The daemon runs any other command that the panel or a
plugin has it run on the node as it gets it, and substitutes nothing in it,
except in the text of a `server-command` to a `simple` server.

The panel substitutes the placeholders of two settings of the node itself, its
**Script Get Console** and **Script Send Command** (`script_get_console` and
`script_send_command`, not the `scripts.*` of the daemon), and then has the
daemon run them on the node directly. It runs the first when it cannot get the
console of a game server from the daemon, and the second, when it is set, for
each command sent to a console with `POST /api/servers/{server}/console`. The
command takes the place of `{command}`, quoted for the shell, before the panel
substitutes the other placeholders, so it substitutes them in the command as
well. `{node_work_path}` and `{node_tools_path}` are among them, also spelled
`{NODE_WORK_PATH}` and `{NODE_TOOLS_PATH}`: the first is the work path the
panel has for the node, and the second is that path with `/tools` appended,
whatever tools directory the daemon uses, see
[The tools directory](#the-tools-directory).

### Game mod variables

Every variable of the game mod (the `vars` list in the games catalogue) is a
placeholder too, in three spellings: the name as the catalogue stores it and its
all-lowercase and all-uppercase forms, so a variable `maxplayers` fills both
`{maxplayers}` and `{MAXPLAYERS}`. A mixed-case `{MaxPlayers}` is substituted
only when the catalogue spells the name that way. The value is resolved in this
order, the last one wins:

1. the variable default from the game mod;
2. the server variables (`vars` on the admin server page);
3. the server settings (the server settings page).

A built-in placeholder wins over a variable of the same name, except `{game}`:
the catalogue defines it as a mod variable (Quake 2 starts with
`+set game {game}` and a variable `game=baseq2`), so the variable wins and the
game start code is only the fallback.

Values are substituted exactly as the panel stores them. Since GameAP 4.5 the
panel validates typed variables (`int`, `float`, `bool`, `select`, ...) and
stores the canonical text: a `bool` variable is its `true_value`/`false_value`
(`1`/`0` by default), a number is its decimal text. The daemon never parses or
converts a value.

Templates are tokenized first and placeholders are substituted into the
individual tokens, so a value never splits into several arguments and shell
metacharacters in a value are harmless. An empty value yields an empty
argument: `+sv_setsteamaccount {server_token}` becomes
`+sv_setsteamaccount ""`. A flag-style `bool` variable with an empty
`false_value` should therefore be embedded in a larger token
(`--flag={var}`) rather than used as a standalone `{var}`.

### Environment

The merged variables (same order as above) are exported to the game server
process as environment variables. The name is upper-cased, `-` and spaces
become `_`, other characters are dropped (`max-players` becomes
`MAX_PLAYERS`). Then `HOME` is set when a `home_dir` is configured, and finally
`SERVER_PORT`, `PORT`, `QUERY_PORT` and `RCON_PORT`, which a variable cannot
override.

## Game server working directory

By default a game server process starts in the server directory
(`work_path` + the server `dir` from the panel). Some games keep their server
binary in a subdirectory and must be started from there, for example Ground
Branch ships `GroundBranch/Binaries/Win64/GroundBranchServer-Win64-Shipping.exe`.
The working directory of the process can be moved into such a subdirectory
without changing the server directory itself.

The directory is read from these keys, in this order, and the first non-empty
value wins:

1. server variables (per-server override, edited on the server page in the panel);
2. game mod metadata;
3. game metadata.

| Key                | Applies to                                            |
|--------------------|-------------------------------------------------------|
| `work_dir_linux`   | Linux nodes (and any OS other than Windows and macOS) |
| `work_dir_windows` | Windows nodes                                         |
| `work_dir_macos`   | macOS nodes                                           |
| `work_dir`         | Any OS, used when the OS-specific key is not set      |

On each level the key for the node OS is checked before the generic `work_dir`.
macOS does not fall back to `work_dir_linux`.

Rules for the value:

- it is a path relative to the server directory, forward slashes work on every OS
  (`GroundBranch/Binaries/Win64`);
- an absolute path (`/srv/x`, `C:\x`, `\\host\share`) or a path that leaves the
  server directory (`../x`) is rejected and the server does not start;
- control characters and `%` are rejected as well, because they cannot be
  written safely into a systemd unit;
- an empty value, `.` or `./` means the server directory, which is the historical
  behaviour;
- when the configured directory does not exist at start time, the start fails with
  `server process work directory does not exist` instead of quietly running the
  command somewhere else. Installation and updates run before that check, so a
  directory created by the installer is fine.

Only the process working directory moves. Installation, updates, deletion, the
after-install script, the panel file manager, the `{dir}` placeholder and the
Docker/Podman bind mount keep working with the server directory. The new
`{work_dir}` placeholder expands to the absolute process working directory
(inside a Docker/Podman container: the container path, like `{dir}`).

Example for Ground Branch (game mod metadata):

```
work_dir_windows: GroundBranch/Binaries/Win64
work_dir_linux:   GroundBranch/Binaries/Linux
work_dir_macos:   GroundBranch/Binaries/Mac
```

with the start command `GroundBranchServer-Win64-Shipping.exe ?MaxPlayers={max_players} ...`.

A `work_dir` set as a server variable is also exported to the process
environment as `WORK_DIR`, like every other server variable. Values from
metadata are not exported.

## Game server home directory

Every game server on a node normally runs as the same system user, so every
game that stores its configuration under `$HOME` shares one directory. SCP:
Secret Laboratory is the clearest case: it keeps per-server configs in
`$HOME/.config/SCP Secret Laboratory/config/<port>/`, and everything outside
that per-port subdirectory — accepted EULA, global plugins, permissions, key
caches — is shared between all servers on the node.

`home_dir` gives one server its own `HOME` inside its server directory. It is
read from the same three sources as `work_dir`, in the same order, and the first
non-empty value wins:

| Key                | Applies to                                            |
|--------------------|-------------------------------------------------------|
| `home_dir_linux`   | Linux nodes (and any OS other than Windows and macOS) |
| `home_dir_windows` | Windows nodes                                         |
| `home_dir_macos`   | macOS nodes                                           |
| `home_dir`         | Any OS, used when the OS-specific key is not set      |

The value follows the same rules as `work_dir`: a path relative to the server
directory, with absolute paths, paths leaving the server directory, control
characters and `%` rejected. `.` means the server directory itself.

When nothing is configured, `HOME` is left exactly as it is today: systemd
derives it from `User=`, and the other process managers inherit it from the
daemon or from the server user. This is deliberate — `hlds_run` and `srcds_run`
look for `$HOME/.steam/sdk32/steamclient.so`, so a private `HOME` must be opted
into per game.

`home_dir` is applied after the server variables, so it wins over a variable
that happens to be named `home`. Inside a Docker or Podman container `HOME`
points at the container path, like `{dir}`.

Example for SCP: Secret Laboratory (game mod metadata):

```
home_dir: .
```

with the start command `./LocalAdmin {port} --useDefault`. The configuration
then lands in `<server directory>/.config/SCP Secret Laboratory/config/<port>/`.

## After-install script

An installation that leaves `gdaemon_after_install.sh` in the server directory
runs it once the files are in place, with the server directory as its working
directory, and removes it afterwards. A script that exits with an error fails
the installation, and the other installation sources are not tried.
An update does not run the script, it only removes it.

What the script writes to its standard output and standard error, through
`/dev/stdout` and `/dev/stderr` as well, goes to the installation output, as
does the exit code of a script that fails.

The script should not leave anything running: what has to keep running belongs
in the start command of the server, which runs under the process manager. A
process the script leaves in the background, such as `./server &`, holds the
output of the script: it is read for 10 more seconds once the script has exited
and no longer after that, so the installation does not wait for that process,
which gets SIGPIPE when it writes to the output again. Redirecting its output
does not make that process a part of the server: the panel cannot show its
status, stop it or attach to its console, and where the daemon runs as a
systemd service, as gameapctl sets it up, systemd stops it whenever it stops or
restarts the service.

The script is one of the files of the game server, which its tenant can change
through the panel, so it runs with no more rights than the game server itself:

- a daemon that runs as `root` runs it as the `su_user` of the server. A server
  without `su_user`, or with one that has uid 0, does not get its script run, and
  an `su_user` the node does not know fails the installation;
- it runs only with the `tmux`, `systemd` and `simple` process managers. With
  `docker` and `podman` an installation in a container takes both
  `docker_installation_image` and `docker_installation_script`;
- it does not run on Windows (`gdaemon_after_install.ps1`);
- it has to be a regular file: a symlink, a directory or anything else under its
  name is not run.

A script that is not run because of the process manager, or because it would
run as root, is left in place: the game server may run it itself, with its own
rights. The FiveM runner `fivem_run.sh` does so on its first start when the
files it fetches are missing. A script on Windows and anything under its name
that is not a regular file are removed. The installation output says why the
script is not run.

## Running as root

On Linux and macOS the daemon normally runs as `root`, and the game servers run
as their `su_user` (`gameap` by default, often shared by every server of the
node). On Windows the daemon runs as LocalSystem, and the game servers as
`NT AUTHORITY\NetworkService` or as the accounts of the `users` section. Whoever
may manage the files of a game server in the panel and start it can run any
code as that user, so the daemon must not run, with its own privileges,
anything that user can change. This section describes how it keeps the two
apart, and what it warns about when the layout of the node does not let it.

### Programs the daemon runs

How the program of a command is found depends on whose command it is:

- The commands of a game server under the `simple` process manager (start,
  stop, restart, status, console output and input) look a bare program name
  such as `srcds_run` up in the working directory of the server process first
  and in PATH second, as the start commands of the other process managers do
  (see [How the start command's program is found](internal/processmanager/README.md#how-the-start-commands-program-is-found)).
- Every other command looks a bare name up in PATH only, and only in the
  absolute entries of PATH: `scripts.install`, `scripts.delete`, the node
  commands of the panel and of plugins, `systemctl`, `su`, `tmux`, `winsw`.
  Neither the working directory of the command nor the one of the daemon is
  searched, so a file named `systemctl` in `work_path` or `winsw.exe` in
  `C:\gameap` never runs in place of the real one.
- A name with a path separator, such as `./run.sh` or `bin/tool`, is resolved
  against the working directory of the command. An absolute one is used as it
  is.

On Linux and macOS a daemon that runs as root starts a program as root, either
as itself or as a user with uid 0, only when the program is root's alone. The
file, every directory on the way to it from `/` and every symbolic link the path
leads through have to be owned by root and writable neither by a group other
than root's (gid 0) nor by others, except for a directory with the sticky bit
such as `/tmp`. These are the rules of OpenSSH's `safe_path`. Anything else is
refused, and the error names the entry that others can change:

```
refusing to run "/srv/gameap/scripts/install.sh" as root: /srv/gameap is owned by uid 1002
```

This affects `scripts.install` and `scripts.delete` that run a file kept in a
`work_path` owned by the user of the game servers, node commands that start a
file from a server directory, and, on macOS, `tmux` from Homebrew, which
belongs to the admin user, for a server without a `su_user`. Keep such programs
in a directory of root, for example `/usr/local/bin`, or let them run as an
unprivileged user. Only the program is checked, not its arguments:
`bash /srv/gameap/script.sh` runs a script that others can change as root, so
do not configure commands like that.

The commands of a game server are not checked: what they run is the game
server's own. They run as the `su_user` of the server, and as the daemon for a
server without one (see below), so give every server a `su_user`.

A command that names the user it runs as must name the group as well, and the
other way round. One without the other is an error.

### The tools directory

The tools directory and the directories right inside it are appended to PATH,
after the directories that are already there, so a tool never stands in for a
system program such as `systemctl`, `su`, `powershell.exe` or `cmd.exe`. They
used to come first. On a daemon that runs as root a directory that others can
change, or add entries to as they can to a sticky directory such as `/tmp`, is
left out of PATH, with a warning: root runs whatever it finds there under a name
that no directory before it holds.

The tools run as root, called by name from the node commands of plugins. On
Linux and macOS a daemon that runs as root therefore keeps them in
`<state_path>/tools` (owned by root, `0755`) when `tools_path` is not set: the
default, `<work_path>/tools`, belongs to whoever owns `work_path`. It says
nothing about it, unless `<work_path>/tools`, where daemons without
`tools_path` kept their tools before, holds something: those tools are no
longer on PATH, and a warning lists them. Run the setup of the plugins that
install tools on the node again, then remove `<work_path>/tools`, and the
warning stops.

Such a daemon does not use a `tools_path` that is set either when it

- lies inside `work_path` or is `work_path` itself, as gameapctl sets it up,
- is not an absolute path,
- is not root's alone (see above), or
- lets others add entries to it, as a sticky directory such as `/tmp` does.

It uses `<state_path>/tools` instead and logs a warning on every start that
lists what the configured directory holds: the first 30 names among the first
1025 entries it reads, since others may have filled it. To stop it, set
`tools_path` to a directory outside `work_path` that only root can change, or
remove `tools_path` from the configuration.

`get-tool` downloads into the tools directory the daemon uses, only that one is
on PATH, and `{node_tools_path}` expands to it wherever the daemon substitutes
it (see [Built-in placeholders](#built-in-placeholders)). The old tools are not
copied, since others could change them: run the setup of the plugins that
install tools on the node again. A `tools_path` outside `work_path` that does
not exist yet is created, with the permissions `0755`, when the directory above
it is root's alone and does not let others add entries to it either.

When `<state_path>/tools` cannot be used, the daemon logs an error that says
why, and still does not use `tools_path` or `<work_path>/tools`.
`{node_tools_path}` expands to `<state_path>/tools` all the same, and PATH,
`get-tool` and the programs run as root take nothing from there that others can
change. Fix what the error names, then run the setup of the plugins again.

The panel does not know which tools directory the daemon uses. In the
**Script Get Console** and the **Script Send Command** of a node, whose
placeholders the panel substitutes itself, `{node_tools_path}` is always
`<work_path>/tools`, which is the tools directory only of a daemon that keeps
its tools there, see below. On a daemon that runs as root on Linux or macOS
these two scripts must therefore not use `{node_tools_path}`. Where
`work_path` belongs to the user of the game servers, as gameapctl sets it up,
`{node_tools_path}/<name>` fails, since the daemon does not run as root a file
in a directory that user can change, and `sh {node_tools_path}/<name>.sh` is
worse: the daemon checks only the program it starts, `sh`, and so runs as root
a script that user can change. Where root owns `work_path`, the script runs
what an older daemon may have left in `<work_path>/tools` instead of the tool
`get-tool` installs now, and fails where nothing is left there. Call the tool
by its name alone, which the daemon finds on PATH unless a directory before the
tools directory holds a program of that name, or by its path in the tools
directory the daemon uses: `tools_path` when the daemon uses it, as it does one
outside `work_path` that only root can change (see above), and
`<state_path>/tools` when `tools_path` is not set or the daemon logs at startup
that it does not use it. With the default `state_path` the path is
`/var/lib/gameap-daemon/tools/<name>` on Linux, and on macOS, in quotes for the
space in it, `"/Library/Application Support/gameap-daemon/tools/<name>"`. The
scripts gameapctl registers a node with, `server-output {id}` and
`server-command {id} {command}`, are commands of the daemon itself and call no
tool.

On Windows, and on a daemon that does not run as root, the tools directory is
`tools_path` as configured, or `<work_path>/tools` when it is not set: plugins
expect their tools in `<work_path>\tools` on Windows.

### Game server commands and console files

- `tmux` and `simple` run the commands of a game server as its `su_user` when
  the daemon runs as root, and as the daemon when the server has no `su_user`.
  `simple` used to run them as the daemon, that is as root. Scripts configured
  for `simple` that need root have to get it some other way, for example through
  sudo rules for that user.
- On Windows `simple` runs the game servers as the account of the daemon. The
  daemon warns about it at startup: use `shawl`, the default.
- The `systemd` process manager keeps the console log and the console input of
  each game server in `<state_path>/systemd/` instead of
  `<work_path>/.systemd-services/`, and refuses a variable, an argument of the
  start command, a working directory or a user with a control character in it.
  On each restart, and on each start of a server that is not running, a
  daemon that runs as root gives the game server a new console log that
  belongs to its `su_user`, with the permissions `0600`, so that the game
  server can reopen `/dev/stdout` and `/dev/stderr` and the user it ran as
  before keeps nothing of it. The console therefore shows the output of the
  current run only: what the game server printed before a restart, how it
  stopped included, is not kept. A start of a server that is still running
  keeps its log, unless its `su_user` changed or the log is not a regular file
  with one name that belongs to root, to the daemon or to that user: it then
  gets a new log as well, and its console shows the output of its next run.
  See
  [Console files](internal/processmanager/README.md#console-files) and
  [Values in the units](internal/processmanager/README.md#values-in-the-units).
- The daemon reads the output of a command it runs for 10 more seconds once
  the command has exited, and no longer after that: the commands of a game
  server, `scripts.install` and `scripts.delete`, the after-install script,
  SteamCMD, the commands the panel and plugins run on the node, and the
  `systemctl` calls of the `systemd` process manager. A process the command
  leaves running in the background with that output still attached gets
  SIGPIPE at its next write to it on Linux and macOS, and dies unless it
  ignores the signal; on Windows its writes fail. This holds for every daemon,
  root or not. A `simple` start script therefore has to redirect the output of
  the game server it starts in the background, for example
  `./server > server.log 2>&1 &`. See
  [Who the commands of a game server run as](internal/processmanager/README.md#who-the-commands-of-a-game-server-run-as).
- While the panel is attached to the console of a `tmux` server, the file the
  console is relayed through is `0600` and belongs to the `su_user` of the
  server, instead of being `0666`.

#### Upgrading a node that uses `simple`

Where a daemon that runs as root uses `simple` for game servers that have a
`su_user`:

1. Stop those game servers before the upgrade, while the old daemon still runs
   their stop commands as root. A game server it started keeps running as root,
   while the new daemon runs the status, stop and console commands as the
   `su_user`, who can neither reach the `screen` or `tmux` sessions of root nor
   signal its processes. The panel would then show such a server as stopped and
   could not stop it, and with autostart the daemon would start a second copy,
   which fails on the ports the first one holds. A copy that is left running has
   to be killed as root.
2. Before they start again, give each server directory back to its `su_user`:
   what a game server wrote while it ran as root still belongs to root, and the
   server can no longer change it, nor can the file manager change it for the
   tenant. Do it as [Upgrading](#upgrading) under the file manager says. For a
   game with installation rules, on a node without `scripts.install` and on
   Linux with `fs.protected_hardlinks = 1`, update the server from the panel:
   the daemon installs the game itself and gives the `su_user` every entry
   with one name, see [Installation](#installation). With `scripts.install`
   the update runs only that script and hands nothing over, a game without
   installation rules fails to update, and on macOS or on Linux with the
   protection off the installation gives back none of the files of root it
   did not write itself. In those cases, as root, run the two lines of
   [Upgrading](#upgrading): the second runs `chown -R` only where `test` finds
   the shell in the directory of this game server, by the path you expect it
   to have. `/bin/pwd -P` rules out a symlink only: where game servers run as
   different users, compare with `ls -ld <work_path>/servers/*` first. Where
   hard links are not protected, stop every process of the `su_user` before
   that.
3. Let the `su_user` get to its server directory: it needs search permission on
   `work_path` and on the `servers` directory in it, as it does with `tmux` and
   `systemd`. Where only root can enter `work_path` (`0700`), the start fails
   with "permission denied".

On every node that uses `simple`, whether its daemon runs as root or not:

4. Make each start script redirect the output of a game server it leaves
   running in the background, for example `./server > server.log 2>&1 &`.
   `nohup` does not help: it redirects only output that goes to a terminal, and
   the output of the script goes to a pipe. The daemon reads that output for 10
   more seconds once the script has exited, and then stops reading it: a game
   server that still writes to it gets SIGPIPE and dies at its next write.
   Before the upgrade such a start did not finish until the game server exited.
5. Check each `get_console` script. The daemon gives it 10 seconds and reads
   256 MiB of what it prints at most, and stops it at either bound: a console
   that takes longer is not shown, and one that is longer ends with a line that
   says it was cut. An attached console skips a read that takes longer, says
   so, and closes after three such reads in a row. A script that prints a whole
   log, such as `cat server.log`, reads all of it for every console request,
   and every 200 ms while the panel is attached to the console, so rotate such
   a log. See
   [Who the commands of a game server run as](internal/processmanager/README.md#who-the-commands-of-a-game-server-run-as).

### Startup warnings

When it starts, the daemon logs a warning for each path that game servers can
change although the daemon uses it with privileges they lack. It only warns:
the node keeps working as it is configured.

On Linux and macOS a daemon that runs as root checks `work_path`, the `servers`
directory in it, `tools_path` as configured, when it is set, and
`steamcmd_path` by the rules of
[Programs the daemon runs](#programs-the-daemon-runs). The daemon itself shares
the steamcmd directory with the group of the game servers, so for
`steamcmd_path` only the directories on the way to it and the links it leads
through count, and the directory itself only when it lies in a sticky
directory. A path that does not exist is skipped. A hint about the layout
follows the warnings:

```
/srv/gameap (work_path, tools_path) can be changed by a user other than root: /srv/gameap is owned by uid 1002
/srv/gameap/servers (the servers directory in work_path) can be changed by a user other than root: /srv/gameap is owned by uid 1002
/srv/gameap/steamcmd (steamcmd_path) can be replaced by a user other than root: /srv/gameap is owned by uid 1002
```

When `work_path` or its `servers` directory is among them, the hint also says
that game servers running as other `su_user`s are not isolated from whoever can
change these directories: they can rename the directory of one server into the
place of another's, and its installation, update, removal and start, which find
the server directory by its name, act on what they chose. The file manager
looks at the owner of the server directory alone, see
[The directory of a game server](#the-directory-of-a-game-server): it refuses a
directory of another user put in its place, but takes the directory of another
server of the same user, and, for a server that runs as root, one without a
`su_user` included, any directory of root's. Nor does it ask whose the
directories below the server directory are. A user who owns both `work_path` and
its `servers` directory can move that directory, with the directories of the
other game servers in it, into the directory of their own game server, as
[A server directory that is a symlink](#a-server-directory-that-is-a-symlink)
tells for the installation. There the file manager of that server lists what the
directories of the other servers hold, changes the mode and owner of those
directories and puts new files in them, and it replaces and removes their files,
which it reads only where every user may read them, see
[Files of other users](#files-of-other-users). Only the layout below keeps the
servers apart.

gameapctl gives all of `work_path` to the user of the game servers. In the
recommended layout `work_path` and its `servers` directory are owned by
`root:root` with the permissions `0755`, each server directory belongs to the
user of its server, `tools_path` is not set or lies outside `work_path`, and
`steamcmd_path` lies in a directory only root can change, such as `work_path`
in this layout.
gameapctl will provide a migration for existing nodes.

gameapctl also makes `work_path` the home directory of the user of the game
servers (`useradd -m -d /srv/gameap gameap`), and so the `HOME` of every game
server that has no [home directory](#game-server-home-directory) of its own:
systemd takes it from `User=`, and `tmux` and `simple` from the account of that
user. Once root owns `work_path`, the game servers can no longer create the
directories they keep in their home, such as `~/.steam/sdk64`,
`~/.config/unity3d` or `~/.local/share`, and that shows only in their own logs.
So before you give `work_path` to root:

1. Stop the game servers of that user. With `tmux`, also end the tmux server
   they share, as that user: `su gameap -c 'tmux -L default kill-server'`. It
   keeps the `HOME` it was started with, and the daemon starts it again with
   the new one. `tmux kill-server` run as root would end the tmux server of
   root instead, and without `-L default` a shell inside a tmux session of root
   would point tmux at the socket of that session.
2. Give that user another home:

   ```sh
   install -d -o gameap -g gameap -m 0750 /home/gameap && usermod -d /home/gameap gameap
   ```

   `usermod` refuses with "user gameap is currently used by process ..." while
   a process of that user still runs, such as its tmux server: end it first.
   Do not use `usermod -m`: it would move all of `work_path`, the server
   directories included, into the new home. On macOS, where gameapctl sets
   `NFSHomeDirectory` to `work_path`, run
   `dscl . -create /Users/gameap NFSHomeDirectory /Users/gameap` and
   `createhomedir -c -u gameap` instead.
3. Move the directories the game servers keep in their home, such as `.steam`,
   `.config` and `.local`, from `work_path` to the new home. Leave `servers`,
   `steamcmd` and the other directories of the daemon where they are.

Then give `work_path` and its `servers` directory to root, as root, one after the
other, here for `/srv/gameap`:

```sh
cd -P /srv/gameap && test "$(/bin/pwd -P)" = /srv/gameap && chown 0:0 . && chmod 0755 . &&
  cd -P /srv/gameap/servers && test "$(/bin/pwd -P)" = /srv/gameap/servers && chown 0:0 . && chmod 0755 .
```

Until `work_path` is root's, the user of the game servers can put a symlink in place
of `servers`, also while the command runs, from a process of that user that still
runs, a game server or a job of `cron`. Given the paths, `chown` and `chmod` would
follow that link, and give what it leads to, `/etc/shadow` say, the mode `0755`,
which lets every user read it. The command has the shell go to each directory with
`cd -P` instead, and `chown` and `chmod` act on `.` there only where `test` finds the
shell in the directory named, see
[The directory of a game server](#the-directory-of-a-game-server). A step that fails
ends the command, and `test` fails without a word:
`ls -ld /srv/gameap /srv/gameap/servers` shows how far it got. Where `work_path` is
a symlink or lies under one, as `/var` does on macOS, put after each `=` its path
with the symlinks resolved, `/private/var/...` for `/var/...`. The group is given by
number, as macOS has no group named `root`.

A game that should not share its home with the others can get one of its own,
inside its server directory, with the `home_dir` metadata instead, see
[Game server home directory](#game-server-home-directory).

On Windows the daemon reads the DACLs of the directory of its executable, of its
config file, of the certificate files it reads, of `work_path`, the tools
directory (`tools_path`, or `<work_path>\tools` when it is not set) and
`steamcmd_path`. It warns about each that lets `NT AUTHORITY\NetworkService`,
`BUILTIN\Users`, `NT AUTHORITY\Authenticated Users`, `Everyone` or an account of
the `users` section write to it, deleting and changing permissions included.
Inherit-only entries do not count, and deny entries are not weighed against the
grants:

```
C:\gameap\daemon (the directory of the daemon executable) is writable by NT AUTHORITY\NetworkService; game servers running as this account can replace what the daemon runs as NT AUTHORITY\SYSTEM
```

gameapctl grants NetworkService full control of all of `C:\gameap` and runs
every game server as NetworkService, so on such a node any game server can
replace the daemon, its configuration and its certificates, and with them run
code as LocalSystem. The daemon cannot change that: only SYSTEM and
Administrators should be able to write to anything but the server directories.
gameapctl will provide a migration for existing nodes.

## Running the tests as root

The `...AsRoot` tests check what the daemon does as `root` and skip themselves
for any other user. Other tests take the paths of a daemon that runs as `root`
as well when they run as `root`: the game server command tests give the files
of a game server to `gameap-user` and run its commands as that user, and the
file manager tests give new files to `gameap`, and those of a second game
server to `gameap-user`. The `test-root` job in
`.github/workflows/test.yml` runs the unit tests as root and creates both users
first. To do the same on a Linux machine, create them as that job does:

```bash
sudo useradd --system --no-create-home gameap-user
sudo useradd --system --no-create-home gameap
```

Without them, those tests fail with `user: unknown user gameap-user` or
`user: unknown user gameap` instead of skipping. Then build the tests as
yourself and run them as root, as the job does:

```bash
go test -race -v -count=1 -exec 'sudo -E' $(go list ./... | grep -v /test/)
```
