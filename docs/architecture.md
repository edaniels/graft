# Architecture

Graft is a local-first remote development platform. It runs commands and syncs files on remote machines (SSH or Docker) while making them feel local.

## Overview

```mermaid
graph LR
    shell["Shell (shimmed)"] -->|Unix socket| local["Local Daemon (graftd)"]
    local -->|gRPC over SSH/Docker| remote["Remote Daemon (graftd)"]
    remote --> cmds["Commands"]
    remote --> files["Files"]

    subgraph "Local machine"
        shell
        local
    end

    subgraph "Remote machine"
        remote
        cmds
        files
    end
```

The system has two tiers: a **local daemon** on your machine and a **remote daemon** on each target. Both are the same `graft` binary running in different modes (`graft daemon` vs `graft daemon --as-remote`). They communicate over gRPC.

## Server internals

```mermaid
graph TD
    server["Server"]
    server --> connMgr["ConnectionManager"]
    server --> sessMgr["SessionManager"]
    server --> syncMgr["Synchronization Manager (mutagen)"]
    server --> grpcSrv["gRPC Server"]

    connMgr --> conn1["Connection (SSH)"]
    connMgr --> conn2["Connection (Docker)"]
    conn1 --> rd1["remoteDaemon"]
    conn2 --> rd1
    conn1 --> sshConn["SSHConnector"]
    conn2 --> dockerConn["DockerConnector"]

    sessMgr --> sess1["Session (PID 1234)"]
    sessMgr --> sess2["Session (PID 5678)"]
    sess1 --> shims1["Shim directory"]
    sess2 --> shims2["Shim directory"]

    grpcSrv --> cmdSvc["Command service"]
    grpcSrv --> connSvc["Connection service"]
    grpcSrv --> sessSvc["Session service"]
    grpcSrv --> adminSvc["Administrative service"]
    grpcSrv --> portFwdSvc["Port forward service"]
```

## Daemons

### Local daemon

The local daemon listens on a Unix socket at `~/.local/state/graft/local/graftd.sock`. It manages:

- **Connections** - SSH and Docker connections to remote machines
- **Sessions** - active shell sessions and their shimmed commands
- **Synchronization** - bidirectional file sync via mutagen
- **Port forwarding** - automatic forwarding of remote listening ports

Clients (the `graft` CLI) talk to the local daemon over this socket using gRPC.

### Remote daemon

The local daemon automatically installs and manages the remote daemon. On first connection:

1. Discovers the remote OS, architecture, and home directory
2. Copies the appropriate `graft` binary via SCP (SSH) or `docker cp` (Docker)
3. Starts it with `bash -ic 'graft daemon --as-remote'`

The remote daemon listens on `~/.local/state/graft/remote/graftd.sock` on the remote machine. It handles command execution, command discovery, file sync endpoints, and port scanning.

### gRPC transport

The local daemon connects to the remote daemon's Unix socket in one of two ways:

```mermaid
graph LR
    local["Local Daemon"]

    local -->|"1. SSH streamlocal (preferred)"| sock["Remote Unix socket"]
    local -->|"2. stdio tunnel (fallback)"| raw["graft raw -> socket"]
    sock --> remote["Remote Daemon"]
    raw --> remote
```

1. **SSH Unix socket forwarding** (preferred) - the SSH client dials the remote socket directly via `streamlocal` channel
2. **Stdio tunnel** (fallback) - runs `graft raw` over SSH/Docker exec, which dials the socket and pipes stdin/stdout. An `ACK` handshake confirms the connection before gRPC traffic begins.

In both cases the resulting `net.Conn` is wrapped into a `grpc.ClientConn` using a passthrough dialer.

### Reconnection

A health check runs every second. If the remote daemon becomes unreachable, or if initial connection failed (e.g. network not yet available at startup), the connection enters `Reconnecting` state and retries with exponential backoff (1s to 30s). Reconnection re-initializes the transport, checks the daemon, and reinstalls if the version has drifted.

## Connections

A connection represents a link to a remote machine. It has a name, a destination URI (e.g. `ssh://user@host`), optional local/remote root directories, and forwarding/sync configuration.

### Connection states

```mermaid
stateDiagram-v2
    [*] --> New
    New --> Initializing
    Initializing --> Connected
    Initializing --> Failed
    Connected --> Reconnecting
    Failed --> Reconnecting
    Reconnecting --> Connected
    Connected --> Closed
    Failed --> Closed
    Reconnecting --> Closed
    Closed --> [*]
```

| State | Meaning |
|---|---|
| Initializing | Transport and daemon setup in progress |
| Connected | Ready for commands |
| Failed | Initialization failed |
| Reconnecting | Health check failed, retrying |
| Closed | Torn down |

### Daemon sharing

Multiple connections to the same host share a single remote daemon via reference counting. When the last connection to a host is removed, the daemon is destroyed.

### Configuration

Connections are persisted in `~/.config/graft/local/config.yml`:

```yaml
connections:
  - name: dev
    destination: ssh://user@host
    localRoot: /home/user/project
    remoteRoot: /home/user/project
    forward:
      - python
      - node
    prefixForward:
      - cargo
    synchronizations:
      - fromLocal: /home/user/project
        toRemote: /home/user/project
```

On startup, the local daemon restores all connections from this config in parallel.

## Sessions

A session represents an active shell where graft is activated. It is identified by the shell's PID (set as `GRAFT_SESSION`).

### Shell activation

`eval "$(graft activate zsh)"` generates a script that:

1. Sets `GRAFT_SESSION=$$` (shell PID)
2. Creates a shim directory at `~/.local/state/graft/local/sessions/$PID/shims/`
3. Prepends the shim directory to `PATH`
4. Saves the original PATH as `_GC_LOCAL_PATH`
5. Installs shell hooks:
  - **precmd/prompt** - reports the current working directory to the daemon and reads the session's `current_connection` file to set `GRAFT_CONNECTION` for the prompt
  - **preexec** - extracts inline environment variable assignments for security

### Connection selection

When a session needs a connection (for running commands, opening a shell, etc.), the daemon follows this hierarchy:

1. **Explicit name** - `--to <connection>` on the command line
2. **Session pin** - set via `graft use <connection>`, stored as `pinnedConnection` on the session
3. **CWD-based** - matches the session's current working directory against each connection's `localRoot`

Background connections (created with `--background`) are excluded from CWD-based matching but can still be used explicitly or via pinning.

If multiple non-background connections match the CWD, auto-selection is refused and the user must pin or specify explicitly.

### CWD tracking

Every time the prompt renders, the shell hook runs `graft report-cwd` in the background. The daemon uses this to update the session's CWD state. The reconciliation loop then writes the resolved connection name to the session's `current_connection` file, which the shell prompt reads to display `[connection-name]`. The resolved name respects the selection hierarchy above (pin takes precedence over CWD).

## Command shimming

Shimming is how graft intercepts local commands and runs them remotely.

### How it works

```mermaid
sequenceDiagram
    participant User
    participant Shim as Shim script (in PATH)
    participant CLI as graft CLI
    participant Daemon as Local Daemon
    participant Remote as Remote Daemon

    User->>Shim: python main.py
    Shim->>CLI: graft run-shimmed-argv --cmd=python
    CLI->>Daemon: RunShimmedCommand (gRPC)
    Daemon->>Daemon: Lookup connection for cmd
    Daemon->>Remote: RunCommand (gRPC)
    Remote->>Remote: Execute python main.py
    Remote-->>Daemon: stdout/stderr stream
    Daemon-->>CLI: stdout/stderr stream
    CLI-->>User: output
```

When a connection forwards commands (e.g. `forward: [python]`), the SessionManager writes a small shell script into the session's shim directory:

```
~/.local/state/graft/local/sessions/12345/shims/python
```

Since the shim directory is first in PATH, typing `python` runs the shim instead of the local binary. The shim:

1. Restores the original PATH (to avoid recursive shimming)
2. Calls `graft run-shimmed-argv --pid=$GRAFT_SESSION --cwd=$(pwd) --cmd=python -- <args>`
3. The daemon looks up which connection handles `python` and forwards it

### Forward vs prefix-forward

- **forward** - the shim has the same name as the command (`python` -> `python`). Only one connection can forward a given command name.
- **prefixForward** - the shim is prefixed with the connection name (`python` -> `dev-python`). Multiple connections can forward the same command without conflict.

### Reconciliation

The SessionManager runs a reconciliation loop every second per session:

1. Lists existing shim files
2. Computes desired shims from connection forwardings and the session's CWD
3. Deletes stale shims, creates new ones
4. Updates the `current_connection` file for the prompt

## File synchronization

Graft uses a fork of [mutagen](https://github.com/mutagen-io/mutagen) for bidirectional file sync.

```mermaid
graph LR
    localFS["Local filesystem"] <-->|mutagen| syncMgr["Sync Manager"]
    syncMgr <-->|"SyncFilesToConnectionProtocol (gRPC)"| remoteFS["Remote filesystem"]
```

When `graft sync` is called, the local daemon:

1. Reads `.gitignore` rules from the source directory
2. Creates the remote directory
3. Creates a mutagen sync session with `TwoWayResolved` mode

Mutagen's sync protocol runs over gRPC via the `SyncFilesToConnectionProtocol` RPC. A stream wrapper translates between mutagen's binary stream protocol and gRPC protobuf messages so mutagen doesn't need any modifications.

## Port forwarding

Automatic port forwarding detects listening ports on the remote and mirrors them locally.

```mermaid
sequenceDiagram
    participant Remote as Remote Daemon
    participant Local as Local Daemon
    participant App as Local app/browser

    Remote->>Remote: Scan /proc/net/tcp for listening ports
    Remote->>Local: WatchPorts (push snapshot)
    Local->>Local: Open local listener on port
    App->>Local: Connect to localhost:port
    Local->>Remote: ForwardPort (bidirectional stream)
    Remote->>Remote: Dial remote localhost:port
    Note over Local,Remote: Bidirectional relay
```

**Detection** (Linux only): The remote daemon scans `/proc/net/tcp{,6}` and `/proc/net/udp{,6}` for listening sockets owned by commands it spawned. When the set changes, it pushes a snapshot to the local daemon via the `WatchPorts` RPC.

**Relay**: For each detected port, the local daemon opens a local listener. Accepted connections are relayed to the remote via the `ForwardPort` bidirectional streaming RPC. TCP half-close is handled correctly so protocols like HTTP work as expected.

If a local port is already in use, the forward is marked as a conflict and reported in `graft status`.

## Security model

### Local and remote daemon sockets

The local daemon listens on a Unix socket at `~/.local/state/graft/local/graftd.sock` (see `Server.Run` in `pkg/server.go`). A client that can `connect(2)` to that socket can run arbitrary commands on any configured remote, open new connections, and read session state. Two POSIX checks have to pass for a connection to succeed:

1. **Directory traversal.** The state directory tree under `~/.local/state/graft/` is created by `os.MkdirAll(sockDir, DirPerms)` during server construction in `pkg/server.go`, using `DirPerms = 0o750` from `pkg/utils.go`. Users outside the owning group cannot walk into the tree to reach the socket at all.
2. **Socket write permission.** The socket file is created by the `listenUnixSocket` helper in `pkg/utils.go`, which calls `net.Listen("unix", path)` and then chmods the result to `FilePerms = 0o600`. Both Linux and macOS enforce the write bit on `connect(2)` on a Unix socket, so only the socket's owning user can dial it.

With those two checks in place, only the user who started the daemon can reach it. Graft does not sandbox or authenticate individual clients beyond that, however, so any process running under that user (a shell, a language SDK, a compromised package) has the same level of access the user does.

The remote daemon (`graft daemon --as-remote`) reuses the same startup path, so the same permission story applies to its socket at `~/.local/state/graft/remote/graftd.sock` on the remote machine. The SSH agent forwarding bridge in `pkg/server_grpc_connection.go` creates a short-lived socket under `/tmp` and goes through the same `listenUnixSocket` helper, so the world-accessible `/tmp` parent directory does not weaken the restriction; the socket file itself is still owner-only.

### Direction of RPCs

Every gRPC method (`RunCommand`, `WatchPorts`, `ForwardPort`, `SyncFilesToConnectionProtocol`, and the rest, defined in `proto/graft/v1/graft.proto`) is initiated by the local daemon and serviced by the remote daemon. Local is always the client; remote is always the server. There is no reverse connection, and the remote machine has no endpoint to reach on the local machine outside the SSH session that the local daemon itself opened.

This direction matters when reasoning about a compromised remote. If the remote account is taken over, the attacker cannot initiate arbitrary actions against the local daemon. What they can do is return malicious data in response to RPCs the local daemon has already made:

- A `WatchPorts` server stream can report ports that are not actually listening, which causes the local daemon to open local listeners and relay accepted traffic to an attacker-chosen target on the remote.
- `ForwardPort`, `RunCommand`, and other streaming responses carry payloads that reach the local daemon's parsing and handling code; a bug there is reachable from the remote.
- `SyncFilesToConnectionProtocol` tunnels mutagen's sync protocol, so compromise of that stream is equivalent to compromise of the mutagen peer on the local side, with the same ability to write files within the configured sync roots.

The blast radius is bounded by what the local daemon does with remote responses. A compromised remote cannot run arbitrary commands on the local machine.

### File synchronization

Files moved by `graft sync` are written by mutagen under the remote user's account. Graft does not attempt to preserve or translate ownership across machines, and it does not run as root on either end.

Mutagen's synchronization model tracks file content and the POSIX executable bit, not permission bits, so per-file source modes are never mirrored. Instead, every file and directory the sync writes gets a fixed mode from the session configuration. Graft sets these on the beta (remote) endpoint only, in `EstablishSynchronization` in `pkg/connection.go` via `syncBetaConfiguration` in `pkg/synchronization.go`: files land `0644` and directories `0755` on the remote, with the source's executable bit layered on top (so locally-executable files land `0755`). The sync root directory itself is created by graft rather than mutagen; roots graft creates are chmodded to the same directory mode so a restrictive remote umask cannot produce an untraversable root, while pre-existing roots are left untouched (they may deliberately carry other modes, such as a `0700` home directory, or be owned by another account). World-readable is deliberate: the usual consumers of a synced tree are remote processes running as other users, most commonly non-root container users reading docker bind mounts, and mutagen's own `0600`/`0700` defaults make the tree unreadable to them.

Two boundaries limit what that exposes. First, the loosening is remote-only: the local endpoint keeps mutagen's `0600`/`0700` defaults, so files the sync creates on the local machine (content that originated on the remote) stay private locally, and permission bits never propagate from the remote to the local machine beyond the executable bit. A compromised remote cannot widen local file modes through the sync. Second, the `.git` replica session created for `syncGit` keeps `0600`/`0700` on the remote (including its graft-created root, pinned to `0700`) unless explicit per-sync modes are configured, which apply to the replica as well: `.git` contents are only needed by the remote user's own git commands, and `.git/config` can embed credentials while `.git/objects` holds full history, so by default they stay readable by the owning account alone.

The remaining exposure is inherent to the model: any locally-private (`0600`) file inside a synced tree becomes readable on the remote by anything that can traverse to it, including every local account on hosts where the path to the sync root is world-traversable (`0700` home directories gate this on RHEL-family remotes; other distributions and sync roots outside `$HOME` may not). Files matching the sync root's top-level `.gitignore` are never synced at all. Where a tree warrants tighter modes, `defaultFileMode` and `defaultDirectoryMode` can be set per synchronization (octal strings, e.g. `"600"`/`"700"`) in the daemon config or a `graft.yaml` destination; they apply to both the working tree and the `.git` replica, and file modes carrying executability bits are rejected at validation since mutagen owns the executable bit. Mode configuration only affects content the sync writes after it applies: mutagen assigns modes as it creates and updates files, so trees synced under an earlier configuration keep their existing modes until each file is next rewritten (a one-time `chmod` on the remote is the practical fix for an already-synced tree).

### Authentication

Graft does no authentication of its own. It relies on operating-system permissions at each end of a connection, and on SSH (or Docker) for the channel between them.

## Key directories

| Path | Purpose |
|---|---|
| `~/.config/graft/local/config.yml` | Connection configuration |
| `~/.local/state/graft/local/graftd.sock` | Local daemon socket |
| `~/.local/state/graft/local/graftd.pid` | Local daemon PID file |
| `~/.local/state/graft/local/sessions/` | Per-session shim directories and `current_connection` files |
| `~/.local/state/graft/local/connection_roots` | CWD-to-connection mapping (used internally by the daemon) |
| `~/.local/state/graft/local/logs/` | Local daemon logs |
| `~/.cache/graft/binaries/` | Cached cross-compiled remote daemon binaries |

All paths respect `GRAFT_STATE_HOME`, `GRAFT_CONFIG_HOME`, `GRAFT_CACHE_HOME`, and `XDG_*` equivalents.
