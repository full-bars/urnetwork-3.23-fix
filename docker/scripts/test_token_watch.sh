#!/bin/bash
# test_token_watch.sh: a running provider does not exit on an expired token, so
# the container scripts must sign in again while it runs. Offline: the provider
# binary is a stub and no loop or sleep is run.
set -u

HERE="$(cd "$(dirname "$0")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

pass=0
fail=0
check() {
    if [ "$2" = "$3" ]; then
        pass=$((pass+1)); echo "PASS: $1"
    else
        fail=$((fail+1)); echo "FAIL: $1 (got '$2', want '$3')"
    fi
}

token() { # exp
    payload=$(printf '{"exp":%s}' "$1" | base64 | tr -d '=\n' | tr '+/' '-_')
    printf 'e30.%s.sig' "$payload"
}

cat > "$tmp/provider" << 'STUB_EOF'
#!/bin/sh
echo "$@" >> "$CALLS"
STUB_EOF
chmod +x "$tmp/provider"

# A library copy of a script with the real helpers beside it, so the sourcing
# the script does at startup is exercised. pelican_panel.sh is cut at its Main
# section, and provider_common.sh in stable mode only defines functions.
make_lib() {
    dir="$tmp/lib-$1"
    mkdir -p "$dir"
    cp "$HERE/jwt_verify.sh" "$HERE/provider_env.sh" "$dir/"
    if [ "$1" = pelican_panel.sh ]; then
        awk '/^# Main$/{exit} {print}' "$HERE/$1" > "$dir/$1"
    else
        cp "$HERE/$1" "$dir/$1"
    fi
    printf '%s/%s' "$dir" "$1"
}

# run <lib path> <token exp or empty> <user> <password>: two checks in
# one shell, then the number of sign-in calls, or shell-exit-<status> when the
# helper shell itself failed so the test cannot read that as zero calls.
run() {
    : > "$tmp/calls"
    rm -rf "${tmp:?}/home"
    mkdir -p "$tmp/home/.urnetwork"
    [ -n "$2" ] && token "$2" > "$tmp/home/.urnetwork/jwt"
    status=0
    CALLS="$tmp/calls" HOME="$tmp/home" PROVIDER_BIN="$tmp/provider" \
    USER_AUTH="$3" PASSWORD="$4" PROVIDER_MODE=stable sh -c '
        set -e
        . "$1"
        log() { :; }
        func_refresh_expired_token
        func_refresh_expired_token
    ' "$1" "$1" || status=$?
    if [ "$status" -ne 0 ]; then
        printf 'shell-exit-%s' "$status"
        return
    fi
    wc -l < "$tmp/calls" | tr -d ' '
}

future=4102444800
for script in provider_common.sh pelican_panel.sh; do
    lib="$(make_lib "$script")"
    check "$script: valid token, no sign-in" "$(run "$lib" $future u p)" 0
    check "$script: missing token, no sign-in" "$(run "$lib" '' u p)" 0
    check "$script: expired token signs in" "$(run "$lib" 1 u p)" 2
    check "$script: no credentials, no sign-in" "$(run "$lib" 1 '' '')" 0
    check "$script: watcher starts before the provider loop" \
        "$(grep -c '^ *func_start_token_watch$' "$HERE/$script" | awk '{print ($1>0)?"yes":"no"}')" yes
done
check "pelican_panel.sh: jwt branch starts the token watcher" \
    "$(sed -n '/^if \[ "\$BUILD" = "jwt" \]/,/^else$/p' "$HERE/pelican_panel.sh" | grep -c '^ *func_start_token_watch$' | awk '{print ($1>0)?"yes":"no"}')" yes
badlib="$tmp/failing_refresh.sh"
cat > "$badlib" <<'BAD_EOF'
func_refresh_expired_token() { return 1; }
BAD_EOF
check "a failed helper shell is reported" "$(run "$badlib" 1 u p)" "shell-exit-1"

echo "passed=$pass failed=$fail"
[ "$fail" -eq 0 ]
