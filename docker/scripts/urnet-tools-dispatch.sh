#!/bin/sh
# urnet-tools dispatcher for the provider image.
#
# The shell wrapper remains the default owner of every command it already
# implements. Only commands the wrapper never handled are routed to the Go
# client. This keeps Docker-specific behavior for proxy, auth, logs, status,
# session, update and the rest while making the Go-only commands available
# through the standard urnet-tools name.
#
# Global flags may precede the command, so the command word is found by
# skipping flags and their values before choosing a target.
#
# URNET_TOOLS_WRAPPER / URNET_TOOLS_GO_BINARY override the two paths for the
# offline dispatcher contract test.
set -eu

wrapper="${URNET_TOOLS_WRAPPER:-/app/urnet-tools.sh}"
go_binary="${URNET_TOOLS_GO_BINARY:-/usr/local/bin/urnet-tools-go}"

go_go() {
    exec "$go_binary" "$@"
}

go_wrapper() {
    exec "$wrapper" "$@"
}

for arg in "$@"; do
    case "$arg" in
        -h|--help|help) go_go "$@" ;;
    esac
done

command=""
skip_value=0
for arg in "$@"; do
    if [ "$skip_value" -eq 1 ]; then
        skip_value=0
        continue
    fi
    case "$arg" in
        --unit|--user|--network|--network-id|--state-dir|--interval)
            skip_value=1
            continue
            ;;
        --unit=*|--user=*|--network=*|--network-id=*|--state-dir=*|--interval=*)
            continue
            ;;
        -*)
            continue
            ;;
    esac
    command="$arg"
    break
done

case "$command" in
    top|direct|usage|sn-status|rename|show-ip|history|metrics)
        go_go "$@"
        ;;
    proxy)
        for arg in "$@"; do
            case "$arg" in
                paste|audit) go_go "$@" ;;
            esac
        done
        go_wrapper "$@"
        ;;
    *)
        go_wrapper "$@"
        ;;
esac
