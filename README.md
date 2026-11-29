# Locker

Locker keeps other users off a shared Linux system while you work on it. You
take the lock, and until you release it (or it releases itself) only you, the
users and groups you name, and the administrators can log in over SSH. Everyone
else is turned away with a notice that says who holds the lock, why, and when
it ends.

It is meant for exclusive tasks on shared machines: maintenance, benchmarking,
kernel or hardware testing, a demo, or anything else that goes wrong when
someone logs in halfway through. It is made of three parts: a PAM module that
enforces the lock at login, a small daemon (`lockerd`) that holds the lock and
releases it on time, and the `locker` command-line tool.

> **Locker is a convenience layer, not a security boundary.** It makes it easy
> to agree on who uses a machine and when. It does not replace accounts,
> permissions or access control, and root, administrators and anyone with an
> existing session are not stopped by it. See [Security model](#security-model).

> **Notice:** Locker is still in early development. Commands, configuration and
> behaviour may change between releases; see [CHANGELOG.md](CHANGELOG.md).

## Table of Contents

1. [Features](#features)
2. [How it works](#how-it-works)
3. [Installation](#installation)
   - [Supported systems](#supported-systems)
   - [Quick install](#quick-install)
   - [Verified install](#verified-install)
   - [From source](#from-source)
   - [What the installer does](#what-the-installer-does)
   - [Other login services](#other-login-services)
   - [Upgrading from v0.1.x](#upgrading-from-v01x)
   - [Uninstalling](#uninstalling)
4. [The locker group](#the-locker-group)
5. [Usage](#usage)
   - [Commands](#commands)
   - [Lock flags](#lock-flags)
   - [Examples](#examples)
   - [Status and JSON output](#status-and-json-output)
   - [Exit codes](#exit-codes)
6. [Session and idle unlock](#session-and-idle-unlock)
7. [Login notices](#login-notices)
8. [Configuration](#configuration)
9. [Locked out?](#locked-out)
10. [Security model](#security-model)
11. [Known limitations](#known-limitations)
12. [Development](#development)
13. [Testing](#testing)
14. [License](#license)

---

## Features

- **Exclusive logins.** While the system is locked, SSH logins are refused for
  everyone except the lock holder, the users and groups the holder allows,
  `root`, and the configured bypass users and groups (by default members of
  `sudo`, `admin` and `wheel`).
- **Automatic release.** A lock can end at a time (`--time-unlock 2h` or
  `--until 17:30`), when the holder logs out (the default), after the holder's
  session has been idle for a while (`--idle-time-unlock 30m`), or any
  combination. A lock with none of these lasts until `locker unlock`.
- **Clear notices at login.** Refused users see who holds the lock, how to
  contact them, why, since when and until when. Users who may log in see a
  warning that the system is locked.
- **One lock at a time.** A second `locker lock` is refused and names the
  current holder; it never replaces the existing lock.
- **Locks survive restarts.** The lock is a file under `/var/lib/locker`, so it
  survives a restart of `lockerd` and a reboot, and the PAM module enforces it
  even when `lockerd` is not running.
- **Authenticated control.** `lockerd` is reachable only over a unix socket
  limited to `root` and the `locker` group, and it identifies every caller from
  the kernel's peer credentials. Only the holder or `root` can unlock.
- **Scriptable CLI.** `locker status --json` and documented exit codes.
- **Fails closed.** A lockfile that cannot be read or is not trusted keeps the
  system locked (except for `root` and the bypass users and groups) unless you
  set `fail_open: true`.

## How it works

```text
  locker lock / unlock / status                         ssh user@host
             │                                                │
             │ gRPC over the unix socket                      │ PAM account and
             │ /run/locker/lockerd.sock (root:locker 0660)    │ session phases
             ▼                                                ▼
  ┌──────────────────────────────┐                ┌───────────────────────────┐
  │ lockerd  (systemd, root)     │                │ pam_locker.so (in sshd)   │
  │  peercred: uid, pid of caller│                │  account: allow or refuse │
  │  server:   who may do what,  │                │  session: warn if locked  │
  │            caller's session  │                └─────────────┬─────────────┘
  │  controller: the one lock,   │   writes, removes            │ reads at every
  │   checks unlock conditions   ├──────────────►  /var/lib/locker/locker.lock
  │   every second               │                              ◄┘ login
  └──────────────┬───────────────┘
                 │ loginctl, terminal times
                 ▼
          systemd-logind
```

- **The lockfile** (`/var/lib/locker/locker.lock`, JSON) is the lock. It
  records the holder's name and uid, the reason, contact email, the holder's
  login session and terminal, the unlock conditions, the allowed users and
  groups, when the lock was taken and the boot it was taken in. `lockerd`
  writes it atomically (temporary file, `fsync`, rename), so a login never sees
  a half-written file.
- **The PAM module**, `pam_locker.so`, runs inside `sshd`.
  - In the **account** phase (`account required pam_locker.so`) it reads the
    lockfile and decides whether the user may log in. If not, it shows the lock
    notice and returns `PAM_PERM_DENIED`. The account phase runs for password
    and key logins alike.
  - In the **session** phase (`session optional pam_locker.so`) it shows users
    who were let in a warning that the system is locked.
  - It reads the lockfile directly and never talks to `lockerd`, so a stopped
    daemon does not stop the lock from being enforced, and a lock whose unlock
    time has passed is ignored even if `lockerd` is down.
- **The daemon**, `lockerd`, runs as root under systemd. It is the only writer
  of the lockfile. It takes and releases locks for the CLI, checks every second
  whether the current lock should end (time reached, holder logged out, holder
  idle), restores the lock on start, and follows changes made to the lockfile
  by hand.
- **The unix socket** `/run/locker/lockerd.sock` is owned by `root` and the
  `locker` group with mode `0660`, so only those users can talk to `lockerd` at
  all. There is no network listener.
- **Peer-credential authentication.** When a client connects, `lockerd` reads
  the client process's uid and pid from the kernel (`SO_PEERCRED`). The lock
  holder is the user of that uid, and the login session and terminal recorded
  in the lock are those of that process. Nothing the client sends about its own
  identity is trusted.

Maintainers: [docs/architecture.md](docs/architecture.md) describes the code in
detail.

## Installation

Every install method needs root.

### Supported systems

Locker runs on Linux with systemd, systemd-logind and Linux-PAM. Releases are
published for `amd64` only and need **glibc 2.28 or newer**:

| Distribution | Versions |
|---|---|
| Debian | 10 (buster) and newer |
| Ubuntu | 20.04 and newer |
| RHEL, Rocky Linux, AlmaLinux | 8 and newer |
| Fedora | current releases |

Release builds are made on AlmaLinux 8, and the release fails if the PAM module
needs anything newer than glibc 2.28. The installer also checks that the module
loads on your system (`ldd`, plus a `dlopen` test when `python3` is available)
before it touches PAM, because `sshd` refuses every login, root's included,
when a `required` module cannot be loaded. For other architectures and older
systems, build [from source](#from-source).

### Quick install

> **Until the r1 release is published, install [from source](#from-source).**
> The quick install and the verified install below need a release built with
> the current layout (`locker_<version>_linux_amd64.tar.gz` plus
> `checksums.txt`), and until r1 the quick-install URL still serves the old
> v0.1.x installer, which cannot install this version. Do not run the commands
> below before then.

From the r1 release onward:

    curl -fsSL https://bgrewell.github.io/locker/install.sh | sudo bash

To install a specific release instead of the latest one:

    curl -fsSL https://bgrewell.github.io/locker/install.sh | sudo bash -s -- --version v1.0.0

### Verified install

Available from the r1 release onward, like the quick install.

The installer checks the release archive against the release's `checksums.txt`
(SHA-256) before it installs anything. `checksums.txt` comes from the same place
as the archive, so this proves the download is complete and unmodified
(integrity), not who published it (authenticity); signed releases are planned.
The installer warns when `--base-url` or `LOCKER_RELEASE_BASE_URL` points it
somewhere other than GitHub. If you would rather read the script before running
it, download the release yourself:

    VERSION=v1.0.0
    curl -fsSLO https://github.com/bgrewell/locker/releases/download/$VERSION/locker_${VERSION#v}_linux_amd64.tar.gz
    curl -fsSLO https://github.com/bgrewell/locker/releases/download/$VERSION/checksums.txt
    sha256sum --ignore-missing -c checksums.txt
    mkdir locker && tar -xzf locker_${VERSION#v}_linux_amd64.tar.gz -C locker
    less locker/scripts/install.sh
    sudo locker/scripts/install.sh --from-dir locker

### From source

Building needs Go (the version in `go.mod`), `make`, a C compiler and the libpam
headers (`sudo apt-get install -y gcc libpam0g-dev` on Debian and Ubuntu,
`sudo dnf install -y gcc pam-devel` on Fedora and RHEL). Then:

    git clone https://github.com/bgrewell/locker.git
    cd locker
    make dist
    sudo build/dist/scripts/install.sh --from-dir build/dist

This is also how to install on architectures other than `amd64` and on systems
older than the release glibc floor. `make dist` builds against your system's
glibc, so the module only loads on systems with that glibc version or newer.

### What the installer does

`install.sh` checks everything it can before it changes anything: the artifacts
are all present, the PAM module is a shared object that exports the PAM entry
points and loads on this system, `/etc/pam.d/sshd` exists and is a regular
file, and the PAM module directory can be found. Then, in this order, stopping
at the first error:

1. Installs `locker` and `lockerd` to `/opt/locker/bin`, `uninstall.sh` to
   `/opt/locker`, the `/usr/local/bin/locker` symlink, and the `lock` and
   `unlock` wrapper scripts in `/usr/local/bin` (they run `locker lock "$@"`
   and `locker unlock "$@"`).
2. Installs `pam_locker.so` into the PAM module directory (the one holding
   `pam_unix.so`) and checks it again in place.
3. Installs `/etc/locker/config.yaml` (root, `0644`). An existing config is not
   overwritten; the new default is written to `config.yaml.new` instead, and the
   installer warns loudly if the existing file is not owned by root or is
   writable by group or others, because `lockerd` and the PAM module then ignore
   it. A v0.1.x config is the exception; see
   [Upgrading from v0.1.x](#upgrading-from-v01x).
4. Creates `/var/lib/locker` (root, `0755`), where the lockfile lives.
5. Creates the `locker` system group.
6. Installs, enables and starts `lockerd.service`, checks that it is still
   running a couple of seconds later, and checks that its socket exists.
7. Only then edits `/etc/pam.d/sshd`, after backing it up to
   `/etc/pam.d/sshd.locker-backup.<timestamp>`. It adds these two lines and
   verifies that each is present exactly once; if anything fails, the backup is
   restored:

       account    required     pam_locker.so
       session    optional     pam_locker.so

   The `account` line goes first in the account stack (an existing one is moved
   there, keeping its arguments) so that no earlier `sufficient` rule can skip
   it. It enforces the lock and must be `required`: under `optional` or
   `sufficient`, an error in the module would let the login through. The
   `session` line goes after `@include common-session` and only shows the
   warning to users who may log in while the system is locked.

Running the installer again upgrades in place and does not add the PAM lines
twice. If `/etc/pam.d/sshd` is a symlink, the installer refuses to edit it;
replace it with a regular file, or use `--skip-pam` and add the lines yourself.

| Option | Meaning |
|---|---|
| `--version vX.Y.Z` | Install this release instead of the latest one |
| `--from-dir DIR` | Install locally built artifacts (the `make dist` layout) |
| `--base-url URL` | Download the release from `URL` (needs `--version`; also read from `LOCKER_RELEASE_BASE_URL`) |
| `--skip-pam` | Install everything but leave `/etc/pam.d/sshd` alone |
| `--pam-dir DIR` | PAM module directory, if it cannot be detected |
| `--root DIR` | Install under `DIR` instead of `/` (for packaging and tests; skips `systemctl` and `groupadd`) |
| `--run-host-commands` | With `--root`, still run `systemctl` and the group commands |

> **Keep a root shell open.** After installing, open a new SSH session from
> another terminal and check that you can still log in before you close the
> shell you installed from.

### Other login services

Only SSH logins (`/etc/pam.d/sshd`) are restricted. Console, display-manager,
`su` and `sudo` logins are not. To restrict another service, add the same two
lines to its file in `/etc/pam.d` (for example `/etc/pam.d/login`): the
`account` line before the first `account` rule or `@include common-account`, and
the `session` line after `@include common-session`. Keep a root shell open while
you test it.

### Upgrading from v0.1.x

Run the installer as for a new install. It upgrades in place, but note:

- **A held lock is not carried over.** v0.1.x kept the lock in
  `/var/lock/locker.lock`; the lockfile is now `/var/lib/locker/locker.lock`.
  Release any lock before upgrading, and take it again afterwards.
- **The v0.1.x config is replaced.** A config with the old `grpc_address` key
  is moved to `/etc/locker/config.yaml.v0-backup.<timestamp>` and the new
  default is installed in its place. v0.1.x never read its config file, so its
  values (such as `fail_open: true`) were never in effect and are not carried
  over. Re-apply any custom `bypass_users` or `bypass_groups` by hand.
- **Only `root` and the `locker` group can lock.** Add the users who need to
  lock to the group; see [The locker group](#the-locker-group).
- **The command line changed.** Flags now go after the command
  (`locker lock -t 1h`, not `locker -t 1h lock`), and the exit codes are new.
  See [CHANGELOG.md](CHANGELOG.md) for every breaking change.

### Uninstalling

    sudo /opt/locker/uninstall.sh

This removes the `pam_locker` lines from every file in `/etc/pam.d` first (each
changed file is backed up as `<file>.locker-backup.<timestamp>`), then stops and
disables `lockerd`, and removes the unit, `/opt/locker`, the `locker` symlink,
the `lock` and `unlock` wrappers and the PAM module. It keeps `/etc/locker`,
`/var/lib/locker` and the `locker` group; add `--purge` to remove the config and
state, and `--remove-group` to delete the group. Running it again is safe.

Symlinked files in `/etc/pam.d` are cleaned through the link. Vendor PAM
directories such as `/usr/lib/pam.d` are not edited: if any file there (or
`/etc/pam.conf`) still loads `pam_locker.so`, the uninstaller lists it and keeps
the module so those services keep working.

## The locker group

`lockerd` lets only `root` and members of the `locker` group use it. The
installer creates the group; add the users who may lock the system with:

    sudo usermod -aG locker <user>

They must log in again for the new group to take effect.

| Command | Who may run it |
|---|---|
| `locker lock` | `root` and members of the `locker` group |
| `locker unlock` | The lock holder and `root`. Only `root` can clear an unreadable lockfile |
| `locker status` | Anyone who can connect to the socket, that is `root` and the `locker` group |

Being in the `locker` group lets a user take the lock; it does not let them log
in during someone else's lock. Who may log in while the system is locked is
decided at login, in this order:

1. `root`, always, whatever the configuration says.
2. Users listed in `bypass_users`.
3. Everyone, if there is no lockfile or the lock's unlock time has passed.
4. The lock holder and the users allowed with `--users-allowed`.
5. Members of the `bypass_groups` and of the groups allowed with
   `--groups-allowed`.
6. Nobody else. If the lockfile cannot be read or is not trusted, members of
   the bypass groups are still let in and everyone else is refused, unless
   `fail_open` is `true`.

If the `locker` group does not exist when `lockerd` starts, `lockerd` serves a
root-only socket (`0600`) and logs a warning. It keeps looking the group up in
the background and opens the socket to the group once it resolves. Lookup
failures (for example SSSD not running yet) are retried until `lockerd` stops.
A plain "not found" is retried for the first three minutes, because SSSD that is
not ready yet at boot answers the same way. After that, `lockerd` logs that the
group does not exist and stops retrying; create the group with
`groupadd --system locker` and restart `lockerd`.

## Usage

    locker lock [flags]
    locker unlock
    locker status [--json]

The installer also adds two shortcuts that pass their arguments on:
`lock [flags]` runs `locker lock [flags]` and `unlock` runs `locker unlock`.

**Flags go after the command**: `locker lock -t 1h`, not `locker -t 1h lock`.
This also applies to the global flags: `locker status -v`.

The CLI talks to `lockerd` over `/run/locker/lockerd.sock`. Set `LOCKER_SOCKET`
to use another socket; it exists for testing.

### Commands

| Command | What it does |
|---|---|
| `locker lock` | Takes the lock for you. Refused if the system is already locked |
| `locker unlock` | Releases the lock. Refused if the system is not locked or the lock is someone else's (unless you are `root`) |
| `locker status` | Shows whether the system is locked and, if so, every detail of the lock. `--json` prints it as JSON |
| `locker help <command>` | Shows the help for a command, like `locker <command> --help` |

Global flags, accepted after any command:

| Flag | Meaning |
|---|---|
| `-v`, `--verbose` | Print diagnostic notes to stderr, such as why no contact email was found |
| `-h`, `--help` | Show help for `locker` or for a command |
| `-V`, `--version` | Show version information |

### Lock flags

| Flag | Meaning |
|---|---|
| `-r`, `--reason <text>` | Reason for the lock, shown to users who are refused |
| `-m`, `--email <address>` | Contact email shown to users who are refused (looked up if not given) |
| `-u`, `--users-allowed <list>` | Users allowed to log in while locked (comma-separated or repeated) |
| `-g`, `--groups-allowed <list>` | Groups whose members may log in while locked (comma-separated or repeated) |
| `-t`, `--time-unlock <duration>` | Unlock automatically after this duration, e.g. 45m or 2h |
| `--until <time>` | Unlock automatically at this time: HH:MM (next occurrence) or RFC 3339 |
| `-i`, `--idle-time-unlock <duration>` | Unlock automatically after this much idle time, e.g. 30m |
| `-a`, `--auto-unlock` | Unlock when you log out (on by default); disable with `--no-auto-unlock` |

Details:

- **Durations** are Go durations: a number and a unit (`s`, `m`, `h`), such as
  `90s`, `45m`, `2h` or `1h30m`. They must be positive; `0`, negative values
  and `1d` are rejected with exit code 2.
- **`--until`** takes `HH:MM` on a 24-hour clock, meaning its next occurrence
  in local time (later today, or tomorrow if that time has passed), or an
  RFC 3339 time such as `2026-05-01T17:30:00+02:00`, which must be in the
  future. It cannot be combined with `--time-unlock`.
- **Unlock conditions combine**: the lock ends when the first of them is met.
  With `--no-auto-unlock` and no time or idle limit, the lock lasts until
  `locker unlock`.
- **The email** is looked up in SSSD (the `mail` attribute, over D-Bus) when
  `--email` is not given. If that fails, the lock is taken without one; run
  with `-v` to see why.
- **Text is cleaned up before it is stored.** Control characters and terminal
  escape sequences are removed from every field, the reason is cut to 256
  characters and the email to 254. User and group names may be at most 64
  characters, and each list at most 64 names. Names are not checked against
  the user database; a name that does not exist simply matches nobody.
- **Unlocking on logout or when idle needs a login session.** See
  [Session and idle unlock](#session-and-idle-unlock). Without one, the lock
  is refused with exit code 3 and a message suggesting `--no-auto-unlock`.

### Examples

Lock until you log out (the default):

    $ locker lock
    System locked. Only you can log in. Auto-unlocks when you log out.

Lock for two hours with a reason (`-t`, `-r`):

    locker lock -t 2h -r "Kernel regression testing"

Lock until 17:30, let `tom`, `jerry` and the `devs` group in, and keep the lock
after you log out (`--until`, `-u`, `-g`, `--no-auto-unlock`):

    $ locker lock --until 17:30 -u tom,jerry -g devs --no-auto-unlock
    System locked. Only you, tom, jerry and members of devs can log in. Auto-unlocks at 17:30 (in 3h 30m).

`-u` and `-g` can also be repeated: `-u tom -u jerry`.

Lock until a specific moment in another time zone (`--until` with RFC 3339):

    locker lock --until 2026-05-01T17:30:00+02:00

Release the lock after 30 minutes without activity, even if you stay logged in
(`-i`):

    $ locker lock -i 30m
    System locked. Only you can log in. Auto-unlocks after 30m of inactivity or when you log out.

Give a contact address instead of looking it up (`-m`):

    locker lock -m oncall@example.com -r "Firmware update"

Lock until you unlock it yourself, whatever happens to your session:

    $ locker lock --no-auto-unlock
    System locked. Only you can log in. It stays locked until you run 'locker unlock'.

Release the lock:

    $ locker unlock
    System unlocked. Everyone can log in again.

The shortcuts take the same flags:

    lock -t 1h -r "kernel testing"
    unlock

Show help and version, and see why the email lookup failed (`-h`, `-V`, `-v`):

    locker lock --help
    locker help status
    locker --version
    locker lock -v

### Status and JSON output

    $ locker status
    The system is locked.

      Held by:  jim (uid 1001, jim@example.com)
      Since:    2026-11-28 13:35 UTC (25m ago)
      Session:  14 on pts/2
      Reason:   kernel testing
      Allowed:  jim, users tom; members of devs
      Unlocks:  at 2026-11-28 15:35 UTC (in 1h 35m)
                or when jim logs out

When the system is free, `locker status` prints `The system is not locked.` and
exits 0. A locked system exits 1, so scripts can test it directly:

    if locker status >/dev/null; then echo "free"; else echo "locked or unknown"; fi

`--json` prints the same details as a JSON object. Times are RFC 3339 and
durations are whole seconds. Fields that do not apply are left out; an unlocked
system is just `{"state": "unlocked"}`.

    $ locker status --json
    {
      "state": "locked",
      "user": "jim",
      "uid": 1001,
      "email": "jim@example.com",
      "reason": "kernel testing",
      "tty": "pts/2",
      "session_id": "14",
      "allowed_users": [
        "tom"
      ],
      "allowed_groups": [
        "devs"
      ],
      "locked_at": "2026-11-28T13:35:00Z",
      "unlock_on_exit": true,
      "unlock_at": "2026-11-28T15:35:00Z",
      "unlock_in_seconds": 5700
    }

| Field | Meaning |
|---|---|
| `state` | `locked` or `unlocked` |
| `user`, `uid` | The lock holder |
| `email`, `reason` | The contact address and reason, if given |
| `session_id`, `tty` | The holder's logind session and terminal, if known |
| `allowed_users`, `allowed_groups` | Who else may log in |
| `locked_at` | When the lock was taken |
| `unlock_on_exit` | Whether the lock ends when the holder logs out |
| `unlock_at`, `unlock_in_seconds` | When a timed lock ends, and how long that is from now |
| `unlock_after_idle_seconds` | The idle time after which the lock ends |

For example, `locker status --json | jq -r .state`.

**An unreadable lockfile.** When the lockfile exists but cannot be read or is
not trusted (and `fail_open` is `false`), the system counts as locked by an
unknown holder: `state` is `"locked"`, `user` is `"unknown"`, `uid` is `-1`,
and `reason` is the fixed text
`lockfile is unreadable; run 'locker unlock' as root to clear it`. The text
output shows `Held by:  unknown (uid -1)` with the same reason, and the exit
code is 1. The underlying error is only in the `lockerd` log. This also
applies to a held lock whose file is made group-writable or re-owned after it
was written, or whose directory is: `lockerd` follows the change of the
lockfile or its directory, and only root can clear it.

`lockerd` always reports one of the two states above. The CLI only prints
`"state": "unknown"` (and `The lock state is unknown; check the lockerd log.`,
exit code 3) if `lockerd` answers with a state it does not recognise, which the
current `lockerd` never does.

### Exit codes

| Code | Meaning |
|------|---------|
| 0 | Success; for `status`, the system is not locked |
| 1 | `status` only: the system is locked |
| 2 | Usage error, such as an unknown command, an unknown flag or an invalid flag value |
| 3 | The request failed, for example because the system is already locked, it is not locked (`unlock`), no login session could be found for an auto-unlock lock, or `lockerd` rejected a value |
| 4 | `lockerd` could not be reached |
| 5 | Permission denied: you are not `root` or in the `locker` group, or you tried to unlock someone else's lock |

Errors are printed to stderr. Errors from `locker` itself and from `lockerd`
are prefixed with `locker:`, for example
`locker: invalid --time-unlock value "0": the duration must be positive`.
Errors from the flag parser, such as an unknown flag (`unknown flag: --bogus`)
or a stray argument (`unexpected argument "lock"`), are printed without the
prefix and followed by the command's help. Usage errors exit with code 2
either way.

## Session and idle unlock

Unlocking on logout (the default) and `--idle-time-unlock` both watch the login
session the lock was taken in. `lockerd` checks the conditions every second.

**Which session.** `lockerd` takes the session from the process that ran
`locker lock` (its cgroup names a logind session, such as `session-14.scope`),
and logind must agree that the session belongs to you. When `locker` runs
outside any session, as in a GNOME or KDE terminal, tmux or screen started from
the desktop, or `systemd-run --user`, `lockerd` uses your display session, or
your only open session. `sudo locker lock` uses the session sudo was run from,
even though it belongs to you rather than root; run from a desktop terminal or
tmux, it uses your display session or your only open session.

If no session can be found (cron, a systemd service, several open sessions and
no display session, or `su` into another user's session), a lock that should end
on logout or when idle is refused with exit code 3. Lock with
`--no-auto-unlock` and without `--idle-time-unlock` instead, optionally with
`--time-unlock` or `--until`. Locks that need no session are taken anyway, with
the session left empty.

**When a session has ended.** A session has ended when logind no longer knows
it, it is in the `closing` state, or it was recorded during an earlier boot.
`lockerd` stores the kernel boot ID in the lockfile because logind session
numbers restart after a reboot. Processes left running after logout (tmux,
`nohup`, `screen`) do not keep a session alive.

**When a session is idle.** Idle time is measured from the most recent activity
seen by either signal:

- logind's idle hint. Graphical sessions (X11, Wayland) maintain it, and for
  them it is the only signal used.
- The session's terminal, for text and SSH sessions: the access and
  modification times of `/dev/pts/N`, as `w` reports them. Typing and output
  both count as activity. SSH sessions often have no idle hint, so the terminal
  is what decides there.

A text session with neither a terminal nor an idle hint is treated as active.

**When something cannot be checked** (for example, logind is unavailable), the
error is logged once and the lock is **kept**: a failing check never unlocks.

**Across restarts.** The lock survives a restart of `lockerd` and a reboot. When
`lockerd` starts it restores the lock, releases it at once if its unlock time
has passed, and resumes the checks. A lock that ends on logout is released
shortly after a reboot, because the session it was taken in belonged to the
earlier boot.

Limitations:

- **A session that streams output never goes idle**, because terminal output
  counts as activity (a running `top` or `tail -f`, for example). Terminal
  times may also be coarse on some systems.
- **An idle-only lock outlives its session.** With `--idle-time-unlock` and
  `--no-auto-unlock`, if you log out, the idle time can no longer be measured
  and the lock is kept until its time limit, `locker unlock`, or a reboot.
  Leave auto-unlock on, or add a time limit.
- **Locks taken outside a login session.** When `locker lock` runs in no
  session at all (cron, a systemd service), `lockerd` still falls back to your
  display session or your only open session. A cron job of a user who is
  logged in on the desktop therefore takes a lock that ends when that desktop
  session ends, or after the idle time measured on it. Use `--no-auto-unlock`
  without `--idle-time-unlock` in such jobs.
- **The session is found from the client's process ID** at the time it
  connected. If `locker` exits and its process ID is reused before `lockerd`
  looks it up, the lock could be tied to another session of the same user.

## Login notices

A user who is refused sees the lock notice instead of a shell:

```text
┌────────────────────────────────────────────────────────────────────┐
│                         SYSTEM LOCK NOTICE                         │
├────────────────────────────────────────────────────────────────────┤
│ This system is currently restricted to ensure exclusive access for │
│ scheduled testing and/or maintenance. If you require access during │
│ this lockout period please contact the lock holder for further     │
│ assistance.                                                        │
│                                                                    │
│ Locked by: jim                                                     │
│ Contact: jim (jim@example.com)                                     │
│ Reason: Kernel regression testing on the shared GPU box            │
│ Locked since: 2026-11-28 13:35:00 UTC (25m ago)                    │
│ Unlocks at: 2026-11-28 15:35:00 UTC (in 1h 35m)                    │
│             or when the holder logs out                            │
│                                                                    │
└────────────────────────────────────────────────────────────────────┘
```

A user who may log in while the system is locked (the holder, allowed users and
groups, root and the bypass users and groups) sees a warning when the session
opens:

```text
┌────────────────────────────────────────────────────────────────────┐
│                  SYSTEM LOCKED - YOU HAVE ACCESS                   │
├────────────────────────────────────────────────────────────────────┤
│ This system is locked for exclusive use by the user below. Your    │
│ account is allowed to log in while it is locked; other users are   │
│ turned away. Please coordinate with the lock holder before making  │
│ changes.                                                           │
│                                                                    │
│ Locked by: jim (jim@example.com)                                   │
│ Reason: Kernel regression testing on the shared GPU box            │
│ Locked since: 2026-11-28 13:35:00 UTC (25m ago)                    │
│ Unlocks at: 2026-11-28 15:35:00 UTC (in 1h 35m)                    │
│             or when the holder logs out                            │
└────────────────────────────────────────────────────────────────────┘
```

The unlock line reads `Unlocks: when the holder logs out` or
`Unlocks: when the holder releases the lock` when there is no unlock time.
Times are shown in the server's local time zone. Every value that came from the
lock holder is stripped of control characters and escape sequences and fitted
to the 70-column box, and a long reason is wrapped over at most four lines.

If the lockfile cannot be read, refused users see instead: *Access to this
system is temporarily restricted because its lock state could not be verified.
Please contact your system administrator.* The details go to syslog.

The PAM module logs to syslog (facility `authpriv`, tag `pam_locker`). Add the
`debug` argument to the PAM lines (`account required pam_locker.so debug`) for
more detail.

## Configuration

`lockerd` and the PAM module read `/etc/locker/config.yaml`. `lockerd` also
accepts `lockerd --config PATH` or the `LOCKER_CONFIG` environment variable (the
flag wins). The PAM module always reads the fixed path and ignores the
environment, which a login can influence. If `lockerd` is pointed at another
file whose `lock_file_location` differs from the one in
`/etc/locker/config.yaml`, the PAM module will not see its locks; `lockerd` logs
a prominent warning when it starts in that state.

`lockerd` reads the file once, when it starts: restart it
(`sudo systemctl restart lockerd`) after a change. The PAM module reads it at
every login, so changes to the bypass lists and `fail_open` apply to the next
login.

The file must be a regular file (not a symlink) owned by root, not writable by
group or others, at most 64 KiB, in a directory owned by root that is not
writable by group or others. If it is missing, the defaults below apply. If it
is unreadable, untrusted, malformed, holds an unknown key or holds an invalid
value, the whole file is ignored, the defaults below apply **and** the problem
is logged (`lockerd` to its log, the PAM module to syslog). Keys left out of the
file keep their defaults.

| Key | Default | Read by | Description |
|---|---|---|---|
| `lock_file_location` | `/var/lib/locker/locker.lock` | both | Absolute path of the lockfile. `/var/lib` survives reboots, so a lock does too (unlike `/var/lock`, a tmpfs on most distributions). The systemd unit only lets `lockerd` write to `/var/lib/locker` and `/run/locker`; a lockfile elsewhere needs a `ReadWritePaths=` drop-in. |
| `log_level` | `info` | lockerd | `lockerd` log level: `debug`, `info`, `warn` or `error`. |
| `fail_open` | `false` | both | What happens when the lockfile exists but cannot be read or is not trusted. `false`: the system stays locked for everyone except root and the bypass users and groups, `lockerd` reports the lock as held by `unknown`, and `root` clears it with `locker unlock`. `true`: everyone may log in, and `lockerd` moves the bad file aside (`<path>.corrupt-<timestamp>`) when it starts, and an untrusted one when it finds it while running (a lock moved aside is not restored; an unparsable file found while running is held as `unknown` until root clears it, since it may be mid-write). |
| `socket_path` | `/run/locker/lockerd.sock` | lockerd | Absolute path of the unix socket `lockerd` listens on, owned by `root:locker` with mode `0660` (`0600` while the `locker` group cannot be found). The CLI always connects to `/run/locker/lockerd.sock` (or `LOCKER_SOCKET`), and the systemd unit only makes `/run/locker` writable, so change this only for testing. A stale socket left at the path is replaced; any other file there stops `lockerd` from starting. |
| `bypass_users` | `[root]` | PAM | Users who may always log in. `root` is always allowed whatever this list says, even if it is empty or null. |
| `bypass_groups` | `[sudo, admin, wheel]` | PAM | Groups whose members may always log in, so by default every `sudo`, `admin` and `wheel` member can log in during a lock. Groups that do not exist are ignored, so the default covers Debian and Ubuntu (`sudo`, `admin`) and the RHEL family (`wheel`). |

The shipped [`config/config.yaml`](config/config.yaml) sets exactly these
defaults. A minimal file that only narrows the bypass groups:

```yaml
bypass_groups: ["wheel"]
```

`grpc_address` is deprecated: `lockerd` no longer listens on TCP. A file that
still sets it loads normally, with every other key applied; the key is ignored
and `lockerd` logs a warning naming its replacement, `socket_path` (the PAM
module logs it at debug level). Remove the key to silence the warning.

`lockerd` logs to stderr, which systemd sends to the journal
(`journalctl -u lockerd`), at the configured `log_level`, with one line per
lock, unlock and automatic unlock naming the holder and the cause.

## Locked out?

- **Locker never blocks root, but `sshd` may.** The PAM module always lets
  `root` in, but `sshd`'s own settings still apply: with
  `PermitRootLogin no` (or `prohibit-password` without a key for root, or an
  `AllowUsers`/`DenyUsers` rule that excludes root), root cannot log in over
  SSH whatever Locker does. Plan your way back in before you need it: the
  local console, a cloud provider's serial or recovery console, a root shell
  you still have, or a bypass user who can `sudo`.
- **Release the lock:** run `sudo locker unlock`. If `lockerd` is not running,
  delete the lockfile as root: `rm /var/lib/locker/locker.lock`. A running
  `lockerd` notices the file is gone and treats the system as unlocked.
- **Bypass users and groups:** users in `bypass_users` and members of
  `bypass_groups` in `/etc/locker/config.yaml` may always log in (they see a
  warning while the system is locked). Without a config file the defaults are
  `root` and the `sudo`, `admin` and `wheel` groups. The file must be owned by
  root and not writable by group or others, otherwise it is ignored and the
  defaults apply.
- **Disable the module:** as root, delete the `pam_locker.so` lines from
  `/etc/pam.d/sshd` (and any other file you added them to), or run
  `/opt/locker/uninstall.sh`. PAM rereads these files at every login, so no
  restart is needed.
- **Every login fails, even root's:** the PAM module probably cannot be loaded
  (for example, a module built against a newer glibc). Remove the
  `pam_locker.so` lines from the console, then reinstall a release build or
  build from source on that system.

## Security model

Locker coordinates people who share a machine. It is **not a security
boundary**, and should not be the only thing standing between a user and a
system they must not use.

**What it protects against.**

- Accidental concurrent use: someone logging in over SSH in the middle of your
  exclusive work.
- Unprivileged local users tampering with the lock. They cannot write the
  lockfile or the config (both root-owned in root-owned directories), cannot
  reach `lockerd` unless they are in the `locker` group, cannot pose as someone
  else when they do (identity comes from `SO_PEERCRED`, not from the request),
  and cannot release another user's lock.
- Unprivileged users planting a lockfile. The lockfile used to live in the
  world-writable `/var/lock`, where anyone could create one and lock everyone
  out. It now lives in `/var/lib/locker`, which only root can write to, so an
  unprivileged user cannot create, replace or remove it. This is what protects
  the lock; the trust checks below are a second line. A file there that is not
  owned by root, is writable by others or is not a regular file is not trusted
  and is treated like an unreadable lockfile. That is not harmless: with the
  default `fail_open: false`, it keeps the system locked for everyone except
  root and the bypass users and groups until root clears it.
- Terminal injection through the lock notice. The reason, email and names are
  shown on other users' terminals, so control characters, escape sequences and
  bidirectional overrides are removed and lengths are capped, both when the lock
  is taken and when it is displayed.
- Lockouts caused by Locker itself. Locker always lets `root` in, the bypass groups
  are let in even when the lockfile is unreadable, a panic in the PAM module
  becomes a refused login rather than a crash of `sshd`, and the installer
  refuses to enable a module that cannot be loaded.

**What it does not protect against.**

- **Root and administrators.** Locker always lets `root` log in, and root can edit or delete the
  lockfile, and stop `lockerd`. By default every member of `sudo`, `admin` and
  `wheel` can log in during a lock too, which is reasonable because they could
  remove Locker anyway. Narrow `bypass_groups` if you want administrators to
  respect locks, but they keep the power to remove them.
- **Sessions that already exist.** Taking a lock does not end other users'
  sessions, background jobs or `tmux` sessions, and an SSH connection that is
  already open can open new shells without a new login (for example, with SSH
  connection multiplexing).
- **Logins that do not go through the PAM stack.** Only `/etc/pam.d/sshd` is
  configured by default. Console, display-manager, `su`, `sudo`, cron and
  services are not affected, and an `sshd` with `UsePAM no` ignores Locker
  entirely.
- **Members of the `locker` group** can lock the system for everyone else, for
  as long as they like. Add only people you trust with that; `root` can always
  release the lock.
- **A compromised `lockerd` or root account.**

**Bypass rules.** `root` is matched by name and always allowed; other uid-0
accounts need to be listed in `bypass_users`. Bypass users are allowed before
the lockfile is even read, so their logins never wait on it. Bypass groups are
looked up only when the system is locked (or the lockfile is unreadable), so
logins on an unlocked system never wait on LDAP or SSSD.

**`fail_open`.** When the lockfile exists but cannot be read or trusted,
`fail_open: false` (the default) keeps the system locked for everyone but root
and the bypass users and groups; `true` lets everyone in. A missing lockfile
always means unlocked. Keep the default unless an unreadable lockfile locking
out ordinary users is worse for you than a lock being ignored.

**Trust checks.** Files that control access decisions are read defensively:

- The lockfile and the config are opened without following symlinks and
  without blocking (a FIFO cannot stall a login), must be regular files, must
  not be writable by group or others, must sit in a directory with the same
  rules, and are read up to 64 KiB. The config must be owned by root; the
  lockfile by root (or by the user `lockerd` runs as). A file that fails is
  treated as unreadable (lockfile) or ignored in favour of the secure defaults
  (config).
- The socket's directory must be a real directory owned by root and not
  writable by others. The socket is created with a restrictive umask so it is
  never briefly open to everyone.
- `lockerd` runs `getent`, `id`, `loginctl` and `dbus-send` only from
  `/usr/bin`, `/bin`, `/usr/sbin` and `/sbin`, without a shell, with a minimal
  environment, and validates session IDs and terminal names before using them.
- A caller's user name must resolve back to the same uid before it is recorded
  as the lock holder.

**The daemon** runs under a hardened systemd unit: a read-only file system
except `/run/locker` and `/var/lib/locker`, no network address families other
than unix sockets, a system-call filter, and no capabilities other than
`CAP_CHOWN` (to give the socket to the `locker` group).

**Releases** are checked against SHA-256 checksums from the same release, which
proves integrity but not authenticity.

## Known limitations

- Only SSH logins are restricted unless you add the module to other PAM
  services; see [Other login services](#other-login-services).
- Existing sessions are not ended when a lock is taken.
- Releases are `amd64` only and need glibc 2.28 or newer; build from source
  elsewhere.
- The CLI always connects to `/run/locker/lockerd.sock` (or `LOCKER_SOCKET`);
  `socket_path` is for testing.
- `lockerd` reads its configuration only when it starts.
- Helper programs are only looked for in standard locations. On systems that
  install `getent`, `id`, `loginctl` or `dbus-send` elsewhere (NixOS, Guix and
  other non-FHS layouts) these lookups fail. `lockerd` then cannot resolve any
  caller's user name, so **nobody can lock, root included**. The `locker` group
  cannot be found either, so the socket stays root-only. Root can still run
  `locker status` and `locker unlock`, and sessions and email addresses cannot
  be looked up.
- A host whose NSS talks to LDAP directly (without SSSD or nscd) needs
  `AF_INET` and `AF_INET6` allowed, and `IPAddressDeny=` cleared, in a drop-in
  for `lockerd.service`.
- A user added to the `locker` group must log in again before they can use the
  CLI. If the group is created after `lockerd` started and gave up looking for
  it, `lockerd` must be restarted.
- The email lookup only knows SSSD's `mail` attribute.
- The PAM module does not honour `PAM_SILENT`; the notices are always sent.
- The notices do not list the allowed users and groups.
- Session and idle detection have the limits listed under
  [Session and idle unlock](#session-and-idle-unlock).

## Development

Building needs Go (the version in `go.mod`), a C compiler and the libpam
headers; see [From source](#from-source). Maintainer documentation:

- [docs/architecture.md](docs/architecture.md): the packages, the life of a
  lock, the concurrency model, trust checks, extension points and invariants.
- [docs/release.md](docs/release.md): how to cut a release.
- [CHANGELOG.md](CHANGELOG.md): what changed in each release.

| Target | What it does |
|---|---|
| `make` / `make all` | Builds `bin/locker`, `bin/lockerd` and `bin/pam_locker.so`. No network, no sudo |
| `make locker`, `make lockerd`, `make pam_locker` | Builds one of them |
| `make test` | Runs `go test -race ./...`, including the install and uninstall script tests |
| `make test-scripts` | Runs only the `install.sh` and `uninstall.sh` tests |
| `make cover` | Runs the unit tests with coverage and writes `build/coverage.out` and `build/coverage.html` |
| `make lint` | Runs golangci-lint (the pinned version) and, when installed, shellcheck on the scripts |
| `make dist` | Stages an install tree in `build/dist` for `install.sh --from-dir` |
| `make proto` | Regenerates `api/go` from `api/locker.proto` with the pinned plugins (needs `protoc`) |
| `make install_deps` | Checks that the libpam headers and a C compiler are present (installs nothing) |
| `make test-e2e` | Builds `dist` and runs the end-to-end suite with DART in an LXD container; see [Testing](#testing) |
| `make clean` | Removes `bin/` and `build/` |

Before sending a change, run:

    gofmt -l .        # must print nothing
    go vet ./...
    make lint
    go test -race ./...
    make pam_locker   # the cgo c-shared build

`.github/workflows/test.yml` runs the same checks on pushes to `main` and on
pull requests, and `.github/workflows/govulncheck.yml` checks the dependencies for
known vulnerabilities.

**Regenerating the API.** After changing `api/locker.proto`, run `make proto`.
It needs `protoc` (`sudo apt-get install -y protobuf-compiler`) and installs the
pinned `protoc-gen-go` and `protoc-gen-go-grpc` into `bin/tools`, so the
generated files only change when the proto does. A plain `make` never
regenerates them. Keep the wire format compatible: add fields rather than
renumbering or removing them.

## Testing

Unit tests, including the install and uninstall script tests: `make test`
(or `make cover` for coverage).

`make test-e2e` runs the end-to-end suite, the release acceptance gate. It
builds `make dist` from the working tree, installs it with
`scripts/install.sh --from-dir` into a throwaway LXD `ubuntu:24.04` container,
and drives real SSH logins through sshd, PAM and `pam_locker.so`. It needs LXD
and [DART](https://github.com/bgrewell/dart) `v0.5.0` (`make install_dart`).
See [testing/README.md](testing/README.md) for prerequisites, how to run and
debug the suite, and what each test group covers.

## License

Locker is free software, distributed under the terms of the **GNU General
Public License v3 (GPLv3)**. See the [LICENSE](LICENSE) file for details.

---

**Contributions and feedback**: issues, bug reports and pull requests are
welcome on GitHub.

**Maintainer**: [@bgrewell](https://github.com/bgrewell)

<sub>© 2025 Ben Grewell. All rights reserved.</sub>
