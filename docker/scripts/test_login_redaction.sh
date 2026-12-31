#!/bin/sh
# Run one failed attempt per login implementation without waiting for retries.
set -eu
cd "$(dirname "$0")"
HOME=$(mktemp -d)
export HOME
trap 'rm -rf "$HOME"' EXIT
APP_DIR=$HOME
JWT_FILE=$HOME/jwt
A_SYS_ARCH=test
PROVIDER_FLAVOR=stable
USER_AUTH=' Private-User-123 '
PASSWORD=private-pass-456
log() { printf '%s\n' "$*"; }
func_exit_if_stopping() { :; }
func_sleep() { if [ "$1" = 300 ]; then exit 0; fi; }
cat > "$HOME/urnetwork_test_stable" <<'STUB'
#!/bin/sh
printf '%s\n' "$message" >&2
exit 3
STUB
chmod +x "$HOME/urnetwork_test_stable"
cp "$HOME/urnetwork_test_stable" "$HOME/urnetwork_test_nightly"
failed=0
for script in provider_common.sh start_stable.sh start_nightly.sh pelican_panel.sh; do
    [ -f "$script" ] || continue
    login=func_do_login
    if [ "$script" = provider_common.sh ]; then login=func_login_retry_loop; fi
    sed -n "/^$login()/,/^}/p" "$script" > "$HOME/login"
    [ -s "$HOME/login" ] || continue
    . "$HOME/login"
    for DEBUG in true false; do
        for message in 'panic: private-pass-456' 'denied private-user-123'; do
            export message
            ( "$login" ) > "$HOME/out" 2>&1
            grep -q 'Authentication failed (exit code: 3)' "$HOME/out"
            if grep -qiE 'private-pass-456|private-user-123' "$HOME/out"; then
                echo "$script leaked credentials with DEBUG=$DEBUG"
                failed=1
            fi
        done
    done
done
exit "$failed"
