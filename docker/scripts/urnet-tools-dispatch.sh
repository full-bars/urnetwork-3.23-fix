#!/bin/sh
# urnet-tools dispatcher for the provider image.
#
# The shell wrapper remains the default owner of every command it already
# implements. Only commands the wrapper never handled are routed to the Go
# client. This keeps Docker-specific behavior for proxy, auth, logs, status,
# session, update and the rest while making the Go-only commands available
# through the standard urnet-tools name. A bare help request prints a menu of
# the commands this container serves; `help <command>` reaches the Go client.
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
#     --state-dir/--pid) names a provider on the host, which the
#     single-provider container does not have, so it is refused;
#   - the Go view option --interval has no effect on a wrapper command, so it
#     is refused under its own name;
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

# set/unset/rename are confirm-gated in the Go client, which needs a terminal
# for the prompt. The container has one provider and scripts run
# `docker exec` without a TTY; the old wrapper never prompted either. Pass -f
# unless the caller already did. -n/--dry-run still wins inside the Go client.
go_go_container() {
    case "$command" in
        set|unset|rename|set-node-name) ;;
        *) go_go "$@" ;;
    esac
    for arg in "$@"; do
        case "$arg" in
            -f|--force|-y|--yes) go_go "$@" ;;
        esac
    done
    go_go "$@" -f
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

# --interval refreshes the Go top view. The wrapper operations do not parse
# it, so it is refused under its own name rather than as a provider selector.
refuse_view_option() {
    refuse "$1 refreshes the Go top view and is not an option of '$2' in the container; run 'urnet-tools $2' without it"
}

# Flags that take the following word as their value.
takes_value() {
    case "$1" in
        --unit|--user|--network|--network-id|--state-dir|--pid|--interval|--theme|--tag|--threshold|--window)
            return 0
            ;;
    esac
    return 1
}

# Selectors of the host Go client. They have no meaning inside the container.
host_selector() {
    case "$1" in
        --unit|--user|--network|--network-id|--state-dir|--pid)
            return 0
            ;;
    esac
    return 1
}

leading_selectors_only() {
    left=$1
    shift
    while [ "$left" -gt 0 ]; do
        opt=$1
        shift
        left=$((left - 1))
        case "$opt" in
            --unit|--user|--network|--network-id|--state-dir|--pid)
                [ "$left" -gt 0 ] || return 1
                shift
                left=$((left - 1))
                ;;
            --unit=*|--user=*|--network=*|--network-id=*|--state-dir=*|--pid=*|--no-logo) ;;
            *) return 1 ;;
        esac
    done
    return 0
}

go_proxy_with_leading_selectors() {
    left=$1
    shift
    tail_count=$(($# - left))
    i=$left
    while [ "$i" -gt 0 ]; do
        set -- "$@" "$1"
        shift
        i=$((i - 1))
    done
    if [ "$tail_count" -ge 2 ]; then
        cmd=$1
        shift
        case "$1" in
            -?*)
                rest_count=$((tail_count - 1))
                while [ "$rest_count" -gt 0 ]; do
                    set -- "$@" "$1"
                    shift
                    rest_count=$((rest_count - 1))
                done
                set -- "$cmd" "$@"
                ;;
            *)
                sub=$1
                shift
                rest_count=$((tail_count - 2))
                while [ "$rest_count" -gt 0 ]; do
                    set -- "$@" "$1"
                    shift
                    rest_count=$((rest_count - 1))
                done
                set -- "$cmd" "$sub" "$@"
                ;;
        esac
    fi
    go_go "$@"
}

# Options that only configure the Go live views.
view_option() {
    case "$1" in
        --interval)
            return 0
            ;;
    esac
    return 1
}

# The commands this container serves. The Go client's menu also lists install,
# lifecycle and host commands that the wrapper refuses here, so a bare help
# request answers from this list instead. `help <command>` still reaches the
# Go client, which owns the per-command pages.
container_help() {
    cat <<'EOF'
urnet-tools in this container

Provider:
  status                    health and live metrics of the provider
  auth <code>               authenticate the provider
  choose-network <api> <connect>
                            set the API and connect endpoints
  rename <name>             set the dashboard display name
  usage [graphs]            billable and control traffic
  sn-status [--json]        Subnet 25 status
  fleet wallet <subcommand> Top 200 payout wallet check (status, set, check, clear)
  extender [status|on|off]  extender role status and control
  top                       live full-screen view
  direct [on|off|status]    direct IP providing
  show-ip [on|off|status]   public IP on the dashboard label
  metrics [status|on|off|listen <ip:port|auto>]
                            Prometheus endpoint
  history [limit]           provider command audit trail
  config [--json]           provider settings with source and age
  diag                      capture a diagnostic profile bundle
  logs [N]                  recent provider logs
  version                   provider version

Proxies, sessions and settings:
  proxy <subcommand>        add, paste, clear, remove, remove-dead, scan, doctor,
                            refresh, health, traffic, trim, audit, ids,
                            exclude, summary, add-source, remove-source
  session save|load <file>  move the identity to another host
  set <key> [<value>|off]   runtime setting through the provider control socket
  get <key>                 show a runtime setting
  unset <key>               clear a runtime setting
  fast-auth [on|off|status] auth rate limiter bypass
  self-heal [on|off|status] automatic proxy self-healing
  optimize                  kernel and container hints

Updates:
  update [--tag TAG]        update the provider binary
  idle-update [--window S]  update in a quiet traffic window

Lifecycle commands run with docker (docker start, docker stop, docker
restart). `update` changes the provider binary in this container; replacing
the image is a separate operation. help <command> prints the Go client page
for that command.
EOF
    exit 0
}

container_idle_update_help() {
    cat <<'EOF'
Usage: urnet-tools idle-update [--threshold BYTES_PER_SECOND] [--window SECONDS]
Defaults: --threshold 5120, --window 300
Both options require non-negative integer values; --window is seconds.
EOF
    exit 0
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
        # Only a word consumed before the command word is part of the
        # leading prefix. A flag value after the command is dropped from the
        # label without touching the shift count.
        if [ "$leading" -eq 1 ]; then
            leading_count=$((leading_count + 1))
        fi
        continue
    fi
    case "$arg" in
        -h|--help)
            # Help before the command word is the root help, which answers
            # from the container menu. After it the flag belongs to the
            # command, and the Go client owns that page.
            if [ "$leading" -eq 1 ]; then
                container_help
            fi
            if [ "$command" = idle-update ]; then
                container_idle_update_help
            fi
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
        # A flag after the command word is not the subcommand, and neither is
        # the value of such a flag.
        case "$arg" in
            -?*)
                case "$arg" in
                    *=*) ;;
                    *)
                        if takes_value "$arg"; then
                            skip_value=1
                        fi
                        ;;
                esac
                ;;
            *) subcommand="$arg" ;;
        esac
    fi
done

route=wrapper
case "$command" in
    help|status|top|direct|usage|sn-status|rename|set-node-name|show-ip|ip-detect|ipdetect|history|metrics|diag|config|fleet|extender|wallet|baseline|autopilot|enforcement|dashboard|providers|default|get|show|unset|set|profile|smart-dialer)
        route=go
        ;;
    proxy)
        case "$subcommand" in
            paste|audit|scan|doctor|ids) route=go ;;
        esac
        ;;
esac

if [ "$route" = go ]; then
    # A bare `help` prints the container menu; `help <command>` keeps the Go
    # client, which owns the per-command pages.
    if [ "$command" = help ] && [ -z "$subcommand" ]; then
        if [ "$has_leading" -eq 1 ]; then
            refuse "$1 is not an option of 'help' in the container; run 'urnet-tools help' without it"
        fi
        container_help
    fi
    if [ "$command" = proxy ] && [ "$has_leading" -eq 1 ] && leading_selectors_only "$leading_count" "$@"; then
        go_proxy_with_leading_selectors "$leading_count" "$@"
    fi
    go_go_container "$@"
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
        has_equals=0
        case "$opt" in
            *=*)
                name="${opt%%=*}"
                value="${opt#*=}"
                has_equals=1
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
                [ "$command" = update ] || \
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                [ -n "$value" ] || \
                    refuse "$name requires a value; run 'urnet-tools $label' with $name <value>"
                [ -z "$carry_tag" ] || \
                    refuse "$name is repeated; run 'urnet-tools $label' with one $name"
                carry_tag="$value"
                ;;
            -f|--force)
                [ "$command" = session ] && [ "$subcommand" = load ] || \
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                [ "$has_equals" -eq 0 ] || \
                    refuse "$name does not take a value; run 'urnet-tools $label' with $name"
                carry_force=1
                ;;
            --threshold)
                [ "$command" = idle-update ] || \
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                [ -n "$value" ] || \
                    refuse "$name requires a value; run 'urnet-tools $label' with $name <value>"
                [ -z "$carry_threshold" ] || \
                    refuse "$name is repeated; run 'urnet-tools $label' with one $name"
                carry_threshold="$value"
                ;;
            --window)
                [ "$command" = idle-update ] || \
                    refuse "$name is not an option of '$label' in the container; run 'urnet-tools $label' without it"
                [ -n "$value" ] || \
                    refuse "$name requires a value; run 'urnet-tools $label' with $name <value>"
                [ -z "$carry_window" ] || \
                    refuse "$name is repeated; run 'urnet-tools $label' with one $name"
                carry_window="$value"
                ;;
            --interval)
                refuse_view_option "$name" "$label"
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
            if view_option "$name"; then
                refuse_view_option "$name" "$label"
            fi
            ;;
    esac
done

go_wrapper "$@"
