#!/usr/bin/env bash
#
# uninstall.sh removes locker. It first removes every pam_locker line from the
# files in /etc/pam.d (keeping a timestamped backup of each file it changes),
# then stops and disables lockerd and removes the unit, binaries, command
# shortcuts and the PAM module.
#
# /etc/locker and /var/lib/locker are kept unless --purge is given, and the
# 'locker' group is kept unless --remove-group is given. Running it again is
# safe.
#
# Run with --help for all options.

set -euo pipefail

readonly SERVICE="lockerd.service"
readonly GROUP="locker"
readonly MODULE="pam_locker.so"

readonly OPT_DIR="/opt/locker"
readonly BIN_DIR="${OPT_DIR}/bin"
readonly LINK_DIR="/usr/local/bin"
readonly CONFIG_DIR="/etc/locker"
readonly STATE_DIR="/var/lib/locker"
readonly UNIT_DIR="/etc/systemd/system"
readonly PAM_CONF_DIR="/etc/pam.d"

ROOT=""
PURGE=0
REMOVE_GROUP=0
RUN_HOST_COMMANDS=""

info() { printf '[locker] %s\n' "$*"; }
warn() { printf '[locker] WARNING: %s\n' "$*" >&2; }
die() {
    printf '[locker] ERROR: %s\n' "$*" >&2
    exit 1
}

usage() {
    cat <<'EOF'
Usage: uninstall.sh [options]

Removes locker. Must be run as root unless --root is given.

  --purge              Also remove /etc/locker and /var/lib/locker
  --remove-group       Also delete the 'locker' group
  --root DIR           Uninstall from DIR instead of / (DESTDIR-style, for
                       testing). Host commands (systemctl, groupdel) are
                       skipped unless --run-host-commands is also given.
  --run-host-commands  With --root, still run systemctl and group commands
  -h, --help           Show this help
EOF
}

parse_args() {
    while [ "$#" -gt 0 ]; do
        case "$1" in
            --purge) PURGE=1; shift ;;
            --remove-group) REMOVE_GROUP=1; shift ;;
            --root)
                [ "$#" -ge 2 ] || die "--root needs a value"
                ROOT="$2"
                shift 2
                ;;
            --root=*) ROOT="${1#*=}"; shift ;;
            --run-host-commands) RUN_HOST_COMMANDS=1; shift ;;
            -h | --help)
                usage
                exit 0
                ;;
            *) die "unknown option: $1 (see --help)" ;;
        esac
    done
    if [ -n "$ROOT" ]; then
        [ -d "$ROOT" ] || die "--root directory '${ROOT}' does not exist"
        ROOT="$(cd "$ROOT" && pwd)"
        [ "$ROOT" != "/" ] || ROOT=""
    fi
    if [ -n "$RUN_HOST_COMMANDS" ] && [ -z "$ROOT" ]; then
        die "--run-host-commands only applies with --root"
    fi
}

host_commands_enabled() {
    [ -z "$ROOT" ] || [ -n "$RUN_HOST_COMMANDS" ]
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

# LOCKER_AWK matches an active (non-comment) PAM line that loads pam_locker.so,
# by bare name or by path. has_locker and strip_pam use the same expression so
# that detection and removal always agree.
# shellcheck disable=SC2016 # An awk program; $0 is awk's, not the shell's.
readonly LOCKER_AWK='$0 !~ /^[[:space:]]*#/ && $0 ~ /(^|[[:space:]\/])pam_locker\.so([[:space:]]|$)/'

# has_locker reports whether file has an active pam_locker line.
has_locker() {
    awk "${LOCKER_AWK} { found = 1; exit } END { exit !found }" "$1"
}

# flush writes path to disk before it is renamed into place. It is best
# effort (older coreutils ignore the argument and sync everything), so a
# failure is not fatal.
flush() {
    sync -- "$1" 2>/dev/null || sync || true
}

# resolve_link follows symlinks inside the install root and prints the final
# path. Absolute link targets are taken relative to the root.
resolve_link() {
    local path="$1" target n=0
    while [ -L "$path" ]; do
        n=$((n + 1))
        [ "$n" -le 20 ] || die "too many levels of symlinks at ${1#"$ROOT"}"
        target="$(readlink "$path")"
        case "$target" in
            /*) path="${ROOT}${target}" ;;
            *) path="$(dirname "$path")/${target}" ;;
        esac
    done
    printf '%s' "$path"
}

# strip_pam removes every active pam_locker line from one PAM file, following
# a symlink to the file it points to rather than replacing the link. The file
# is backed up first and is left unchanged if the result cannot be verified.
strip_pam() {
    local name="$1" file backup new
    file="$(resolve_link "$name")"
    [ -f "$file" ] || return 0
    has_locker "$file" || return 0
    if [ "$file" != "$name" ]; then
        info "${name#"$ROOT"} is a symlink to ${file#"$ROOT"}; editing the target"
    fi

    backup="$(backup_path "$file")"
    new="${file}.locker-new.$$"
    cp -p "$file" "$backup"
    cp -p "$file" "$new"
    awk "!(${LOCKER_AWK})" "$file" >"$new"
    if has_locker "$new"; then
        rm -f "$new"
        die "could not remove the pam_locker lines from ${file#"$ROOT"}; it is unchanged"
    fi
    flush "$new"
    if ! mv -f "$new" "$file"; then
        cp -p "$backup" "$file" || true
        rm -f "$new"
        die "could not update ${file#"$ROOT"}; restored it from ${backup#"$ROOT"}"
    fi
    info "Removed pam_locker from ${file#"$ROOT"} (backup: ${backup#"$ROOT"})"
}

remove_pam_lines() {
    local f
    [ -d "${ROOT}${PAM_CONF_DIR}" ] || return 0
    for f in "${ROOT}${PAM_CONF_DIR}"/*; do
        if [ ! -f "$f" ] && [ ! -L "$f" ]; then continue; fi
        case "$f" in
            *.locker-backup.* | *.locker-new.* | *.bak | *~) continue ;;
        esac
        strip_pam "$f"
    done
}

# find_other_references prints the files outside /etc/pam.d that still load
# pam_locker. uninstall.sh does not edit vendor PAM directories, so while any
# remain the module is kept: removing it would make those services refuse
# logins.
find_other_references() {
    local f
    for f in "${ROOT}"/usr/lib/pam.d/* "${ROOT}"/lib/pam.d/* "${ROOT}"/usr/share/pam.d/* \
        "${ROOT}"/usr/local/etc/pam.d/* "${ROOT}/etc/pam.conf"; do
        if [ -f "$f" ] && has_locker "$f"; then
            printf '%s\n' "${f#"$ROOT"}"
        fi
    done
}

stop_service() {
    local unit="${ROOT}${UNIT_DIR}/${SERVICE}"
    if host_commands_enabled && command -v systemctl >/dev/null 2>&1; then
        if [ -f "$unit" ]; then
            info "Stopping and disabling ${SERVICE}"
            systemctl stop "$SERVICE" || warn "could not stop ${SERVICE}"
            systemctl disable "$SERVICE" || warn "could not disable ${SERVICE}"
        fi
    elif ! host_commands_enabled; then
        info "Skipping systemctl (--root without --run-host-commands)"
    fi
    if [ -f "$unit" ]; then
        rm -f "$unit"
        info "Removed ${UNIT_DIR}/${SERVICE}"
        if host_commands_enabled && command -v systemctl >/dev/null 2>&1; then
            systemctl daemon-reload || warn "systemctl daemon-reload failed"
        fi
    fi
}

# remove_tree deletes the directory tree at path. ROOT is empty when
# uninstalling from the real system, so the empty-value guard belongs on the
# joined path, never on ROOT itself.
remove_tree() {
    local path="$1"
    rm -rf -- "${path:?}"
}

# is_our_wrapper reports whether path is a shortcut created by install.sh.
is_our_wrapper() {
    [ -f "$1" ] && [ ! -L "$1" ] && grep -q "exec ${BIN_DIR}/locker " "$1"
}

remove_files() {
    local name link d refs
    link="${ROOT}${LINK_DIR}/locker"
    if [ -L "$link" ] && [ "$(readlink "$link")" = "${BIN_DIR}/locker" ]; then
        rm -f "$link"
        info "Removed ${LINK_DIR}/locker"
    fi
    for name in lock unlock; do
        if is_our_wrapper "${ROOT}${LINK_DIR}/${name}"; then
            rm -f "${ROOT}${LINK_DIR}/${name}"
            info "Removed ${LINK_DIR}/${name}"
        fi
    done
    if [ -d "${ROOT}${OPT_DIR}" ]; then
        remove_tree "${ROOT}${OPT_DIR}"
        info "Removed ${OPT_DIR}"
    fi
    refs="$(find_other_references)"
    if [ -n "$refs" ]; then
        warn "these PAM files outside ${PAM_CONF_DIR} still load ${MODULE}:"
        printf '%s\n' "$refs" | sed 's/^/  /' >&2
        warn "keeping ${MODULE} so that those services keep working; remove the pam_locker lines from them, then delete ${MODULE} by hand"
        return 0
    fi
    for d in "${ROOT}"/usr/lib/*/security "${ROOT}"/lib/*/security \
        "${ROOT}/usr/lib64/security" "${ROOT}/lib64/security" \
        "${ROOT}/usr/lib/security" "${ROOT}/lib/security"; do
        if [ -e "${d}/${MODULE}" ] || [ -L "${d}/${MODULE}" ]; then
            rm -f "${d:?}/${MODULE}"
            info "Removed ${d#"$ROOT"}/${MODULE}"
        fi
    done
}

purge() {
    if [ "$PURGE" -ne 1 ]; then
        info "Kept ${CONFIG_DIR} and ${STATE_DIR} (use --purge to remove them)"
        return 0
    fi
    remove_tree "${ROOT}${CONFIG_DIR}"
    remove_tree "${ROOT}${STATE_DIR}"
    info "Removed ${CONFIG_DIR} and ${STATE_DIR}"
}

remove_group() {
    if [ "$REMOVE_GROUP" -ne 1 ]; then
        info "Kept the '${GROUP}' group (use --remove-group to delete it)"
        return 0
    fi
    if ! host_commands_enabled; then
        info "Skipping group removal (--root without --run-host-commands)"
        return 0
    fi
    if getent group "$GROUP" >/dev/null 2>&1; then
        groupdel "$GROUP" || die "could not delete group '${GROUP}'"
        info "Deleted group '${GROUP}'"
    fi
}

main() {
    parse_args "$@"
    if [ -z "$ROOT" ] && [ "$(id -u)" -ne 0 ]; then
        die "must be run as root, or with --root DIR"
    fi
    umask 022

    # PAM first: once the lines are gone, removing the module cannot affect
    # logins.
    remove_pam_lines
    stop_service
    remove_files
    purge
    remove_group
    info "locker has been uninstalled."
}

main "$@"
