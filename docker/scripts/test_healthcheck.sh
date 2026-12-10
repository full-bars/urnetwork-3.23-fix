#!/bin/bash
set -eu

here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../.." && pwd)"
healthcheck="$here/healthcheck.sh"
dockerfile="$repo/Dockerfile"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# 1. Verify Dockerfile pins alpine minor tag and defines HEALTHCHECK.
if grep -Eq '^FROM alpine:latest([[:space:]]|$)' "$dockerfile"; then
    echo "FAIL: Dockerfile still uses unpinned alpine:latest" >&2
    exit 1
fi
grep -Eq '^FROM alpine:[0-9]+\.[0-9]+([[:space:]]|$)' "$dockerfile" \
    || { echo "FAIL: Dockerfile runtime stage is not pinned to an alpine minor tag" >&2; exit 1; }
grep -Eq '^HEALTHCHECK .*--interval=30s.*--retries=3' "$dockerfile" \
    || { echo "FAIL: Dockerfile missing expected HEALTHCHECK parameters" >&2; exit 1; }
grep -Fq 'CMD ["/app/healthcheck.sh"]' "$dockerfile" \
    || { echo "FAIL: Dockerfile HEALTHCHECK does not invoke /app/healthcheck.sh" >&2; exit 1; }

# 2. Verify healthcheck.sh exists and passes when provider process is running.
[ -f "$healthcheck" ] || { echo "FAIL: $healthcheck not found" >&2; exit 1; }

cat > "$tmp/pgrep" <<'EOF'
#!/bin/sh
printf '%s\n' "$*" > "$HC_PGREP_ARGS"
exit "$HC_TEST_PGREP"
EOF
chmod +x "$tmp/pgrep"

export HC_PGREP_ARGS="$tmp/pgrep_args"
export PATH="$tmp:$PATH"

export HC_TEST_PGREP=0
sh "$healthcheck"
args="$(cat "$HC_PGREP_ARGS")"
expected='-f ^/app/urnetwork_[^ ]* (auth-)?provide([[:space:]]|$)'
if [ "$args" != "$expected" ]; then
    echo "FAIL: unexpected pgrep args: $args" >&2
    exit 1
fi

# 3. Verify custom APP_DIR is honored.
APP_DIR="/opt/custom" sh "$healthcheck"
args="$(cat "$HC_PGREP_ARGS")"
expected_custom='-f ^/opt/custom/urnetwork_[^ ]* (auth-)?provide([[:space:]]|$)'
if [ "$args" != "$expected_custom" ]; then
    echo "FAIL: unexpected custom APP_DIR pgrep args: $args" >&2
    exit 1
fi

# 4. Verify healthcheck fails when provider process is absent.
export HC_TEST_PGREP=1
if sh "$healthcheck"; then
    echo "FAIL: healthcheck passed when pgrep returned 1" >&2
    exit 1
fi

# 5. Verify healthcheck fails cleanly when pgrep is unavailable.
empty_bin="$tmp/empty_bin"
mkdir -p "$empty_bin"
err_out="$(PATH="$empty_bin" /bin/sh "$healthcheck" 2>&1 || true)"
if PATH="$empty_bin" /bin/sh "$healthcheck" >/dev/null 2>&1; then
    echo "FAIL: healthcheck passed without pgrep" >&2
    exit 1
fi
case "$err_out" in
    *"pgrep unavailable"*) ;;
    *)
        echo "FAIL: expected pgrep unavailable error, got: $err_out" >&2
        exit 1
        ;;
esac

printf 'healthcheck tests passed\n'
