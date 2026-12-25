#!/bin/bash
# Run the macOS installer's do_install and service commands against a stub
# launchctl, and check what a failed or interrupted update leaves behind.
# Everything stays in a temp directory. It needs no network and no Mac.
set -u

here="$(cd "$(dirname "$0")" && pwd)"
installer="$here/Provider_Install_Mac.sh"

fails=0
pass() { printf 'ok   %s\n' "$1"; }
fail() { printf 'FAIL %s\n' "$1"; fails=$((fails + 1)); }
assert_eq() {
    if [ "$1" = "$2" ]; then pass "$3"; else
        fail "$3"
        printf '     expected: %s\n     actual:   %s\n     output:   %s\n' "$1" "$2" "$out"
    fi
}
assert_has() {
    case "$out" in *"$1"*) pass "$2" ;; *) fail "$2"; printf '     output: %s\n' "$out" ;; esac
}
assert_hasnt() {
    case "$out" in *"$1"*) fail "$2"; printf '     output: %s\n' "$out" ;; *) pass "$2" ;; esac
}

tmpd="$(mktemp -d "${TMPDIR:-/tmp}/provider-update-mac.XXXXXX")" || exit 1
trap 'rm -rf "$tmpd"' EXIT
lib="$tmpd/mac_lib.sh"
sed '/^# --- arg parsing ---$/,$d' "$installer" > "$lib"

HOME="$tmpd/home"
export HOME
state="$tmpd/state"
# shellcheck source=/dev/null
. "$lib"
FORCE=1

# launchd: $state/loaded holds the program text of the loaded job, and
# $state/draining the number of status checks until a booted-out job is gone.
launchctl() {
    case "$1" in
        print)
            [ ! -e "$state/no-session" ] || return 1
            case "$2" in */com.urnetwork.provider) ;; *) return 0 ;; esac
            if [ -s "$state/draining" ]; then
                _left="$(cat "$state/draining")"
                if [ "$_left" -gt 0 ]; then
                    echo $((_left - 1)) > "$state/draining"
                    echo "	state = running"
                    return 0
                fi
                rm -f "$state/draining"
            fi
            [ -e "$state/loaded" ] || return 113
            case "$(cat "$state/loaded")" in
                *crashes*) echo "	state = spawn scheduled" ;;
                *) echo "	state = running"; echo "	pid = 42" ;;
            esac
            ;;
        bootout)
            [ -e "$state/loaded" ] || return 3
            rm -f "$state/loaded"
            [ ! -e "$state/slow" ] || cp "$state/slow" "$state/draining"
            ;;
        bootstrap)
            [ ! -e "$state/no-session" ] || return 125
            [ ! -e "$state/loaded" ] && [ ! -s "$state/draining" ] || return 5
            if [ -e "$state/hangup" ]; then rm -f "$state/hangup"; kill -TERM "$BASHPID"; return 1; fi
            case "$(cat "$provider_bin")" in *refused*) return 5 ;; esac
            cp "$provider_bin" "$state/loaded"
            ;;
    esac
}
sleep() { :; }
xattr() { :; }
uname() { echo arm64; }
check_provider_digest() { :; }
curl() {
    _out=""
    while [ $# -gt 0 ]; do
        case "$1" in -o) _out="$2"; shift ;; esac
        shift
    done
    if [ -n "$_out" ]; then echo tool > "$_out"; else echo '{"tag_name":"vnew","assets":[]}'; fi
}
prepare_release() {
    tmpdir="$(mktemp -d "$tmpd/work.XXXXXX")"
    mkdir -p "$tmpdir/darwin/arm64"
    printf '%s' "$new_binary" > "$tmpdir/darwin/arm64/provider"
}
# a full disk: the copy of the new provider stops half way
cp() {
    case "$*" in
        *darwin/arm64/provider*)
            if [ -e "$state/full" ]; then
                for _dst in "$@"; do :; done
                printf 'half' > "$_dst"
                return 1
            fi ;;
    esac
    command cp "$@"
}

mv() {
    case "$*" in
        *.urnetwork.new.*) [ ! -e "$state/no-rename" ] || return 1 ;;
    esac
    command mv "$@"
}

# setup running|stopped|fresh
setup() {
    rm -rf "$state" "$HOME"
    mkdir -p "$state" "$HOME"
    new_binary="new binary"
    [ "$1" != fresh ] || return 0
    mkdir -p "$install_path/bin" "$(dirname "$plist_path")"
    printf 'old binary' > "$provider_bin"
    echo vold > "$install_path/version"
    write_plist
    [ "$1" != running ] || cp "$provider_bin" "$state/loaded"
}
running() { cat "$state/loaded" 2>/dev/null || echo stopped; }
install_now() { out="$( (PATH="$install_path/bin:$PATH"; do_install latest) 2>&1)"; rc=$?; }
leftovers() { find "$install_path/bin" "$(dirname "$plist_path")" -name '*.new*' -o -name '*.bak*' | wc -l | tr -d ' '; }

# 1. The normal update.
setup running
ln "$provider_bin" "$tmpd/live"
install_now
assert_eq 0 "$rc" "mac: an update succeeds"
assert_eq "new binary" "$(running)" "mac: the updated provider runs"
assert_eq "vnew" "$(cat "$install_path/version")" "mac: the update records the version"
assert_eq "old binary" "$(cat "$tmpd/live")" "mac: the running program file is replaced, never written into"
assert_eq 0 "$(leftovers)" "mac: the update leaves no staged or backup file"
rm -f "$tmpd/live"

# 2. A full disk while the new binary is copied.
setup running
touch "$state/full"
install_now
assert_eq 1 "$rc" "mac: a failed copy is an error"
assert_eq "old binary" "$(cat "$provider_bin")" "mac: a failed copy keeps the live binary"
assert_eq "old binary" "$(running)" "mac: a failed copy leaves the provider running"
assert_eq "vold" "$(cat "$install_path/version")" "mac: a failed copy keeps the version"
assert_eq 0 "$(leftovers)" "mac: a failed copy leaves no staged file"

if [ "$fails" -ne 0 ]; then
    printf 'FAILED (%d failures)\n' "$fails"
    exit 1
fi
printf 'ALL PASSED (mac update)\n'
