#!/bin/bash
# Test Provider_Install_OpenBSD.sh link_tool and remove_tool_links helpers.
# Runs deterministically against temp directories with stubbed priv.
set -u

here="$(cd "$(dirname "$0")" && pwd)"
installer="$here/Provider_Install_OpenBSD.sh"

fails=0
pass() { printf 'ok   %s\n' "$1"; }
fail() { printf 'FAIL %s\n' "$1"; fails=$((fails + 1)); }
assert_eq() {
    if [ "$1" = "$2" ]; then pass "$3"; else
        fail "$3"
        printf '     expected: %s\n     actual:   %s\n' "$1" "$2"
    fi
}

tmpd="$(mktemp -d "${TMPDIR:-/tmp}/provider-link-openbsd.XXXXXX")" || exit 1
trap 'rm -rf "$tmpd"' EXIT

# Source functions from the installer without running its arg-parsing dispatch.
lib="$tmpd/openbsd_lib.sh"
sed '/^# --- arg parsing ---$/,$d' "$installer" > "$lib"
HOME="$tmpd/home"
mkdir -p "$HOME"
# shellcheck source=/dev/null
. "$lib"

# Stub priv to run directly inside our temp dir.
priv() {
    command "$@"
}

install_path="$tmpd/urnetwork-provider"
provider_bin="$install_path/bin/urnetwork"
bindir="$tmpd/local-bin"
mkdir -p "$install_path/bin" "$bindir"
printf '#!/bin/sh\necho urnetwork-ok\n' > "$provider_bin"
printf '#!/bin/sh\necho urnet-tools-ok\n' > "$install_path/bin/urnet-tools"
chmod 755 "$provider_bin" "$install_path/bin/urnet-tools"

# 1. Both urnet-tools and provider links are created and resolve on PATH.
link_tool "$bindir"
assert_eq "$install_path/bin/urnet-tools" "$(readlink "$bindir/urnet-tools")" "openbsd: urnet-tools links to install tree"
assert_eq "$install_path/bin/urnetwork" "$(readlink "$bindir/provider")" "openbsd: provider links to urnetwork in install tree"
out="$(env -i HOME="$HOME" PATH="$bindir:/usr/bin:/bin" sh -c 'provider' 2>&1)"
assert_eq "urnetwork-ok" "$out" "openbsd: provider runs urnetwork via PATH"

# 2. Stale/broken symlink is repointed.
ln -sfn /nonexistent/old-provider "$bindir/provider"
link_tool "$bindir"
assert_eq "$install_path/bin/urnetwork" "$(readlink "$bindir/provider")" "openbsd: stale provider symlink is repointed"

# 3. Symlink pointing elsewhere is repointed.
ln -sfn /usr/bin/true "$bindir/provider"
link_tool "$bindir"
assert_eq "$install_path/bin/urnetwork" "$(readlink "$bindir/provider")" "openbsd: foreign provider symlink is repointed"

# 4. Real file named provider is left alone while urnet-tools still links.
rm -f "$bindir/provider" "$bindir/urnet-tools"
printf 'theirs\n' > "$bindir/provider"
link_tool "$bindir" 2>/dev/null
assert_eq "0" "$([ -L "$bindir/provider" ] && echo 1 || echo 0)" "openbsd: real provider file stays a real file"
assert_eq "theirs" "$(cat "$bindir/provider")" "openbsd: real provider file content is untouched"
assert_eq "$install_path/bin/urnet-tools" "$(readlink "$bindir/urnet-tools")" "openbsd: urnet-tools still links when provider is a real file"

# 5. remove_tool_links leaves a real file alone and removes our urnet-tools link.
remove_tool_links "$bindir"
assert_eq "theirs" "$(cat "$bindir/provider")" "openbsd: remove_tool_links leaves real provider file alone"
assert_eq "0" "$([ -L "$bindir/urnet-tools" ] && echo 1 || echo 0)" "openbsd: remove_tool_links removes our urnet-tools link"

# 6. remove_tool_links leaves a symlink pointing elsewhere alone.
rm -f "$bindir/provider"
ln -sfn /usr/bin/true "$bindir/provider"
remove_tool_links "$bindir"
assert_eq "/usr/bin/true" "$(readlink "$bindir/provider")" "openbsd: remove_tool_links leaves foreign provider symlink alone"

# 7. remove_tool_links removes our provider symlink.
link_tool "$bindir"
remove_tool_links "$bindir"
assert_eq "0" "$([ -L "$bindir/provider" ] && echo 1 || echo 0)" "openbsd: remove_tool_links removes our provider link"
assert_eq "0" "$([ -L "$bindir/urnet-tools" ] && echo 1 || echo 0)" "openbsd: remove_tool_links removes our urnet-tools link"

# 8. A failed link creation fails the helper and names the command to run.
bindir2="$tmpd/local-bin2"
mkdir -p "$bindir2"
priv() { case "$1" in ln) return 1 ;; *) command "$@" ;; esac; }
out="$(link_tool "$bindir2" 2>&1)"
assert_eq "1" "$?" "openbsd: link_tool fails when ln fails"
assert_eq "0" "$([ -e "$bindir2/provider" ] && echo 1 || echo 0)" "openbsd: failed link leaves no provider name"
case "$out" in
    *"provider binary was not replaced"*) pass "openbsd: link failure names the outcome" ;;
    *) fail "openbsd: link failure names the outcome" ;;
esac
case "$out" in
    *"ln -sf $install_path/bin/urnet-tools $bindir2/urnet-tools"*) pass "openbsd: link failure names the ln command" ;;
    *) fail "openbsd: link failure names the ln command" ;;
esac
case "$out" in
    *"As root"*"run the installer again"*) pass "openbsd: link failure says to use root and to run the installer again" ;;
    *) fail "openbsd: link failure says to use root and to run the installer again" ;;
esac
priv() { command "$@"; }

if [ "$fails" -ne 0 ]; then
    printf 'FAILED (%d failures)\n' "$fails"
    exit 1
fi
printf 'ALL PASSED (openbsd)\n'
