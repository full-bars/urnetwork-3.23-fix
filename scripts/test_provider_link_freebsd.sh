#!/bin/bash
# Test Provider_Install_FreeBSD.sh link_provider, remove_provider_link, and
# enforce_install_tree_perms symlink handling on update.
# Runs deterministically against a temp directory with stubbed priv/stat.
set -u

here="$(cd "$(dirname "$0")" && pwd)"
installer="$here/Provider_Install_FreeBSD.sh"

fails=0
pass() { printf 'ok   %s\n' "$1"; }
fail() { printf 'FAIL %s\n' "$1"; fails=$((fails + 1)); }
assert_eq() {
    if [ "$1" = "$2" ]; then pass "$3"; else
        fail "$3"
        printf '     expected: %s\n     actual:   %s\n' "$1" "$2"
    fi
}

tmpd="$(mktemp -d "${TMPDIR:-/tmp}/provider-link-freebsd.XXXXXX")" || exit 1
trap 'rm -rf "$tmpd"' EXIT

# Source functions from the installer without running its arg-parsing dispatch.
lib="$tmpd/freebsd_lib.sh"
sed '/^# --- arg parsing ---$/,$d' "$installer" > "$lib"
# Stub resolve_service_user/user_home before sourcing so top-level vars stay clean.
HOME="$tmpd/home"
mkdir -p "$HOME"
# shellcheck source=/dev/null
. "$lib"

# Stub priv so commands execute directly inside our temp dir without sudo/root.
priv() {
    case "${1:-}" in
        chown) return 0 ;;
        stat)
            # Translate FreeBSD stat -f %u / %Lp to fake root-owned or actual mode.
            if [ "${2:-}" = "-f" ] && [ "${3:-}" = "%u" ]; then
                echo 0
                return 0
            elif [ "${2:-}" = "-f" ] && [ "${3:-}" = "%Lp" ]; then
                command stat -c '%a' "$4"
                return $?
            fi
            command "$@"
            ;;
        *) command "$@" ;;
    esac
}

install_path="$tmpd/urnetwork-provider"
provider_bin="$install_path/bin/urnetwork"
mkdir -p "$install_path/bin"
chmod 755 "$install_path" "$install_path/bin"
printf '#!/bin/sh\necho urnetwork-v1\n' > "$provider_bin"
chmod 755 "$provider_bin"

# 1. Link created as relative symlink to urnetwork and resolves on PATH.
link_provider
assert_eq "urnetwork" "$(readlink "$install_path/bin/provider")" "freebsd: provider links relatively to urnetwork"
out="$(env -i HOME="$HOME" PATH="$install_path/bin:/usr/bin:/bin" sh -c 'provider' 2>&1)"
assert_eq "urnetwork-v1" "$out" "freebsd: provider runs urnetwork via PATH"

# 2. Update flow: enforce_install_tree_perms allows our provider -> urnetwork link
#    and swapping urnetwork via staged binary keeps provider pointing at the new binary.
staged="$install_path/bin/.urnetwork.new.$$"
printf '#!/bin/sh\necho urnetwork-v2\n' > "$staged"
chmod 755 "$staged"
if enforce_install_tree_perms "$install_path" "$staged" 2>/dev/null; then
    pass "freebsd: enforce_install_tree_perms allows provider -> urnetwork link on update"
else
    fail "freebsd: enforce_install_tree_perms allows provider -> urnetwork link on update"
fi
mv -f "$staged" "$provider_bin"
out="$(env -i HOME="$HOME" PATH="$install_path/bin:/usr/bin:/bin" sh -c 'provider' 2>&1)"
assert_eq "urnetwork-v2" "$out" "freebsd: provider follows swapped urnetwork binary"

# 3. enforce_install_tree_perms still refuses a foreign symlink at provider or elsewhere.
ln -sfn /etc/passwd "$install_path/bin/provider"
if enforce_install_tree_perms "$install_path" "$provider_bin" 2>/dev/null; then
    fail "freebsd: enforce_install_tree_perms refuses foreign provider symlink"
else
    pass "freebsd: enforce_install_tree_perms refuses foreign provider symlink"
fi
link_provider
# A foreign link whose name is a glob pattern must not be mistaken for the
# allowed provider link: bin/[p]rovider expands to bin/provider if pathname
# expansion is on while the links are inspected.
link_provider
ln -sfn /etc/passwd "$install_path/bin/[p]rovider"
if enforce_install_tree_perms "$install_path" "$provider_bin" 2>/dev/null; then
    fail "freebsd: enforce_install_tree_perms refuses a glob-named foreign symlink"
else
    pass "freebsd: enforce_install_tree_perms refuses a glob-named foreign symlink"
fi
rm -f "$install_path/bin/[p]rovider"
ln -sfn /etc/passwd "$install_path/bin/evil"
if enforce_install_tree_perms "$install_path" "$provider_bin" 2>/dev/null; then
    fail "freebsd: enforce_install_tree_perms refuses other symlinks in install tree"
else
    pass "freebsd: enforce_install_tree_perms refuses other symlinks in install tree"
fi
rm -f "$install_path/bin/evil"

# 4. Stale/broken symlink is repointed.
ln -sfn /nonexistent/old-provider "$install_path/bin/provider"
link_provider
assert_eq "urnetwork" "$(readlink "$install_path/bin/provider")" "freebsd: stale provider symlink is repointed"

# 5. Real file named provider is left alone.
rm -f "$install_path/bin/provider"
printf 'theirs\n' > "$install_path/bin/provider"
link_provider 2>/dev/null
assert_eq "0" "$([ -L "$install_path/bin/provider" ] && echo 1 || echo 0)" "freebsd: real provider file stays a real file"
assert_eq "theirs" "$(cat "$install_path/bin/provider")" "freebsd: real provider file content is untouched"

# 6. remove_provider_link leaves a real file alone.
remove_provider_link
assert_eq "theirs" "$(cat "$install_path/bin/provider")" "freebsd: remove_provider_link leaves real file alone"

# 7. remove_provider_link leaves a symlink pointing elsewhere alone.
rm -f "$install_path/bin/provider"
ln -sfn /usr/bin/true "$install_path/bin/provider"
remove_provider_link
assert_eq "/usr/bin/true" "$(readlink "$install_path/bin/provider")" "freebsd: remove_provider_link leaves foreign symlink alone"

# 8. remove_provider_link removes our symlink.
link_provider
remove_provider_link
assert_eq "0" "$([ -L "$install_path/bin/provider" ] && echo 1 || echo 0)" "freebsd: remove_provider_link removes our link"

if [ "$fails" -ne 0 ]; then
    printf 'FAILED (%d failures)\n' "$fails"
    exit 1
fi
printf 'ALL PASSED (freebsd)\n'
