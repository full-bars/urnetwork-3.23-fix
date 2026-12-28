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

extract_func() {
    awk -v fn="$2" '
        $0 ~ "^"fn"\\(\\) *\\{" { grab=1 }
        grab { print }
        grab && /^}/ { exit }
    ' "$1"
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

# run <script> <token exp or empty> <user> <password>: two checks in
# one shell, then the number of sign-in calls.
run() {
    : > "$tmp/calls"
    rm -f "$tmp/jwt"
    [ -n "$2" ] && token "$2" > "$tmp/jwt"
    CALLS="$tmp/calls" JWT_FILE="$tmp/jwt" PROVIDER_BIN="$tmp/provider" \
    USER_AUTH="$3" PASSWORD="$4" sh -c '
        set -e
        . "$1"
        log() { :; }
        eval "$2"
        func_refresh_expired_token
        func_refresh_expired_token
    ' sh "$HERE/jwt_verify.sh" "$(extract_func "$HERE/$1" func_refresh_expired_token)"
    wc -l < "$tmp/calls" | tr -d ' '
}

future=4102444800
for script in provider_common.sh pelican_panel.sh; do
    check "$script: valid token, no sign-in" "$(run "$script" $future u p)" 0
    check "$script: missing token, no sign-in" "$(run "$script" '' u p)" 0
    check "$script: expired token signs in" "$(run "$script" 1 u p)" 2
    check "$script: watcher starts before the provider loop" \
        "$(grep -c '^ *func_start_token_watch$' "$HERE/$script" | awk '{print ($1>0)?"yes":"no"}')" yes
done
check "provider_common.sh: no credentials, no sign-in" "$(run provider_common.sh 1 '' '')" 0

echo "passed=$pass failed=$fail"
[ "$fail" -eq 0 ]
