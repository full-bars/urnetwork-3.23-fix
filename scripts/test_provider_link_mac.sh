#!/bin/bash
# Test Provider_Install_Mac.sh link_provider and remove_provider_link helpers.
# Runs deterministically against a temp directory with no network or real install.
set -u

here="$(cd "$(dirname "$0")" && pwd)"
installer="$here/Provider_Install_Mac.sh"

fails=0
pass() { printf 'ok   %s\n' "$1"; }
fail() { printf 'FAIL %s\n' "$1"; fails=$((fails + 1)); }
assert_eq() {
    if [ "$1" = "$2" ]; then pass "$3"; else
        fail "$3"
        printf '     expected: %s\n     actual:   %s\n' "$1" "$2"
    fi
}

tmpd="$(mktemp -d "${TMPDIR:-/tmp}/provider-link-mac.XXXXXX")" || exit 1
trap 'rm -rf "$tmpd"' EXIT

# Source functions from the installer without running its arg-parsing dispatch.
lib="$tmpd/mac_lib.sh"
sed '/^# --- arg parsing ---$/,$d' "$installer" > "$lib"
# shellcheck source=/dev/null
. "$lib"

# Override paths to stay inside the temp directory.
HOME="$tmpd/home"
install_path="$HOME/.local/share/urnetwork-provider"
provider_bin="$install_path/bin/urnetwork"
mkdir -p "$install_path/bin"
printf '#!/bin/sh\necho urnetwork-ok\n' > "$provider_bin"
chmod 755 "$provider_bin"

# 1. Link created as relative symlink to urnetwork and resolves on PATH.
link_provider
assert_eq "urnetwork" "$(readlink "$install_path/bin/provider")" "mac: provider links relatively to urnetwork"
out="$(env -i HOME="$HOME" PATH="/usr/bin:/bin:$install_path/bin" sh -c 'provider' 2>&1)"
assert_eq "urnetwork-ok" "$out" "mac: provider runs urnetwork via PATH"

# 2. Stale/broken symlink is repointed.
ln -sfn /nonexistent/old-provider "$install_path/bin/provider"
link_provider
assert_eq "urnetwork" "$(readlink "$install_path/bin/provider")" "mac: stale provider symlink is repointed"

# 3. Symlink pointing elsewhere is repointed.
ln -sfn /usr/bin/true "$install_path/bin/provider"
link_provider
assert_eq "urnetwork" "$(readlink "$install_path/bin/provider")" "mac: foreign provider symlink is repointed"

# 4. Real file named provider is left alone.
rm -f "$install_path/bin/provider"
printf 'theirs\n' > "$install_path/bin/provider"
link_provider 2>/dev/null
assert_eq "0" "$([ -L "$install_path/bin/provider" ] && echo 1 || echo 0)" "mac: real provider file stays a real file"
assert_eq "theirs" "$(cat "$install_path/bin/provider")" "mac: real provider file content is untouched"

# 5. remove_provider_link leaves a real file alone.
remove_provider_link
assert_eq "theirs" "$(cat "$install_path/bin/provider")" "mac: remove_provider_link leaves real file alone"

# 6. remove_provider_link leaves a symlink pointing elsewhere alone.
rm -f "$install_path/bin/provider"
ln -sfn /usr/bin/true "$install_path/bin/provider"
remove_provider_link
assert_eq "/usr/bin/true" "$(readlink "$install_path/bin/provider")" "mac: remove_provider_link leaves foreign symlink alone"

# 7. remove_provider_link removes our symlink.
link_provider
remove_provider_link
assert_eq "0" "$([ -L "$install_path/bin/provider" ] && echo 1 || echo 0)" "mac: remove_provider_link removes our link"

if [ "$fails" -ne 0 ]; then
    printf 'FAILED (%d failures)\n' "$fails"
    exit 1
fi
printf 'ALL PASSED (mac)\n'
