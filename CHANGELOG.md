# Changelog

All notable changes to Locker are listed here. Versions follow
`vMAJOR.MINOR.PATCH`; see [docs/release.md](docs/release.md) for how releases
are made.

## v1.0.0 (2026-11-28)

Nearly every part of Locker was reworked since v0.1.1: how the daemon is
reached and who may use it, how the lock is stored and enforced, the CLI, the
configuration, the installer and the release build. Read **Breaking changes**
before upgrading, and see [Upgrading from v0.1.x](README.md#upgrading-from-v01x).

### Security

- `lockerd` no longer serves an unauthenticated gRPC API on TCP
  `localhost:5128`, where any local user could lock or unlock the system, forge
  the lock holder and look up anyone's email address. It listens only on the
  unix socket `/run/locker/lockerd.sock`, owned by `root:locker` with mode
  `0660`, and identifies every caller by the kernel's peer credentials
  (`SO_PEERCRED`). The holder, uid, session and terminal of a lock come from the
  caller's process; the corresponding request fields are ignored. (#2)
- Only `root` and members of the `locker` group may lock; only the holder and
  `root` may unlock, and only `root` may clear an unreadable lockfile; a user
  may only look up their own email address. The holder check is atomic with the
  release. (#2)
- Every RPC needs an authenticated peer, including `Status` and `Authorize`.
  `Authorize` is still a placeholder that reports every user as authorized (the
  PAM module reads the lockfile itself and does not use it); it is now only
  reachable by `root` and the `locker` group over the socket. (#2)
- The lockfile moved out of the world-writable `/var/lock`, where any local user
  could plant a lockfile and lock everyone out, to the root-only
  `/var/lib/locker`. (#3)
- The lockfile and the configuration are read with trust checks: no symlinks,
  non-blocking open, regular files only, root-owned (or owned by the reading
  daemon, for the lockfile), not writable by group or others, in a directory
  with the same rules, and at most 64 KiB. Files that fail are treated as
  unreadable or ignored. (#3, #11)
- An unreadable lockfile no longer denies bypass users and groups, so it cannot
  lock out root or administrators. `root` is always allowed to log in whatever
  the configuration says. (#10, #21)
- The PAM module recovers from panics (returning `PAM_SERVICE_ERR` instead of
  crashing `sshd`), uses the correct Linux-PAM return codes, frees the C memory
  it allocates and logs to syslog instead of writing to the host process's
  output. (#4, #20)
- Control characters, terminal escape sequences, bidirectional overrides and
  invisible characters are stripped from every lock field, and the lengths are
  capped, both when a lock is taken and when it is shown at login or by
  `locker status`. A long reason, user name or email can no longer crash the
  PAM module or break the notice. (#4, #23)
- The system fails closed by default (`fail_open: false`). The shipped config
  no longer claims `fail_open: true`. (#11)
- `lockerd` runs helper programs (`getent`, `id`, `loginctl`, `dbus-send`)
  only from `/usr/bin`, `/bin`, `/usr/sbin` and `/sbin`, without a shell and
  with a minimal environment, validates session IDs and terminal names, and no
  longer uses `sudo`. (#2, #12)
- The systemd unit is sandboxed (`ProtectSystem=strict`, `NoNewPrivileges`,
  unix sockets only, a system-call filter, and `CAP_CHOWN` as the only
  capability). (#24)
- The installer verifies the release archive against `checksums.txt`, checks
  that the PAM module loads on the system before it touches PAM, edits PAM last
  and rolls the edit back on failure. (#16, #17)
- Release modules are built against glibc 2.28, so they load on every supported
  distribution instead of making `sshd` refuse all logins. (#29)
- The Go toolchain (1.27.4) and dependencies (gRPC 1.85, `golang.org/x/net`
  0.63) were updated; `govulncheck` reports no vulnerabilities. (#19)

### Breaking changes

- **The CLI uses subcommands**: `locker lock`, `locker unlock` and
  `locker status`. The old action argument style and the unimplemented
  `--enable`, `--disable` and `--debug` flags are gone. (#13, #26)
- **Flags go after the command**: `locker lock -t 1h`, not
  `locker -t 1h lock`. Flags before the command are a usage error. (#13)
- **`lockerd` listens on a unix socket instead of TCP.** Clients that connected
  to `localhost:5128` must use `/run/locker/lockerd.sock`. (#2)
- **`grpc_address` is replaced by `socket_path`.** A config that still sets
  `grpc_address` loads with a warning and the key is ignored. The installer
  replaces a v0.1.x config (one with `grpc_address`) with the new default and
  keeps the old one as `config.yaml.v0-backup.<timestamp>`; v0.1.x never read
  its config, so its values were never in effect. (#2, #11, #16)
- **The lockfile moved to `/var/lib/locker/locker.lock`.** A lock held at the
  old `/var/lock/locker.lock` is not carried over on upgrade; release it before
  upgrading and lock again afterwards. (#3)
- **Locking requires the `locker` group** (or root). The installer creates the
  group; add users with `usermod -aG locker <user>`. (#2)
- **Exit codes changed**: `0` success (for `status`: not locked), `1` locked
  (`status` only), `2` usage error, `3` request failed, `4` `lockerd`
  unreachable, `5` permission denied. (#13)
- **A second lock is refused** instead of silently replacing the first. (#3)
- **The configuration file is now read**, by both `lockerd` and the PAM module,
  and a file that is invalid, untrusted or holds an unknown key is ignored as a
  whole in favour of the defaults. (#11)
- **The default bypass groups are `sudo`, `admin` and `wheel`.** (#21)
- **`lockerd` rejects requests it used to accept**: negative durations, names
  longer than 64 characters or made only of control characters, and lists of
  more than 64 names. (#23)
- **Locks that unlock on logout or when idle need a login session.** Without
  one (cron, a service) they are refused; use `--no-auto-unlock`. (#2, #12)
- **Release archives are renamed** to `locker_<version>_linux_amd64.tar.gz`,
  ship `pam_locker.so`, `checksums.txt` and the install scripts, and are built
  for `amd64` only. The old quick-install script cannot install them. (#29)
- **Building needs Go 1.27.4** or newer. (#19)

### Added

- `locker status` shows the holder, uid, email, since when, session, reason,
  allowed users and groups and every unlock condition with the time left;
  `locker status --json` prints the same for scripts. (#22)
- `--until HH:MM` or `--until <RFC 3339 time>` to unlock at a given time;
  `--verbose`; `locker help <command>`; `--version`. (#13, #14)
- Unlock on logout and unlock after idle time now work. They use
  systemd-logind and the session's terminal, are tied to the boot the lock was
  taken in, and keep the lock when the session cannot be checked. (#12)
- `lockerd` restores the lock when it restarts, survives reboots, releases
  expired locks on start, and follows changes made to the lockfile by hand.
  (#7)
- YAML configuration with validation: `lock_file_location`, `log_level`,
  `fail_open`, `socket_path`, `bypass_users`, `bypass_groups`.
  `lockerd --config PATH` and `LOCKER_CONFIG` select another file. (#11)
- `lockerd` logs through a production logger at `log_level`, with one line per
  lock, unlock and automatic unlock naming the holder and the cause. (#25)
- The login notice shows when the lock was taken and when it ends (with
  relative times), and users allowed in while the system is locked see a
  warning box naming the holder. (#22)
- `uninstall.sh`, which removes the PAM lines first and keeps config, state and
  the group unless asked (`--purge`, `--remove-group`). (#18)
- Installer options `--version`, `--from-dir`, `--base-url`, `--skip-pam`,
  `--pam-dir`, `--root` and `--run-host-commands`. (#16, #17)
- Make targets `dist`, `test`, `test-scripts`, `cover`, `lint`, `proto` (with
  pinned generators) and `install_deps`. (#28, #31)
- CI workflows for unit tests, linting and the module build
  (`.github/workflows/test.yml`) and for `govulncheck`. (#19, #31)
- Unit tests for every package, run with the race detector. (#31)
- Maintainer documentation: [docs/architecture.md](docs/architecture.md),
  [docs/release.md](docs/release.md) and this changelog. (#30)

### Fixed

- `lockerd` crashed with a nil dereference after a timed unlock. (#5)
- Data races in the lock controller, and goroutines leaked on every lock. (#6)
- `lockerd` lost the lock state when it restarted. (#7)
- The PAM module ignored an expired unlock time. (#8)
- Lockfile writes were not atomic and leaked a file descriptor. (#9)
- The CLI ignored flags placed after the action and exited 0 on errors. (#13)
- Invalid `--time-unlock` and `--idle-time-unlock` durations were silently
  ignored. (#14)
- The lock holder's email was never sent to `lockerd`, and a failed lookup
  could crash the CLI. (#15)
- `install.sh` could break every SSH login when the PAM module could not be
  loaded, and downloaded release artifacts without verifying them. (#16, #17)
- `make` regenerated the protobuf code and installed packages. (#28)
- The release archive did not match what `install.sh` expected. (#29)
- `lockerd` ignored a change of the lockfile's mode or owner: a held lock whose
  file was made group-writable stayed held by its owner in `locker status`
  while the PAM module already treated it as unverifiable. `lockerd` now reads
  the file again after a mode or owner change of the lockfile or its
  directory, or when it is replaced by an untrusted file, holds the lock as
  corrupt (holder `unknown`, only `root` can unlock) and adopts it again once
  it is trusted. Under `fail_open: true` an untrusted lockfile met while
  running is moved aside, as on start; an unparsable one is held as corrupt.
  (#42)
- `lockerd` logged an error on every `locker lock` on hosts without SSSD's
  InfoPipe. A missing InfoPipe service (or `dbus-send`) and a user without a
  mail attribute now mean "no email" and are logged at debug level; real
  lookup failures are logged as warnings. (#43)

### Changed

- The `account` PAM line is installed as `required` and first in the account
  stack, and the `session` line as `optional`; the installer moves an existing
  account line to the front. (#16)
- The `lock` and `unlock` shortcuts are wrapper scripts that run
  `locker lock "$@"` and `locker unlock "$@"`. (#16)
- `-u` and `-g` mean "allowed to log in while locked" and accept
  comma-separated or repeated values; auto-unlock on logout is on by default
  and turned off with `--no-auto-unlock`. (#26)
- Lock, unlock and error messages are plain sentences, and errors go to
  stderr. (#22)
- Each CLI command waits up to 15 seconds for `lockerd`, and reports at once
  when the daemon is not running or the socket refuses the caller. (#2)
- The CLI connects to `/run/locker/lockerd.sock`; the `LOCKER_SOCKET`
  environment variable overrides the path. It exists for testing only, and
  `lockerd`'s `socket_path` setting does not change where the CLI connects. (#2)
- The CLI no longer runs `loginctl` itself; `lockerd` finds the caller's session
  from the caller's process. (#2)
- Removed dead code: `internal/locker.go`, `pkg/locker.go`, `internal/pam`,
  `pkg/options` and `api/compile.sh`. (#27, #31)

## v0.1.1

Last release before the v1.0.0 rework.
