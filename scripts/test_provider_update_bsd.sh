#!/bin/bash
# Run do_install of the FreeBSD and OpenBSD installers against stub service
# commands, and check what a failed or interrupted update leaves behind.
# Everything stays in a temp directory. It needs no network, root or BSD host.
set -u

here="$(cd "$(dirname "$0")" && pwd)"

if [ $# -eq 0 ]; then
    rc=0
    for os in FreeBSD OpenBSD; do bash "$0" "$os" || rc=1; done
    exit "$rc"
fi
os="$1"
installer="$here/Provider_Install_$os.sh"

fails=0
pass() { printf 'ok   %s: %s\n' "$os" "$1"; }
fail() { printf 'FAIL %s: %s\n' "$os" "$1"; fails=$((fails + 1)); }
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

tmpd="$(mktemp -d "${TMPDIR:-/tmp}/provider-update-bsd.XXXXXX")" || exit 1
trap 'rm -rf "$tmpd"' EXIT
lib="$tmpd/lib.sh"
sed '/^# --- arg parsing ---$/,$d' "$installer" > "$lib"
HOME="$tmpd/home"
export HOME
mkdir -p "$HOME"
# shellcheck source=/dev/null
. "$lib"

service_user=alice
service_home="$HOME"
state_dir="$HOME/.urnetwork"
install_path="$tmpd/libexec/urnetwork-provider"
provider_bin="$install_path/bin/urnetwork"
rc_script="$tmpd/rc.d/urnetwork"
state="$tmpd/state"

# The service: $state/running holds the program text of the running provider.
# As on a real host, an empty rc.d script succeeds at everything, and a program
# that exits right after the start still counts as started.
svc() {
    [ -x "$rc_script" ] || return 1
    [ -s "$rc_script" ] || return 0
    case "$1" in
        status) [ -e "$state/running" ]; return ;;
        stop) rm -f "$state/running"; return ;;
        restart) rm -f "$state/running" ;;
    esac
    if [ -e "$state/hangup" ]; then rm -f "$state/hangup"; kill -TERM "$BASHPID"; return 1; fi
    case "$(cat "$provider_bin")" in
        *refused*) return 1 ;;
        *crashes*) return 0 ;;
    esac
    cat "$provider_bin" > "$state/running"
}
service() {
    case "$2" in
        one*) svc "${2#one}" ;;
        *) [ ! -e "$state/disabled" ] || return 1; svc "$2" ;;
    esac
}
rcctl() {
    case "$1" in
        check) svc status ;;
        enable) : ;;
        *) svc "$1" ;;
    esac
}
id() {
    case "$*" in
        -u) if [ -e "$state/not-root" ]; then echo 1000; else echo 0; fi ;;
        -un) echo alice ;;
        *) echo 1001 ;;
    esac
}
sudo() { [ "$1" != -n ] || shift; "$@"; }
doas() { sudo "$@"; }
chown() { :; }
sysrc() { case "$1" in -n) echo set ;; esac; }
sleep() { :; }
uname() { echo amd64; }
su() { :; }
user_shell() { echo /bin/sh; }
tee() {
    case "$*" in
        *rc.d/*) if [ -e "$state/full" ]; then : > "$1"; cat > /dev/null; return 1; fi ;;
    esac
    command tee "$@"
}
http_fetch() {
    if [ $# -gt 1 ]; then echo tool > "$2"; else echo '{"tag_name":"vnew","assets":[]}'; fi
}
release_lists_asset() { :; }
get_asset_digest_from_api_response() { echo sha256:0; }
verify_sha256_file() { :; }
enforce_install_tree_perms() { :; }
secure_install_dirs() { :; }
install_wrapper_tool() { :; }
link_tool() { [ ! -e "$state/no-link" ]; }
prepare_release() {
    tmpdir="$(mktemp -d "$tmpd/work.XXXXXX")"
    printf '%s' "$new_binary" > "$tmpdir/provider"
}

# setup running|stopped
setup() {
    rm -rf "$state" "$tmpd/libexec" "$tmpd/rc.d"
    mkdir -p "$state" "$install_path/bin" "$tmpd/rc.d"
    new_binary="new binary"
    printf 'old binary' > "$provider_bin"
    echo vold > "$install_path/version"
    echo 'old script' > "$rc_script"
    chmod 755 "$rc_script"
    [ "$1" != running ] || cp "$provider_bin" "$state/running"
}
running() { cat "$state/running" 2>/dev/null || echo stopped; }
update_now() { out="$( (UPDATING=1; do_install latest) 2>&1)"; rc=$?; }
leftovers() { find "$tmpd/libexec" "$tmpd/rc.d" -name '*.new*' -o -name '*.bak*' | wc -l | tr -d ' '; }
assert_rolled_back() {
    assert_hasnt "vnew installed" "$1 is not reported as installed"
    assert_eq "old binary" "$(cat "$provider_bin")" "$1 puts the previous binary back"
    assert_eq "old binary" "$(running)" "$1 leaves the previous version running"
    assert_eq "vold" "$(cat "$install_path/version")" "$1 keeps the version"
    assert_eq 0 "$(leftovers)" "$1 leaves no staged or backup file"
}

# the normal update
setup running
update_now
assert_eq 0 "$rc" "an update succeeds"
assert_eq "new binary" "$(running)" "the updated provider runs"
assert_eq "vnew" "$(cat "$install_path/version")" "the update records the version"
assert_eq 0 "$(leftovers)" "the update leaves no staged or backup file"

setup stopped
update_now
assert_eq 0 "$rc" "an update of a stopped provider succeeds"
assert_eq "stopped" "$(running)" "an update leaves a stopped provider stopped"
assert_eq "new binary" "$(cat "$provider_bin")" "an update of a stopped provider replaces the binary"

# a new version that does not start
setup running
new_binary="refused binary"
update_now
assert_eq 1 "$rc" "a refused start is an error"
assert_rolled_back "a refused start"
# a new version that exits right after the start
setup running
new_binary="crashes at start"
update_now
assert_eq 1 "$rc" "a provider that exits at once is an error"
assert_rolled_back "a provider that exits at once"
# a full disk while the rc.d script is written
setup running
touch "$state/full" "$state/not-root"
update_now
assert_eq 1 "$rc" "a failed rc.d write is an error"
assert_eq "old script" "$(cat "$rc_script")" "a failed rc.d write keeps the previous script"
assert_rolled_back "a failed rc.d write"
# the session drops between the stop and the start
setup running
touch "$state/hangup"
update_now
assert_eq 143 "$rc" "an interrupted update is an error"
assert_rolled_back "an interrupted update"

if [ "$os" = OpenBSD ]; then
    # link_tool runs after the backup was made
    setup running
    touch "$state/no-link"
    out=""
    grep -qE '^    (link_tool \|\||if ! link_tool)' "$installer" && {
        update_now
        assert_eq 1 "$rc" "a failed link is an error"
        assert_rolled_back "a failed link"
    }
fi
if [ "$os" = FreeBSD ]; then
    # started by hand while urnetwork_enable is NO
    setup running
    touch "$state/disabled"
    update_now
    assert_eq 0 "$rc" "an update works for a service that is not enabled"
    assert_eq "new binary" "$(running)" "a service that is not enabled runs the new version"
    out="$( (do_stop) 2>&1)"; rc=$?
    assert_eq 0 "$rc" "stop works for a service that is not enabled"
    assert_eq "stopped" "$(running)" "stop stops a service that is not enabled"
    out="$( (do_start) 2>&1)"; rc=$?
    assert_eq 0 "$rc" "start works for a service that is not enabled"
fi

if [ "$fails" -ne 0 ]; then
    printf 'FAILED (%d failures)\n' "$fails"
    exit 1
fi
printf 'ALL PASSED (%s update)\n' "$os"
