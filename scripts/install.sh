#!/usr/bin/env bash
#
# install.sh installs locker: the locker CLI, the lockerd daemon and the
# pam_locker.so PAM module.
#
# Quick install of the latest release (run as root):
#
#   curl -fsSL https://bgrewell.github.io/locker/install.sh | sudo bash
#
# Install a specific release:
#
#   curl -fsSL https://bgrewell.github.io/locker/install.sh | sudo bash -s -- --version v1.0.0
#
# Install locally built artifacts (see `make dist`):
#
#   sudo ./scripts/install.sh --from-dir build/dist
#
# Every release download is verified against the release's checksums.txt
# before anything is installed. PAM is edited last, only after the module is
# installed and verified and lockerd is running, and the edit is rolled back
# if it cannot be verified.
#
# Run with --help for all options.

set -euo pipefail

readonly REPO="bgrewell/locker"
readonly SERVICE="lockerd.service"
readonly GROUP="locker"
readonly MODULE="pam_locker.so"

# Paths relative to the install root (empty for the real system).
readonly OPT_DIR="/opt/locker"
readonly BIN_DIR="${OPT_DIR}/bin"
readonly LINK_DIR="/usr/local/bin"
readonly CONFIG_DIR="/etc/locker"
readonly STATE_DIR="/var/lib/locker"
readonly UNIT_DIR="/etc/systemd/system"
readonly PAM_CONF_DIR="/etc/pam.d"
readonly PAM_SERVICE="sshd"

# The PAM lines this installer manages. The account line enforces the lock
# and must be "required" so the module fails closed; the session line only
# shows a warning to users who may log in while the system is locked.
readonly ACCOUNT_LINE="account    required     ${MODULE}"
readonly SESSION_LINE="session    optional     ${MODULE}"

# Options (set by parse_args).
ROOT=""
VERSION=""
FROM_DIR=""
BASE_URL="${LOCKER_RELEASE_BASE_URL:-}"
PAM_DIR_OVERRIDE=""
RUN_HOST_COMMANDS=""
CONFIGURE_PAM=1

# Runtime state.
WORK_DIR=""
PAM_FILE=""
PAM_BACKUP=""
PAM_EDITING=0

info() { printf '[locker] %s\n' "$*"; }
warn() { printf '[locker] WARNING: %s\n' "$*" >&2; }
die() {
    printf '[locker] ERROR: %s\n' "$*" >&2
    exit 1
}

usage() {
    cat <<'EOF'
Usage: install.sh [options]

Installs locker (CLI, lockerd daemon and pam_locker.so PAM module) and adds
pam_locker to the sshd PAM stack. Must be run as root unless --root is given.

Source (default: download the latest GitHub release):
  --version vX.Y.Z     Install this release instead of the latest one
  --from-dir DIR       Install locally built artifacts from DIR instead of
                       downloading (layout as produced by `make dist`)
  --base-url URL       Download the release from URL instead of GitHub; URL
                       must contain the archive and checksums.txt (any URL
                       curl supports, including file://). Requires --version.
                       Also read from LOCKER_RELEASE_BASE_URL.

Target:
  --root DIR           Install under DIR instead of / (DESTDIR-style, for
                       packaging and testing). Does not require root. Host
                       commands (systemctl, groupadd) are skipped unless
                       --run-host-commands is also given.
  --run-host-commands  With --root, still run systemctl and group commands
                       (intended for tests that stub them on PATH)
  --pam-dir DIR        PAM module directory (default: the directory that
                       holds pam_unix.so)
  --skip-pam           Install everything but do not edit /etc/pam.d/sshd

  -h, --help           Show this help
EOF
}

parse_args() {
    while [ "$#" -gt 0 ]; do
        case "$1" in
            --version)
                [ "$#" -ge 2 ] || die "--version needs a value"
                VERSION="$2"
                shift 2
                ;;
            --version=*) VERSION="${1#*=}"; shift ;;
            --from-dir)
                [ "$#" -ge 2 ] || die "--from-dir needs a value"
                FROM_DIR="$2"
                shift 2
                ;;
            --from-dir=*) FROM_DIR="${1#*=}"; shift ;;
            --base-url)
                [ "$#" -ge 2 ] || die "--base-url needs a value"
                BASE_URL="$2"
                shift 2
                ;;
            --base-url=*) BASE_URL="${1#*=}"; shift ;;
            --root)
                [ "$#" -ge 2 ] || die "--root needs a value"
                ROOT="$2"
                shift 2
                ;;
            --root=*) ROOT="${1#*=}"; shift ;;
            --pam-dir)
                [ "$#" -ge 2 ] || die "--pam-dir needs a value"
                PAM_DIR_OVERRIDE="$2"
                shift 2
                ;;
            --pam-dir=*) PAM_DIR_OVERRIDE="${1#*=}"; shift ;;
            --run-host-commands) RUN_HOST_COMMANDS=1; shift ;;
            --skip-pam) CONFIGURE_PAM=0; shift ;;
            -h | --help)
                usage
                exit 0
                ;;
            *) die "unknown option: $1 (see --help)" ;;
        esac
    done

    if [ -n "$VERSION" ]; then
        case "$VERSION" in
            v[0-9]*) ;;
            [0-9]*) VERSION="v${VERSION}" ;;
            *) die "invalid --version '${VERSION}', expected vX.Y.Z" ;;
        esac
    fi
    if [ -n "$FROM_DIR" ] && { [ -n "$VERSION" ] || [ -n "$BASE_URL" ]; }; then
        die "--from-dir cannot be combined with --version or --base-url"
    fi
    if [ -n "$BASE_URL" ] && [ -z "$VERSION" ]; then
        die "--base-url requires --version"
    fi
    if [ -n "$ROOT" ]; then
        [ -d "$ROOT" ] || die "--root directory '${ROOT}' does not exist"
        ROOT="$(cd "$ROOT" && pwd)"
        [ "$ROOT" != "/" ] || ROOT=""
    fi
    if [ -n "$RUN_HOST_COMMANDS" ] && [ -z "$ROOT" ]; then
        die "--run-host-commands only applies with --root"
    fi
}

# host_commands_enabled reports whether systemctl and group commands run.
host_commands_enabled() {
    [ -z "$ROOT" ] || [ -n "$RUN_HOST_COMMANDS" ]
}

is_root() {
    [ "$(id -u)" -eq 0 ]
}

require_cmd() {
    local c
    for c in "$@"; do
        command -v "$c" >/dev/null 2>&1 || die "required command not found: ${c}"
    done
}

# set_owner_root sets root ownership when running as root. Unprivileged runs
# under --root keep the invoking user as owner.
set_owner_root() {
    if is_root; then
        chown root:root "$@"
    fi
}

# make_dir creates a root-owned directory with the given mode.
make_dir() {
    local mode="$1" dir="$2"
    if [ -L "$dir" ]; then
        die "${dir} is a symlink; refusing to use it"
    fi
    mkdir -p "$dir"
    chmod "$mode" "$dir"
    set_owner_root "$dir"
}

# put_file installs src at dst with mode, atomically, so that running
# binaries and loaded modules are replaced rather than overwritten in place.
put_file() {
    local mode="$1" src="$2" dst="$3"
    local tmp="${dst}.locker-new.$$"
    cp "$src" "$tmp"
    chmod "$mode" "$tmp"
    set_owner_root "$tmp"
    mv -f "$tmp" "$dst"
}

cleanup() {
    local status=$?
    if [ "$PAM_EDITING" -eq 1 ] && [ -n "$PAM_BACKUP" ] && [ -f "$PAM_BACKUP" ]; then
        warn "restoring ${PAM_FILE} from ${PAM_BACKUP}"
        if cp -p "$PAM_BACKUP" "$PAM_FILE"; then
            warn "${PAM_FILE} restored; PAM is unchanged"
        else
            warn "could not restore ${PAM_FILE}; restore it from ${PAM_BACKUP} by hand NOW"
        fi
        rm -f "${PAM_FILE}.locker-new."*
    fi
    if [ -n "$WORK_DIR" ] && [ -d "$WORK_DIR" ]; then
        rm -rf "$WORK_DIR"
    fi
    if [ "$status" -ne 0 ]; then
        printf '[locker] Installation failed (exit %s).\n' "$status" >&2
    fi
    exit "$status"
}

# detect_arch prints the goreleaser architecture name for this machine.
detect_arch() {
    local m
    m="$(uname -m)"
    case "$m" in
        x86_64 | amd64) echo amd64 ;;
        *) die "no release is published for architecture '${m}' (only amd64); build from source and use --from-dir" ;;
    esac
}

# resolve_latest prints the tag of the latest GitHub release.
resolve_latest() {
    local url tag
    url="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/${REPO}/releases/latest")" ||
        die "could not determine the latest release; pass --version vX.Y.Z"
    tag="${url##*/}"
    case "$tag" in
        v[0-9]*) echo "$tag" ;;
        *) die "could not determine the latest release (got '${url}'); pass --version vX.Y.Z" ;;
    esac
}

# fetch_release downloads, verifies and extracts the release archive into
# the work directory and prints the extracted directory.
fetch_release() {
    local arch archive base expected actual dl="${WORK_DIR}/download" out="${WORK_DIR}/release"
    require_cmd curl tar sha256sum
    arch="$(detect_arch)"
    if [ -z "$VERSION" ]; then
        VERSION="$(resolve_latest)"
    fi
    archive="locker_${VERSION#v}_linux_${arch}.tar.gz"
    base="${BASE_URL:-https://github.com/${REPO}/releases/download/${VERSION}}"
    base="${base%/}"

    mkdir -p "$dl" "$out"
    info "Downloading locker ${VERSION} (${archive})" >&2
    curl -fsSL --proto '=https,file' -o "${dl}/checksums.txt" "${base}/checksums.txt" ||
        die "could not download ${base}/checksums.txt"
    curl -fsSL --proto '=https,file' -o "${dl}/${archive}" "${base}/${archive}" ||
        die "could not download ${base}/${archive}"

    expected="$(awk -v f="$archive" '$2 == f || $2 == "*" f { print $1; exit }' "${dl}/checksums.txt")"
    [ -n "$expected" ] || die "checksums.txt has no entry for ${archive}; aborting"
    actual="$(sha256sum "${dl}/${archive}" | awk '{ print $1 }')"
    if [ "$expected" != "$actual" ]; then
        die "SHA256 mismatch for ${archive} (expected ${expected}, got ${actual}); nothing was installed"
    fi
    info "SHA256 verified: ${actual}" >&2

    tar -xzf "${dl}/${archive}" -C "$out" --no-same-owner
    echo "$out"
}

# check_artifacts verifies that dir has every file the installer needs.
check_artifacts() {
    local dir="$1" f
    for f in locker lockerd "$MODULE" service/lockerd.service config/config.yaml; do
        [ -f "${dir}/${f}" ] || die "artifact missing: ${dir}/${f}"
    done
}

# verify_module checks that path is an ELF shared object that exports the
# PAM entry points pam_locker relies on.
verify_module() {
    local path="$1" magic etype data syms sym
    [ -f "$path" ] || die "PAM module not found: ${path}"
    magic="$(od -An -t x1 -N 4 "$path" | tr -d ' \n')"
    [ "$magic" = "7f454c46" ] || die "${path} is not an ELF file"
    data="$(od -An -t x1 -j 5 -N 1 "$path" | tr -d ' \n')"
    etype="$(od -An -t x1 -j 16 -N 2 "$path" | tr -d ' \n')"
    case "${data}:${etype}" in
        01:0300 | 02:0003) ;;
        *) die "${path} is not an ELF shared object" ;;
    esac

    if command -v nm >/dev/null 2>&1; then
        syms="$(nm -D --defined-only "$path" 2>/dev/null | awk '{ print $NF }')" ||
            die "nm could not read ${path}"
    elif command -v objdump >/dev/null 2>&1; then
        syms="$(objdump -T "$path" 2>/dev/null | awk '$4 != "*UND*" { print $NF }')" ||
            die "objdump could not read ${path}"
    else
        warn "neither nm nor objdump is installed; skipping the symbol check of ${path}"
        return 0
    fi
    for sym in pam_sm_acct_mgmt pam_sm_open_session; do
        printf '%s\n' "$syms" | grep -qx "$sym" || die "${path} does not export ${sym}"
    done
}

# detect_pam_dir prints the PAM module directory: the one holding pam_unix.so,
# preferring this machine's multiarch directory.
detect_pam_dir() {
    local m triplet d
    if [ -n "$PAM_DIR_OVERRIDE" ]; then
        echo "${ROOT}${PAM_DIR_OVERRIDE}"
        return 0
    fi
    m="$(uname -m)"
    case "$m" in
        x86_64 | amd64) triplet="x86_64-linux-gnu" ;;
        aarch64 | arm64) triplet="aarch64-linux-gnu" ;;
        armv7l | armhf) triplet="arm-linux-gnueabihf" ;;
        *) triplet="${m}-linux-gnu" ;;
    esac
    for d in \
        "${ROOT}/usr/lib/${triplet}/security" \
        "${ROOT}/lib/${triplet}/security" \
        "${ROOT}/usr/lib64/security" \
        "${ROOT}/lib64/security" \
        "${ROOT}/usr/lib/security" \
        "${ROOT}/lib/security"; do
        if [ -f "${d}/pam_unix.so" ]; then
            echo "$d"
            return 0
        fi
    done
    for d in "${ROOT}"/usr/lib/*/security "${ROOT}"/lib/*/security; do
        if [ -f "${d}/pam_unix.so" ]; then
            echo "$d"
            return 0
        fi
    done
    return 1
}

install_binaries() {
    local src="$1" name wrapper
    info "Installing binaries to ${BIN_DIR}"
    make_dir 0755 "${ROOT}${OPT_DIR}"
    make_dir 0755 "${ROOT}${BIN_DIR}"
    put_file 0755 "${src}/locker" "${ROOT}${BIN_DIR}/locker"
    put_file 0755 "${src}/lockerd" "${ROOT}${BIN_DIR}/lockerd"
    if [ -f "${src}/scripts/uninstall.sh" ]; then
        put_file 0755 "${src}/scripts/uninstall.sh" "${ROOT}${OPT_DIR}/uninstall.sh"
    fi

    mkdir -p "${ROOT}${LINK_DIR}"
    ln -sfn "${BIN_DIR}/locker" "${ROOT}${LINK_DIR}/locker"
    for name in lock unlock; do
        wrapper="${WORK_DIR}/${name}"
        printf '#!/bin/sh\nexec %s/locker %s "$@"\n' "$BIN_DIR" "$name" >"$wrapper"
        put_file 0755 "$wrapper" "${ROOT}${LINK_DIR}/${name}"
    done
}

install_module() {
    local src="$1" pam_dir="$2"
    info "Installing PAM module to ${pam_dir#"$ROOT"}/${MODULE}"
    put_file 0644 "${src}/${MODULE}" "${pam_dir}/${MODULE}"
    verify_module "${pam_dir}/${MODULE}"
    info "PAM module verified"
}

install_config() {
    local src="$1" cfg="${ROOT}${CONFIG_DIR}/config.yaml"
    make_dir 0755 "${ROOT}${CONFIG_DIR}"
    if [ -e "$cfg" ]; then
        put_file 0644 "${src}/config/config.yaml" "${cfg}.new"
        info "Kept existing ${CONFIG_DIR}/config.yaml; the new default is in ${CONFIG_DIR}/config.yaml.new"
    else
        put_file 0644 "${src}/config/config.yaml" "$cfg"
        info "Installed ${CONFIG_DIR}/config.yaml"
    fi
}

install_state_dir() {
    info "Preparing ${STATE_DIR}"
    make_dir 0755 "${ROOT}${STATE_DIR}"
}

ensure_group() {
    if ! host_commands_enabled; then
        info "Skipping creation of the '${GROUP}' group (--root without --run-host-commands)"
        return 0
    fi
    if getent group "$GROUP" >/dev/null 2>&1; then
        info "Group '${GROUP}' already exists"
    else
        info "Creating system group '${GROUP}'"
        groupadd --system "$GROUP" || die "could not create group '${GROUP}'"
    fi
}

install_service() {
    local src="$1" i
    info "Installing ${UNIT_DIR}/${SERVICE}"
    make_dir 0755 "${ROOT}${UNIT_DIR}"
    put_file 0644 "${src}/service/lockerd.service" "${ROOT}${UNIT_DIR}/${SERVICE}"
    if ! host_commands_enabled; then
        info "Skipping systemctl (--root without --run-host-commands)"
        return 0
    fi
    require_cmd systemctl
    systemctl daemon-reload || die "systemctl daemon-reload failed"
    systemctl enable "$SERVICE" || die "could not enable ${SERVICE}"
    systemctl restart "$SERVICE" || die "could not start ${SERVICE}; see: journalctl -u ${SERVICE}"
    for i in 1 2 3 4 5; do
        if systemctl is-active --quiet "$SERVICE"; then
            info "${SERVICE} is active"
            return 0
        fi
        [ "$i" -eq 5 ] || sleep 1
    done
    die "${SERVICE} is not active; see: journalctl -u ${SERVICE}"
}

# pam_rewrite writes to stdout a copy of the PAM file on stdin with the
# managed pam_locker lines in place. Existing managed lines (including any
# module arguments) are kept; other pam_locker lines from older installers are
# dropped. The account line goes first in the account stack so that no
# earlier "sufficient" rule can skip it; the session line goes right after the
# standard session setup (@include common-session) or, failing that, after
# the last session rule.
pam_rewrite() {
    awk -v acct="$ACCOUNT_LINE" -v sess="$SESSION_LINE" '
        function is_locker(l) { return l !~ /^[[:space:]]*#/ && l ~ /(^|[[:space:]\/])pam_locker\.so([[:space:]]|$)/ }
        function is_acct(l)   { return l ~ /^[[:space:]]*account[[:space:]]+required[[:space:]]+pam_locker\.so([[:space:]]|$)/ }
        function is_sess(l)   { return l ~ /^[[:space:]]*session[[:space:]]+optional[[:space:]]+pam_locker\.so([[:space:]]|$)/ }
        { lines[NR] = $0 }
        END {
            for (i = 1; i <= NR; i++) {
                l = lines[i]
                if (is_acct(l)) { have_acct = 1; continue }
                if (is_sess(l)) { have_sess = 1; continue }
                if (is_locker(l)) continue
                if (!acct_at && (l ~ /^[[:space:]]*-?account[[:space:]]/ || l ~ /^@include[[:space:]]+common-account/)) acct_at = i
                if (l ~ /^@include[[:space:]]+common-session([[:space:]]|$)/) sess_inc = i
                if (l ~ /^[[:space:]]*-?session[[:space:]]/ || l ~ /^@include[[:space:]]+common-session/) sess_last = i
            }
            sess_at = sess_inc ? sess_inc : sess_last
            for (i = 1; i <= NR; i++) {
                l = lines[i]
                if (is_acct(l)) { if (!acct_done) { print l; acct_done = 1 } continue }
                if (is_sess(l)) { if (!sess_done) { print l; sess_done = 1 } continue }
                if (is_locker(l)) continue
                if (i == acct_at && !have_acct) { print acct; acct_done = 1 }
                print l
                if (i == sess_at && !have_sess) { print sess; sess_done = 1 }
            }
            if (!acct_done) exit 3
            if (!sess_done) print sess
        }
    '
}

# backup_path prints an unused timestamped backup name for file.
backup_path() {
    local base n=1
    base="${1}.locker-backup.$(date +%Y%m%d%H%M%S)"
    if [ ! -e "$base" ]; then
        echo "$base"
        return 0
    fi
    while [ -e "${base}.${n}" ]; do
        n=$((n + 1))
    done
    echo "${base}.${n}"
}

# count_lines prints how many lines of file match the extended regex.
count_lines() {
    grep -cE "$1" "$2" || true
}

configure_pam() {
    local new n_acct n_sess
    PAM_FILE="${ROOT}${PAM_CONF_DIR}/${PAM_SERVICE}"
    [ -f "$PAM_FILE" ] || die "${PAM_CONF_DIR}/${PAM_SERVICE} not found; is openssh-server installed?"

    PAM_BACKUP="$(backup_path "$PAM_FILE")"
    cp -p "$PAM_FILE" "$PAM_BACKUP"
    info "Backed up ${PAM_CONF_DIR}/${PAM_SERVICE} to ${PAM_BACKUP#"$ROOT"}"

    PAM_EDITING=1
    new="${PAM_FILE}.locker-new.$$"
    cp -p "$PAM_FILE" "$new"
    if ! pam_rewrite <"$PAM_FILE" >"$new"; then
        rm -f "$new"
        die "could not find an account stack in ${PAM_CONF_DIR}/${PAM_SERVICE}; not editing it"
    fi

    n_acct="$(count_lines '^[[:space:]]*account[[:space:]]+required[[:space:]]+pam_locker\.so([[:space:]]|$)' "$new")"
    n_sess="$(count_lines '^[[:space:]]*session[[:space:]]+optional[[:space:]]+pam_locker\.so([[:space:]]|$)' "$new")"
    if [ "$n_acct" -ne 1 ] || [ "$n_sess" -ne 1 ]; then
        rm -f "$new"
        die "PAM edit verification failed (account lines: ${n_acct}, session lines: ${n_sess})"
    fi

    if cmp -s "$new" "$PAM_FILE"; then
        rm -f "$new" "$PAM_BACKUP"
        PAM_EDITING=0
        info "${PAM_CONF_DIR}/${PAM_SERVICE} already configured; no changes made"
        return 0
    fi
    mv -f "$new" "$PAM_FILE"

    n_acct="$(count_lines '^[[:space:]]*account[[:space:]]+required[[:space:]]+pam_locker\.so([[:space:]]|$)' "$PAM_FILE")"
    n_sess="$(count_lines '^[[:space:]]*session[[:space:]]+optional[[:space:]]+pam_locker\.so([[:space:]]|$)' "$PAM_FILE")"
    if [ "$n_acct" -ne 1 ] || [ "$n_sess" -ne 1 ]; then
        die "PAM edit verification failed after writing ${PAM_CONF_DIR}/${PAM_SERVICE}"
    fi
    PAM_EDITING=0
    info "Configured ${PAM_CONF_DIR}/${PAM_SERVICE}:"
    info "  ${ACCOUNT_LINE}"
    info "  ${SESSION_LINE}"
}

print_summary() {
    cat <<EOF

[locker] Installation complete.

  locker status              Show whether the system is locked
  locker lock [flags]        Lock the system (shortcut: lock)
  locker unlock              Release your lock (shortcut: unlock)
  systemctl status lockerd   Check the daemon

Only root and members of the '${GROUP}' group may lock the system. Add users with:

  usermod -aG ${GROUP} <user>      (they must log in again to pick it up)

Only sshd logins are restricted (${PAM_CONF_DIR}/${PAM_SERVICE}). To restrict other
services, add these lines to their file in ${PAM_CONF_DIR}:

  ${ACCOUNT_LINE}
  ${SESSION_LINE}

Uninstall with: ${OPT_DIR}/uninstall.sh  (add --purge to remove config and state)
EOF
    if [ "$CONFIGURE_PAM" -eq 1 ]; then
        cat <<'EOF'

#############################################################################
#  IMPORTANT: keep this root shell open. From another terminal, open a NEW  #
#  SSH login and confirm that it works before you close this session.       #
#  If logins fail, remove the pam_locker lines from /etc/pam.d/sshd (or     #
#  run /opt/locker/uninstall.sh) from this shell.                           #
#############################################################################
EOF
    fi
}

main() {
    local src pam_dir
    parse_args "$@"

    if [ -z "$ROOT" ] && ! is_root; then
        die "must be run as root (for example: curl -fsSL ... | sudo bash), or with --root DIR"
    fi
    require_cmd awk cp chmod cmp grep mkdir mv od rm tr uname

    umask 022
    trap cleanup EXIT
    WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/locker-install.XXXXXX")"

    if [ -n "$FROM_DIR" ]; then
        [ -d "$FROM_DIR" ] || die "--from-dir '${FROM_DIR}' is not a directory"
        src="$(cd "$FROM_DIR" && pwd)"
        info "Installing from ${src}"
    else
        src="$(fetch_release)"
    fi

    # Check everything before changing anything on the system.
    check_artifacts "$src"
    verify_module "${src}/${MODULE}"
    pam_dir="$(detect_pam_dir)" ||
        die "could not find the PAM module directory (no pam_unix.so found); pass --pam-dir"
    [ -d "$pam_dir" ] || die "PAM module directory ${pam_dir} does not exist"

    install_binaries "$src"
    install_module "$src" "$pam_dir"
    install_config "$src"
    install_state_dir
    ensure_group
    install_service "$src"

    if [ "$CONFIGURE_PAM" -eq 1 ]; then
        configure_pam
    else
        info "Skipping PAM configuration (--skip-pam); locker does not restrict logins until pam_locker is added to a PAM stack"
    fi
    print_summary
}

main "$@"
