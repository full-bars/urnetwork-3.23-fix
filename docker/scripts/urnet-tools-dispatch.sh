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
# The wrapper reads its first argument as the operation
# (/app/urnet-tools.sh: operation="${1:-}"), so a command that stays on the
# wrapper must have the operation first. Leading flags are therefore handled
# here before the wrapper is called:
#   - a flag the target operation parses itself is moved after the operation;
#   - a Go-client provider selector (--unit/--user/--network/--network-id/
#     --state-dir/--interval) names a provider on the host, which the
#     single-provider container does not have, so it is refused;
#   - any other leading flag is refused.
# A refused flag is never dropped silently: it prints one line and exits 2.
# A Go-only command keeps its arguments in the original order, because cobra
# accepts its persistent flags before the command word.
#
# URNET_TOOLS_WRAPPER / URNET_TOOLS_GO_BINARY override the two paths for the
# offline dispatcher tests.
set -eu

wrapper="${URNET_TOOLS_WRAPPER:-/app/urnet-tools.sh}"
go_binary="${URNET_TOOLS_GO_BINARY:-/usr/local/bin/urnet-tools-go}"

go_go() {
    exec "$go_binary" "$@"
}

go_wrapper() {
    exec "$wrapper" "$@"
}

# One line on stderr, then exit. An option that cannot be honoured is never
# dropped silently.
refuse() {
    printf 'urnet-tools: %s\n' "$*" >&2
    exit 2
}

# Flags that take the following word as their value.
takes_value() {
    case "$1" in
        --unit|--user|--network|--network-id|--state-dir|--interval|--tag|--threshold|--window)
            return 0
            ;;
    esac
    return 1
}

# Selectors of the host Go client. They have no meaning inside the container.
host_selector() {
    case "$1" in
        --unit|--user|--network|--network-id|--state-dir|--interval)
            return 0
            ;;
    esac
    return 1
}

command=""
subcommand=""
leading=1        # still before the command word
leading_count=0  # argv words consumed before the command word
has_leading=0
skip_value=0
for arg in "$@"; do
    if [ "$skip_value" -eq 1 ]; then
        skip_value=0
        leading_count=$((leading_count + 1))
        continue
    fi
    case "$arg" in
        -h|--help)
            go_go "$@"
            ;;
    esac
    if [ "$leading" -eq 1 ]; then
        case "$arg" in
            -?*)
                has_leading=1
                leading_count=$((leading_count + 1))
                case "$arg" in
                    *=*) ;;
                    *)
                        if takes_value "$arg"; then
                            skip_value=1
                        fi
                        ;;
                esac
                continue
                ;;
        esac
        leading=0
    fi
    if [ -z "$command" ]; then
        command="$arg"
    elif [ -z "$subcommand" ]; then
        # A flag after the command word is not the subcommand.
        case "$arg" in
            -?*) ;;
            *) subcommand="$arg" ;;
        esac
    fi
done

route=wrapper
case "$command" in
    help|top|direct|usage|sn-status|rename|show-ip|history|metrics)
        route=go
        ;;
    proxy)
        case "$subcommand" in
            paste|audit) route=go ;;
        esac
        ;;
esac

if [ "$route" = go ]; then
    go_go "$@"
fi

# No command word at all (for example `-v` or `--version`): the wrapper owns
# the whole line.
if [ -z "$command" ]; then
    go_wrapper "$@"
fi

label="$command"
if [ -n "$subcommand" ]; then
    label="$command $subcommand"
fi

if [ "$has_leading" -eq 1 ]; then
    carry_tag=""
    carry_force=0
    carry_threshold=""
    carry_window=""
    left="$leading_count"
    while [ "$left" -gt 0 ]; do
        opt="${1:-}"
        shift
        left=$((left - 1))
        name="$opt"
        value=""
        case "$opt" in
            *=*)
                name="${opt%%=*}"
                value="${opt#*=}"
                ;;
            *)
                if takes_value "$opt" && [ "$left" -gt 0 ]; then
                    value="${1:-}"
                    shift
                    left=$((left - 1))
                fi
                ;;
        esac
        case "$name" in
            --tag)
                [ "$command" = update ] && [ -n "$value" ] || \
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                carry_tag="$value"
                ;;
            -f|--force)
                [ "$command" = session ] && [ "$subcommand" = load ] || \
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                [ -z "$value" ] || \
                    refuse "$name does not take a value; run 'urnet-tools $label' with $name"
                carry_force=1
                ;;
            --threshold)
                [ "$command" = idle-update ] && [ -n "$value" ] || \
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                carry_threshold="$value"
                ;;
            --window)
                [ "$command" = idle-update ] && [ -n "$value" ] || \
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                carry_window="$value"
                ;;
            *)
                if host_selector "$name"; then
                    refuse "$name selects a provider on the host and has no meaning in the container; run 'urnet-tools $label' without it"
                fi
                refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                ;;
        esac
    done
    op="$1"
    shift
    if [ -n "$carry_window" ]; then
        set -- --window "$carry_window" "$@"
    fi
    if [ -n "$carry_threshold" ]; then
        set -- --threshold "$carry_threshold" "$@"
    fi
    if [ -n "$carry_tag" ]; then
        set -- --tag "$carry_tag" "$@"
    fi
    set -- "$op" "$@"
    if [ "$carry_force" -eq 1 ]; then
        set -- "$@" --force
    fi
fi

# Host provider selectors have no meaning inside the single-provider container,
# whether placed before or after the wrapper command.
skip_next=0
for arg in "$@"; do
    if [ "$skip_next" -eq 1 ]; then
        skip_next=0
        continue
    fi
    case "$arg" in
        --)
            break
            ;;
        -?*)
            name="$arg"
            case "$arg" in
                *=*) name="${arg%%=*}" ;;
                *)
                    if takes_value "$arg" && ! host_selector "$arg"; then
                        skip_next=1
                    fi
                    ;;
            esac
            if host_selector "$name"; then
                refuse "$name selects a provider on the host and has no meaning in the container; run 'urnet-tools $label' without it"
            fi
            ;;
    esac
done

go_wrapper "$@"
