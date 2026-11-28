# Locker

---

Locker is an adaptable solution that lets you allocate and revoke system access on the fly, ensuring that specific users or groups can perform exclusive tasks—such as system maintenance, temporary collaboration, or uninterrupted processing—without interference from other accounts. By combining a PAM module, a lightweight background daemon, and a user-friendly CLI, Locker simplifies the process of dynamically granting or denying logins based on real-time requirements. 

Please note that Locker is not intended to replace or enhance any native security infrastructure. It is designed purely as a convenience layer atop existing authentication and authorization systems, making it easier to manage who can log in at any given time for short-term or specialized needs.

---
> **Notice:** This project is in an early development phase and may not yet be fully stable or feature complete. As it evolves, you may encounter significant changes to the API, behavior, and overall functionality.

## Table of Contents

1. [Features](#features)  
2. [Installation](#installation)  
3. [Usage](#usage)  
   - [Locker CLI](#locker-cli)  
   - [Lock/Unlock Examples](#lockunlock-examples)  
4. [Components](#components)  
   - [Locker PAM Module](#locker-pam-module)  
   - [Locker Service](#locker-service)  
   - [Locker CLI (detailed)](#locker-cli-detailed)  
5. [Configuration](#configuration)  
6. [How It Works](#how-it-works)  
7. [Development](#development)  
   - [Building From Source](#building-from-source)  
   - [Compile API](#compile-api)  
   - [Testing](#testing)  
8. [License](#license)

---

## Features

- **System-Level Locking**: Prevents unauthorized logins when the system is locked, allowing only the locking user, admin/sudo accounts, or those explicitly included on the access list. 
- **Flexible Unlock Options**:  
  - Auto-unlock when the locking user's session ends.  
  - Unlock at a specific time (time-unlock).  
  - Unlock after a specified period of system idle time (idle-time-unlock).  
- **Granular Access Control**: Configure lists of allowed users/groups who can bypass the lock.  
- **Warning and Messaging**: Display an MOTD or warning message to users who are allowed to log in under lock conditions.  
- **Easy CLI Commands**: `lock`, `unlock`, and `locker status` for quick control and status checks.

---

## Installation

### Quick Install Script

You can install **Locker** on most Debian/Ubuntu-based systems using the following command:

    curl -sL https://bgrewell.github.io/locker/install.sh | sudo bash

This script will:

1. Download the latest release artifacts from GitHub.  
2. Install binaries to `/opt/locker/bin`.  
3. Configure the PAM module.  
4. Set up and enable the `lockerd.service` systemd service.  
5. Create handy symlinks: `locker`, `lock`, and `unlock`.

**Note**: The install script may require you to have certain prerequisites (e.g., `curl`). If you run into issues, please make sure your system is up-to-date and has `curl` installed.

### From Source

If you prefer to install from source, jump to the [Development](#development) section for build instructions.

---

## Usage

Once installed, you can control the system lock using the following commands:

    locker lock [flags]
    locker unlock
    locker status [--json]

Or use the shortcut scripts, which pass their arguments on to `locker lock` and `locker unlock`:

    lock [flags]
    unlock

### Locker CLI

Flags go after the command (`locker lock -t 1h`, not `locker -t 1h lock`).

The CLI talks to `lockerd` over the unix socket `/run/locker/lockerd.sock`, which is owned by `root` and the `locker` group with mode `0660`. lockerd identifies every caller from the socket's peer credentials, so the lock holder, session and terminal cannot be forged:

| Command | Who may run it |
|---|---|
| `locker lock` | `root` and members of the `locker` group (`usermod -aG locker USER`, then log in again) |
| `locker unlock` | The lock holder and `root`; only `root` can clear an unreadable lockfile |
| `locker status` | Anyone who can connect to the socket |

Unlocking on logout (the default) and `--idle-time-unlock` need a login session to watch. lockerd uses the session `locker lock` runs in. When it runs outside one (a GNOME or KDE terminal, tmux or screen under the user manager, `systemd-run --user`), lockerd uses your display session, or your only open session. `sudo locker lock` uses the session sudo was run from, even though it belongs to you rather than root; run from a desktop terminal or tmux, it uses your display session or your only open session. If no session can be determined (cron, a service, several open sessions with no display session, or `su` into another user's session), lock with `--no-auto-unlock` without `--idle-time-unlock`, optionally with `--time-unlock` or `--until`.

If the `locker` group cannot be found when lockerd starts, lockerd serves a root-only socket and logs a warning. It keeps looking the group up in the background and opens the socket to the group once it resolves. Lookup failures (for example SSSD down) are retried until lockerd stops. A plain "not found" is retried for the first three minutes, because SSSD that is not ready yet at boot answers the same way. After that, lockerd logs that the group does not exist and stops retrying; create the group and restart lockerd.

```text
Commands:
  lock     Lock the system so that only you and the users you allow can log in
  unlock   Release your lock
  status   Show whether the system is locked, by whom and until when

Lock flags:
  -r, --reason <text>            Reason for the lock, shown to users who are refused
  -m, --email <address>          Contact email shown to users who are refused (looked up if not given)
  -u, --users-allowed <list>     Users allowed to log in while locked (comma-separated or repeated)
  -g, --groups-allowed <list>    Groups whose members may log in while locked (comma-separated or repeated)
  -t, --time-unlock <duration>   Unlock automatically after this duration, e.g. 45m, 2h or 1h30m
      --until <time>             Unlock automatically at HH:MM (next occurrence) or an RFC 3339 time;
                                 cannot be combined with --time-unlock
  -i, --idle-time-unlock <dur>   Unlock automatically after this much idle time, e.g. 30m
  -a, --auto-unlock              Unlock when you log out (default: true); disable with --no-auto-unlock

Status flags:
      --json                     Print the status as JSON

Global flags (place them after the command, e.g. `locker status -v`):
  -v, --verbose                  Print diagnostic notes to stderr
  -h, --help                     Show help for locker or for a command
  -V, --version                  Show version information
```

Durations must be positive Go durations such as `90m` or `1h30m`; anything else is rejected.

Exit codes:

| Code | Meaning |
|------|---------|
| 0 | Success; for `status`, the system is not locked |
| 1 | `status` only: the system is locked |
| 2 | Usage error, such as an unknown command or an invalid flag value |
| 3 | The request failed, for example because the system is already locked |
| 4 | `lockerd` could not be reached |
| 5 | Permission denied: you are not `root` or in the `locker` group, or you tried to unlock someone else's lock |

### Lock/Unlock Examples

- **Lock the system** until you log out:

      locker lock

- **Lock the system** for two hours, with a reason shown to anyone who is refused:

      locker lock --time-unlock 2h --reason "Running critical experiments"

- **Lock until a wall-clock time** and let `tom` and members of `devs` log in, without unlocking on logout:

      locker lock --until 17:30 -u tom -g devs --no-auto-unlock

- **Unlock the system** explicitly:

      locker unlock

- **Check the system’s current status**:

      locker status

      locker status --json | jq -r .state

- **Use the exit code in a script**:

      if locker status >/dev/null; then echo "free"; else echo "locked or unknown"; fi

> **TIP**: You can also use the shortcut commands `lock` and `unlock`, for example `lock -t 1h -r "kernel testing"`.

---

## Components

### Locker PAM Module

The Locker PAM module is a shared object (`pam_locker.so`) loaded by the PAM system on user login attempts. It checks whether the system is locked, and if so, decides whether to allow or deny access based on:

- **Lock status**  
- **User groups**  
- **Allowed users**  
- **Admin/sudo privileges**  

Denied users see a custom message explaining why the system is locked.

### Locker Service

A background service (`lockerd`) runs in the background and handles:

- **auto-unlock**: Monitors sessions and unlocks once the locking session ends.  
- **time-unlock**: Automatically unlocks the system at a specified time.  
- **idle-unlock**: Unlocks the system after a configured period of inactivity.  
- **manual-control**: Coordinates lock/unlock requests from the CLI.

Session state comes from systemd-logind (`loginctl show-session`):

- A session has **ended** when logind no longer knows it, it is in the `closing` state, or it was recorded during an earlier boot. lockerd stores the kernel boot ID in the lockfile (`boot_id`) because logind session numbers restart after a reboot. Processes left running after logout do not keep a session alive.
- **Idle time** is measured from the most recent activity seen by either logind's idle hint or the session's terminal (the access and modification times of `/dev/pts/N`, as `w` reports them). SSH sessions often have no idle hint, so typing or output on the terminal counts as activity. Graphical sessions rely on logind's idle hint alone.
- If a session cannot be checked (for example, logind is unavailable), the error is logged and the lock is **kept**.

lockerd logs to stderr (the journal under systemd) at the configured `log_level`, with one line per lock, unlock and automatic unlock naming the holder and the cause.

### Known Limitations

- **Locks taken outside a login session.** When `locker lock` runs in no login session at all (cron, a systemd service), lockerd still falls back to the user's display session, or their only open session. A cron job of a user who is logged in on the desktop therefore takes a lock that unlocks when that desktop session ends, or after the idle time measured on it. Use `--no-auto-unlock` without `--idle-time-unlock` in such jobs.
- **Helper programs in standard locations only.** lockerd runs `getent`, `id`, `loginctl` and `dbus-send` only from `/usr/bin`, `/bin`, `/usr/sbin` and `/sbin`, ignoring its `PATH`. On systems that install them elsewhere (NixOS, Guix and other non-FHS layouts) these lookups fail. Users and groups then cannot be resolved, so only root can lock, and sessions and email addresses cannot be looked up.

### Locker CLI (detailed)

The `locker` (or `lock` and `unlock`) commands allow users to:

- **Lock**: Create a lock file at `/var/lib/locker/locker.lock` containing metadata like the locking user, lock time, optional email, allowed users/groups, and more.
- **Unlock**: Remove or expire the lock file.
- **Status**: Check if a lock file exists and retrieve its details.

When another user attempts to log in under a locked system, the PAM module checks whether they’re allowed. If they are not in the allowed list or an admin, login is denied.

---

## Configuration

lockerd and the PAM module read `/etc/locker/config.yaml`. lockerd also accepts `--config PATH` or the `LOCKER_CONFIG` environment variable (the flag wins). The PAM module always reads the fixed path and ignores the environment, which a login can influence. If lockerd is pointed at another file whose `lock_file_location` differs from the one in `/etc/locker/config.yaml`, the PAM module will not see its locks; lockerd logs a prominent warning when it starts in that state.

The file must be a regular file (not a symlink) owned by root, not writable by group or others, at most 64 KiB, in a directory owned by root that is not writable by group or others. If it is missing, the defaults below apply. If it is unreadable, untrusted, malformed, holds an unknown key or holds an invalid value, the defaults below apply **and** the problem is logged (lockerd to its log, the PAM module to syslog). Keys left out of the file keep their defaults.

| Key | Default | Description |
|---|---|---|
| `lock_file_location` | `/var/lib/locker/locker.lock` | Absolute path of the lockfile. `/var/lib` survives reboots, so a lock does too (unlike `/var/lock`, which is a tmpfs on most distributions). |
| `log_level` | `info` | lockerd log level: `debug`, `info`, `warn` or `error`. |
| `fail_open` | `false` | When the lockfile exists but cannot be read or is untrusted: `false` keeps the system locked for everyone except bypass users and groups; `true` lets everyone in. |
| `socket_path` | `/run/locker/lockerd.sock` | Absolute path of the unix socket lockerd listens on, owned by `root:locker` with mode `0660` (`0600` if the `locker` group does not exist). The CLI always connects to `/run/locker/lockerd.sock`, and the systemd unit only makes `/run/locker` writable, so change this only for testing. A stale socket left at the path is replaced; any other file there stops lockerd from starting. |
| `bypass_users` | `[root]` | Users who may always log in. `root` is always allowed whatever this list says, even if it is empty or null. |
| `bypass_groups` | `[sudo, admin, wheel]` | Groups whose members may always log in, so by default every `sudo`, `admin` and `wheel` member can log in during a lock. Groups that do not exist on the system are ignored, so the default covers Debian/Ubuntu (`sudo`, `admin`) and RHEL-family (`wheel`) systems. |

The shipped [`config/config.yaml`](config/config.yaml) sets exactly these defaults.

`grpc_address` is deprecated: lockerd no longer listens on TCP. A file that still sets it loads normally, with every other key applied; the key is ignored and lockerd logs a warning naming its replacement, `socket_path` (the PAM module logs it at debug level). Remove the key to silence the warning.

---

## How It Works

**Locker** is designed for scenarios where you need to ensure uninterrupted system access for a single user or a specific set of users.

1. **Locking**  
   - When a user runs `locker lock`, Locker checks if another user has already locked the system. If locked, it denies the request. Otherwise, a lock file is created at `/var/lib/locker/locker.lock` with details:
     - Locking username  
     - Lock time and optional unlock time  
     - Allowed users/groups  
     - Reason for lock (if any)  
     - Auto unlock flags (time-based, session-based, idle-based)
2. **PAM Interception**  
   - Upon a login attempt, the **PAM module** checks the lock file. If the system is locked and the user is neither on the allowed list nor an admin, access is denied and a message is displayed.
3. **Unlocking**  
   - The user can run `locker unlock` to release the lock.  
   - The **Locker Service** may also automatically unlock the system based on time or session rules.
4. **Admin Override**  
   - Root/sudo users always have access but will see a warning on login when the system is locked.

---

## Development

If you’d like to modify Locker, compile from source, or contribute, please follow these steps:

### Building From Source

1. Clone this repository:

       git clone https://github.com/bgrewell/locker.git
       cd locker

2. Install or verify system dependencies:

       sudo apt update && sudo apt install -y libpam0g-dev

3. Build Locker:

       make

This will compile:
- `bin/locker` (CLI)  
- `bin/lockerd` (Service)  
- `bin/pam_locker.so` (PAM module)

### Compile API

If you make changes to the protobuf definitions or need to regenerate the gRPC stubs, install the protoc plug-ins:

    go install google.golang.org/protobuf/cmd/protoc-gen-go@latest
    go install google.golang.org/grpc/cmd/protoc-gen-go-grpc@latest

Then compile the proto definitions:

    make proto


### Unit Testing

Locker’s code can be tested with:

    go test ./...

### End-to-End (Functional) Tests

This project includes a suite of end-to-end (E2E) tests—sometimes called *functional tests*—which verify the full workflow of installing, configuring, and using Locker in a real(ish) environment. These tests help ensure that all parts of the system work together correctly under actual usage scenarios.

### What Do the Tests Cover?
- **Environment Setup**: Installs necessary dependencies (e.g., `sshpass`), ensures DNS is operational, and deploys the Locker binaries.
- **User Management**: Creates test users (like `bob`, `jim`, `tom`) with different privileges or roles to check various access control scenarios.
- **Locker Operations**: Tests locking and unlocking the system, verifying that only allowed users can access it while locked.
- **SSH Connectivity**: Ensures that users who *should* be able to SSH in can do so, and those who *shouldn’t* cannot.

A typical test run looks like this:

```
[+] Running test setup
  running setup on localhost ......... done 
  running setup on locker-test ....... done 
  ensure sshpass is installed ........ done 
  ensure dns is working .............. done 
  install locker ..................... done 
  create user bob .................... done 
  create user jim .................... done 
  create user tom .................... done 
  ensure password login is allowed ... done 
  restart ssh ........................ done 

[+] Running tests
  00001: verify locker is installed .................. passed
  00002: test ........................................ passed
  00003: ssh to locker-test as bob ................... passed
  00004: ssh to locker-test as jim ................... passed
  00005: lock system as jim .......................... passed
  00006: ssh to locker-test as disallowed user bob ... passed
  00007: ssh to locker-test as allowed user tom ...... passed
  00008: unlock system as jim ........................ passed
  00009: verify bob can again access the system ...... passed

[+] Running test teardown
  running teardown on localhost ...... done 
  running teardown on locker-test .... done 

[+] Results
  Pass: 00009
  Fail: 00000
```

### How to Run the Tests

1. **Install or Update `dart`**  
   The tests are orchestrated by [Dart](https://github.com/bgrewell/dart), a small testing framework. You can install it via:
   ```bash
   go install github.com/bgrewell/dart/cmd/dart@latest
   ```
   or use the provided Make target (`make install_dart`).

2. **Run E2E Tests**  
   Once Dart is installed, simply run:
   ```bash
   dart -c testing/locker-e2e.yaml
   ```
   or use the Make target:
   ```bash
   make test-e2e
   ```
   This spins up the environment, executes the tests, and tears everything down automatically.

### Customizing or Extending Tests
- You can modify the `testing/locker-e2e.yaml` file to add new scenarios or tweak existing ones (e.g., adding more test cases, different user setups, etc.).
- The underlying approach supports multiple hosts or containers, so you can adapt it to more complex environments if needed.

These end-to-end tests are an essential part of validating that **Locker** behaves correctly across installation, configuration, and usage, giving you confidence in each release.


---

## License

Locker is free software, distributed under the terms of the **GNU General Public License v3 (GPLv3)**.  
Please see the [LICENSE](LICENSE) file for details.

---

**Contributions and Feedback**  
We welcome issues, bug reports, and pull requests! Please open an issue on GitHub with any questions or suggestions.

**Maintainer**: [@bgrewell](https://github.com/bgrewell)

<sub>© 2025 Ben Grewell. All rights reserved.</sub>
