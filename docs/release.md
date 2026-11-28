# Cutting a release

Releases are built by [GoReleaser](https://goreleaser.com) from a version tag.
This page lists the steps and the checks that keep a release from locking
people out of their machines.

## What a release contains

`.goreleaser.yml` builds, for `linux/amd64` only:

- `locker` and `lockerd` (`CGO_ENABLED=0`, so they need no particular glibc);
- `pam_locker.so` (`-buildmode=c-shared`, cgo, linked against libpam);

and packs them into `locker_<version>_linux_amd64.tar.gz` together with
`LICENSE`, `README.md`, `service/lockerd.service`, `config/config.yaml`,
`scripts/install.sh` and `scripts/uninstall.sh`. This is the same layout as
`make dist`, and it is what `install.sh` expects. A `checksums.txt` with the
SHA-256 of every archive is published alongside.

Other architectures are not released because cross-compiling the cgo module
needs a C cross toolchain and libpam headers for each target. Users on those
systems build from source.

## The glibc floor

The PAM module is loaded into `sshd`. If it needs a newer glibc than the system
has, it cannot be loaded, and because the installer configures it as
`account required`, `sshd` then refuses **every** login, root's included. Every
release must therefore load on the oldest supported distribution: glibc 2.28
(RHEL 8, Debian 10, Ubuntu 20.04 and newer).

Two things enforce this:

1. The release workflow (`.github/workflows/goreleaser.yml`) builds inside an
   `almalinux:8` container, which has glibc 2.28.
2. A GoReleaser post-build hook runs `scripts/check-glibc.sh` on the module. It
   reads the versioned glibc symbols with `objdump -T` and fails the build,
   before anything is published, if any is newer than `LOCKER_MAX_GLIBC`
   (`2.28` in the workflow). The workflow's last step prints the glibc versions
   the released module needs.

Do not raise the floor without updating the supported-systems table in the
README and the installer's help text. The release container itself cannot go
below glibc 2.28, because the GitHub JavaScript actions need it.

## Before tagging

1. Make sure `main` holds everything for the release and is green: `gofmt -l .`
   prints nothing, and `go vet ./...`, `make lint`, `go test -race ./...` and
   `make pam_locker` pass. Run the end-to-end suite (see
   [testing/README.md](../testing/README.md)).
2. Move the `Unreleased` entries in [CHANGELOG.md](../CHANGELOG.md) under a
   heading for the new version and date, and merge that change.
3. Check the README: install commands, flags, exit codes and configuration must
   match the code. Run `locker <command> --help` for each command and compare.
4. Optionally build a snapshot locally to check the archive. Outside the
   AlmaLinux container the module links against the host glibc, so tell the
   hook which floor to expect:

       LOCKER_MAX_GLIBC="$(ldd --version | head -n 1 | awk '{ print $NF }')" \
           goreleaser release --snapshot --clean

   A snapshot built this way is only for inspection; never publish a module
   built on a newer system.

## Tagging

Versions are `vMAJOR.MINOR.PATCH`; `v1.0.0` on this page is only an example.
The workflow triggers on tags matching `v*.*.*`. Pushing the tag starts it:

    git checkout main
    git pull --ff-only
    git tag -a v1.0.0 -m "locker v1.0.0"
    git push origin v1.0.0

The workflow installs `gcc`, `pam-devel` and `binutils` in the container, sets
up Go from `go.mod`, runs `goreleaser release --clean` with
`LOCKER_MAX_GLIBC=2.28` and publishes the GitHub release with the archive and
`checksums.txt`.

If GitHub Actions is unavailable, the same build can be run by hand in the same
container (a recent `goreleaser` and a `GITHUB_TOKEN` allowed to create
releases are needed):

    docker run --rm -it -v "$PWD":/src -w /src -e GITHUB_TOKEN -e LOCKER_MAX_GLIBC=2.28 almalinux:8 bash
    # inside the container:
    dnf install -y git gcc pam-devel binutils tar gzip findutils
    # install the Go version from go.mod and goreleaser, then:
    git config --global --add safe.directory /src
    goreleaser release --clean

## After the release

1. **Check the artifacts.** Download the archive and `checksums.txt`, verify
   them, and check the module's glibc needs:

       VERSION=v1.0.0
       gh release download "$VERSION" --repo bgrewell/locker
       sha256sum --ignore-missing -c checksums.txt
       tar -xzf "locker_${VERSION#v}_linux_amd64.tar.gz" pam_locker.so
       objdump -T pam_locker.so | grep -o 'GLIBC_[0-9.]*' | sort -u -V | tail -n 1

2. **Update the quick-install script.** `https://bgrewell.github.io/locker/install.sh`
   is served by GitHub Pages from the `gh-pages` branch, which holds a copy of
   `scripts/install.sh` as `install.sh`. It is not updated automatically. When
   `scripts/install.sh` changed since the last release (and for the first r1
   release, whose layout the old script cannot install), copy it from the tag:

       git fetch origin
       git switch gh-pages
       git show v1.0.0:scripts/install.sh > install.sh
       git add install.sh
       git commit -m "chore: update install.sh to v1.0.0"
       git push origin gh-pages
       git switch main

   Then check what is served:

       curl -fsSL https://bgrewell.github.io/locker/install.sh | diff - <(git show v1.0.0:scripts/install.sh)

3. **Test an install** on a clean machine or container of the oldest supported
   distribution (for example Debian 10 or AlmaLinux 8) with the quick install,
   keeping a root shell open, and confirm that a new SSH login still works.

## Repository visibility

The repository is private until the r1 release and becomes public with it.
While it is private:

- anonymous `curl` requests for release assets and for the
  `releases/latest` redirect fail, so the quick install (`install.sh` without
  `--version`, or with it) cannot download anything; install with
  `install.sh --from-dir` from a `make dist` tree or a manually downloaded
  archive instead;
- the GitHub Pages site may not be published, depending on the account's plan.

After r1 is published, make the repository public, then repeat the checks in
[After the release](#after-the-release) anonymously (without `gh` credentials)
to confirm that the quick install works for everyone.
