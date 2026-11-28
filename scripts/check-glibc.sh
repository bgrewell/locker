#!/usr/bin/env bash
#
# check-glibc.sh fails if a shared object or executable needs a newer glibc
# than the supported floor, so that a release cannot ship a PAM module that
# older systems cannot load (which would make sshd refuse every login).
#
# Usage: check-glibc.sh FILE [MAX_VERSION]
#
# MAX_VERSION defaults to $LOCKER_MAX_GLIBC, or 2.28 (RHEL 8, Debian 10).

set -euo pipefail

die() {
    printf 'check-glibc: %s\n' "$*" >&2
    exit 1
}

main() {
    local file="${1:-}" max="${2:-${LOCKER_MAX_GLIBC:-2.28}}" syms needed
    [ -n "$file" ] || die "usage: check-glibc.sh FILE [MAX_VERSION]"
    [ -f "$file" ] || die "${file} not found"
    command -v objdump >/dev/null 2>&1 || die "objdump is required (install binutils)"

    syms="$(objdump -T "$file")" || die "objdump could not read ${file}"
    needed="$(printf '%s\n' "$syms" | grep -o 'GLIBC_[0-9][0-9.]*' | sed 's/^GLIBC_//' | sort -u -V | tail -n 1)" || true
    if [ -z "$needed" ]; then
        echo "check-glibc: ${file} does not reference versioned glibc symbols"
        return 0
    fi
    if [ "$(printf '%s\n%s\n' "$needed" "$max" | sort -V | tail -n 1)" != "$max" ]; then
        printf '%s\n' "$syms" | grep -F "GLIBC_${needed}" | sed 's/^/  /' >&2 || true
        die "${file} needs GLIBC_${needed}, newer than the supported floor GLIBC_${max}; build it on an older system"
    fi
    echo "check-glibc: ${file} needs at most GLIBC_${needed} (floor ${max})"
}

main "$@"
