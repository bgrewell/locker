# End-to-End Tests

`testing/locker-e2e.yaml` is locker's end-to-end suite and the release
acceptance gate. It runs on [DART](https://github.com/bgrewell/dart) (Dynamic
Assessment & Regression Toolkit), a YAML-driven test runner.

The suite tests the code in your working tree, not a published release:

1. On the host, `make dist` builds `locker`, `lockerd` and `pam_locker.so`, and
   the result is packed into `build/e2e/locker-dist.tar.gz`.
2. DART creates a fresh LXD `ubuntu:24.04` container named
   `locker-e2e-<run_id>` and pushes the tarball into it.
3. The container gets `openssh-server`, `sshpass` and `python3`, a set of test
   accounts, password SSH logins, and locker itself through the repository's
   own `scripts/install.sh --from-dir`.
4. The tests log in with `sshpass` + `ssh` from inside the container to
   `127.0.0.1`. Every login goes through sshd, PAM and the module, with no
   host networking involved.
5. DART deletes the container at the end of the run, including runs with
   failing tests.

Nothing depends on the host's user name or IP address, and the container needs
no access to GitHub. It does need the Ubuntu archive for `apt-get`, which is
retried.

## Prerequisites

- Linux with LXD (snap or packaged) or Incus. Your user must be able to manage
  containers without sudo, so it must be in the `lxd` group (or `incus-admin`
  for Incus). Check with `lxc list`.
- The `ubuntu:24.04` image must be available from the default image server.
- [DART](https://github.com/bgrewell/dart) **v0.5.0**:

      make install_dart        # go install github.com/bgrewell/dart/cmd/dart@v0.5.0

  You can also download a release binary from
  <https://github.com/bgrewell/dart/releases/tag/v0.5.0>. Make sure the
  installed `dart` is on your `PATH`, and check it with `dart -V`.
- The build prerequisites for `make dist`: Go, a C compiler and the libpam
  headers (`sudo apt-get install -y gcc libpam0g-dev`).
- glibc on the host no newer than the container's. `make dist` links
  `pam_locker.so` against the host's glibc, and the container runs Ubuntu 24.04
  (glibc 2.39). A module built on a newer host does not load in the container,
  and the installer refuses to install it. Build on Ubuntu 24.04, or on a
  distribution with glibc 2.39 or older.

## Running

    make test-e2e

This builds `dist`, runs the suite with a unique `run_id`, writes a JUnit
report to `build/e2e-junit.xml`, and fails unless the report shows that tests
ran and none failed. The report check matters because `dart` exits 0 on an
unknown or malformed flag without running anything.

A full run, including two container reboots, takes about three minutes.

To run DART directly:

    dart -c testing/locker-e2e.yaml --vars run_id=$(date +%s) -r junit:build/e2e-junit.xml

`run_id` defaults to `dev`, which gives the container `locker-e2e-dev`. The
report directory must exist, because DART does not create it.

Useful DART flags:

| Flag | Effect |
|---|---|
| `-v` | Also print every check that passed |
| `-d` | Stream each command's output live |
| `-s` | Stop at the first failing test (the container is still deleted) |
| `-o tag=...` / `-sk tag=...` | Run or skip tagged tests (the suite does not tag tests yet) |
| `--check` | Validate the YAML and print the plan without touching LXD |

## Debugging

Leave the environment up after setup and explore it by hand:

    dart -c testing/locker-e2e.yaml --setup-only
    lxc exec locker-e2e-dev -- bash
    # inside: t-ssh bob whoami, locker status, journalctl -u lockerd ...

Stop after a named test (or a 1-based test number), keeping the container
for inspection. With `-ub pause`, DART waits for Enter and then continues,
including teardown:

    dart -c testing/locker-e2e.yaml -u "enforce: bob is denied with the lock notice"
    dart -c testing/locker-e2e.yaml -u 42 -ub pause

`--setup-only` and `-u` (with the default `-ub exit`) skip all cleanup. Remove
the container afterwards with the same `run_id`:

    dart -c testing/locker-e2e.yaml --teardown-only
    # or: lxc delete --force locker-e2e-dev

Inside the container, `/root/install-*.log` holds the installer output,
`/run/t-session/*.log` the held sessions, and `journalctl -u lockerd` and
`journalctl -u ssh` the daemon logs.

## Layout

```
testing/
  locker-e2e.yaml      main file: suite name, vars, !!load_from for each section
  nodes/               host (local, builds) and target (lxd, system under test)
  setup/               build, push, packages, helpers, accounts, sshd, install
  tests/               one numbered file per test group, run in filename order
  teardown/            removes the packaged tarball from the host
```

DART concatenates the `.yaml` files in each directory in lexical order, so the
numeric prefixes set the order. A fragment must be a plain YAML list and must
not start with a `---` separator. Because the suite uses `!!load_from`, DART
config errors give no file and line; `dart --check` names the fragments.

### Test accounts

Every account, root included, uses the password in the suite's `password`
variable.

| User | Groups | Role in the tests |
|---|---|---|
| `alice`, `tom` | `locker` | may lock; alice is the usual holder |
| `bob`, `carol` | none | refused while locked unless allowed (`-u carol`) |
| `sam` | `sudo` | a default bypass group; runs `sudo locker lock` |
| `dave` | `devs` | allowed with `-g devs` |

### Helpers in the container

The helpers are written during setup to `/usr/local/bin` and keep the test YAML
short:

| Helper | Purpose |
|---|---|
| `t-ssh USER CMD...` | Runs CMD over a password SSH login. A refused login exits 255; the notice is on stderr |
| `t-interactive USER` | An interactive login (shell on a pty), where sshd shows PAM session messages |
| `t-session start\|stop\|log NAME [USER CMD]` | Holds a login session with a TTY open in the background for logout and idle tests |
| `t-reset` | Returns to the unlocked baseline: ends sessions, restores the config, starts lockerd, unlocks as root |
| `t-lockfile MODE [OWNER]` | Replaces the lockfile with stdin, as an external tool would |
| `t-hostile reason\|lockfile` | Prints a hostile lock reason, or a hostile lockfile |
| `t-boxcheck` | Checks a captured notice for control bytes and checks that every box line is 70 columns |
| `t-expect PATH TYPE OWNER:GROUP MODE` | Checks a path's type, owner and mode |
| `t-pam-check [FILE]` | Checks the pam_locker lines in `/etc/pam.d/sshd` |

Each test group starts with `t-reset`, so it does not depend on lock state left
by an earlier group. Time-based checks poll with `retry:` and do not use fixed
sleeps.

## What each group covers

| File | Group | Covers |
|---|---|---|
| `01-install.yaml` | install | the installer's module and socket checks; owners and modes of the binaries, wrappers, module, unit, config, state dir and socket; the system `locker` group; each PAM line exactly once with the account line first; `locker --version`; lockerd active and enabled |
| `02-baseline.yaml` | baseline | every account can log in while unlocked; `status` exits 0; `status --json` parses and says unlocked |
| `03-authorization.yaml` | authz | a user outside `locker` cannot lock (exit 5, names the group); a member locks; status exits 1 and names the holder; another member cannot unlock (5); a non-member cannot connect (5); a second lock fails (3); root unlocks anyone; unlock when not locked fails (3); the holder unlocks; `sudo locker lock` makes root the holder, and with auto-unlock it follows the sudo user's session |
| `04-enforcement.yaml` | enforce | while locked: the holder, root, the sudo group, `-u` and `-g` get in; others are refused with the full notice (holder, reason, "Locked since", "Unlocks at") in a well-formed box; allowed users see the warning at an interactive login; everyone gets in after the unlock |
| `05-auto-unlock.yaml` | auto | `-t 20s`; `--until HH:MM` sets the right minute; `--until` RFC 3339 releases on time; logout releases a session lock; `-i 15s` releases an idle session while it is still open; `--no-auto-unlock` survives logout |
| `06-recovery.yaml` | recovery | restart while locked restores the lock; with lockerd stopped the lock is still enforced without delay, root and bypass users still get in, and `status` exits 4; an expired timed lock lets users in while lockerd is stopped, and lockerd clears it on start; corrupt, group-writable and foreign-owned lockfiles deny non-bypass users with the "could not be verified" notice, let root and bypass users in, show an unknown holder, and only root can clear them; a real lock whose file is made group-writable afterwards also denies non-bypass users as unverifiable, and lockerd follows the change: `status` shows an unknown holder, the holder (alice) gets exit 5 from `unlock`, and only root clears it; across a container reboot a `--no-auto-unlock` lock survives and a session lock from the previous boot is released |
| `07-notice.yaml` | notice | a reason with ANSI escapes, OSC, BEL, CR, backspace, CJK, emoji and 300 characters, both through the CLI (lockerd sanitises it) and written straight into the lockfile (the module sanitises it): no escape bytes reach the client, every box line is 70 columns, long text wraps and truncates, `status` is clean, and sshd does not crash |
| `08-cli.yaml` | cli | usage errors exit 2 (bad, negative or conflicting durations, a bad `--until`, unknown commands, extra arguments); `status`, `lock` and `unlock` exit 4 without lockerd; the `lock` and `unlock` wrappers pass their flags through |
| `09-config.yaml` | config | `bypass_users` from a trusted config applies; a legacy `grpc_address` key is ignored with a warning; a group-writable or foreign-owned config is ignored by PAM and lockerd (which logs it), and the secure defaults apply |
| `10-uninstall.yaml` | uninstall | `uninstall.sh` removes the PAM lines, service, binaries, wrappers and module, and keeps config, state and group; everyone can log in; a second run is safe; reinstalling keeps the config, restores a lock left in the kept state, and leaves each PAM line exactly once; a second `install.sh` run changes nothing; `--purge` and `--remove-group` |

### Known limits

- Only sshd logins are covered, because the installer only edits
  `/etc/pam.d/sshd`.
- Idle detection is tested through the TTY's access and modification times.
  SSH sessions in the container report no logind `IdleHint`, so the
  graphical-session path, which uses `IdleHint` alone, is covered only by unit
  tests.
