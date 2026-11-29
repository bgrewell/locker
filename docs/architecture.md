# Locker architecture

This document is for people changing Locker. It describes how the code is laid
out, what happens to a lock from the moment someone types `locker lock` until a
login is refused, how the pieces share state safely, and the rules a change
must not break. The [README](../README.md) covers installation and use.

## Contents

1. [Components](#components)
2. [Package map](#package-map)
3. [The life of a lock](#the-life-of-a-lock)
4. [Concurrency model](#concurrency-model)
5. [Trust checks](#trust-checks)
6. [Extension points](#extension-points)
7. [Invariants](#invariants)

## Components

Locker has three binaries and one shared file:

| Piece | Built from | Runs as | Job |
|---|---|---|---|
| `locker` | `cmd/locker` (`CGO_ENABLED=0`) | the user | CLI; talks gRPC to `lockerd` over the unix socket |
| `lockerd` | `cmd/lockerd` (`CGO_ENABLED=0`) | root, under systemd | Owns the lock: writes and removes the lockfile, enforces unlock conditions |
| `pam_locker.so` | `cmd/module` (`-buildmode=c-shared`, cgo) | inside `sshd` (root) | Reads the lockfile at login and allows or refuses the login |
| lockfile | `internal/lock` | root-owned file | The lock itself, as JSON at `/var/lib/locker/locker.lock` |

`lockerd` is the only writer of the lockfile and the PAM module is its main
reader. They never talk to each other; the lockfile is the whole interface
between them. This keeps logins independent of the daemon: a stopped or hung
`lockerd` cannot stop a lock from being enforced or delay a login.

## Package map

```text
cmd/locker ──gRPC──► cmd/lockerd ─► pkg/server ─► pkg/controller ─► internal/lock
                          │              │               │
                          │              ├─► internal/session ◄────┘ (SessionChecker)
                          │              ├─► internal/nss
                          │              └─► internal/peercred
                          ├─► internal/unixsock
                          └─► internal/config ─► internal/lock (trust checks)

cmd/module ─► internal/access ─► internal/config, internal/lock, internal/termtext, internal/timefmt
          └─► internal/pamlog
```

### Commands

| Package | Responsibility |
|---|---|
| `cmd/locker` | The CLI, built on `github.com/bgrewell/stencil`. `cli.go` builds the command tree and maps errors to exit codes (`errors.go`); `lock.go`, `unlock.go` and `status.go` are the subcommands; `parse.go` validates durations, `--until` and name lists; `connect.go` dials the socket and turns dial failures into "permission denied" or "unavailable". Dependencies (connector, clock, writers) are injected with functional options so every command is unit tested without a daemon. |
| `cmd/lockerd` | The daemon. `main.go` resolves the config path (`--config`, `LOCKER_CONFIG`, default), builds the logger and assembles the app with `go.uber.org/fx`. `socket.go` creates the socket, gives it to the `locker` group and retries the group lookup in the background when it is not available yet. |
| `cmd/module` | The PAM module. Only C/Go conversion lives here: the exported `pam_sm_*` functions, argument conversion, the PAM conversation call and panic recovery. Decisions are made in `internal/access`. Go test files cannot use cgo, so anything worth testing belongs in a Go package. |

### Internal packages

| Package | Responsibility |
|---|---|
| `internal/access` | The login decision (`Checker.CheckAccess`) and the warning for allowed users (`Checker.CheckWarning`), plus rendering of both notices (`notice.go`). Dependencies (config loader, lockfile reader, group check, clock, loggers) are options. Must never panic or write to stdout, because it runs inside `sshd`. |
| `internal/config` | Loads and validates `/etc/locker/config.yaml`. Always returns a usable configuration: the secure `Default()` on any error. Knows deprecated keys (`grpc_address`) and reports them as warnings rather than errors. |
| `internal/lock` | The lockfile format (`LockFile`), atomic writes, hardened reads, the boot ID, and the trust checks (`trust.go`) shared with `internal/config`. |
| `internal/nss` | Resolves uids to user names, user names to groups and group names to gids through NSS by running `getent` and `id`. `lockerd` is built without cgo, so `os/user` would only read `/etc/passwd` and miss LDAP and SSSD accounts. |
| `internal/pamlog` | The PAM module's syslog logger: dials lazily, drops messages when syslog is unavailable, emits debug messages only with the `debug` module argument. |
| `internal/peercred` | gRPC transport credentials that accept only unix socket connections and attach the peer's `SO_PEERCRED` uid, gid and pid to every RPC; interceptors that reject RPCs without them. |
| `internal/safeexec` | Resolves helper programs to absolute paths in `/usr/bin:/bin:/usr/sbin:/sbin`, never through `PATH`. |
| `internal/session` | logind integration: the session of a process from its cgroup (`cgroup.go`), the fallback session of a user (`user.go`), and `Checker`, which implements the controller's `SessionChecker` (session ended, idle since) with `loginctl` and terminal timestamps. |
| `internal/termtext` | Makes untrusted text safe for a terminal (`Sanitize`) and lays it out by display width (`Width`, `Fit`, `Wrap`). Defines the field length limits. |
| `internal/timefmt` | Short human durations ("1h 5m") and relative times ("in 42m"), shared by the CLI and the notices. |
| `internal/unixsock` | Creates the listening socket safely: trusted directory, stale socket removal, private umask during `bind`, then group and mode. |

### Public packages

| Package | Responsibility |
|---|---|
| `pkg/controller` | `StandardLockController`: the in-memory lock state, its persistence in the lockfile, the per-lock processing loop that applies the unlock conditions, and the directory watcher that follows external changes. |
| `pkg/server` | The `LockerService` gRPC implementation: authentication from peer credentials, authorization, session discovery, request validation and sanitising, and mapping controller errors to gRPC codes. |
| `api/go` | Code generated from `api/locker.proto` by `make proto`. Do not edit by hand. |

### Other files

| Path | What it is |
|---|---|
| `service/lockerd.service` | The hardened systemd unit. |
| `config/config.yaml` | The default config; a test checks it parses to exactly `config.Default()`. |
| `scripts/install.sh`, `scripts/uninstall.sh` | Installer and uninstaller, tested by `scripts/scripts_test.go` against a temporary root with stubbed system commands. |
| `scripts/check-glibc.sh` | Fails a build whose PAM module needs a newer glibc than the release floor. |
| `.goreleaser.yml`, `.github/workflows/` | Release build, unit test and govulncheck workflows. See [release.md](release.md). |
| `testing/` | The DART end-to-end suite. |

## The life of a lock

### Taking a lock

```text
locker lock -t 2h -u tom
  │ 1. parse and validate flags (cmd/locker/lock.go, parse.go)
  │ 2. dial /run/locker/lockerd.sock (connect.go); EACCES → exit 5, nothing listening → exit 4
  │ 3. Email RPC, if --email was not given (best effort)
  │ 4. Lock RPC: reason, email, allowed users/groups, unlock_on_exit, unlock_time, unlock_after_idle
  ▼
peercred.TransportCredentials.ServerHandshake
  │ 5. reads SO_PEERCRED (uid, gid, pid) and attaches it as the peer's AuthInfo
  │    peercred.UnaryServerInterceptor rejects any RPC without it (Unauthenticated)
  ▼
server.Lock (pkg/server/server.go)
  │ 6. identify: uid → user name through NSS; the name must resolve back to the same uid
  │ 7. requireLocker: root, or "locker" among the uid's NSS groups; else PermissionDenied
  │ 8. validateLockRequest, sanitizeLockRequest: no negative durations, control characters stripped,
  │    lengths capped, names validated, at most 64 names per list
  │ 9. callerSession: session from /proc/<pid>/cgroup, else logind's fallback for the uid
  │    (or, for root under user@<uid>.service, for that uid); must exist, not be closing and
  │    belong to the caller (root may use the session its own cgroup names)
  │    no session + unlock_on_exit or idle → FailedPrecondition; otherwise recorded empty
  │10. builds lock.LockFile: holder and uid from the peer, session and TTY from logind,
  │    LockedAt and UnlockTime from the server clock
  │11. returns Canceled/DeadlineExceeded if the client already gave up
  ▼
controller.Lock (pkg/controller/controller.go), under lc.mu
  │12. if memory says unlocked, re-reads the lockfile: a valid file is adopted, an unreadable
  │    or untrusted one marks the system held by a corrupt lockfile; either way the request is
  │    refused (under fail_open an untrusted file is moved aside instead)
  │13. refuses with AlreadyLockedError (FailedPrecondition) if a lock is held
  │14. stamps BootID, writes the lockfile atomically, starts the processing loop
  ▼
/var/lib/locker/locker.lock
```

### Enforcing it at login

```text
sshd → PAM account phase → pam_sm_acct_mgmt (cmd/module)
  │ pam_get_user, then access.Checker.CheckAccess(user):
  │   root                          → PAM_SUCCESS   (before anything can fail)
  │   load config (secure defaults on any error)
  │   bypass_users                  → PAM_SUCCESS   (no lookups)
  │   read lockfile:
  │     missing                     → PAM_SUCCESS
  │     unreadable or untrusted     → bypass group member? success : fail_open ? success : refuse
  │   UnlockTime passed             → PAM_SUCCESS   (works with lockerd down)
  │   holder or allowed user        → PAM_SUCCESS
  │   bypass or allowed group       → PAM_SUCCESS   (NSS lookups only reach here)
  │   otherwise                     → send the deny notice, PAM_PERM_DENIED
sshd → PAM session phase → pam_sm_open_session
  │ access.Checker.CheckWarning(): if a live lock exists, send the warning box; always PAM_SUCCESS
```

### Releasing it

- **`locker unlock`** → `server.Unlock` authenticates the peer and calls
  `controller.UnlockIf` with a check that allows root, or the holder by uid. The
  check runs while the controller holds its mutex, so the lock it approves is
  the lock that is removed. The lockfile is deleted; an unreadable one is moved
  aside to `<path>.corrupt-<timestamp>` instead, and only root may do that.
- **Automatically** → the processing loop (`process`, every
  `DefaultPollInterval`, one second) evaluates `unlockReason`: unlock time
  reached, idle time exceeded (`SessionChecker.IdleSince`), session ended
  (`SessionChecker.SessionEnded`). A checker error never unlocks.
- **By hand** → deleting the lockfile is seen by the directory watcher and
  treated as an unlock.

### Following the lockfile on disk

The PAM module reads the lockfile itself, so `lockerd` tries to keep its
in-memory state in line with the file on disk. A directory watcher
(`watchLockfile` and `dispatchEvent`, fsnotify on the lockfile's directory)
acts on events for the lockfile and on mode changes of the directory itself;
events for other files in the directory are ignored:

- **Created or written** → a valid lockfile is adopted (or, if it differs from
  the current lock, reloaded). A file that fails the trust checks, such as one
  put in place with `install -m664`, `mv` or a umask-002 write, is handled like
  a mode change (below). An unparsable one is left alone, since an external
  tool may still be writing it.
- **Removed or renamed away** → treated as an unlock.
- **Mode, owner or timestamps of the lockfile or its directory changed**
  (`fsnotify.Chmod`) → the file is read again through the trust checks, which
  cover the directory too. A held lock whose file (or directory) is no longer
  trusted, for example after `chmod g+w`, becomes corrupt: its processing loop
  stops, `Status` reports holder `unknown` (uid -1) and only root can unlock,
  which is what the PAM module enforces. A corrupt lock whose file becomes
  trusted and valid again (`chmod g-w`) is adopted as that lock. A change that
  leaves the trust decision as it was, such as a `touch`, changes nothing.

`Status` and `UnlockIf` also adopt a lockfile that appeared on disk while the
controller was started and unlocked, including an unreadable or untrusted one
the watcher did not adopt. So `locker status` reports such a file as held by
`unknown` instead of hiding it, and `root` can clear it with `locker unlock`.

`holdCorruptLocked` applies `fail_open` wherever the controller meets an
unreadable or untrusted lockfile: on `Start`, on adoption by `Lock`, `Status`
or `UnlockIf`, and on watcher events.

- With `false` the file is kept and the system is held as corrupt.
- With `true`, a file that fails the trust checks is moved aside to
  `<path>.corrupt-<timestamp>` and the system is unlocked, matching the PAM
  module, which lets everyone in. A lock moved aside is gone: it is not
  restored if the file would have become trusted again. While running, an
  unparsable file is not moved aside, because it may be mid-write; it is held
  as corrupt, so `lockerd` reports a lock that PAM does not enforce until root
  clears it. On `Start` an unparsable file is moved aside too.
- If moving the file aside fails while running, the system is held as corrupt
  (fails closed). On `Start` the error is returned and the daemon does not
  start.

Limits: the watcher sees only what inotify reports for the directory it
watches. A change to the trust of a directory further up the path, or a
change made while the watcher could not be started (it logs a warning), is
not noticed until the next event, `Lock`, `Status` adoption or restart. The
PAM module checks on every login, so it always enforces the current state of
the file even when `lockerd` has not caught up.

### Restarts

On `Start`, the controller ensures the lockfile directory exists and is
trusted, then restores the lockfile: an expired lock is removed at once, a live
one gets its processing loop back, and an unreadable or untrusted one follows
`fail_open` (moved aside and unlocked when `true`, held as "corrupt" when
`false`). `Stop`
stops every goroutine but leaves the lockfile on disk, so the next start
restores it. fx starts the controller before the gRPC server and stops it after.

## Concurrency model

**Controller.** `StandardLockController` keeps all lock state behind one mutex,
`mu`: the current lockfile, the corrupt-lockfile error, `started`, `stopping`,
the generation counter `gen` and the cancel functions. The system is in exactly
one of three states: unlocked (`lockfile == nil && corrupt == nil`), locked
(`lockfile != nil`) or held by an unreadable lockfile (`corrupt != nil`).

- Lockfile reads and writes happen while holding `mu`, so decisions cannot
  interleave. That is safe because `lock.ReadLockfile` never blocks (no
  symlinks, non-blocking open, regular files only) and reads at most 64 KiB,
  and a write is a bounded local operation.
- Each valid lock has one processing goroutine, tagged with the value of `gen`
  when it started and cancelled through `cancel`. Every state change that ends
  or replaces a lock increments `gen`, so a loop that wakes up late sees a
  different generation and exits without acting.
- The processing loop snapshots the lockfile under `mu`, evaluates the unlock
  conditions **without** the mutex (the session checker runs `loginctl` and may
  be slow), then takes `mu` again and unlocks only if the generation and the
  lockfile pointer are unchanged.
- One directory watcher (fsnotify on the lockfile's directory, because writes
  replace the file by rename) runs while the controller is started. Its events
  are handled under `mu` and ignored while stopping.
- `wg` tracks every goroutine; `Stop` cancels them, releases `mu` and waits.
- `Status` and `UnlockIf` hand out deep copies, so callers cannot change the
  controller's lockfile.

**Server.** `LockerServiceServerImpl` holds no mutable state; gRPC runs handlers
concurrently and all serialisation happens in the controller.

**lockerd start-up.** `unixsock.Listen` changes the process umask around
`bind`, which affects the whole process, so it runs during start-up before other
goroutines create files. The locker group retrier is a single goroutine started
in the server's `OnStart` hook and cancelled and awaited in `OnStop`.

**PAM module.** Each `pam_sm_*` call is independent: it creates its own logger
and checker, reads the config and lockfile, and returns. The module keeps no
state between calls, so concurrent logins in different `sshd` processes or
threads do not interact. The lockfile is replaced atomically by rename, so a
login sees either the old or the new lock, never a partial one.

## Trust checks

| What | Where | Checks | On failure |
|---|---|---|---|
| Lockfile | `lock.ReadLockfile` | `O_NOFOLLOW`, `O_NONBLOCK`; regular file; owner root or the reader's euid; not group/other writable; directory passes the same owner and mode checks; at most 64 KiB; valid JSON | `ErrUntrustedLockfile` / `ErrCorruptLockfile`: PAM applies `fail_open`, `lockerd` holds the system as corrupt or moves the file aside |
| Lockfile directory | `lock.EnsureLockDir` (controller `Start`) | created `0755` if missing; directory; owner root or the daemon's euid; not group/other writable | `lockerd` refuses to start |
| Config file | `config.Load` via `lock.ReadTrustedFile` | as the lockfile, but owner root only; YAML with known keys only; one document; valid values | the whole file is ignored, secure defaults apply, the error is logged |
| Socket directory | `unixsock.Listen` | not a symlink; directory; owner root or the daemon's euid; not group/other writable | `lockerd` refuses to start |
| Socket path | `unixsock.RemoveStale` | only a socket nobody is listening on is removed | anything else stops start-up |
| Caller identity | `peercred`, `server.identify` | kernel-reported uid and pid; uid → name → uid must round-trip | `Unauthenticated` / `PermissionDenied` |
| Helper programs | `safeexec.Lookup` | absolute path in the fixed system directories; regular executable file | lookup fails; the feature that needs it fails closed |
| Session ID, TTY | `session.ValidateSessionID`, `ttyActivity` | `^c?[0-9]{1,16}$`; `pts/N` or `ttyX`; not a symlink | error; the lock is kept |
| Displayed text | `termtext.Sanitize` (server on input, CLI and PAM on output) | strips control, escape, bidi, zero-width and tag characters; caps lengths | n/a |

## Extension points

**Session detection.** The controller depends only on the `SessionChecker`
interface (`pkg/controller/options.go`). Provide another implementation with
`controller.WithSessionChecker`; it must be safe for concurrent use, honour the
context, and return an error rather than guess when it cannot tell.
`session.Checker` takes a `Runner` (`session.WithRunner`) so tests never run the
real `loginctl`.

**Controller dependencies.** `controller.WithClock`, `WithPollInterval` and
`WithBootIDSource` exist for tests and should stay the only way time and boot
identity enter the controller.

**Server identity lookups.** `server.WithUserName`, `WithGroups`,
`WithSessionOf`, `WithSessionQuery`, `WithUserSession`, `WithManagerUID`,
`WithLockerGroup` and `WithClock` replace each lookup. `cmd/lockerd` wires the
NSS resolver and the logind checker into them.

**Access decisions.** `access.NewChecker` takes the config loader, lockfile
reader, group check, clock and loggers as options. The PAM module uses the
defaults; tests replace them.

**Adding a configuration key.** Add the field with its YAML tag to
`config.Configuration`, its default to `config.Default()`, validation to
`Validate`, the key with a comment to `config/config.yaml` (a test requires the
file to match the defaults and every key to be commented), and a row to the
README's configuration table. Remember that the PAM module and `lockerd` read
the file independently and at different times. To retire a key, add it to
`deprecatedKeys` and to `fileConfig` so old files keep loading.

**Adding an RPC or a field.** Change `api/locker.proto` (new field numbers
only; never reuse or renumber), run `make proto`, implement the handler in
`pkg/server` starting with `authenticate` or `identify`, and decide its
authorization explicitly. Fields describing the caller must come from the peer
credentials, never from the request.

**Adding a CLI flag.** Declare it in the subcommand's builder in `cmd/locker`,
validate it in `lockOptionsFromFlags` (invalid input is a `usageError`, exit 2),
and update the help text, the README flag table and the examples.

**Extra login services.** The PAM module works in any PAM stack; only the
installer limits itself to `sshd`.

## Invariants

Changes must keep all of these true. Most have tests; keep it that way.

1. **The PAM module never crashes its host and never blocks a login on the
   daemon.** Every exported function recovers panics into `PAM_SERVICE_ERR`; it
   writes nothing to stdout or stderr; it reads files without blocking and
   without talking to `lockerd`.
2. **`root` can always log in.** `CheckAccess` approves `root` before loading
   anything, whatever the config, lockfile or loaders do.
3. **Bypass users and bypass group members are never refused because the
   lockfile is unreadable.**
4. **Unlocked logins do no NSS lookups.** Group membership is only checked when
   a lock is active or the lockfile is unreadable.
5. **Fail closed.** A config that cannot be loaded yields the secure defaults; a
   session check that fails keeps the lock; an unreadable lockfile denies
   ordinary users unless `fail_open` is set.
6. **One lock at a time.** `Lock` never replaces an existing lock, in memory or
   on disk, valid or not.
7. **Lockfile writes are atomic** (temporary file in the same directory, sync,
   rename), and the file is `0644` in a root-owned `0755` directory.
8. **Identity comes from the kernel.** The holder, uid, session and terminal of
   a lock come from `SO_PEERCRED` and logind, never from the request.
9. **Only the holder or root releases a lock, and the check is atomic with the
   release** (`UnlockIf`).
10. **Untrusted text is sanitised and capped before it is stored and before it
    is shown.** Notices are exactly `access.BoxWidth` columns wide for any
    input.
11. **`lockerd` stops cleanly.** `Stop` cancels and waits for every goroutine and
    leaves the lockfile in place for the next start.
12. **The account line is `required`.** Under `optional` or `sufficient`, a
    module error would let logins through.
13. **Release modules need at most glibc 2.28** (`scripts/check-glibc.sh`), so
    the installed module loads on every supported distribution.
