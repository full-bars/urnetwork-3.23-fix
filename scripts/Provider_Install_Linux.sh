#!/bin/sh
# urnet-tools: URnetwork provider manager
# Author: full-bars (GitHub), onlyinthe707 / "mesocyclone" (Discord)
# Based on: Ar Rakin, Ryan Mello (original)
# https://github.com/full-bars/urnetwork-3.23-fix

me="$0"
script_rundir="$(pwd)"

if [ "$me" = "sh" ] || [ "$me" = "bash" ] || [ "$me" = "zsh" ]; then
    me="urnet-tools"
fi

ensure_extender_cap ()
(
    [ "$(uname -s)" = Linux ] || return 0
    cap_file=$1
    cap_present() {
        command -v getcap >/dev/null 2>&1 || return 1
        getcap "$cap_file" 2>/dev/null | awk '
            { for (i=2; i<=NF; i++) {
                split($i, parts, "="); split(parts[1], caps, ",")
                for (c in caps) if (caps[c] == "cap_net_bind_service" && parts[2] ~ /e/ && parts[2] ~ /p/) found=1
            } } END { exit !found }'
    }
    # A file capability outside the bounding set makes exec fail with EPERM.
    # CAP_NET_BIND_SERVICE is bit 10: the 0x4 bit of the third hex digit from
    # the right of the CapBnd mask.
    cap_bindable() {
        [ -r /proc/self/status ] || return 0
        awk '/^CapBnd:/ { seen=1; h=$2; if (length(h) >= 3) ok = (substr(h, length(h) - 2, 1) ~ /[4-7cdefCDEF]/); else ok = 1 }
            END { if (!seen) exit 0; exit !ok }' /proc/self/status
    }
    if ! cap_bindable; then
        if cap_present; then
            # setcap -r clears the whole xattr; never erase other capabilities.
            if ! getcap "$cap_file" 2>/dev/null | awk '{ v=$NF; safe=(v == "cap_net_bind_service=ep" || v == "cap_net_bind_service+ep") } END { exit !safe }'; then
                printf "WARNING: blocked file has other capabilities or unrecognized flags; refusing to remove them\n" >&2
                return 1
            fi
            if ! command -v setcap >/dev/null 2>&1; then
                printf "WARNING: setcap tool not found; could not remove blocked file capability; provider may not start\n" >&2
                return 1
            fi
            if ! setcap_out=$(${SUDO:-} setcap -r "$cap_file" 2>&1) || cap_present; then
                if [ -n "$setcap_out" ]; then
                    printf "WARNING: setcap -r failed: %s\n" "$setcap_out" >&2
                fi
                printf "WARNING: could not remove blocked file capability; provider may not start\n" >&2
                return 1
            fi
        fi
        printf "WARNING: extender capability blocked by the process bounding set; check any existing file capabilities before starting\n" >&2
        return 0
    fi
    if cap_present; then
        return 0
    fi
    if command -v setcap >/dev/null 2>&1; then
        if setcap_err=$(${SUDO:-} setcap cap_net_bind_service=+ep "$cap_file" 2>&1) && cap_present; then
            return 0
        fi
        if [ -n "$setcap_err" ] && [ "${2:-}" != "quiet" ]; then
            printf "WARNING: setcap failed: %s\n" "$setcap_err" >&2
        fi
    fi
    # The install path passes "quiet": it explains the missing capability once, in
    # the extender notice, instead of printing the same warning twice.
    [ "${2:-}" = quiet ] && return 0
    quoted_file=$(printf '%s' "$cap_file" | sed "s/'/'\\\\''/g")
    printf "WARNING: extender capability missing or unverified; run: sudo setcap cap_net_bind_service=+ep '%s'\n" "$quoted_file" >&2
    return 0
)

# extender_ports_note prints the ports the extender uses, in plain terms: which
# one is required and which are optional. Only the extender needs them; the
# provider earns the same without any of them.
extender_ports_note ()
{
    printf '%s\n' \
        "  Ports the extender uses (the provider itself needs none of these):" \
        "    TCP 443   required. The extender cannot run without it. Allow it in your firewall and router." \
        "    UDP 443   optional. QUIC, an alternative path." \
        "    UDP 4053  optional. A DNS-style way in for networks that block the others. It answers DNS" \
        "              queries from anyone who can reach it (rate limited), so open it only if you want that." \
        "    UDP 53    optional. Used only if nothing else on this host is using it." \
        "  To check your firewall and open the ports, run: urnet-tools extender setup" \
        "  (it shows the exact commands and asks before changing anything)."
}

# extender_what_note says what the extender is and, first, that it does not touch
# earnings. It is a short block so it reads as a list, not a wall of text.
extender_what_note ()
{
    printf '%s\n' \
        "  It helps people in censored countries reach URnetwork through this host." \
        "  It relays only to URnetwork's own servers and does not change your earnings:" \
        "  the provider earns the same with it off." \
        "  Turn it off at any time: urnet-tools extender disable"
}

# report_extender_port says, at install time, what the extender will do on this
# host. The extender is ON by default, so this never asks a question: it prints
# whether TCP 443 (the port the platform must reach to list this host) is free or
# who holds it, and how to turn the extender off. It never fails the install.
# A listener that is this provider's own (an update keeps the old process up) is
# not blamed. Whether this user may bind 443 is handled by
# offer_extender_capability, which runs right after.
report_extender_port ()
(
    [ "$(uname -s)" = Linux ] || return 0
    provider_file=$1
    off_hint="To turn it off at any time: urnet-tools extender disable"
    if ! command -v ss >/dev/null 2>&1; then
        pr_info "Extender: on by default. Could not check whether TCP 443 is free (ss is not installed)."
        extender_what_note
    elif ! tcp_listeners=$(ss -ltnpH 'sport = :443' 2>/dev/null); then
        # a failed ss says nothing about the port: never call that "free"
        pr_info "Extender: on by default. Could not check whether TCP 443 is free (ss failed)."
        extender_what_note
    elif [ -z "$tcp_listeners" ]; then
        pr_info "Extender: on by default. TCP 443 is free."
        extender_what_note
    else
        holder=$(printf '%s\n' "$tcp_listeners" | sed -n 's/.*users:(("\([^"]*\)",pid=\([0-9]*\).*/\1 (pid \2)/p' | head -n 1)
        holder_pid=$(printf '%s' "$holder" | sed -n 's/.*(pid \([0-9]*\))$/\1/p')
        case "$holder" in
            "")
                pr_warn "Extender: TCP 443 is in use by another process (its name is hidden; run: sudo ss -ltnp 'sport = :443'). The extender needs 443, so it cannot run until that is freed. It keeps retrying and starts by itself once it is. $off_hint"
                ;;
            "urnetwork "*)
                # the name alone proves nothing: another program can be called
                # urnetwork. Prove it is this provider by its executable. An update
                # replaces the file, so a running old process reads "(deleted)".
                holder_exe=$(readlink -f "/proc/$holder_pid/exe" 2>/dev/null) || holder_exe=""
                holder_exe=${holder_exe% (deleted)}
                own_exe=$(readlink -f "$provider_file" 2>/dev/null) || own_exe=""
                if [ -z "$holder_exe" ]; then
                    pr_warn "Extender: TCP 443 is in use by $holder; could not confirm it is this provider (its executable is not readable). If it is not, the extender cannot run until 443 is freed; it keeps retrying and starts by itself once it is. $off_hint"
                elif [ "$holder_exe" = "$own_exe" ]; then
                    pr_info "Extender: already listening on TCP 443 from this provider. $off_hint"
                else
                    pr_warn "Extender: TCP 443 is in use by $holder, which is a different program ($holder_exe). The extender needs 443, so it cannot run until that is freed. It keeps retrying and starts by itself once it is. $off_hint"
                fi
                ;;
            *)
                pr_warn "Extender: TCP 443 is in use by $holder. The extender needs 443, so it cannot run until that is freed. It keeps retrying and starts by itself once it is. $off_hint"
                ;;
        esac
    fi
    # Where this user may bind 443 already (root, the capability is set, or
    # the sysctl threshold allows it), the extender can run now: say which
    # ports it uses. Otherwise offer_extender_capability prints the same note
    # after it fixes that.
    can_bind=1
    if [ "$(id -u 2>/dev/null)" != 0 ] && ! want_system_service; then
        can_bind=0
        if command -v getcap >/dev/null 2>&1; then
            case "$(getcap "$provider_file" 2>/dev/null)" in
                *cap_net_bind_service*) can_bind=1 ;;
            esac
        fi
        if [ "$can_bind" -eq 0 ]; then
            port_start_file="${URNETWORK_PORT_START_FILE:-/proc/sys/net/ipv4/ip_unprivileged_port_start}"
            if [ -r "$port_start_file" ]; then
                # cat, not read: dash reads a /proc sysctl file one byte at a time
                port_start="$(cat "$port_start_file" 2>/dev/null || true)"
                case "$port_start" in
                    ''|*[!0-9]*) ;;
                    *) [ "$port_start" -le 443 ] && can_bind=1 ;;
                esac
            fi
        fi
    fi
    [ "$can_bind" -eq 1 ] && extender_ports_note
    return 0
)

# offer_extender_capability fixes the one thing a non-root user cannot do alone:
# listen on TCP 443. Only the extender needs it; the provider is unaffected. It
# asks first. On a systemd host with sudo it sets up the system service, which
# grants the capability at every start, so an update cannot remove it (the
# caller runs setup_system_service when this returns 10). Everywhere else it
# offers a single `sudo setcap` on the provider file and verifies it.
# It never prompts without a terminal (the update timer, a container, FORCE=1):
# there it prints the command instead. Declining or failing never fails the
# install. A pipe or redirected output is never treated as interactive.
offer_extender_capability ()
(
    [ "$(uname -s)" = Linux ] || return 0
    provider_file=$1
    [ "$(id -u 2>/dev/null)" != 0 ] || return 0
    # the system service grants the capability at every start
    ! want_system_service || return 0
    if command -v getcap >/dev/null 2>&1; then
        case "$(getcap "$provider_file" 2>/dev/null)" in
            *cap_net_bind_service*) return 0 ;;
        esac
    fi
    # a low sysctl threshold already lets this user listen on TCP 443
    port_start_file="${URNETWORK_PORT_START_FILE:-/proc/sys/net/ipv4/ip_unprivileged_port_start}"
    if [ -r "$port_start_file" ]; then
        # cat, not read: dash reads a /proc sysctl file one byte at a time
        port_start="$(cat "$port_start_file" 2>/dev/null || true)"
        case "$port_start" in
            ''|*[!0-9]*) ;;
            *) [ "$port_start" -le 443 ] && return 0 ;;
        esac
    fi
    quoted_file=$(printf '%s' "$provider_file" | sed "s/'/'\\\\''/g")
    cmd="sudo setcap cap_net_bind_service=+ep '$quoted_file'"
    # The system service works only where systemd is init (not OpenRC, not a
    # container without systemd) and sudo can write the unit.
    system_ok=0
    if [ "${has_systemd:-0}" -eq 1 ] && [ "${has_openrc:-0}" -eq 0 ] &&
        [ -n "${systemd_booted_dir:-}" ] && [ -d "${systemd_booted_dir:-}" ] &&
        command -v sudo >/dev/null 2>&1; then
        system_ok=1
    fi
    system_why=""
    if [ "$system_ok" -eq 1 ] && system_unit_foreign; then
        system_ok=0
        system_why="The system service is not offered: a urnetwork system unit on this host is not ours."
    elif [ "$system_ok" -eq 1 ] && ! tool_supports_requests; then
        system_ok=0
        system_why="The system service is not offered: the installed urnet-tools is older and cannot control it without sudo."
    fi
    ext_tty=${extender_tty:-/dev/tty}
    pr_warn "Extender: not running yet. It needs TCP 443, and this user is not allowed to listen on that port. Only the extender needs this: the provider itself is not affected."
    [ -z "$system_why" ] || pr_info "%s" "$system_why"
    # Probe by OPENING the terminal: a readable /dev/tty node can still fail to open.
    # A subshell, not a brace group: a failed redirect on the special builtin ":"
    # makes a POSIX-mode shell (bash run as sh) exit instead of returning false.
    if [ "${FORCE:-0}" = "1" ] || [ ! -t 0 ] || [ ! -t 1 ] || ! ( : < "$ext_tty" ) 2>/dev/null || ! command -v sudo >/dev/null 2>&1; then
        if [ "$system_ok" -eq 1 ]; then
            pr_info "To allow it, run the installer once with --system:"
            pr_info "  curl -fSsL https://install.fullbars.xyz | sh -s -- install --system"
        else
            pr_info "To allow it, run once: $cmd"
        fi
        return 0
    fi
    if [ "$system_ok" -eq 1 ]; then
        printf '\n  I can set up the system service:\n      It runs the provider as you, not as root, and keeps TCP 443 allowed across updates.\n  This asks for your sudo password once. Run it now? [y/N] '
        ans=""
        read -r ans < "$ext_tty" || ans=""
        printf '\n'
        case "$ans" in
            [Yy]*)
                # ask for the password now: a sudo that fails here leaves the
                # plain user install, with nothing to undo
                if ! sudo true; then
                    pr_err "warning: sudo failed, so the system service is not set up. The provider runs normally."
                    return 0
                fi
                pr_info "Extender: setting up the system service. It runs the provider as you, not as root."
                return 10
                ;;
            *)
                pr_info "Skipped. The provider runs normally. To allow the extender later, run the installer with --system: curl -fSsL https://install.fullbars.xyz | sh -s -- install --system"
                ;;
        esac
        return 0
    fi
    printf '\n  I can allow it with one command:\n      %s\n  This asks for your sudo password once. Run it now? [y/N] ' "$cmd"
    ans=""
    read -r ans < "$ext_tty" || ans=""
    printf '\n'
    case "$ans" in
        [Yy]*)
            if sudo setcap cap_net_bind_service=+ep "$provider_file" && getcap "$provider_file" 2>/dev/null | grep -q cap_net_bind_service; then
                pr_info "Extender: port 443 is allowed. It takes effect when the provider next starts."
                extender_ports_note
                pr_info "An update replaces the provider file and removes this permission. The installer and urnet-tools update try to restore it, and tell you if they cannot."
            else
                pr_warn "Extender: setcap did not succeed, so port 443 is still blocked. The provider is unaffected. To try again, run: $cmd"
            fi
            ;;
        *)
            pr_info "Skipped. The provider runs normally. To allow the extender later, run: $cmd"
            ;;
    esac
    return 0
)

show_help ()
{
    echo "Usage: $me [options] <command>"
    echo "URNET_INSTALL_LINGER=sudo allows non-interactive sudo -n loginctl during install."
    echo ""
    echo "Core Commands:"
    echo "  start                   Start the provider"
    echo "  stop                    Stop the provider"
    echo "  restart [-y|-f]         Restart the provider (-y/-f to skip confirmation)"
    echo "  update                  Upgrade to the latest version"
    echo "  status                  Show provider service status"
    echo "  logs [all|dump|-i]      Stream logs (all=from start, dump=save to ~/urlogs.txt, -i=important only)"
    echo ""
    echo "Performance & Tuning:"
    echo "  turbo <v4|v8|off>       🚀  RAISE throughput limits for RAM-rich boxes"
    echo "  auto <on|off>            🧠  AUTO-TUNE detect hardware and pick best profile"
    echo "  eco <on|off>             🌿  ECO MODE GC-tuned for low-RAM systems"
    echo "  lowmode <on|off>         🧊  LOW-MEMORY reduced buffers for max RAM savings"
    echo "  ramlogs <on|off>         📝  RAM LOGS zero disk I/O logging"
    echo "  hot-restart <on|off>     ♻   reuse client_ids across restarts"
    echo "  optimize                 ⚡  Apply Golden Fleet OS/kernel limits"
    echo ""
    echo "Session:"
    echo "  session save <file>      💾  Export identity+proxy state (encrypted)"
    echo "  session load <file>      📥  Import identity+proxy state, then restart"
    echo ""
    echo "Proxy Management:"
    echo "  auth [<code>]            🔑  Authenticate (omit for interactive paste)"
    echo "  proxy add <file>         🌐  Bulk add proxies from a text file"
    echo "  proxy clear              🗑   Remove all configured proxies"
    echo "  proxy health             ❤   Show dead/degraded proxies + live event log"
    echo "  proxy traffic            📈  Real-time bandwidth & client session load"
    echo "  proxy refresh            🔄  Re-read configs and hot-reload proxies"
    echo "  proxy summary            📊  Fleet summary (sources, health, counts)"
    echo "  proxy remove-dead        💀  Interactively prune dead/degraded/failing"
    echo "  fast-auth [on|off]       ⚡  Bypass auth rate limiter without restart"
    echo "  self-heal [on|off]       🏥  Auto-regulate proxies (load gate + cleanup) (default: off)"
    echo "  set [<k> [<v>|off]]      ⚙   Show or change runtime tuning overrides"
    echo ""
    echo "Maintenance:"
    echo "  reinstall               Reinstall provider"
    echo "  uninstall               Uninstall provider"
    echo "  auto-update             Manage auto-update schedule (on/off, --interval daily|weekly|monthly)"
    echo "  auto-start              Toggle auto-start on login"
    echo ""
    echo "Global Options:"
    echo "  -h, --help              Show this help"
    echo "  -v, --version           Show running and installed versions"
    echo "  -t, --tag=TAG           Use a specific version for (re)install"
    echo "  -i, --install=[PATH]    Custom install path"
    echo "  -4, --ipv4              Force IPv4 for network requests"
    echo "  -f, --force             Skip confirmation prompts"
    echo "  -B, --no-modify-bashrc  Do not modify ~/.bashrc"
    echo "  --system                Install or reinstall: run the provider as a system service, as you,"
    echo "                          that may listen on TCP port 443 for the extender (asks for sudo once)"
    echo ""
    echo "Need help? Email support@fullbars.xyz or visit <https://github.com/full-bars/urnetwork-3.23-fix>"
}

get_arch ()
{
    if command -v arch > /dev/null; then
        arch="$(arch)"
    else
        arch="$(uname -m)"
    fi

    case "$arch" in
        i386|i686)
            arch=386
            ;;

        x86_64)
            arch=amd64
            ;;

        aarch64)
            arch=arm64
            ;;

        armv7l)
            arch=arm
            ;;
    esac

    echo "$arch"
}

operation=""
arch="$(get_arch)"
has_systemd=0
has_openrc=0
no_modify_bashrc=0
update_timer_oncalendar="Sun *-*-* 00:00:00 UTC"

# Release endpoints. Overridable so a test harness can serve the build under
# test (a branch build, a staged release) instead of whatever happens to be
# published — without that, any automated run of this installer exercises the
# last PUBLISHED release, never the code being changed.
#
# SECURITY: these redirect the entire trust chain, digests included, because the
# asset digests are read from the same API. That is the same exposure as
# URNET_INSTALL_URL above. A hostile environment can therefore make the install
# succeed against attacker-chosen binaries. This is a testing/CI seam, not a
# user-facing feature; do not document it.
api_base="${URNET_API_BASE:-https://api.github.com/repos/full-bars/urnetwork-3.23-fix}"
urnet_dl_base="${URNET_DL_BASE:-https://dl.fullbars.xyz}"
urnet_github_dl_base="${URNET_MIRROR_BASE:-https://github.com/full-bars/urnetwork-3.23-fix/releases/download}"

install_path="$HOME/.local/share/urnetwork-provider"
install_path_explicit=0
version_file="$install_path/.version"

# Canonical URL for re-running this installer in a freshly created user's context.
# Overridable via URNET_INSTALL_URL (e.g. to test a branch before it lands on main).
urnet_install_url="${URNET_INSTALL_URL:-https://raw.githubusercontent.com/full-bars/urnetwork-3.23-fix/refs/heads/main/scripts/Provider_Install_Linux.sh}"

# If no operation is specified and running as a one-off pipe (curl | sh),
# default to install. The installed urnet-tools binary is handled later
# (after arg parsing) by the empty-operation check.
if [ -z "$operation" ]; then
    operation="install"
fi

if command -v systemctl > /dev/null; then
    has_systemd=1
fi

# OpenRC detection (Alpine and friends): rc-service must be present and the
# host must show an OpenRC marker — /run/openrc on a booted host, or the
# openrc-run runner. This is INSTALL-TIME detection: the installer may run
# before the first OpenRC boot (e.g. provisioning a chroot) and the service it
# writes is meant to start at that boot. The urnet-tools RUNTIME backend
# requires /run/openrc instead, because rc-service refuses every action on a
# system OpenRC did not boot. Systemd wins when both somehow exist: the
# systemd branches below run first and are unchanged (Alpine itself ships no
# systemd package, so a systemctl binary on an OpenRC host is exotic).
if command -v rc-service > /dev/null 2>&1; then
    if [ -d /run/openrc ] || [ -x /sbin/openrc-run ] || [ -x /usr/sbin/openrc-run ]; then
        has_openrc=1
    fi
fi

# --- the system service (--system) -----------------------------------------
# A user service may not listen on a port below 1024, and the extender needs
# TCP 443. With --system the provider runs from a system unit instead: as this
# user, from this install, with the one capability CAP_NET_BIND_SERVICE. systemd
# grants it at every start, so it survives the updates that replace the binary
# (a setcap file capability would not). The update timer stays this user's. This
# user may not control a system service, so the installer adds one root path unit
# per action. Writing its request file makes it run one fixed command for
# urnetwork.service. The request files are this user's, in a directory only root
# can change, so none can be swapped for a link. Root runs only systemctl, sleep
# and rm, never this user's files, and never reads them.
system_service=0
system_unit_dir="/etc/systemd/system"
system_service_file="$system_unit_dir/urnetwork.service"
system_request_dir="/var/lib/urnetwork-requests"
system_request_verbs="restart start stop enable disable uninstall"
# urnet-tools writes this into each request. A tool that does not contain it
# cannot control the system service.
system_request_tag="urnet-tools-system-request-1"
# where root units take systemctl from: never from this user's PATH
system_systemctl_dirs="/usr/bin /bin"
# seconds to wait for the system service to do what was asked
system_wait_limit=120
# present when systemd is the init system
systemd_booted_dir="/run/systemd/system"
system_unit_marker="# Installed by urnet-tools --system"

# $1: the action. The file whose change makes its root path unit run it.
system_request_file ()
{
    echo "$system_request_dir/$1-request"
}

# whether urnetwork.service is this script's system unit for this user. When
# the script runs as root the owner is the invoking user in actual_user.
system_unit_ours ()
{
    [ -f "$system_service_file" ] &&
        [ "$(head -n1 "$system_service_file" | cut -d. -f1)" = "$system_unit_marker" ] &&
        [ "$(sed -n 's/^User=//p' "$system_service_file" | head -n1)" = "${actual_user:-$(id -un)}" ]
}

# whether a unit file the installer would write is there and is not ours: another
# user's system service, or a file somebody else wrote
system_unit_foreign ()
{
    if [ -e "$system_service_file" ] || [ -L "$system_service_file" ]; then
        system_unit_ours || return 0
    fi
    for foreign_verb in $system_request_verbs; do
        for foreign_file in "$system_unit_dir/urnetwork-$foreign_verb.path" "$system_unit_dir/urnetwork-$foreign_verb.service"; do
            [ -e "$foreign_file" ] || [ -L "$foreign_file" ] || continue
            [ "$(head -n1 "$foreign_file")" = "$system_unit_marker" ] || return 0
        done
    done
    return 1
}

# prints the systemctl that root units run
root_systemctl ()
{
    for systemctl_dir in $system_systemctl_dirs; do
        if [ -x "$systemctl_dir/systemctl" ]; then
            echo "$systemctl_dir/systemctl"
            return 0
        fi
    done
    return 1
}

# whether the installed urnet-tools controls the system service through the
# request files
tool_supports_requests ()
{
    grep -a -q -F -- "$system_request_tag" "$install_path/bin/urnet-tools" 2>/dev/null
}

# a release older than this script has a urnet-tools that needs sudo for every
# action on a system service: leave the provider as a user service then
drop_system_service_for_old_tool ()
{
    [ "$system_service" -eq 1 ] || return 0
    ! tool_supports_requests || return 0
    system_service=0
    pr_err "warning: --system is not set up. The installed urnet-tools is older and cannot control a system service without sudo."
    pr_err "The provider is installed as before. Run the installer with --system again after the next release."
}

# whether the provider runs (or will run) as the system service: asked for with
# --system, or already installed so by this script for this user
want_system_service ()
{
    [ "$system_service" -eq 1 ] || system_unit_ours
}

# runs a command as root: directly as root, else through sudo
as_root ()
{
    if [ "$(id -u)" -eq 0 ]; then
        "$@"
    else
        sudo "$@"
    fi
}

# $1: the user. Prints the system unit. The [Service] lines match the user unit
# (notify for HotSwap, the SIGPIPE restart) plus the one capability.
render_system_service ()
{
    cat <<EOF
$system_unit_marker. Remove with: urnet-tools uninstall
[Unit]
Description=URnetwork Provider
Wants=network-online.target
After=network-online.target

[Service]
# HotSwap needs notify and NotifyAccess=all to transfer MainPID.
# All supported providers send READY=1 at the startup barrier.
Type=notify
NotifyAccess=all
User=$1
Environment="HOST_HOSTNAME=$(hostname)"
ExecStart=$install_path/bin/urnetwork provide
Restart=on-failure
RestartForceExitStatus=SIGPIPE
RestartSec=5
# the one privilege the extender needs: to listen on ports below 1024 (TCP 443)
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=yes

[Install]
WantedBy=multi-user.target
EOF
}

# $1: the action
render_system_request_path ()
{
    cat <<EOF
$system_unit_marker
[Unit]
Description=Watch for a urnet-tools $1 request for the URnetwork Provider

[Path]
PathChanged=$(system_request_file "$1")

[Install]
WantedBy=multi-user.target
EOF
}

# $1: the action, $2: the absolute path of systemctl. ConditionFileNotEmpty keeps
# a deleted or emptied request file from running anything. The sleep runs the
# command at most once a second however often the file is written, and the
# command then covers every write made while it slept.
render_system_request_service ()
{
    cat <<EOF
$system_unit_marker
[Unit]
Description=Run a urnet-tools $1 request for the URnetwork Provider
ConditionFileNotEmpty=$(system_request_file "$1")
StartLimitIntervalSec=0

[Service]
Type=oneshot
ExecStartPre=/bin/sleep 1
EOF
    case "$1" in
        restart)
            echo "ExecStartPre=-$2 reset-failed urnetwork.service"
            echo "ExecStart=$2 --no-block try-restart urnetwork.service"
            ;;
        start)
            echo "ExecStartPre=-$2 reset-failed urnetwork.service"
            echo "ExecStart=$2 --no-block start urnetwork.service"
            ;;
        stop)
            echo "ExecStart=$2 --no-block stop urnetwork.service"
            ;;
        disable | enable)
            echo "ExecStart=$2 $1 urnetwork.service"
            ;;
        uninstall)
            paths=""
            files="$system_service_file"
            for name in $system_request_verbs; do
                paths="$paths urnetwork-$name.path"
                files="$files $system_unit_dir/urnetwork-$name.path $system_unit_dir/urnetwork-$name.service"
            done
            echo "ExecStart=$2 disable --now urnetwork.service"
            echo "ExecStart=$2 disable --now$paths"
            echo "ExecStart=/bin/rm -f $files"
            echo "ExecStart=/bin/rm -rf $system_request_dir"
            echo "ExecStart=$2 daemon-reload"
            ;;
    esac
}

# prints the provider's process id under the system service
system_main_pid ()
{
    systemctl show -p MainPID --value urnetwork.service 2>/dev/null
}

# $1: active or inactive, $2: a process id the service must no longer have.
# Waits for the system service to get there, system_wait_limit seconds at most.
system_wait ()
{
    system_waited=0
    while :; do
        # one call for both: read separately, a restart between them shows the
        # old active state with pid 0, which looks like a new process
        system_info="$(systemctl show -p ActiveState -p MainPID urnetwork.service 2>/dev/null)"
        system_state="$(printf '%s\n' "$system_info" | sed -n 's/^ActiveState=//p')"
        system_pid="$(printf '%s\n' "$system_info" | sed -n 's/^MainPID=//p')"
        case "$system_pid" in
            ''|*[!0-9]*) system_pid=0 ;;
        esac
        case "$1:$system_state" in
            active:active)
                if [ "$system_pid" -ne 0 ]; then
                    if [ -z "${2:-}" ] || [ "$system_pid" != "$2" ]; then
                        return 0
                    fi
                fi
                ;;
            inactive:inactive | inactive:failed)
                return 0
                ;;
            active:failed)
                # may be left over from before the request
                [ "$system_waited" -lt 10 ] || return 1
                ;;
        esac
        [ "$system_waited" -lt "$system_wait_limit" ] || return 1
        sleep 1
        system_waited=$((system_waited + 1))
    done
}

# $1: start, stop or restart. Root runs systemctl. This user writes the request
# file, waits for the result and empties the file again, so it cannot run later.
# An older install has no unit for the action: that needs sudo.
system_service_request ()
{
    system_action="$1"
    [ "$system_action" != restart ] || system_action=try-restart
    if [ "$(id -u)" -eq 0 ] || [ ! -f "$system_unit_dir/urnetwork-$1.path" ]; then
        as_root systemctl "$system_action" urnetwork.service
        return $?
    fi

    system_old_pid=""
    if [ "$1" = restart ]; then
        # only a running provider is restarted
        case "$(systemctl is-active urnetwork.service 2>/dev/null)" in
            active | activating | reloading) ;;
            *) return 0 ;;
        esac
        system_old_pid="$(system_main_pid)"
    fi

    system_request="$(system_request_file "$1")"
    echo "$system_request_tag $(date +%s)" > "$system_request" || return 1

    system_target=active
    [ "$1" != stop ] || system_target=inactive
    if [ "$system_target" = inactive ]; then
        system_wait_what=stop
    else
        system_wait_what=start
    fi
    pr_info "Waiting for urnetwork.service to %s (up to %s s)" "$system_wait_what" "$system_wait_limit"
    system_result=0
    system_wait "$system_target" "$system_old_pid" || system_result=1
    : > "$system_request"
    return "$system_result"
}

# restarts a running provider
system_service_restart ()
{
    system_service_request restart
}

# takes back what this run of system_install changed, so a partial install does
# not leave the system unit in charge. Uses system_tmp, system_installed,
# system_requested and system_files.
system_rollback ()
{
    [ "${system_installed:-0}" -eq 1 ] || return 0

    if [ ! -e "$system_tmp/old/urnetwork.service" ]; then
        # there was no system service before this run: stop and remove it, the
        # unit that claims the provider first
        if [ "$system_requested" -eq 1 ]; then
            system_service_request stop > /dev/null 2>&1
        fi
        if [ -e "$system_service_file" ]; then
            as_root systemctl disable --now urnetwork.service > /dev/null 2>&1
            as_root rm -f "$system_service_file"
        fi
        for verb in $system_request_verbs; do
            [ ! -e "$system_unit_dir/urnetwork-$verb.path" ] ||
                as_root systemctl disable --now "urnetwork-$verb.path" > /dev/null 2>&1
        done
    fi

    for file in $system_files; do
        if [ -e "$system_tmp/old/$file" ]; then
            as_root install -m 644 "$system_tmp/old/$file" "$system_unit_dir/$file"
        elif [ -e "$system_unit_dir/$file" ]; then
            as_root rm -f "$system_unit_dir/$file"
        fi
    done

    if [ ! -e "$system_tmp/old/urnetwork.service" ]; then
        as_root rm -rf "$system_request_dir"
    fi

    as_root systemctl daemon-reload

    # a dropped terminal can leave sudo unable to ask for the password: the
    # new install's uninstall path unit is root's and the request file is
    # this user's, so it can remove the units that were just installed
    if [ ! -e "$system_tmp/old/urnetwork.service" ]; then
        system_left=0
        for file in $system_files; do
            [ ! -e "$system_unit_dir/$file" ] || system_left=1
        done
        system_rollback_request="$(system_request_file uninstall)"
        if [ "$system_left" -eq 1 ] &&
            [ -f "$system_unit_dir/urnetwork-uninstall.path" ] &&
            systemctl is-active --quiet urnetwork-uninstall.path 2>/dev/null &&
            [ -w "$system_rollback_request" ]; then
            if echo "$system_request_tag $(date +%s)" > "$system_rollback_request"; then
                system_rollback_waited=0
                while [ "$system_left" -eq 1 ] && [ "$system_rollback_waited" -lt "$system_wait_limit" ]; do
                    sleep 1
                    system_rollback_waited=$((system_rollback_waited + 1))
                    system_left=0
                    for file in $system_files; do
                        [ ! -e "$system_unit_dir/$file" ] || system_left=1
                    done
                done
                if [ "$system_left" -eq 1 ]; then
                    : > "$system_rollback_request" 2>/dev/null || true
                fi
            fi
        fi
    fi

    if [ ! -e "$system_tmp/old/urnetwork.service" ] && [ -e "$system_service_file" ]; then
        pr_err "Could not remove the new system service. Run: sudo systemctl disable --now urnetwork.service; sudo rm -f %s %s/urnetwork-*; sudo systemctl daemon-reload" "$system_service_file" "$system_unit_dir"
    fi
}

# The system unit is written from scratch, so the user unit's drop-ins stop
# applying: a state directory, a proxy or a memory limit set there is gone. They
# are named, never copied, because root would then run settings that any program
# of this user can write.
warn_dropped_dropins ()
{
    dropins_found=0
    for dropin in "$systemd_service.d"/*.conf; do
        [ -f "$dropin" ] || continue
        if [ "$dropins_found" -eq 0 ]; then
            dropins_found=1
            pr_warn "The system service does not use the drop-in settings of the old user service:"
        fi
        pr_warn "    %s" "$dropin"
    done
    [ "$dropins_found" -eq 1 ] || return 0
    pr_warn "If one of them sets a state directory, the provider now uses another login. To keep a setting, review the file, then copy it with sudo to %s/urnetwork.service.d/ and run: sudo systemctl daemon-reload && sudo systemctl restart urnetwork.service" "$system_unit_dir"
}

# the steps of setup_system_service. Everything that needs root comes first, and
# the user unit is removed only once the system service has replaced it.
system_install ()
{
    service_user="$(id -un)"
    if ! { mkdir "$system_tmp/new" "$system_tmp/old" &&
        render_system_service "$service_user" > "$system_tmp/new/urnetwork.service"; }; then
        pr_err "Could not write the system service"
        return 1
    fi

    system_files=""
    system_paths=""
    for verb in $system_request_verbs; do
        if ! { render_system_request_path "$verb" > "$system_tmp/new/urnetwork-$verb.path" &&
            render_system_request_service "$verb" "$system_systemctl" > "$system_tmp/new/urnetwork-$verb.service"; }; then
            pr_err "Could not write the system service"
            return 1
        fi
        system_files="$system_files urnetwork-$verb.path urnetwork-$verb.service"
        system_paths="$system_paths urnetwork-$verb.path"
    done
    # last: until it is there, the provider is not the system service's
    system_files="$system_files urnetwork.service"

    system_was_active=0
    if system_unit_ours && systemctl is-active --quiet urnetwork.service 2>/dev/null; then
        system_was_active=1
    fi

    system_changed=0
    for file in $system_files; do
        cmp -s "$system_tmp/new/$file" "$system_unit_dir/$file" || system_changed=1
        [ ! -e "$system_unit_dir/$file" ] || cp "$system_unit_dir/$file" "$system_tmp/old/$file" || return 1
    done

    system_missing=0
    for verb in $system_request_verbs; do
        [ -w "$(system_request_file "$verb")" ] || system_missing=1
    done

    if [ "$system_changed" -eq 1 ] || [ "$system_missing" -eq 1 ]; then
        if [ "$(id -u)" -ne 0 ]; then
            pr_info "Installing the system service needs sudo once (it runs the provider as %s, not as root)" "$service_user"
        fi

        if ! as_root install -d -m 755 "$system_request_dir"; then
            pr_err "Could not create %s" "$system_request_dir"
            return 1
        fi
        system_installed=1
    fi

    # empty request files, before the path units watch them: a request left from
    # before must not run
    for verb in $system_request_verbs; do
        request="$(system_request_file "$verb")"
        if [ -w "$request" ]; then
            : > "$request" || return 1
        elif ! as_root install -m 644 -o "$service_user" /dev/null "$request"; then
            pr_err "Could not write %s" "$request"
            return 1
        fi
    done

    if [ "$system_changed" -eq 1 ]; then
        pr_info "Installing urnetwork.service in %s" "$system_unit_dir"
        for file in $system_files; do
            if ! as_root install -m 644 "$system_tmp/new/$file" "$system_unit_dir/$file"; then
                pr_err "Could not install the system service"
                return 1
            fi
        done
    fi

    # an unchanged install that is already on needs no sudo
    system_ready=0
    if [ "$system_changed" -eq 0 ] && [ "$system_missing" -eq 0 ]; then
        system_ready=1
        for unit in $system_paths; do
            systemctl is-active --quiet "$unit" 2>/dev/null || system_ready=0
        done
    fi

    if [ "$system_ready" -eq 0 ]; then
        # shellcheck disable=SC2086
        if ! as_root systemctl daemon-reload ||
            ! as_root systemctl enable --now $system_paths > /dev/null 2>&1; then
            pr_err "Could not turn on the system service's request units"
            return 1
        fi

        # like the user unit, the system unit is enabled at install and started
        # by the operator once the provider is signed in
        if ! as_root systemctl enable urnetwork.service > /dev/null 2>&1; then
            pr_err "warning: Could not enable urnetwork.service to start at boot"
        fi

        # the update timer is the user's: without lingering it stops at logout
        if command -v loginctl > /dev/null &&
            [ "$(loginctl show-user "$service_user" -p Linger --value 2>/dev/null)" != yes ] &&
            ! as_root loginctl enable-linger "$service_user" > /dev/null 2>&1; then
            pr_err "warning: Could not enable lingering. Automatic updates stop when you log out. Run: sudo loginctl enable-linger %s" "$service_user"
        fi
    fi

    # stop the user unit: two would mine one identity. Its file stays for now.
    if [ -f "$systemd_service" ] && [ "$has_systemd" -eq 1 ]; then
        systemctl --user disable --now urnetwork.service > /dev/null 2>&1

        if systemctl --user is-active --quiet urnetwork.service 2>/dev/null; then
            pr_err "Could not stop the user's urnetwork.service; stop it and run this again"
            return 1
        fi
    fi

    # a provider that ran moves over, and one already on the system service is
    # restarted on the new binary and unit
    system_start=""
    if [ "${user_unit_was_active:-0}" -eq 1 ]; then
        system_start=start
    elif [ "$system_was_active" -eq 1 ]; then
        system_start=restart
    fi
    if [ -n "$system_start" ]; then
        system_requested=1
        if ! system_service_request "$system_start"; then
            pr_err "The system urnetwork.service did not become active. See: journalctl -u urnetwork"
            return 1
        fi
    fi

    # the system service is active and in charge now: an interrupt from here
    # keeps it rather than rolling back to the old user unit
    system_took_over=1
    if [ -f "$systemd_service" ]; then
        rm -f "$systemd_service"

        if [ "$has_systemd" -eq 1 ]; then
            systemctl --user daemon-reload
            systemctl --user reset-failed urnetwork.service > /dev/null 2>&1
        fi

        pr_info "Replaced the user's urnetwork.service with the system service"
        warn_dropped_dropins
    fi

    return 0
}

# A system service that was running before this run goes back to the binary it
# ran, when the new one did not come up. system_rollback restored its units.
restore_system_binary ()
{
    [ "${system_was_active:-0}" -eq 1 ] || return 0
    # a backup this run did not make belongs to an older install
    [ "${provider_swap_pending:-0}" -eq 1 ] || return 0
    [ -f "$install_path/bin/urnetwork.old" ] || return 0

    if ! ${SUDO:-} mv -f "$install_path/bin/urnetwork.old" "$install_path/bin/urnetwork"; then
        pr_err "Could not restore the previous binary; it is at %s" "$install_path/bin/urnetwork.old"
        return 1
    fi
    binary_restored=1
    ensure_extender_cap "$install_path/bin/urnetwork" || { pr_warn "The restored provider could not keep TCP 443; run the installer again"; }
    if as_root systemctl restart urnetwork.service; then
        pr_info "Restored the previous binary and restarted the system service"
    else
        pr_err "Restored the previous binary; start it with: sudo systemctl restart urnetwork.service"
        return 1
    fi
}

# Installs the system units and takes the provider over from the user unit. Asks
# for sudo when not root. user_unit_was_active holds the user unit's state from
# before the install stopped it. On failure the user unit is still in place.
setup_system_service ()
{
    if ! command -v systemctl > /dev/null || [ ! -d "$systemd_booted_dir" ]; then
        pr_err "--system needs systemd as the init system, and this system doesn't run it"
        return 1
    fi

    if [ "$(id -u)" -ne 0 ] && ! command -v sudo > /dev/null; then
        pr_err "--system needs root once to install the system service, and there is no sudo here"
        pr_err "Run this again as root, or without --system"
        return 1
    fi

    if system_unit_foreign; then
        pr_err "A urnetwork system unit in %s was not installed by this installer for %s. It stays as it is." "$system_unit_dir" "$(id -un)"
        return 1
    fi

    if ! system_systemctl="$(root_systemctl)"; then
        pr_err "--system needs systemctl in /usr/bin or /bin"
        return 1
    fi

    system_tmp="$(mktemp -d)" || {
        pr_err "Could not write the system service"
        return 1
    }
    system_installed=0
    system_requested=0
    system_status=0
    if ! system_install; then
        system_rollback
        system_installed=0
        system_status=1
    fi
    rm -rf "$system_tmp"
    return "$system_status"
}

# puts back the user service this run stopped, so a failed system setup or an
# interrupt leaves the provider running as before, and enabled after a reboot
restore_user_service ()
{
    [ "${user_unit_stopped:-0}" -eq 1 ] || return 0
    if [ ! -f "$systemd_service" ]; then
        pr_err "The user service file is missing. Run the installer again to restore it."
        return 1
    fi
    if [ -e "$system_service_file" ] && [ "${has_systemd:-0}" -eq 1 ]; then
        system_enabled="$(systemctl is-enabled urnetwork.service 2>/dev/null || true)"
        if [ "$system_enabled" != disabled ]; then
            pr_err "The user service is left off because the system service is still installed and enabled. Remove it first: sudo systemctl disable --now urnetwork.service; sudo rm -f %s %s/urnetwork-*; sudo systemctl daemon-reload" "$system_service_file" "$system_unit_dir"
            return 1
        fi
    fi
    if [ "${has_systemd:-0}" -eq 1 ]; then
        restore_status=0
        systemctl --user daemon-reload > /dev/null 2>&1 || {
            pr_err "Could not reload user services. Run: systemctl --user daemon-reload"
            restore_status=1
        }
        systemctl --user enable urnetwork.service > /dev/null 2>&1 || {
            pr_err "Could not enable the user service. Run: systemctl --user enable urnetwork.service"
            restore_status=1
        }
        if [ "${user_unit_was_active:-0}" -eq 1 ]; then
            systemctl --user start urnetwork.service > /dev/null 2>&1 || {
                pr_err "Could not start the user service. Run: systemctl --user start urnetwork.service"
                restore_status=1
            }
        fi
        systemctl --user enable --now urnetwork-update.timer > /dev/null 2>&1 || {
            pr_err "Could not restore the update timer. Run: systemctl --user enable --now urnetwork-update.timer"
            restore_status=1
        }
        return "$restore_status"
    fi
    pr_err "Could not restore the user service without systemd. Run: systemctl --user enable --now urnetwork.service"
    return 1
}

# starts the OpenRC service this run stopped
start_stopped_openrc ()
{
    rc-service urnetwork start && return 0
    pr_err "The provider is stopped. Start it with: rc-service urnetwork start"
    return 1
}

# puts the previous binary back when this run already replaced it
restore_swapped_binary ()
{
    # a backup this run did not make belongs to an older install
    [ "${provider_swap_pending:-0}" -eq 1 ] && [ -f "$install_path/bin/urnetwork.old" ] || return 0
    if ! ${SUDO:-} mv -f "$install_path/bin/urnetwork.old" "$install_path/bin/urnetwork"; then
        pr_err "Could not restore the previous binary; it is at %s" "$install_path/bin/urnetwork.old"
        return 1
    fi
    ensure_extender_cap "$install_path/bin/urnetwork" || { pr_warn "The restored provider could not keep TCP 443; run the installer again"; }
}

# Runs on every exit of the install. provider_start_due is 1 from the moment the
# service is stopped until the install starts it, so an exit in between (a full
# disk, a failed setup step) does not leave the provider down.
restart_stopped_provider ()
{
    if [ "${has_systemd:-0}" -eq 0 ] && [ "${has_openrc:-0}" -eq 1 ]; then
        openrc_restore_update_entry
    fi
    [ "${provider_start_due:-0}" -eq 1 ] || return 0
    provider_start_due=0
    if ! restore_swapped_binary; then
        if [ "${has_systemd:-0}" -eq 1 ]; then
            pr_err "The install did not finish. The service is left stopped. Put %s back as bin/urnetwork, then run: systemctl --user start urnetwork.service" "$install_path/bin/urnetwork.old"
        else
            pr_err "The install did not finish. The service is left stopped. Put %s back as bin/urnetwork, then run: rc-service urnetwork start" "$install_path/bin/urnetwork.old"
        fi
        return 0
    fi
    if [ "${has_systemd:-0}" -eq 1 ]; then
        restore_user_service || return 0
    else
        start_stopped_openrc || return 0
    fi
    pr_info "The install did not finish. The provider service was put back."
}

# runs on HUP, INT or TERM while the install runs
install_interrupted ()
{
    trap '' HUP INT TERM
    if [ "${provider_restarted:-0}" -eq 1 ]; then
        pr_err "Install interrupted. The provider already runs the new version; run the installer again to finish."
        exit 1
    fi
    if [ "${system_installed:-0}" -eq 1 ] && [ "${system_took_over:-0}" -eq 0 ]; then
        system_rollback
    fi
    if [ -n "${system_tmp:-}" ]; then
        rm -rf "$system_tmp"
        system_tmp=""
    fi
    restore_failed=0
    binary_failed=0
    if [ "${provider_start_due:-0}" -eq 1 ]; then
        restore_swapped_binary || binary_failed=1
        if [ "${has_systemd:-0}" -eq 0 ]; then
            start_stopped_openrc || binary_failed=1
        fi
        # done here: the exit trap has nothing left to start
        provider_start_due=0
    fi
    if [ "${system_took_over:-0}" -eq 0 ]; then
        # a system service that ran before this install goes back to its binary
        restore_system_binary || binary_failed=1
        restore_user_service || restore_failed=1
    fi
    if [ "${system_took_over:-0}" -eq 1 ]; then
        pr_err "Install interrupted. The system service stays in place."
    elif [ "$binary_failed" -eq 1 ]; then
        pr_err "Install interrupted. The provider could not be fully restored; see the messages above."
    elif [ "$restore_failed" -eq 0 ]; then
        pr_err "Install interrupted. The provider stays as it was."
    else
        pr_err "Install interrupted. The user service or update timer could not be restored; see the commands above."
    fi
    exit 1
}

# --- service control that works on BOTH backends --------------------------
# Every toggle (ramlogs, lowmode, ecomode, turbomode, automode, hotrestart) and
# the lifecycle verbs end in "restart the provider". That call was hardcoded to
# `systemctl --user`, which does not exist on an OpenRC host, so the command
# appeared to succeed while the service kept running the old configuration.
# These helpers dispatch on the detected backend instead.
#
# A stopped OpenRC service is named plainly: rc-service refuses to "restart"
# something that is not running, so restart is modelled as stop-then-start when
# the service is down (which is also what a user means by it).
urnetwork_service_restart ()
{
    if [ "$has_openrc" -eq 1 ] && [ -f /etc/init.d/urnetwork ]; then
        rc-service urnetwork restart 2>/dev/null && return 0
        # Not running: rc-service restart fails on a stopped service.
        rc-service urnetwork start 2>/dev/null && return 0
        return 1
    fi
    if system_unit_ours; then
        if ! systemctl is-active --quiet urnetwork.service; then
            system_service_request start
            return $?
        fi
        system_service_restart
        return $?
    fi
    systemctl --user restart urnetwork.service
}

urnetwork_service_start ()
{
    if [ "$has_openrc" -eq 1 ] && [ -f /etc/init.d/urnetwork ]; then
        rc-service urnetwork start
        return $?
    fi
    if system_unit_ours; then
        system_service_request start
        return $?
    fi
    systemctl --user start urnetwork.service
}

urnetwork_service_stop ()
{
    if [ "$has_openrc" -eq 1 ] && [ -f /etc/init.d/urnetwork ]; then
        rc-service urnetwork stop
        return $?
    fi
    if system_unit_ours; then
        system_service_request stop
        return $?
    fi
    systemctl --user stop urnetwork.service
}

urnetwork_service_is_active ()
{
    if [ "$has_openrc" -eq 1 ] && [ -f /etc/init.d/urnetwork ]; then
        rc-service urnetwork status 2>/dev/null | grep -q started
        return $?
    fi
    if system_unit_ours; then
        systemctl is-active --quiet urnetwork.service
        return $?
    fi
    systemctl --user is-active --quiet urnetwork.service
}

# urnetwork_service_restart_hint prints the command a user should run, for the
# informational messages that tell someone how to apply a change by hand.
urnetwork_service_restart_hint ()
{
    if [ "$has_openrc" -eq 1 ] && [ -f /etc/init.d/urnetwork ]; then
        echo "rc-service urnetwork restart"
    elif system_unit_ours; then
        echo "urnet-tools restart"
    else
        echo "systemctl --user restart urnetwork.service"
    fi
}

pr_err ()
{
    argv0="$me"
    fmt="$1"
    shift

    if [ -t 2 ]; then
        argv0="\033[1m$me\033[0m"
    fi

    if [ -n "$operation" ]; then
        argv0="$argv0: $operation"
    fi

    # shellcheck disable=SC2059
    if [ $# -eq 0 ]; then
        printf "%b: %s\n" "$argv0" "$fmt" >&2
    else
        printf "%b: $fmt\n" "$argv0" "$@" >&2
    fi
}

pr_info ()
{
    argv0="$me"
    fmt="$1"
    shift

    if [ -t 1 ]; then
        argv0="\033[1m$me\033[0m"
    fi

    if [ -n "$operation" ]; then
        argv0="$argv0: $operation"
    fi

    # shellcheck disable=SC2059
    if [ $# -eq 0 ]; then
        printf "%b: %s\n" "$argv0" "$fmt"
    else
        printf "%b: $fmt\n" "$argv0" "$@"
    fi
}

pr_warn ()
{
    argv0="\033[1;33m$me\033[0m"
    fmt="$1"
    shift

    if [ -n "$operation" ]; then
        argv0="$argv0: $operation"
    fi

    # shellcheck disable=SC2059
    if [ $# -eq 0 ]; then
        printf "%b: %s\n" "$argv0" "$fmt"
    else
        printf "%b: $fmt\n" "$argv0" "$@"
    fi
}

# install_logo draws the URnetwork wordmark at the start of an interactive
# install. The artwork is embedded because the installer runs before anything
# is downloaded, and it is drawn in block characters in the default
# foreground, so it needs no color support and NO_COLOR changes nothing.
# An unattended run (FORCE=1), output that is not a terminal, and a terminal
# narrower than the artwork all keep the output the installer printed before.
install_logo ()
{
    [ "${FORCE:-0}" = "1" ] && return 0
    [ -t 1 ] || return 0
    # The width is read inside a command substitution, where stdout is a pipe.
    # Keep the real stdout on descriptor 7 so the size comes from the terminal
    # that will show the artwork, which is not always the controlling terminal.
    exec 7>&1
    logo_width="$(install_logo_columns)"
    exec 7>&-
    [ "$logo_width" -ge 82 ] || return 0
    cat <<'URNETWORK_WORDMARK'

▗▟███▄  ▐█▌     ▟█ ▐███████▙▖                ▗▄█                         ███
███████ ▐█▌     ██ ▐█▌    ▝▜█  ▄▄▄▄█▄ ▗▄██▄▖▗▟██▙▄▄▄ ▄▄▄▗▄▄▖▄▄██▄▖ ▄▄▄▄▙▖███ ▄▄▖
▜█████▛ ▐█▌     ██ ▐█▙▄▄▄▄▄██  ██▛▜██ ██▛▜██▞▜██▀▐██▗███▐██▐██▛▜██ ██▛██▌███▟██▘
 ▝▀▀▀▘  ▐█▌     ██ ▐█▛▀▀▀▜█▙   ██▌▐██▐██████▌▐██  ██████▟██▐██▌▐██ ██▌██▌█████▌
        ▐█▙    ▗██ ▐█▌    ▝▜█  ██▌▐██▝██▌▐██▖▐██▖ ▜███▐███▌▐██▌▟██ ██▌   ███▜██▖
         ▝▜█████▀  ▐█▌     ▐█  ██▌▐██ ▀████▀ ▝███ ▐███ ███▘ ▀████▀ ██▌   ███▝██▙
URNETWORK_WORDMARK
}

# install_logo_tty_size prints the terminal's "rows columns": first the one
# behind descriptor 7 (the saved stdout, see install_logo), then the
# controlling terminal. It fails when there is neither. A function of its own so
# the test suite can stand in for the terminal.
install_logo_tty_size ()
{
    stty size 2>/dev/null <&7 || stty size 2>/dev/null </dev/tty
}

# install_logo_columns reports the terminal width. COLUMNS is what an
# interactive shell already holds, and stty covers the case where it is not
# exported. Anything unreadable reports 0, which prints no artwork.
install_logo_columns ()
{
    logo_cols="${COLUMNS:-}"
    if [ -z "$logo_cols" ]; then
        # No stdout test here: this runs inside a command substitution, where
        # stdout is a pipe. install_logo has already checked its own stdout, and
        # the terminal itself answers the size query.
        logo_size="$(install_logo_tty_size)" || logo_size=""
        logo_cols="${logo_size#* }"
    fi
    case "$logo_cols" in
        ''|*[!0-9]*) logo_cols=0 ;;
    esac
    echo "$logo_cols"
}

opt_requires_arg ()
{
    pr_err "Option '%s' requires an argument" "$1"
    pr_err "Try '$me --help' for more information"
}

get_version_from_api_response () 
{    
    if command -v jq > /dev/null; then
        latest_version="$(printf "%s" "$1" | tr -d '\000-\037' | jq -r '.tag_name' 2>/dev/null)"
    elif command -v python3 > /dev/null; then
        latest_version="$(printf "%s" "$1" | tr -d '\000-\037' | python3 -c 'import sys, json;
try:
    data = json.load(sys.stdin)
    print(data["tag_name"])
except (json.JSONDecodeError, KeyError):
    print("")
' 2>/dev/null)"
    else
        pr_err "Neither python3 nor jq is available"
        exit 1
    fi

    echo "$latest_version"
}

# get_asset_digest_from_api_response extracts the sha256 digest (hex,
# "sha256:" prefix stripped) for a named release asset from the release
# JSON. Empty when the asset is absent — callers treat that as "release
# predates this asset" and fall back.
get_asset_digest_from_api_response ()
{
    asset="$2"
    if command -v jq > /dev/null; then
        digest="$(printf "%s" "$1" | tr -d '\000-\037' | jq -r --arg a "$asset" '.assets[] | select(.name == $a) | .digest // ""' 2>/dev/null)"
    elif command -v python3 > /dev/null; then
        digest="$(printf "%s" "$1" | tr -d '\000-\037' | python3 -c 'import sys, json;
try:
    data = json.load(sys.stdin)
    asset = sys.argv[1]
    for a in data.get("assets", []):
        if a.get("name") == asset:
            print(a.get("digest") or "")
            break
except (json.JSONDecodeError, KeyError):
    print("")
' "$asset" 2>/dev/null)"
    else
        pr_err "Neither python3 nor jq is available"
        exit 1
    fi

    # The release API digest field is "sha256:<hex>"; strip the prefix so
    # sha256sum comparison works. A JSON null digest (assets uploaded before
    # digest support) yields the literal "null"/"None" — normalize those to
    # empty so callers take the documented pre-digest fallback instead of
    # downloading and hitting a sha256 mismatch (verified 2026-08-12 review).
    case "$digest" in
        null|None) digest="" ;;
    esac
    echo "$digest" | sed 's/^sha256://'
}

# Return success only when the release listing contains the named asset.
release_lists_asset ()
{
    [ -n "$1" ] || return 1
    if command -v jq > /dev/null 2>&1; then
        printf '%s' "$1" | jq -e --arg a "$2" 'any(.assets[]?; .name == $a)' >/dev/null 2>&1
    elif command -v python3 > /dev/null 2>&1; then
        printf '%s' "$1" | python3 -c 'import sys,json
try:
 d=json.load(sys.stdin); sys.exit(0 if any(a.get("name")==sys.argv[1] for a in d.get("assets",[])) else 1)
except Exception: sys.exit(1)' "$2" >/dev/null 2>&1
    else
        return 1
    fi
}

# install_downloader makes sure curl or wget exists, preferring curl (better
# progress output, timeouts and retry semantics that BusyBox wget lacks).
# A minimal host may ship neither — Alpine's busybox provides wget, but a slim
# or distroless-style image may not, and the install used to abort there.
# Returns 0 when a downloader is available afterwards, 1 otherwise.
install_downloader ()
{
    command -v curl > /dev/null && return 0
    command -v wget > /dev/null && return 0

    if [ "${URNET_NO_AUTOINSTALL:-0}" = "1" ]; then
        pr_info "URNET_NO_AUTOINSTALL=1: not installing a downloader"
        return 1
    fi

    SUDO=""
    if [ "$(id -u)" -ne 0 ]; then
        if command -v sudo > /dev/null 2>&1 && sudo -n true > /dev/null 2>&1; then
            SUDO="sudo"
            pr_info "Not root; using passwordless sudo to install the downloader."
        else
            pr_info "Not running as root; cannot install a downloader automatically."
            return 1
        fi
    fi

    dl_id=""
    if [ -f /etc/os-release ]; then
        . /etc/os-release
        dl_id="$ID"
    fi

    case "$dl_id" in
        arch)          $SUDO pacman -Sy --noconfirm curl || true ;;
        debian|ubuntu|linuxmint) $SUDO apt-get update && $SUDO apt-get install -y curl || true ;;
        fedora|rhel|centos|rocky|almalinux|amzn)
            # Amazon Linux 2 has yum and no dnf; the newer RHEL family is the
            # other way round.
            if command -v dnf > /dev/null 2>&1; then
                $SUDO dnf install -y curl || true
            else
                $SUDO yum install -y curl || true
            fi
            ;;
        alpine)        $SUDO apk add --no-cache curl || true ;;
        opensuse*|sles) $SUDO zypper install -y curl || true ;;
        *)
            pr_warn "Unsupported distro ID '%s'; attempting 'curl' by name." "${dl_id:-unknown}"
            command -v apk > /dev/null && $SUDO apk add --no-cache curl || true
            ;;
    esac

    command -v curl > /dev/null && return 0
    command -v wget > /dev/null && return 0
    return 1
}

# install_json_parser makes sure a JSON parser is available, installing one
# when neither is present. jq is preferred (small, packaged everywhere, and the
# primary path in every helper below); python3 is the fallback. A minimal host
# — an Alpine base image, a slim container — has neither, and the install used
# to abort there instead of simply installing what it needs.
#
# Returns 0 when jq or python3 is available afterwards, 1 otherwise (unknown
# package manager, or every install attempt failed). Never exits: callers
# decide how loudly to complain.
# openrc_prompt_auth offers to authenticate the freshly installed provider, so a
# first-time OpenRC user never has to discover the auth step themselves.
#
# WHY IT MATTERS HERE SPECIFICALLY. Under systemd the provider runs as the
# invoking user, so `urnetwork auth` writes the JWT to that same user's home and
# everything lines up. Under OpenRC the service runs as the dedicated
# $openrc_user, so an auth run as root would write /root/.urnetwork/jwt where the
# service cannot read it — the provider would start, find no credential, and fail
# with nothing pointing at the cause. Running the auth AS $openrc_user (via
# `su -s /bin/sh`, BusyBox-safe: no `-l`, no /bin/bash dependency) makes the
# kernel set HOME and the credentials land in the right place with the right
# owner. That is the same privilege-drop the tool uses internally, done here so
# the first-run path is one command instead of three.
#
# The code is read from stdin and never passed as an argv element, so it does not
# appear in `ps` output. Non-interactive runs (no TTY, piped `curl | sh`) skip the
# prompt entirely and fall back to printing the manual command, because a prompt
# with no terminal to answer it would hang the install.
openrc_prompt_auth ()
{
    # The interactive reads go through /dev/tty, NOT stdin. Under the documented
    # `curl ... | sh` one-liner stdin IS the installer script: a plain `read`
    # would consume the script's own text, and a `-t 0` guard would skip the
    # prompt in exactly the case it was written for. /dev/tty is the user's
    # terminal no matter how stdin arrived.
    #
    # With no terminal at all (CI, a bare pipe, a cron job) the prompt is
    # impossible, so fall back to printing the command to run later.
    openrc_tty=/dev/tty
    if [ ! -c "$openrc_tty" ] || ! { true < "$openrc_tty"; } 2>/dev/null; then
        printf "Authenticate:          \e[1msu -s /bin/sh %s -c 'urnetwork auth <code>'\e[0m\n" "$openrc_user"
        return 0
    fi

    # Already authenticated as the service user? Nothing to ask.
    if [ -s "$openrc_home/.urnetwork/jwt" ]; then
        printf "Auth:                  already authenticated for \e[1m%s\e[0m\n" "$openrc_user"
        return 0
    fi

    printf "\n"
    printf "Authenticate now?      The provider needs an auth code to run (from <https://ur.io>).\n"
    printf "                      Press Enter to skip and do it later.\n"
    printf "> "
    read -r openrc_auth_answer < "$openrc_tty" || openrc_auth_answer=""

    case "$openrc_auth_answer" in
        [Yy]*)
            printf "Auth code: "
            read -r openrc_code < "$openrc_tty" || openrc_code=""
            if [ -z "$openrc_code" ]; then
                printf "No code entered; skipping. Authenticate later with:\n"
                printf "                      \e[1msu -s /bin/sh %s -c 'urnetwork auth <code>'\e[0m\n" "$openrc_user"
                return 0
            fi
            printf "Authenticating as \e[1m%s\e[0m...\n" "$openrc_user"
            # Feed the code on stdin so it never appears in the process list.
            if printf '%s\n' "$openrc_code" | su -s /bin/sh "$openrc_user" -c "urnetwork auth"; then
                printf "\e[1;32mAuthenticated.\e[0m Start the service below.\n"
            else
                printf "\e[1;33mAuthentication did not complete.\e[0m You can retry with:\n"
                printf "                      \e[1msu -s /bin/sh %s -c 'urnetwork auth <code>'\e[0m\n" "$openrc_user"
            fi
            ;;
        *)
            printf "Skipped. Authenticate later with:\n"
            printf "                      \e[1msu -s /bin/sh %s -c 'urnetwork auth <code>'\e[0m\n" "$openrc_user"
            ;;
    esac
}

install_json_parser ()
{
    command -v jq > /dev/null && return 0
    command -v python3 > /dev/null && return 0

    if [ "${URNET_NO_AUTOINSTALL:-0}" = "1" ]; then
        pr_info "URNET_NO_AUTOINSTALL=1: not installing a JSON parser"
        return 1
    fi

    pr_info "Neither 'jq' nor 'python3' found; installing a JSON parser..."

    # A package manager needs root. On the OpenRC path the install is run AS
    # the service user (that is what makes the tree user-owned and keeps root
    # out of it), so the common case is "not root" even on a box where root is
    # available. Try sudo (non-interactive) before giving up, otherwise a user
    # following the installer's own printed instructions hits a dead end on a
    # perfectly capable machine.
    SUDO=""
    if [ "$(id -u)" -ne 0 ]; then
        if command -v sudo > /dev/null 2>&1 && sudo -n true > /dev/null 2>&1; then
            SUDO="sudo"
            pr_info "Not root; using passwordless sudo to install the JSON parser."
        else
            pr_info "Not running as root; cannot install a JSON parser automatically."
            return 1
        fi
    fi

    install_id=""
    if [ -f /etc/os-release ]; then
        . /etc/os-release
        install_id="$ID"
    fi

    case "$install_id" in
        arch)
            $SUDO pacman -Sy --noconfirm jq || $SUDO pacman -Sy --noconfirm python || true
            ;;
        debian|ubuntu|linuxmint)
            $SUDO apt-get update && $SUDO apt-get install -y jq || $SUDO apt-get install -y python3 || true
            ;;
        fedora|rhel|centos|rocky|almalinux|amzn)
            if command -v dnf > /dev/null 2>&1; then
                $SUDO dnf install -y jq || $SUDO dnf install -y python3 || true
            else
                $SUDO yum install -y jq || $SUDO yum install -y python3 || true
            fi
            ;;
        alpine)
            # community may be absent from a minimal image's repositories; the
            # install still lands (python3 is in main) and the parser is fine.
            $SUDO apk add --no-cache jq || $SUDO apk add --no-cache python3 || true
            ;;
        opensuse*|sles)
            $SUDO zypper install -y jq || $SUDO zypper install -y python3 || true
            ;;
        *)
            pr_warn "Unsupported distro ID '%s'; attempting 'jq' then 'python3' by name." "${install_id:-unknown}"
            command -v apk > /dev/null && { $SUDO apk add --no-cache jq || $SUDO apk add --no-cache python3 || true; }
            ;;
    esac

    if command -v jq > /dev/null; then
        return 0
    fi
    if command -v python3 > /dev/null; then
        return 0
    fi
    return 1
}

# compute_sha256_file computes the hex sha256 digest of a file.
# Outputs the 64-char lowercase hex string, or returns 1 on error.
compute_sha256_file ()
{
    file="$1"
    if [ ! -f "$file" ]; then
        return 1
    fi
    if command -v sha256sum > /dev/null 2>&1; then
        sha256sum "$file" | awk '{print $1}'
    elif command -v sha256 > /dev/null 2>&1; then
        sha256 -q "$file"
    elif command -v openssl > /dev/null 2>&1; then
        openssl dgst -sha256 "$file" | awk '{print $NF}'
    else
        return 1
    fi
}

# verify_sha256_file checks a file's sha256 against the expected hex digest.
# Returns 0 on match, 1 on mismatch/missing tools.
verify_sha256_file ()
{
    file="$1"
    expected="$2"
    if [ -z "$expected" ] || [ ! -f "$file" ]; then
        return 1
    fi
    actual="$(compute_sha256_file "$file")"
    if [ -z "$actual" ]; then
        pr_err "Neither sha256sum nor openssl is available; cannot verify file"
        return 1
    fi
    [ "$actual" = "$expected" ]
}

# shellcheck disable=SC2317
get_release_date_from_api_response () 
{   
    if command -v jq > /dev/null; then
        date="$(printf "%s" "$1" | tr -d '\000-\037' | jq -r '.published_at | fromdateiso8601' 2>/dev/null)"
    elif command -v python3 > /dev/null; then
        date="$(printf "%s" "$1" | tr -d '\000-\037' | python3 -c 'import sys, json;
from datetime import datetime, timezone
try:
    data = json.load(sys.stdin)
    iso_str = data["published_at"].replace("Z", "+00:00")
    print(int(datetime.fromisoformat(iso_str).timestamp() * 1000))
except (json.JSONDecodeError, KeyError, ValueError):
    print("")
' 2>/dev/null)"
    else
        pr_err "Neither python3 nor jq is available"
        exit 1
    fi

    echo "$date"
}

# shellcheck disable=SC2317
get_current_date () 
{
    if command -v jq > /dev/null; then
        date="$(jq -n 'now * 1000 | floor')"
    elif command -v python3 > /dev/null; then
        date="$(python3 -c 'from datetime import datetime, timezone; now = datetime.now(timezone.utc); print(int(now.timestamp() * 1000));')"
    else
        pr_err "Neither python3 nor jq is available"
        exit 1
    fi

    echo "$date"
}

FORCE_IPV4=0
FORCE=0

network_fetch ()
{
    url="$1"
    
    # Try curl first
    if command -v curl > /dev/null; then
        # --retry 3: retry on transient errors (500, 502, 503, 504, 408)
        # --retry-connrefused: retry even if connection is refused
        # --retry-delay 2: wait 2 seconds between retries
        opts="--connect-timeout 10 --retry 3 --retry-delay 2 --retry-connrefused -fSsL"
        if [ "$FORCE_IPV4" -eq 1 ]; then
            opts="-4 $opts"
        fi
        
        # We use a temporary file to capture output because $(...) can strip trailing newlines
        # and we want to separate stdout from curl's exit code clearly.
        if result=$(curl $opts "$url" 2>/dev/null); then
            printf "%s" "$result"
            return 0
        fi
    fi

    # Try wget fallback. Portable flags only (see wget_common_opts).
    if command -v wget > /dev/null; then
        if result=$(wget_retry_fetch "$url"); then
            printf "%s" "$result"
            return 0
        fi
    fi

    return 1
}

# wget_common_opts returns flags every wget implementation accepts.
#
# BusyBox wget is not GNU wget. It rejects GNU-only options outright:
# --connect-timeout is unknown (it spells the timeout -T SEC), and
# --retry-connrefused may be absent depending on how BusyBox was built.
# Passing an option it does not know makes it exit non-zero with
# "unrecognized option" BEFORE any network attempt, which silently broke
# every download on Alpine and Alpine-derived images (and wrote an index.html
# into the working directory whenever something was listening on port 80).
#
# So: no capability probing at all. -T is understood by both implementations and
# is the documented spelling on each; retries are done in the shell, which works
# the same everywhere. Earlier revisions probed the real binary per flag, which
# could stall for minutes on GNU wget (--retry-connrefused makes a refused
# connection transient and it then retries ~20 times) and had the side effect
# above. Static, portable flags cannot fail that way.
wget_common_opts ()
{
    wopts="-T 10"
    # -4 is not universal; --inet4-only is the GNU spelling and BusyBox
    # recognises neither, so only pass it when the help text says so. Checking
    # help text has no network side effects (unlike probing with a real fetch).
    if [ "$FORCE_IPV4" -eq 1 ] && wget --help 2>&1 | grep -q -- '--inet4-only'; then
        wopts="$wopts --inet4-only"
    fi
    echo "$wopts"
}

# wget_retry_download URL OUTPUT — wget with shell-level retries.
wget_retry_download ()
{
    wr_url="$1"
    wr_out="$2"
    wr_opts="$(wget_common_opts)"
    wr_n=0
    while [ "$wr_n" -lt 3 ]; do
        # shellcheck disable=SC2086  # wr_opts is intentionally word-split flags
        if wget $wr_opts -O "$wr_out" "$wr_url"; then
            return 0
        fi
        wr_n=$((wr_n + 1))
        [ "$wr_n" -lt 3 ] && sleep 2
    done
    return 1
}

# wget_retry_fetch URL — same, to stdout.
wget_retry_fetch ()
{
    wf_url="$1"
    wf_opts="$(wget_common_opts)"
    wf_n=0
    while [ "$wf_n" -lt 3 ]; do
        # shellcheck disable=SC2086  # wf_opts is intentionally word-split flags
        if wget $wf_opts -qO- "$wf_url"; then
            return 0
        fi
        wf_n=$((wf_n + 1))
        [ "$wf_n" -lt 3 ] && sleep 2
    done
    return 1
}

# tls_fetch URL — like network_fetch but tolerates self-signed certificates
# (-k for curl, --no-check-certificate for wget). Used during TLS TOFU
# provisioning when the TLS cert hasn't been pinned yet.
tls_fetch () {
    url="$1"
    if command -v curl > /dev/null; then
        curl -k --connect-timeout 10 -fSsL "$url" 2>/dev/null
    elif command -v wget > /dev/null; then
        wget -q --no-check-certificate --timeout=10 -O - "$url" 2>/dev/null
    else
        return 1
    fi
}

show_version ()
{
    # Report two facts that can legitimately differ, and used to be conflated:
    #   1. the version installed on disk ($install_path/bin/urnetwork), and
    #   2. the version of the provider process actually running right now.
    # A plain (non-forced) `update` swaps the on-disk binary but deliberately
    # leaves the running provider untouched (the restart is left to the
    # operator), so the two drift until the service is restarted. Reading only
    # the on-disk binary — as this used to — reports the *replacement*, never
    # what is serving traffic, which is actively misleading right after an
    # update. The running version is resolved through /proc/<pid>/exe, the
    # kernel's record of the exact image a process is executing, which stays
    # accurate even after the on-disk file is renamed (to .old) or deleted.
    provider_bin="$install_path/bin/urnetwork"
    file_version=""
    disk_version=""

    if [ -f "$version_file" ]; then
        file_version="$(cat "$version_file" 2>/dev/null)"
    fi

    if [ -x "$provider_bin" ]; then
        disk_version="$("$provider_bin" --version 2>/dev/null | head -n 1)"
    fi

    # Resolve the running provider's PID: prefer the systemd unit (user, then
    # system), and fall back to matching the launch path — argv keeps the
    # original "$provider_bin provide" string even after the file is renamed.
    running_pid="$(systemctl --user show -p MainPID --value urnetwork.service 2>/dev/null)"
    if [ -z "$running_pid" ] || [ "$running_pid" = "0" ]; then
        running_pid="$(systemctl show -p MainPID --value urnetwork.service 2>/dev/null)"
    fi
    if [ -z "$running_pid" ] || [ "$running_pid" = "0" ]; then
        running_pid="$(pgrep -f "$provider_bin provide" 2>/dev/null | head -n 1)"
    fi

    run_version=""
    run_exe=""
    if [ -n "$running_pid" ] && [ "$running_pid" != "0" ] && [ -e "/proc/$running_pid/exe" ]; then
        run_exe="$(readlink "/proc/$running_pid/exe" 2>/dev/null)"
        run_version="$("/proc/$running_pid/exe" --version 2>/dev/null | head -n 1)"
    fi

    # Self-heal a stale .version file from whatever the on-disk binary reports,
    # so the installer's own upgrade comparisons (which read .version) stay
    # accurate. This tracks the on-disk binary, not the running one.
    if [ -n "$disk_version" ] && [ -n "$file_version" ] && [ "$file_version" != "$disk_version" ]; then
        if echo "$disk_version" > "$version_file" 2>/dev/null; then
            pr_info "Corrected stale version file: %s -> %s" "$file_version" "$disk_version"
        else
            pr_warn "Version file is stale (%s, should be %s) but could not be updated" "$file_version" "$disk_version"
        fi
    fi

    # On-disk version for display + the latest-release comparison below, with a
    # version-file fallback if the binary itself is not runnable.
    version="$disk_version"
    disk_note=""
    if [ -z "$version" ] && [ -n "$file_version" ]; then
        version="$file_version"
        disk_note=" (from version file; binary not queryable, may be stale)"
    fi
    if [ -z "$version" ] && [ -z "$run_version" ]; then
        pr_err "Could not determine installed version: binary '%s' is not runnable and no version file exists" "$provider_bin"
        exit 1
    fi

    # Flag drift: the running image was replaced on disk (renamed/deleted), or
    # the two reported versions simply disagree.
    stale=0
    case "$run_exe" in
        *"(deleted)"*|*.old) stale=1 ;;
    esac
    if [ -n "$run_version" ] && [ -n "$version" ] && [ "$run_version" != "$version" ]; then
        stale=1
    fi

    if [ -n "$run_version" ]; then
        echo "Running version:   $run_version (PID $running_pid)"
    elif [ -n "$running_pid" ] && [ "$running_pid" != "0" ]; then
        echo "Running version:   unknown (PID $running_pid; binary not queryable)"
    else
        echo "Running version:   provider is not running"
    fi
    echo "Installed on disk: $version$disk_note"

    if [ "$stale" -eq 1 ]; then
        pr_warn "A newer/different binary is installed on disk than the one currently running."
        pr_warn "Restart the service to apply it: %s" "$(urnetwork_service_restart_hint)"
    fi

    api_url="$api_base/releases/latest"
    release="$(network_fetch "$api_url" 2>/dev/null || true)"
    latest_version="$(get_version_from_api_response "$release" 2>/dev/null)"

    if [ -z "$latest_version" ]; then
        if command -v curl > /dev/null; then
            tag_url=$(curl -Ls -o /dev/null -w %{url_effective} "https://github.com/full-bars/urnetwork-3.23-fix/releases/latest")
            if [ -n "$tag_url" ] && [ "$tag_url" != "https://github.com/full-bars/urnetwork-3.23-fix/releases/latest" ]; then
                latest_version="${tag_url##*/}"
            fi
        fi
    fi

    if [ -z "$latest_version" ]; then
        if latest_version="$(network_fetch "$urnet_dl_base/latest-version" 2>/dev/null)"; then
            latest_version="$(printf "%s" "$latest_version" | tr -d '[:space:]')"
        fi
    fi

    if [ -z "$latest_version" ]; then
        echo "Latest version: (could not check for updates)"
        return
    fi

    if [ "$latest_version" != "$version" ]; then
        echo "Latest version (Update available): $latest_version"
    fi
}

tag="latest"

# the options of this run, quoted for a shell, for hints that name a rerun
rerun_args=""
for rerun_arg in "$@"; do
    case "$rerun_arg" in
        "" | *[!A-Za-z0-9_./:=@%+,-]*)
            rerun_arg="'$(printf '%s' "$rerun_arg" | sed "s/'/'\\\\''/g")'"
            ;;
    esac
    rerun_args="$rerun_args $rerun_arg"
done

while [ $# -gt 0 ]; do
    case "$1" in
        -h|--help)
            show_help
            exit 0
            ;;

        -v|--version)
            show_version
            exit 0
            ;;

        -t|--tag)
            if [ -z "$2" ]; then
                opt_requires_arg "$1"
                exit 1
            fi

            tag="$2"

            if [ "$tag" != "latest" ] && [ "$(echo "$tag" | cut -c -1)" != "v" ]; then
                tag="v$tag"
            fi

            shift 2
            ;;

        -i|--install)
            if [ -z "$2" ]; then
                opt_requires_arg "$1"
                exit 1
            fi

            install_path="$2"
            install_path_explicit=1
            shift 2
            ;;

        -y|--yes|-f|--force)
            FORCE=1
            shift
            ;;

        -4|--ipv4)
            FORCE_IPV4=1
            shift
            ;;

        -B|--no-modify-bashrc)
            no_modify_bashrc=1
            shift
            ;;

        --system)
            system_service=1
            shift
            ;;

        --)
            shift
            break
            ;;

        -*)
            pr_warn "Ignoring unknown option '%s'" "$1"
            shift
            ;;

        *)
            break
            ;;
    esac
done

if [ -n "$1" ]; then
    operation="$1"
    shift
fi

# If the default "install" was set above but this is the installed
# urnet-tools binary with no actual subcommand, show help instead.
if [ "$operation" = "install" ]; then
    case "$0" in
        *"/urnet-tools"|*"/bin/urnet-tools")
            operation=""
            ;;
    esac
fi

if [ -z "$operation" ]; then
    show_help >&2
    exit 1
fi

systemd_userdir="$HOME/.config/systemd/user"
systemd_service="$systemd_userdir/urnetwork.service"
systemd_update_service="$systemd_userdir/urnetwork-update.service"
systemd_update_timer="$systemd_userdir/urnetwork-update.timer"
systemd_units_stopped=0

# OpenRC service layout (Alpine and friends). OpenRC has no user services, so
# the provider runs as a system-level service under a dedicated user (default
# 'urnet'), matching the issue's deployment model; URNET_OPENRC_USER overrides
# the account for non-default setups.
openrc_user="${URNET_OPENRC_USER:-urnet}"
openrc_initd_file="/etc/init.d/urnetwork"
# Paths the hourly revive job uses (see openrc_install_revive).
openrc_failed_dir=/run/openrc/failed
openrc_runlevels_dir=/etc/runlevels
openrc_init_dir=/etc/init.d
openrc_periodic_dir=/etc/periodic/hourly
openrc_cron_dir=/etc/cron.hourly
openrc_crontab_file=/etc/crontabs/root
openrc_units_stopped=0

stop_systemd_units ()
{
    if [ -f "$systemd_service" ]; then
        if [ "$(systemctl --user is-active urnetwork.service)" = "active" ]; then
            if [ "$operation" = "update" ] && [ "$FORCE" != "1" ]; then
                pr_info "urnetwork.service is running — binary will be updated on disk."
                pr_info "Restart the service when convenient to apply the update: %s" "$(urnetwork_service_restart_hint)"
                systemd_units_stopped=0

                provider_start_due=1
                systemctl --user disable --now urnetwork-update.timer || {
                    pr_err "Failed to disable urnetwork-update.timer before update; continuing anyway"
                }
                return
            fi

            if [ "$FORCE" != "1" ]; then
                confirm_restart "Upgrading or reinstalling requires temporarily stopping the URNetwork provider to safely swap the core binary."
            fi

            pr_info "urnetwork.service is running — it will be stopped for the update and restarted automatically once finished."
            systemd_units_stopped=1
        fi

        provider_start_due=1
        systemctl --user disable --now urnetwork.service || {
            pr_err "Failed to disable urnetwork.service; continuing anyway"
        }

        systemctl --user disable --now urnetwork-update.timer || {
            pr_err "Failed to disable urnetwork-update.timer; continuing anyway"
        }
    fi
}

# sanitize_restart_dropins
# Repairs any urnetwork.service.d/*.conf drop-in with an invalid `Restart=`
# value. systemd only accepts no/always/on-success/on-failure/on-abnormal/
# on-watchdog/on-abort for this directive -- not a bare "yes"/"true"/"1"
# (a common mistake by analogy to other tools' boolean restart flags). An
# invalid value isn't an error systemd surfaces loudly: it logs a parse
# warning on every daemon-reload/start and silently ignores that one line,
# leaving whatever value the merge chain had in force before it. urnet-tools
# has never written a drop-in like this itself, but a stray/manually-created
# one persists across installs and updates since nothing else in this script
# scans urnetwork.service.d for foreign files -- only override.conf is
# managed by override_set_env/override_rm_env.
#
# A VALID policy can still be wrong for THIS service: the provider's
# swap-thrash watchdog performs its supervised restart by exiting with
# status 75, and `always` and `on-failure` restart on that exit while
# `no`, `on-abnormal`, `on-watchdog` and `on-abort` never do. `on-success`
# only restarts on a clean exit, so it is a problem too UNLESS
# SuccessExitStatus marks 75 (TEMPFAIL) a success: then systemd classifies
# the watchdog exit as clean and restarts on it. A RestartPreventExitStatus
# that lists 75 blocks the restart under EVERY policy, `always` included,
# and SuccessExitStatus that lists 75 under `Restart=on-failure` makes
# systemd count the watchdog exit as a clean stop and never restart. Those
# are warned about, never rewritten: the policy is the operator's choice,
# but the consequence is otherwise silent.
#
# The exit-status checks read the EFFECTIVE drop-in configuration the way
# systemd merges it: drop-ins apply in lexicographic order, the last valid
# `Restart=` wins, and SuccessExitStatus= / RestartPreventExitStatus=
# accumulate across directives, an empty value resetting the list
# (systemd.service(5)). A combination spread over two files, the symbolic
# TEMPFAIL name, or 75 on a repeated directive line therefore cannot slip
# past the warnings, and a weakened value a later drop-in overrides is not
# warned about at all -- only the policy that actually wins can break the
# recovery.
sanitize_restart_dropins ()
{
    dropin_dir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/urnetwork.service.d"
    [ -d "$dropin_dir" ] || return 0

    # Effective state across the whole drop-in set, seeded with the shipped
    # unit's policy. *_75_file remembers which file last put 75 (or TEMPFAIL,
    # its symbolic name) into the respective list, so the warning can name it.
    eff_restart="on-failure"
    eff_restart_file="the shipped unit"
    rpes_75_file=""
    succ_75_file=""
    rpes_pipe_file=""
    force_pipe=1

    for f in "$dropin_dir"/*.conf; do
        [ -f "$f" ] || continue
        if grep -Eq '^[[:space:]]*Restart=(yes|true|1)[[:space:]]*$' "$f"; then
            pr_warn "Repairing invalid 'Restart=' value in %s (systemd requires no/always/on-failure/etc, not yes/true/1)" "$f"
            sed -i -E 's/^[[:space:]]*Restart=(yes|true|1)[[:space:]]*$/Restart=on-failure/' "$f"
        fi
        in_service=0
        while IFS= read -r line || [ -n "$line" ]; do
            # systemd strips whitespace from lines and values, so normalize
            # both ends of the line (also absorbing CRLF endings) and of the
            # Restart= value before matching; comment lines start with a
            # hash and are untouched by the strips.
            line="${line#"${line%%[![:space:]]*}"}"
            line="${line%"${line##*[![:space:]]}"}"
            case "$line" in
                '[Service]') in_service=1; continue ;;
                \[*\]) in_service=0; continue ;;
            esac
            [ "$in_service" = 1 ] || continue
            case "$line" in
                'Restart='*)
                    value="${line#Restart=}"
                    value="${value#"${value%%[![:space:]]*}"}"
                    value="${value%"${value##*[![:space:]]}"}"
                    case "$value" in
                        *[![:space:]]*)
                            # The value is a valid policy word; record it as
                            # the effective restart policy.
                            case " no always on-success on-failure on-abnormal on-watchdog on-abort " in
                                *" $value "*)
                                    eff_restart="$value"
                                    eff_restart_file="$f"
                                    ;;
                            esac
                            ;;
                        # An empty or whitespace-only Restart= is a parse
                        # error: systemd logs and ignores the assignment, so
                        # the last valid value stays in force.
                        *)
                            ;;
                    esac
                    ;;
                'SuccessExitStatus='*)
                    value="${line#SuccessExitStatus=}"
                    case "$value" in
                        *[![:space:]]*)
                            set -f
                            for token in $value; do
                                case "$token" in
                                    75|TEMPFAIL) succ_75_file="$f" ;;
                                esac
                            done
                            set +f
                            ;;
                        # An empty directive resets the accumulated list.
                        *)
                            succ_75_file=""
                            ;;
                    esac
                    ;;
                'RestartPreventExitStatus='*)
                    value="${line#RestartPreventExitStatus=}"
                    case "$value" in
                        *[![:space:]]*)
                            set -f
                            for token in $value; do
                                case "$token" in
                                    75|TEMPFAIL) rpes_75_file="$f" ;;
                                    SIGPIPE) rpes_pipe_file="$f" ;;
                                esac
                            done
                            set +f
                            ;;
                        # An empty directive resets the accumulated list.
                        *)
                            rpes_75_file=""
                            rpes_pipe_file=""
                            ;;
                    esac
                    ;;
                'RestartForceExitStatus='*)
                    value="${line#RestartForceExitStatus=}"
                    case "$value" in
                        *[![:space:]]*)
                            set -f
                            for token in $value; do
                                [ "$token" != SIGPIPE ] || force_pipe=1
                            done
                            set +f
                            ;;
                        *) force_pipe=0 ;;
                    esac
                    ;;
            esac
        done < "$f"
    done

    # Effective-policy warnings (never a rewrite). Only the policy that
    # actually wins is warned about: a weakened value a later drop-in
    # overrides is not a problem, and on-success stops being one once
    # SuccessExitStatus marks 75 a success (systemd restarts on it then).
    case " no on-success on-abnormal on-watchdog on-abort " in
        *" $eff_restart "*)
            if [ "$eff_restart" != "on-success" ] || [ -z "$succ_75_file" ]; then
                pr_warn "%s sets a restart policy that will not restart the provider's swap-thrash recovery (that recovery exits with status 75). Use Restart=on-failure or Restart=always." "$eff_restart_file"
            fi
            ;;
    esac
    if [ -n "$succ_75_file" ] && [ "$eff_restart" = "on-failure" ]; then
        pr_warn "%s marks exit status 75 (TEMPFAIL) as a success; under Restart=on-failure systemd then treats the swap-thrash watchdog exit as a clean stop and will not restart the provider. Remove 75 from SuccessExitStatus, or use Restart=always." "$succ_75_file"
    fi
    if [ -n "$rpes_75_file" ]; then
        pr_warn "%s prevents restart on exit status 75, which the provider's swap-thrash recovery uses. This applies under every Restart= policy, including Restart=always; remove 75 (or TEMPFAIL) from RestartPreventExitStatus, or reset the list with an empty RestartPreventExitStatus= line." "$rpes_75_file"
    fi
    if [ -n "$rpes_pipe_file" ]; then
        pr_warn "%s prevents restart after SIGPIPE; the conflicting restart prevention must be removed to restore recovery." "$rpes_pipe_file"
    elif [ "$force_pipe" = 0 ] && [ "$eff_restart" != always ] && [ "$eff_restart" != on-success ]; then
        pr_warn "The systemd overrides disable restart after SIGPIPE; restoring RestartForceExitStatus=SIGPIPE enables recovery."
    fi
}

# ---- PATH setup ---------------------------------------------------------
# urnet-tools has to be runnable from every kind of shell and for every user:
# interactive and login shells, the non-interactive shell behind
# `ssh host urnet-tools ...` or cron (which never runs the ~/.bashrc block,
# because stock .bashrc files return early when not interactive), zsh, and
# root (which has none of the installing user's PATH). A ~/.bashrc export
# covers only the first. So the tools are also symlinked into directories that
# are already on PATH, and the rc blocks are written to every startup file
# that exists.

# link_tools_into_dir DIR SRC_BIN [RUNNER...]
# Symlink urnet-tools, urnetwork, provider, urtop and urlogs from SRC_BIN into DIR, creating DIR.
# provider is a second name for urnetwork: the docs and the release download call
# the program `provider`, so `provider sn-status` must work after an install.
# urtop is not a binary of its own: it is a second name for urnet-tools, which
# behaves as `top` when started under that name. Each entry is NAME:TARGET.
# RUNNER (for example "sudo -n") prefixes the commands that need privilege.
# A real file that is not a symlink is left alone: it is not ours.
link_tools_into_dir ()
{
    local dir="$1" src="$2" entry name target
    shift 2
    "$@" mkdir -p "$dir" 2>/dev/null || return 1
    for entry in urnet-tools:urnet-tools urnetwork:urnetwork provider:urnetwork urtop:urnet-tools urlogs:urnet-tools; do
        name="${entry%%:*}"
        target="${entry#*:}"
        [ -e "$src/$target" ] || continue
        if [ -e "$dir/$name" ] && [ ! -L "$dir/$name" ]; then
            continue
        fi
        "$@" ln -sfn "$src/$target" "$dir/$name" 2>/dev/null || return 1
    done
    return 0
}

# give_root_its_own_tool SRC_BIN [RUNNER...]
# A link from /usr/local/bin into a home makes root run a file the account can
# change. The tool replaces the links for urnet-tools, urtop and urlogs with
# launchers, and root gets its own copy. Releases without that command keep the
# links.
give_root_its_own_tool ()
{
    local src="$1"
    shift
    grep -q '__root-tool' "$src/urnet-tools" 2> /dev/null || return 0
    "$@" "$src/urnet-tools" __root-tool || pr_err "warning: root has no copy of urnet-tools of its own and runs %s" "$src/urnet-tools"
}

# ensure_tools_on_path INSTALL_PATH
ensure_tools_on_path ()
{
    local src="$1/bin"

    # Non-interactive and login shells: ~/.local/bin is on the default PATH of
    # most distributions and of every systemd user session.
    if link_tools_into_dir "$HOME/.local/bin" "$src"; then
        pr_info "Linked urnet-tools, urnetwork, provider, urtop and urlogs into %s" "$HOME/.local/bin"
    else
        pr_err "warning: could not link the tools into %s" "$HOME/.local/bin"
    fi

    # Root and every other user: /usr/local/bin.
    #
    # On OpenRC the ROOT copies must point at the root-owned staged tool, not
    # into the install tree. A symlink is only as trustworthy as its target's
    # whole ancestor chain: /usr/local/bin/urnet-tools ->
    # <install tree>/urnet-tools is root-executed code reachable through a
    # path the service user can rename aside and replace. The staged copy is
    # the one the cron entry already validates, so there is a single
    # root-owned binary rather than two that can drift.
    #
    # The staged copy is required, not optional: falling back to the install
    # tree here would silently reintroduce the shape this change removes. The
    # install tree is root-owned now, so the fallback is not an escalation
    # hole, but it is the drift the paragraph above exists to avoid, so a
    # missing staged copy is reported rather than papered over.
    #
    # urnet-tools, urtop and urlogs come from the staged root-owned directory.
    # urnetwork comes from the install tree, because that is the only place
    # the provider binary lives (a second root-owned copy of the PROVIDER
    # would be a second image to keep in sync for no gain) and the service
    # user — not root — is who runs it. link_tools_into_dir links every name
    # from one source, so the two sources need two passes, each only touching
    # the names its source actually holds.
    local root_has_openrc=0
    if [ "$has_openrc" -eq 1 ]; then
        if [ -e "$openrc_root_tool_path" ]; then
            root_has_openrc=1
        else
            pr_err "error: the staged root-owned tool %s is missing; not linking root's PATH to the install tree" "$openrc_root_tool_path"
        fi
    fi

    if [ "$root_has_openrc" -eq 1 ]; then
        # Tools under OpenRC: both from the root-owned libexec dir.
        if [ "$(id -u)" -eq 0 ]; then
            # The install tree has urnetwork and also urnet-tools, so it goes
            # first. The staged directory then takes its own names back.
            link_tools_into_dir /usr/local/bin "$src" || pr_err "warning: could not link urnetwork into /usr/local/bin"
            link_tools_into_dir /usr/local/bin "$openrc_root_tool_dir" || pr_err "warning: could not link the tools into /usr/local/bin"
        elif command -v sudo > /dev/null 2>&1 && sudo -n true 2> /dev/null; then
            if ! link_tools_into_dir /usr/local/bin "$src" sudo -n; then
                pr_err "warning: could not link urnetwork into /usr/local/bin"
            fi
            if link_tools_into_dir /usr/local/bin "$openrc_root_tool_dir" sudo -n; then
                pr_info "Linked urnet-tools, urtop and urlogs into /usr/local/bin (root-owned staging, works for root)"
            else
                pr_err "warning: could not link the tools into /usr/local/bin"
            fi
        else
            pr_info "root cannot find urnet-tools yet. Run once: sudo ln -sfn %s/urnet-tools /usr/local/bin/urnet-tools" "$openrc_root_tool_dir"
        fi
        return 0
    fi

    # Non-OpenRC (systemd and friends): everything from the install tree.
    # Root installs write it directly; otherwise use passwordless sudo when it
    # exists, and tell the operator the one command when it does not (an
    # unprivileged installer cannot do more).
    if [ "$(id -u)" -eq 0 ]; then
        link_tools_into_dir /usr/local/bin "$src" || pr_err "warning: could not link the tools into /usr/local/bin"
        give_root_its_own_tool "$src"
        # with launchers in place, root's own ~/.local/bin uses root's copy too
        if [ -f /usr/local/bin/urnet-tools ] && [ ! -L /usr/local/bin/urnet-tools ] && [ -x "$openrc_root_tool_path" ]; then
            link_tools_into_dir "$HOME/.local/bin" "$openrc_root_tool_dir" || true
        fi
    elif command -v sudo > /dev/null 2>&1 && sudo -n true 2> /dev/null; then
        if link_tools_into_dir /usr/local/bin "$src" sudo -n; then
            pr_info "Linked urnet-tools, urnetwork, provider, urtop and urlogs into /usr/local/bin (works for root)"
            give_root_its_own_tool "$src" sudo -n
        else
            pr_err "warning: could not link the tools into /usr/local/bin"
        fi
    elif grep -q '__root-tool' "$src/urnet-tools" 2> /dev/null; then
        pr_info "root cannot find urnet-tools yet. Run once: sudo %s/urnet-tools __root-tool" "$src"
    else
        pr_info "root cannot find urnet-tools yet. Run once: sudo ln -sfn %s/urnet-tools /usr/local/bin/urnet-tools" "$src"
    fi
}

# add_path_block FILE INSTALL_PATH: idempotently append the PATH export block.
add_path_block ()
{
    local file="$1" install="$2"
    if grep -q '^[[:space:]]*# == urnetwork-provider start[[:space:]]*$' "$file" 2> /dev/null; then
        pr_info "%s is up-to-date" "$file"
        return 0
    fi
    pr_info "Adding '%s' to %s" "$install/bin" "$file"
    cat >> "$file" <<EOF

# == urnetwork-provider start
export URNETWORK_PROVIDER_INSTALL="$install"
export PATH="\$PATH:\$URNETWORK_PROVIDER_INSTALL/bin"
# == urnetwork-provider end
EOF
}

# add_path_blocks INSTALL_PATH: ~/.bashrc always; ~/.profile and ~/.zshenv when
# they exist (zshenv is created if zsh is installed: zsh reads it for every
# invocation, interactive or not).
add_path_blocks ()
{
    local install="$1"
    [ -f "$HOME/.bashrc" ] || : > "$HOME/.bashrc"
    add_path_block "$HOME/.bashrc" "$install"
    [ -f "$HOME/.profile" ] && add_path_block "$HOME/.profile" "$install"
    if [ -f "$HOME/.zshenv" ] || command -v zsh > /dev/null 2>&1; then
        add_path_block "$HOME/.zshenv" "$install"
    fi
    return 0
}

# remove_path_block FILE: delete the block, keeping a backup.
remove_path_block ()
{
    local file="$1"
    [ -f "$file" ] || return 0
    grep -q '# == urnetwork-provider start' "$file" || return 0
    cp "$file" "$file.backup.old"
    awk '/# == urnetwork-provider start/ { pr=1 } pr == 0 { print } /# == urnetwork-provider end/ { pr=0 }' "$file" > "$file.new" && mv "$file.new" "$file"
}

tool_launcher_dir=/usr/local/bin
# remove_tool_links INSTALL_PATH: remove only symlinks that point into our
# install. Under OpenRC this ALSO covers the root-owned staging dir
# (/usr/local/libexec/urnetwork). The urtop and urlogs links can point there.
remove_tool_links ()
{
    local src="$1/bin" dir name t
    for dir in "$HOME/.local/bin" /usr/local/bin; do
        for name in urnet-tools urnetwork provider urtop urlogs; do
            [ -L "$dir/$name" ] || continue
            t="$(readlink "$dir/$name" 2>/dev/null)"
            # match the install tree, or the OpenRC root-owned staging dir
            case "$t" in
                "$src/$name"|"$src/urnet-tools"|"$src/urnetwork"|"$openrc_root_tool_dir"/*)
                    rm -f "$dir/$name" 2> /dev/null || { command -v sudo > /dev/null 2>&1 && sudo -n rm -f "$dir/$name" 2> /dev/null; } || true
                    ;;
            esac
        done
    done

    # The launchers of this install. One of another install stays, and so does
    # root's copy of the tool, which it starts.
    for name in urnet-tools urtop urlogs; do
        t="$tool_launcher_dir/$name"
        [ -f "$t" ] && [ ! -L "$t" ] && grep -qxF "# urnet-tools launcher, written by the installer" "$t" 2> /dev/null || continue
        if grep -qxF "bin='$src'" "$t"; then
            rm -f "$t" 2> /dev/null || { command -v sudo > /dev/null 2>&1 && sudo -n rm -f "$t" 2> /dev/null; } || true
        fi
        if [ -e "$t" ]; then
            return 0
        fi
    done

    # The staged root tool and its dir are ours when installed; remove them
    # on uninstall. Harmless no-op unless staging happened.
    if [ -n "$openrc_root_tool_dir" ]; then
        rm -f "$openrc_root_tool_dir/urnet-tools" 2> /dev/null \
            || { command -v sudo > /dev/null 2>&1 && sudo -n rm -f "$openrc_root_tool_dir/urnet-tools" 2>/dev/null; } || true
        rmdir "$openrc_root_tool_dir" 2>/dev/null \
            || { command -v sudo > /dev/null 2>&1 && sudo -n rmdir "$openrc_root_tool_dir" 2>/dev/null; } || true
    fi
}

install_systemd_units ()
{
    if [ "${1:-}" = prepare ]; then
    mkdir -p "$systemd_userdir" || {
        pr_err "Could not create the systemd user directory; the binary and unit remain unchanged. Run: mkdir -p '%s'" "$systemd_userdir"
        exit 1
    }
    unit_backup_made=0
    unit_changed=1
    if system_unit_ours; then
        # the system service runs the provider: no user unit to prepare
        unit_changed=0
        return
    fi
    unit_candidate=$(mktemp "$systemd_service.new.XXXXXXXX") || {
        pr_err "Could not create a temporary systemd unit; existing unit was not replaced. Check permissions with: ls -ld '%s'" "$systemd_userdir"
        exit 1
    }
    cat > "$unit_candidate" <<EOF
[Unit]
Description=URnetwork Provider

[Service]
# HotSwap needs notify and NotifyAccess=all to transfer MainPID.
# All supported providers send READY=1 at the startup barrier.
Type=notify
NotifyAccess=all
Environment="HOST_HOSTNAME=$(hostname)"
ExecStart=$install_path/bin/urnetwork provide
Restart=on-failure
RestartForceExitStatus=SIGPIPE
RestartSec=5

[Install]
WantedBy=default.target
EOF
    if [ -f "$systemd_service" ] && cmp -s "$systemd_service" "$unit_candidate"; then
        rm -f "$unit_candidate"
        unit_changed=0
    else
        if [ -f "$systemd_service" ]; then
            unit_backup_tmp=$(mktemp "$systemd_service.backup.XXXXXXXX") || {
                pr_err "Could not create a temporary unit backup; the existing unit remains in place. Check permissions with: ls -ld '%s'" "$systemd_userdir"
                rm -f "$unit_candidate"
                exit 1
            }
            if ! cp -p "$systemd_service" "$unit_backup_tmp"; then
                pr_err "Could not back up the previous systemd unit; it remains in place. Run: cp -p '%s' '%s'" "$systemd_service" "$systemd_service.old"
                pr_err "The provider binary and systemd unit remain unchanged."
                rm -f "$unit_candidate" "$unit_backup_tmp"
                exit 1
            fi
            if ! mv -f "$unit_backup_tmp" "$systemd_service.old"; then
                pr_err "Could not install the unit backup; the existing unit remains in place. Run: mv -f '%s' '%s'" "$unit_backup_tmp" "$systemd_service.old"
                rm -f "$unit_candidate"
                exit 1
            fi
            unit_backup_made=1
        fi
        if ! chmod 644 "$unit_candidate"; then
            pr_err "Could not set the new systemd unit permissions. Run: chmod 644 '%s'" "$unit_candidate"
            exit 1
        fi
    fi
    return
    fi

    start="$systemd_units_stopped"
    if want_system_service; then
        # setup_system_service starts the system service in its place
        start=0
    fi
    sanitize_restart_dropins
    if system_unit_ours; then
        unit_changed=0
    elif [ "$system_service" -ne 1 ]; then
        pr_info "Installing urnetwork.service in %s" "$systemd_service"
    fi
    if [ "$unit_changed" -eq 1 ]; then
        if [ -e "$systemd_service" ]; then
            if ! mv -f "$unit_candidate" "$systemd_service"; then
                pr_err "Could not install the new systemd unit. Run: mv -f '%s' '%s'" "$unit_candidate" "$systemd_service"
                exit 1
            fi
        else
            if ! cp "$unit_candidate" "$systemd_service"; then
                pr_err "Could not install the new systemd unit. Run: cp '%s' '%s'" "$unit_candidate" "$systemd_service"
                exit 1
            fi
            rm -f "$unit_candidate"
        fi
    fi
    
    pr_info "Installing urnetwork-update.service in %s" "$systemd_update_service"
    cat > "$systemd_update_service" <<EOF
[Unit]
Description=URnetwork Update

[Service]
Type=oneshot
ExecStart=$install_path/bin/urnet-tools update -y
EOF
    
    pr_info "Installing urnetwork-update.timer in %s" "$systemd_update_timer"
    cat > "$systemd_update_timer" <<EOF
[Unit]
Description=Run URnetwork Update

[Timer]
OnCalendar=$update_timer_oncalendar
Persistent=true

[Install]
WantedBy=default.target
EOF

    installer_linger_user=""
    if want_system_service; then
        # the provider is the system service's: the user manager keeps only
        # the update timer
        installer_linger_user="$(id -un)"
    elif ! enable_out=$(systemctl --user enable urnetwork.service 2>&1); then
        if [ "$(id -u)" -eq 0 ]; then
            pr_warn "Running as root: user systemd service skipped (requires user session bus). Use Docker 'restart: unless-stopped' or manually run the provider binary."
        else
            pr_err "Could not enable the newly installed systemd service"
            [ -n "$enable_out" ] && pr_err "systemctl said: %s" "$enable_out"
            pr_info "The new binary and unit files are installed; service enable failed and this installer has not restarted the service. Once systemd works for your user, finish with: systemctl --user daemon-reload && systemctl --user enable --now urnetwork.service urnetwork-update.timer"
            exit 1
        fi
    else
        installer_linger_user="$(id -un)"
    fi

    if ! enable_out=$(systemctl --user enable --now urnetwork-update.timer 2>&1); then
        if [ "$(id -u)" -ne 0 ]; then
            pr_err "Could not enable the newly installed update timer"
            [ -n "$enable_out" ] && pr_err "systemctl said: %s" "$enable_out"
            pr_info "The new binary and unit files are installed. The service enable succeeded but this installer has not restarted it; the timer enable/start did not complete. Finish with: systemctl --user daemon-reload && systemctl --user enable --now urnetwork.service urnetwork-update.timer"
            exit 1
        fi
    fi

    if [ "$start" -eq 1 ]; then
        if ! systemctl --user daemon-reload; then
            pr_err "systemctl --user daemon-reload failed. The new binary and unit files are installed, but this installer did not restart the service. Finish with: systemctl --user daemon-reload && systemctl --user start urnetwork.service"
            exit 1
        fi
        
        provider_start_due=0
        if ! systemctl --user start urnetwork.service; then
            pr_err "Failed to restart urnetwork.service after update. The new binary and unit files are installed; the service start command failed. Retry with: systemctl --user daemon-reload && systemctl --user start urnetwork.service"
            if [ -f "$install_path/bin/urnetwork.old" ]; then
                restored_unit=0
                if [ "$unit_backup_made" -eq 1 ] && [ -f "$systemd_service.old" ]; then
                    if mv -f "$systemd_service.old" "$systemd_service"; then
                        restored_unit=1
                    else
                        pr_err "Could not restore this run's unit backup. Run: mv -f '%s' '%s'" "$systemd_service.old" "$systemd_service"
                    fi
                else
                    pr_err "No usable systemd unit backup was made by this run; the new Type=notify unit remains in place. Edit it to restore the previous settings with: systemctl --user edit --full urnetwork.service"
                fi
                if ${SUDO:-} mv -f "$install_path/bin/urnetwork.old" "$install_path/bin/urnetwork" 2>/dev/null; then
                    ensure_extender_cap "$install_path/bin/urnetwork" || {
                        if [ "$restored_unit" -eq 1 ]; then
                            pr_err "Could not verify provider file capabilities; update stopped. Previous binary and systemd unit were restored but service is stopped."
                        else
                            pr_err "Could not verify provider file capabilities; update stopped. Previous binary was restored (new unit remains in place) but service is stopped."
                        fi
                        exit 1
                    }
                    if [ "$restored_unit" -eq 1 ]; then
                        pr_err "Restored previous binary and systemd unit after service restart failure"
                    else
                        pr_err "Restored previous binary after service restart failure; previous systemd unit was not restored and the new unit remains in place"
                    fi
                    if ! systemctl --user daemon-reload; then
                        pr_err "Reload after restoring the binary failed; the previous binary is installed but its service has not been restarted. Run: systemctl --user daemon-reload && systemctl --user start urnetwork.service"
                    elif ! systemctl --user start urnetwork.service; then
                        pr_err "Starting the restored binary failed; run: systemctl --user start urnetwork.service"
                    else
                        pr_info "The restored provider service started."
                    fi
                else
                    if [ -f "$install_path/bin/urnetwork.old" ] && [ -f "$install_path/bin/urnetwork" ]; then
                        pr_err "Failed to restore previous binary; backup remains at %s and replacement at %s" "$install_path/bin/urnetwork.old" "$install_path/bin/urnetwork"
                    else
                        pr_err "Failed to restore previous binary; check backup at %s and installed binary at %s" "$install_path/bin/urnetwork.old" "$install_path/bin/urnetwork"
                    fi
                fi
            fi
            exit 1
        fi
        provider_restarted=1
        ${SUDO:-} rm -f "$install_path/bin/urnetwork.old" 2>/dev/null || true
        if [ "$unit_backup_made" -eq 1 ]; then
            rm -f "$systemd_service.old" 2>/dev/null || true
        fi
    elif [ "$unit_backup_made" -eq 1 ]; then
        rm -f "$systemd_service.old" 2>/dev/null || true
    fi
    provider_start_due=0
}

# ---- OpenRC (Alpine and friends) -----------------------------------------
# The provider runs as a system service under a dedicated user (default
# 'urnet'). OpenRC has no user services, so the init script is system-level
# and needs root; a non-root install still gets the exact commands to finish
# (never a silent degrade). The script uses supervise-daemon for crash
# respawn. Zero-downtime updates are unavailable (no sd_notify): the
# urnet-tools update path performs a stop/start restart instead.

# openrc_user_home: the service user's home — the provider's state dir and
# the supervise-daemon logs live under it. Falls back to /home/<user> when
# the account has no passwd entry yet.
openrc_user_home ()
{
    openrc_home=""
    if command -v getent > /dev/null 2>&1; then
        openrc_home="$(getent passwd "$openrc_user" 2>/dev/null | cut -d: -f6)"
    fi
    if [ -z "$openrc_home" ] && [ -r /etc/passwd ]; then
        openrc_home="$(awk -F: -v u="$openrc_user" '$1 == u { print $6; exit }' /etc/passwd 2>/dev/null)"
    fi
    [ -n "$openrc_home" ] || openrc_home="/home/$openrc_user"
    printf '%s' "$openrc_home"
}

# openrc_service_running: rc-service status exits 0 when the service is
# started and 3 when stopped; any other failure (missing service, no
# permission) counts as not running for the stop/restart notes.
openrc_service_running ()
{
    [ -f "$openrc_initd_file" ] || return 1
    rc-service urnetwork status > /dev/null 2>&1
}

# openrc_maybe_redirect_install_path: on OpenRC the install tree is ROOT-OWNED,
# not in the service user's home.
#
# Why. Root runs things here: the weekly auto-update entry execs the staged
# tool, `sudo urnet-tools update` is the documented upgrade path, and the
# service's command points into the tree. A tree under /home/<user> has a
# user-writable ancestor, and a user-writable ancestor defeats root-owned
# files: the owner can rename the directory aside and put their own binary at
# the same path. Root would then execute a file the service user controls.
# That is the whole reason the auto-update entry walks every path component
# before exec'ing, and it is a losing position to defend with checks.
#
# So the tree itself moves to a location with no user-writable ancestor. Root
# ownership of the tree is then load-bearing rather than decorative, the
# installer can write it without fighting the service user, and only the
# STATE dir (~/.urnetwork, where the JWT and live state live) stays in the
# user's home — which is where it belongs, since the provider must write it.
#
# Explicit -i/--install paths and non-root runs are untouched: an operator who
# names a directory gets exactly that directory. This only redirects the
# OpenRC + root + non-explicit default, which is the case that needed fixing.
openrc_maybe_redirect_install_path ()
{
    [ "$has_openrc" -eq 1 ] || return 0
    # Only when the OpenRC branch is the one that will run: a host where the
    # systemd path is chosen (systemctl present) keeps root's own install path.
    [ "$has_systemd" -eq 0 ] || return 0
    [ "$(id -u)" -eq 0 ] || return 0
    [ "$install_path_explicit" -eq 0 ] || return 0

    # Migrate an older OpenRC install out of the service user's home. Run as
    # root (or via sudo). The migration is idempotent so an interrupted run
    # completes on the next invocation: a missing new tree triggers the copy,
    # and the new tree is authoritative once present. The legacy tree stays
    # until openrc_remove_legacy_tree runs, because the installed init script
    # still starts the binary inside it. Skipped entirely during uninstall: there the legacy
    # location is cleaned by do_uninstall itself, and copying a tree just to
    # delete it seconds later is pointless.
    #
    # The legacy tree is NOT moved by dereferencing: it lives in the service
    # user's home, so the tree itself AND every ancestor component down from
    # the home can be a planted symlink (e.g. .local/share/urnetwork-provider
    # -> /etc). `cp -a` follows such a link and copies the host directory's
    # CONTENTS (shadow files, keys) into the root-owned tree as regular files
    # — an info leak. Refuse the migration outright when any component is a
    # symlink: prefer a fresh install over a copied /etc.
    openrc_legacy_tree=""
    openrc_legacy_home="$(openrc_user_home)"
    if [ "$openrc_migrating" -eq 1 ] \
        && [ -n "$openrc_legacy_home" ] \
        && [ -e "$openrc_legacy_home/.local/share/urnetwork-provider" ]; then
        if ! openrc_path_has_no_symlink "$openrc_legacy_home/.local/share/urnetwork-provider"; then
            pr_warn "the previous install at %s is a symlink; refusing to migrate it (a fresh install will be placed at %s)" \
                "$openrc_legacy_home/.local/share/urnetwork-provider" "$openrc_install_root"
        elif [ ! -d "$openrc_install_root" ]; then
            openrc_legacy_tree="$openrc_legacy_home/.local/share/urnetwork-provider"
            pr_info "Moving the existing OpenRC install out of %s into %s" \
                "$openrc_legacy_home/.local/share/urnetwork-provider" "$openrc_install_root"
            ${SUDO:-} mkdir -p "$openrc_install_root" 2>/dev/null \
                && ${SUDO:-} cp -a "$openrc_legacy_home/.local/share/urnetwork-provider/." "$openrc_install_root/" 2>/dev/null \
                || pr_warn "could not move the old install tree; continuing with the new location"
        else
            # New tree present: an earlier run copied it but did not finish.
            openrc_legacy_tree="$openrc_legacy_home/.local/share/urnetwork-provider"
        fi
    fi

    install_path="$openrc_install_root"
    version_file="$install_path/.version"
    return 0
}

# openrc_path_has_no_symlink: true when neither $1 nor any directory above it
# is a symlink.
openrc_path_has_no_symlink ()
{
    _legacy_path="$1"
    while [ "$_legacy_path" != "/" ] && [ -n "$_legacy_path" ]; do
        [ ! -L "$_legacy_path" ] || return 1
        _legacy_path="$(dirname "$_legacy_path")"
    done
}

# openrc_remove_legacy_tree drops the install tree that was copied out of the
# service user's home. Call it only when the installed init script names the new
# tree and no provider runs from the old one: a service whose binary is gone
# cannot respawn. The service user can write to these directories, so the
# symlink check is repeated right before the removal.
openrc_remove_legacy_tree ()
{
    [ -n "${openrc_legacy_tree:-}" ] && [ -e "$openrc_legacy_tree" ] || return 0
    if ! openrc_path_has_no_symlink "$openrc_legacy_tree"; then
        pr_warn "the old install tree at %s is behind a symlink; it was not removed" "$openrc_legacy_tree"
        return 0
    fi
    pr_info "Removing the old OpenRC install at %s (now at %s)" "$openrc_legacy_tree" "$install_path"
    ${SUDO:-} rm -rf "$openrc_legacy_tree" 2>/dev/null \
        || pr_warn "could not remove the old install tree at %s" "$openrc_legacy_tree"
}

# openrc_pause_update_entry / openrc_restore_update_entry: move the periodic
# auto-update entry out of the queue while the installer swaps binaries, so a
# scheduled `urnet-tools update -f` cannot race the install (the systemd path
# disables its timer for the same reason). busybox run-parts executes a merely
# renamed file, so the pause ALSO drops the executable bit — without it the
# entry would still fire during the swap this pause exists to protect. The
# .installer-paused suffix is restored by the next install run even if this one
# dies mid-way (a failed restore leaves the file non-executable, i.e. inert),
# and the restore scans every queue so leftovers self-heal.
openrc_pause_update_entry ()
{
    [ "$(id -u)" -eq 0 ] || return 0
    for d in daily weekly monthly; do
        if [ -f "/etc/periodic/$d/urnetwork-update" ]; then
            if mv "/etc/periodic/$d/urnetwork-update" "/etc/periodic/$d/urnetwork-update.installer-paused" 2>/dev/null; then
                chmod 644 "/etc/periodic/$d/urnetwork-update.installer-paused" 2>/dev/null || true
            fi
        fi
    done
    return 0
}

openrc_restore_update_entry ()
{
    [ "$(id -u)" -eq 0 ] || return 0
    for d in daily weekly monthly; do
        if [ -f "/etc/periodic/$d/urnetwork-update.installer-paused" ]; then
            if mv "/etc/periodic/$d/urnetwork-update.installer-paused" "/etc/periodic/$d/urnetwork-update" 2>/dev/null; then
                chmod 755 "/etc/periodic/$d/urnetwork-update" 2>/dev/null || true
            else
                chmod 644 "/etc/periodic/$d/urnetwork-update.installer-paused" 2>/dev/null || true
                pr_warn "could not re-enable the auto-update entry in /etc/periodic/%s" "$d"
            fi
        fi
    done
    return 0
}

# openrc_teardown_service: stop and de-register the OpenRC service and remove
# its artifacts (init script, periodic entry including a paused one, and the
# service user's state). Root does the work; a non-root run prints the exact
# sudo commands. Shared by the normal uninstall path and the
# missing-install-directory path, where the service must still be removed.
openrc_teardown_service ()
{
    pr_info "Removing OpenRC service"
    if [ "$(id -u)" -eq 0 ]; then
        rc-service urnetwork stop 2>/dev/null || true
        rc-service urnetwork zap 2>/dev/null || true
        rm -f "$openrc_failed_dir/urnetwork" 2>/dev/null || true
        rc-update del urnetwork default 2>/dev/null || true
        rm -f "$openrc_initd_file" 2>/dev/null || pr_err "warning: could not remove %s" "$openrc_initd_file"
        rm -f "$openrc_periodic_dir/urnetwork-revive" "$openrc_cron_dir/urnetwork-revive" 2>/dev/null || true
        rm -f /etc/periodic/daily/urnetwork-update /etc/periodic/daily/urnetwork-update.installer-paused \
              /etc/periodic/weekly/urnetwork-update /etc/periodic/weekly/urnetwork-update.installer-paused \
              /etc/periodic/monthly/urnetwork-update /etc/periodic/monthly/urnetwork-update.installer-paused 2>/dev/null || true
        # The provider's state lives in the SERVICE user's home (the service
        # runs as that user), not in the invoking user's home.
        openrc_state_home="$(openrc_user_home)"
        if [ -d "$openrc_state_home/.urnetwork" ]; then
            pr_info "Removing: %s/.urnetwork" "$openrc_state_home"
            rm -rf "$openrc_state_home/.urnetwork"
        fi
    else
        pr_warn "Removing the system service needs root; run:"
        pr_info "    sudo rc-service urnetwork stop"
        pr_info "    sudo rc-service urnetwork zap"
        pr_info "    sudo rc-update del urnetwork default"
        pr_info "    sudo rm -f %s" "$openrc_initd_file"
        pr_info "    sudo rm -f %s/urnetwork-revive %s/urnetwork-revive" "$openrc_periodic_dir" "$openrc_cron_dir"
        pr_info "    sudo rm -f /etc/periodic/daily/urnetwork-update /etc/periodic/daily/urnetwork-update.installer-paused"
        pr_info "    sudo rm -f /etc/periodic/weekly/urnetwork-update /etc/periodic/weekly/urnetwork-update.installer-paused"
        pr_info "    sudo rm -f /etc/periodic/monthly/urnetwork-update /etc/periodic/monthly/urnetwork-update.installer-paused"
    fi
}

# stop_openrc_units mirrors stop_systemd_units for the OpenRC service. Only
# root can stop a system service; a non-root run leaves it up (the binary
# swap is rename-based and safe) and prints the restart command that applies
# the update.
stop_openrc_units ()
{
    openrc_service_running || return 0

    if [ "$(id -u)" -ne 0 ]; then
        pr_info "urnetwork (OpenRC service) is running; the installer cannot restart it as a non-root user."
        pr_info "Apply this install afterwards with: sudo rc-service urnetwork restart"
        return 0
    fi

    # Refuse an unsafe state symlink before anything is stopped, so the
    # refusal leaves the running provider untouched.
    if openrc_state_symlink_refused "$(openrc_user_home)"; then
        pr_err "The provider stays as it was."
        exit 1
    fi

    if [ "$operation" = "update" ] && [ "$FORCE" != "1" ]; then
        pr_info "urnetwork (OpenRC service) is running — the binary will be updated on disk."
        pr_info "Restart the service when convenient to apply the update: rc-service urnetwork restart"
        # The swap still happens: keep a scheduled update from racing it.
        openrc_pause_update_entry
        return 0
    fi

    if [ "$FORCE" != "1" ]; then
        confirm_restart "Upgrading or reinstalling requires temporarily stopping the URNetwork provider to safely swap the core binary."
    fi

    # Only now, after the confirm gate can no longer abort the install, pause
    # the scheduled update entry (an aborted confirm must not leave it
    # paused). Restored by install_openrc_units.
    openrc_pause_update_entry

    pr_info "urnetwork (OpenRC service) is running — it will be stopped for the update and restarted once finished."
    provider_start_due=1
    if rc-service urnetwork stop; then
        openrc_units_stopped=1
    else
        pr_err "warning: failed to stop urnetwork (OpenRC service); continuing anyway"
    fi
}

# openrc_finalize_root_paths sets the ownership and permissions the OpenRC
# service depends on, and creates the log targets.
#
# PRIVILEGE BOUNDARY. The weekly auto-update runs as ROOT from busybox crond and
# execs the urnet-tools that sits beside the provider binary. That tool must
# therefore NOT be writable by the service user: the account running the
# internet-facing relay could otherwise replace the tool (or rename a parent
# directory it owns and recreate the path) and get code execution as root at the
# next tick.
#
# The chown that used to be here handed the whole install tree to
# $openrc_user. It bought nothing: under OpenRC `urnet-tools update` runs as
# root anyway, because `rc-service restart` requires root, so the service user
# never needs to replace its own binary. The binaries stay root-owned and
# world-readable/executable, which is all the supervised process needs. Only the
# STATE directory under the user's home is user-owned, and the user already owns
# their home.
#
# Called from BOTH install paths (already-root, and the sudo-escalated one).
# SUDO prefixes every privileged operation, including tool staging and logrotate
# writes, so this also works when the installer is piped into a POSIX shell.
# openrc_stage_root_owned_tool copies urnet-tools to a ROOT-ONLY location.
#
# Why this exists (security): the weekly auto-update runs as ROOT from busybox
# crond and EXECUTES this binary. The OpenRC install tree is root-owned and
# lives at $openrc_install_root (no user-writable ancestor), so the tree
# itself is defended by construction — but this staged copy under
# /usr/local/libexec is the single tool path root runs, deliberately separate
# from the install tree's own copy of urnet-tools. Root executable code must
# not be reachable through any path a non-root user can influence; the staged
# copy lives under a path where root ownership of every component holds.
# openrc_root_tool_dir: where the auto-update tool copy root executes lives.
# The tool root runs therefore lives under /usr/local/libexec, where no path
# component is writable by a non-root user.
#
# The tool self-updates (selfUpdateTool replaces the running executable), so a
# root-run update keeps this copy current.
openrc_root_tool_dir=/usr/local/libexec/urnetwork
openrc_root_tool_path="$openrc_root_tool_dir/urnet-tools"

# openrc_install_root: the OpenRC install tree. Root-owned, and crucially NOT
# under a service-user-writable ancestor — that is the property the cron guard
# and the /usr/local/bin links both depend on. /usr/local/lib is on the root
# path from the filesystem root down (/usr, /usr/local, /usr/local/lib), so
# root ownership of the tree actually holds.
openrc_install_root=/usr/local/lib/urnetwork-provider

openrc_stage_root_owned_tool ()
{
    [ "$(${SUDO:-} id -u)" -eq 0 ] || return 1
    [ -f "$install_path/bin/urnet-tools" ] || return 1
    if ! ${SUDO:-} mkdir -p "$openrc_root_tool_dir"; then
        pr_warn "Could not create auto-update tool directory; run: sudo mkdir -p '%s'" "$openrc_root_tool_dir"
        return 1
    fi
    if ! ${SUDO:-} chown root:root "$openrc_root_tool_dir"; then
        pr_warn "Could not secure auto-update tool directory; run: sudo chown root:root '%s'" "$openrc_root_tool_dir"
        return 1
    fi
    if ! ${SUDO:-} chmod 0755 "$openrc_root_tool_dir"; then
        pr_warn "Could not set auto-update tool directory mode; run: sudo chmod 0755 '%s'" "$openrc_root_tool_dir"
        return 1
    fi
    if ${SUDO:-} cp "$install_path/bin/urnet-tools" "$openrc_root_tool_path"; then
        if ! ${SUDO:-} chown root:root "$openrc_root_tool_path"; then
            pr_warn "Could not secure auto-update tool; run: sudo chown root:root '%s'" "$openrc_root_tool_path"
            return 1
        fi
        if ! ${SUDO:-} chmod 0755 "$openrc_root_tool_path"; then
            pr_warn "Could not set auto-update tool mode; run: sudo chmod 0755 '%s'" "$openrc_root_tool_path"
            return 1
        fi
        return 0
    fi
    pr_warn "Could not stage auto-update tool; run: sudo cp '%s' '%s'" "$install_path/bin/urnet-tools" "$openrc_root_tool_path"
    return 1
}

# openrc_state_symlink_refused reports $1/.urnetwork when it is a symlink that
# must be refused: one pointing OUTSIDE the service user's own home, or one
# that cannot be resolved. That is the planted-symlink escalation, since a
# chown through it would hand a system directory to the service user. A link
# pointing INSIDE the home is a legitimate relocation and is not refused here.
# Returns 0 when refused (after printing why), 1 otherwise. Shared by the
# pre-stop guard and openrc_finalize_root_paths so a refusal happens before
# the service is stopped.
openrc_state_symlink_refused ()
{
    [ -L "$1/.urnetwork" ] || return 1
    _symlink_target="$(readlink -f "$1/.urnetwork" 2>/dev/null || true)"
    # The home itself can be reached through a symlink, so compare resolved
    # paths. An empty result must not become a pattern that matches everything.
    _symlink_home="$(readlink -f "$1" 2>/dev/null || true)"
    case "$_symlink_target" in
        "${_symlink_home:-$1}"/*)
            return 1
            ;;
    esac
    if [ -z "$_symlink_target" ]; then
        pr_err "%s/.urnetwork is a DANGEROUS symlink (unresolvable); refusing to change ownership through it" "$1"
    else
        pr_err "%s/.urnetwork points OUTSIDE the home (%s) — refusing to change ownership through it" "$1" "$_symlink_target"
    fi
    # Removing the link alone would start the provider with an empty state
    # directory, so name the way that keeps the login.
    if [ -n "$_symlink_target" ] && [ -d "$_symlink_target" ]; then
        pr_err "The provider's login and proxy state are in %s. Do not only remove the symlink: the provider would start without its login." "$_symlink_target"
        pr_err "Stop the service, move the state into the home, then re-run the installer: rc-service urnetwork stop; rm '%s/.urnetwork' && cp -a '%s' '%s/.urnetwork'" "$1" "$_symlink_target" "$1"
        pr_err "To keep the state on the other disk, use a bind mount at %s/.urnetwork in place of the symlink." "$1"
    else
        pr_err "The symlink has no usable target. If the provider's login and proxy state are on another disk, mount it first. Then replace the symlink with that directory, or with a bind mount of it, and re-run the installer."
    fi
    return 0
}

# openrc_own_state_dir USER HOME DIR: make USER the owner of DIR inside HOME.
# USER can swap DIR for a link after any check. So enter it, look where that
# led, and change the owner of that place only.
openrc_own_state_dir ()
{
    # shellcheck disable=SC2016 # expanded by the inner shell
    ${SUDO:-} sh -c '
        home=$(cd -P -- "$2" && pwd -P) && cd -P -- "$3" || exit 1
        case "$(pwd -P)" in "${home%/}"/*) chown -h "$1" . ;; *) exit 1 ;; esac
    ' own-state "$1" "$2" "$3"
}

openrc_finalize_root_paths ()
{
    # The install tree is root-owned whatever path it sits on, and under the
    # OpenRC default (/usr/local/lib/urnetwork-provider) it no longer has a
    # user-writable ancestor, so this is the step that makes root ownership
    # load-bearing rather than cosmetic. chmod a+rX keeps the
    # provider readable while the service user runs it as a non-root process.
    #
    # SYMLINKS ARE STRIPPED BEFORE THE RECURSIVE PERMISSIONS, never copied
    # through: chown -R / chmod -R dereference symlinks, so a link planted in
    # a legacy tree (the migration path copies from a user-writable home where
    # the service user could plant one) would let this step rewrite ARBITRARY
    # host files — e.g. chmod -R a+rX on a link pointing at /etc/shadow.
    # The install tree is built by this installer and must contain no
    # symlinks by construction, so deleting any that appear is fail-closed.
    if ! ${SUDO:-} find "$install_path" -type l -delete; then
        pr_err "Could not strip symlinks; inspect the tree and retry: sudo find '%s' -type l -delete" "$install_path"
        return 1
    fi
    # These two are the security property of the whole layout; a failure must
    # stop the install, not warn-and-continue into a service whose tree the
    # service user can modify.
    if ! ${SUDO:-} chown -R "root:root" "$install_path"; then
        pr_err "Could not set root ownership; retry: sudo chown -R root:root '%s'" "$install_path"
        return 1
    fi
    # go-w: mkdir -p inherits the caller's umask, which on a 002 system
    # leaves group/other writable — root-owned files do not help if the
    # service user can rename entries inside a o+w directory. a+rX keeps
    # everything readable/executable so the service user can still run the
    # provider. The root dir is pinned 0755, not mode-dependent.
    if ! ${SUDO:-} chmod -R go-w,a+rX "$install_path"; then
        pr_err "Could not secure install tree permissions; retry: sudo chmod -R go-w,a+rX '%s'" "$install_path"
        return 1
    fi
    if ! ${SUDO:-} chmod 0755 "$install_path"; then
        pr_err "Could not set install directory mode; retry: sudo chmod 0755 '%s'" "$install_path"
        return 1
    fi

    # The STATE dir is the one thing that must stay somewhere the service
    # user can write — the provider writes its JWT and live state there.
    # Default placement is the service user's home, and the installer is
    # responsible for making sure that dir exists and is owned by them.
    #
    # A pre-existing SYMLINK needs careful handling rather than refusal:
    #  - if it points INSIDE the service user's own home, follow it (a
    #    legitimate relocation, e.g. a separate filesystem mounted in the
    #    home) and chown the target — chown -h on the link is impossible to
    #    race because the link is in the user's own writable home anyway,
    #    which is the whole reason the default tree move happened;
    #  - if it points OUTSIDE the home (e.g. /etc), refuse loudly: chowning
    #    through it would hand a system directory to the service user. This
    #    is the planted-symlink escalation.
    if [ -L "$openrc_home/.urnetwork" ]; then
        if openrc_state_symlink_refused "$openrc_home"; then
            return 1
        fi
        openrc_state_target="$(readlink -f "$openrc_home/.urnetwork" 2>/dev/null || true)"
        if ! ${SUDO:-} mkdir -p "$openrc_state_target"; then
            pr_err "Could not create state directory; run: sudo mkdir -p '%s'" "$openrc_state_target"
            return 1
        fi
    else
        openrc_state_target="$openrc_home/.urnetwork"
        if ! ${SUDO:-} mkdir -p "$openrc_state_target"; then
            pr_err "Could not create state directory; run: sudo mkdir -p '%s/.urnetwork'" "$openrc_home"
            return 1
        fi
    fi
    if ! openrc_own_state_dir "$openrc_user" "$openrc_home" "$openrc_state_target"; then
        pr_err "Could not set state ownership of %s. It must be a directory inside %s" "$openrc_state_target" "$openrc_home"
        return 1
    fi

    # Create the log targets in /var/log, OWNED BY THE SERVICE USER.
    #
    # Ownership matters here and was wrong at first: supervise-daemon opens
    # output_log/error_log AFTER dropping to command_user, so a root-owned 0644
    # file cannot be opened by the service user and the child dies before exec -
    # silently, with both logs empty. Root-owning the files looked safer and
    # broke the service.
    #
    # Handing the FILES to the service user is still safe, because the safety
    # property is the DIRECTORY: /var/log is root-owned and not writable by the
    # service user, so they cannot create, rename or replace a name in it - a
    # symlink planted there is impossible. All they can do is write the log file
    # they were given, which is what a log is for.
    if ! ${SUDO:-} mkdir -p /var/log; then
        pr_err "Could not create /var/log directory; run: sudo mkdir -p /var/log"
        return 1
    fi
    for openrc_log in /var/log/urnetwork.log /var/log/urnetwork.err; do
        if [ ! -e "$openrc_log" ]; then
            if ! ${SUDO:-} touch "$openrc_log"; then
                pr_err "Could not create %s; run: sudo touch '%s'" "$openrc_log" "$openrc_log"
                return 1
            fi
        fi
    done
    if ! ${SUDO:-} chown "$openrc_user" /var/log/urnetwork.log /var/log/urnetwork.err; then
        pr_err "Could not set log ownership; run: sudo chown '%s' /var/log/urnetwork.log /var/log/urnetwork.err" "$openrc_user"
        return 1
    fi
    if ! ${SUDO:-} chmod 0644 /var/log/urnetwork.log /var/log/urnetwork.err; then
        pr_err "Could not set log modes; run: sudo chmod 0644 /var/log/urnetwork.log /var/log/urnetwork.err"
        return 1
    fi

    # Stage the root-owned tool the weekly cron will execute (see the function
    # comment: root must never exec anything reachable through a user-writable
    # directory).
    if openrc_stage_root_owned_tool; then
        pr_info "Staged the auto-update tool at %s (root-owned)." "$openrc_root_tool_path"
    fi

    # Rotate them. A provider that crash-loops (or one simply busy enough)
    # writes to these without limit, and Alpine boxes are often small VPS with a
    # couple of GB of root filesystem - filling /var/log bricks the host, not
    # just the provider. Alpine ships busybox logrotate via the `logrotate`
    # package, but the rule is harmless to install even before that package
    # exists, so write it unconditionally.
    if [ -d /etc/logrotate.d ]; then
        if ${SUDO:-} tee /etc/logrotate.d/urnetwork > /dev/null <<'ROTATE'
/var/log/urnetwork.log /var/log/urnetwork.err {
    weekly
    rotate 4
    size 10M
    missingok
    notifempty
    copytruncate
    compress
    delaycompress
}
ROTATE
        then
            ${SUDO:-} chmod 0644 /etc/logrotate.d/urnetwork || pr_warn "Could not set mode on /etc/logrotate.d/urnetwork; run: sudo chmod 0644 /etc/logrotate.d/urnetwork"
        else
            pr_warn "Could not write /etc/logrotate.d/urnetwork"
        fi
    fi
}

# openrc_revive_script prints the hourly job that starts a service again after
# supervise-daemon gave up on it (respawn_max). OpenRC marks a service failed
# when that happens. A stopped service has no mark, so this never undoes an
# operator's stop. A failed start drops the mark, so the job puts it back.
openrc_revive_script ()
{
    cat <<EOF
#!/bin/sh
# URnetwork: start the provider again after supervise-daemon gave up on it.
# Written by URnetwork setup. Cron runs this every hour.
# To cancel the retries of a service that gave up: rc-service urnetwork zap
PATH="\$PATH:/usr/sbin:/usr/bin:/sbin:/bin"
failed="$openrc_failed_dir/urnetwork"
[ -e "\$failed" ] || exit 0
# Disabled at boot means the operator does not want it running.
ls $openrc_runlevels_dir/*/urnetwork > /dev/null 2>&1 || exit 0
rc-service urnetwork start && exit 0
ln -sf "$openrc_initd_file" "\$failed"
EOF
}

# openrc_revive_target picks the hourly queue this host's cron runs and the
# service that runs it. It fails when the host has neither.
openrc_revive_target ()
{
    openrc_revive_dir=""
    openrc_revive_cron=""
    # busybox crond runs /etc/periodic from its crontab; other crons run
    # /etc/cron.hourly. /etc/crontabs/root is typically 0600 root:root (and
    # /etc/crontabs 0700 on Alpine), so read it via ${SUDO:-} when available.
    # For the non-root manual-instructions path (no SUDO) when the crontab is
    # unreadable, assume Alpine's periodic queue instead of dropping the job.
    if [ -x "$openrc_init_dir/crond" ] && [ -d "$openrc_periodic_dir" ]; then
        openrc_crontab_dir="$(dirname "$openrc_crontab_file")"
        if ${SUDO:-} grep -Eq '^[[:space:]]*[^#].*periodic/hourly' "$openrc_crontab_file" 2>/dev/null \
            || { [ -z "${SUDO:-}" ] && [ "$(id -u)" -ne 0 ] \
                 && { { [ -d "$openrc_crontab_dir" ] && [ ! -r "$openrc_crontab_dir" ]; } \
                      || { [ -e "$openrc_crontab_file" ] && [ ! -r "$openrc_crontab_file" ]; }; }; }; then
            openrc_revive_dir="$openrc_periodic_dir"
            openrc_revive_cron=crond
        fi
    fi
    if [ -z "$openrc_revive_dir" ] && [ -d "$openrc_cron_dir" ]; then
        for openrc_cron_name in cronie crond vixie-cron dcron fcron cron; do
            if [ -x "$openrc_init_dir/$openrc_cron_name" ]; then
                openrc_revive_dir="$openrc_cron_dir"
                openrc_revive_cron="$openrc_cron_name"
                break
            fi
        done
    fi
    [ -n "$openrc_revive_dir" ]
}

# openrc_install_revive installs the job above where this host's cron will run
# it, and makes sure that cron service is enabled and running. Without a cron
# service it warns and installs nothing. It never fails the install.
openrc_install_revive ()
{
    if ! openrc_revive_target; then
        pr_warn "Found no cron service, so a provider that crashes 10 times in an hour stays stopped. Install cron (Alpine: apk add busybox-openrc) and rerun the installer to have it retried hourly."
        return 0
    fi

    openrc_revive_tmp="$(mktemp 2>/dev/null)" || {
        pr_warn "Could not create a temporary file; the hourly revive job was not installed."
        return 0
    }
    openrc_revive_script > "$openrc_revive_tmp"
    openrc_revive_stage="$openrc_revive_dir/.urnetwork-revive.tmp.$$"
    if ! ${SUDO:-} cp "$openrc_revive_tmp" "$openrc_revive_stage" \
        || ! ${SUDO:-} chmod 755 "$openrc_revive_stage" \
        || ! ${SUDO:-} mv -f "$openrc_revive_stage" "$openrc_revive_dir/urnetwork-revive"; then
        rm -f "$openrc_revive_tmp"
        ${SUDO:-} rm -f "$openrc_revive_stage" 2>/dev/null || true
        pr_warn "Could not write %s/urnetwork-revive; a service that gives up stays stopped." "$openrc_revive_dir"
        return 0
    fi
    rm -f "$openrc_revive_tmp"
    if ! ${SUDO:-} rc-update add "$openrc_revive_cron" default > /dev/null 2>&1 \
        || { ! ${SUDO:-} rc-service "$openrc_revive_cron" status > /dev/null 2>&1 \
             && ! ${SUDO:-} rc-service "$openrc_revive_cron" start > /dev/null 2>&1; }; then
        pr_warn "Installed %s/urnetwork-revive, but the %s service is not enabled and running. Run: rc-update add %s default && rc-service %s start" \
            "$openrc_revive_dir" "$openrc_revive_cron" "$openrc_revive_cron" "$openrc_revive_cron"
        return 0
    fi
    pr_info "Installed %s/urnetwork-revive (run by the %s service): a provider that gives up after repeated crashes is started again within about an hour." \
        "$openrc_revive_dir" "$openrc_revive_cron"
}

# install_openrc_units: write the openrc-run service script (supervise-daemon,
# command_user = the service user, output/error logs under /var/log) and
# either install it as root or print the exact sudo commands to finish. The
# script is always staged inside the install dir so a non-root operator has a
# concrete file to copy.
install_openrc_units ()
{
    openrc_home="$(openrc_user_home)"
    openrc_staged="$install_path/urnetwork.openrc"

    # Re-enable a paused auto-update entry (including one left by a previous
    # failed install run) before anything can return early.
    openrc_restore_update_entry

    # A path warning is only meaningful when the install did NOT land in a
    # root-owned or service-user-owned location: the OpenRC default
    # (/usr/local/lib/urnetwork-provider) and an install under the service
    # user's home are both fine, but an arbitrary -i path that neither the
    # service user can read nor root owns breaks the service.
    case "$install_path" in
        "$openrc_install_root"|"$openrc_install_root"/*|"$openrc_home"/*) ;;
        *)
            pr_warn "This install is at %s but the service runs as '%s' (%s)." "$install_path" "$openrc_user" "$openrc_home"
            pr_warn "The tree must be readable by the service user; if this is not deliberate, reinstall with the default location."
            ;;
    esac

    pr_info "Writing OpenRC service script to %s" "$openrc_staged"
    cat > "$openrc_staged" <<EOF
#!/sbin/openrc-run
# URnetwork Provider — OpenRC service (written by Provider_Install_Linux.sh)
#
# supervise-daemon keeps the provider running and respawns it on exit
# (5s initial delay, 5s backoff steps up to 60s, at most 10 restarts/hour).
# command_user makes the provider run
# as '$openrc_user' with HOME=$openrc_home, so its state lives in
# $openrc_home/.urnetwork.
#
# NOTE: zero-downtime updates (HotSwap) are unavailable under OpenRC —
# supervise-daemon has no sd_notify MainPID handoff. \`urnet-tools update\`
# performs a stop/start service restart under this init system.

command="$install_path/bin/urnetwork"
command_args="provide"
command_user="$openrc_user"
supervisor="supervise-daemon"
# supervise-daemon sets neither INVOCATION_ID nor NOTIFY_SOCKET, so without this
# marker the provider cannot tell it is supervised and refuses the thrash
# watchdog's supervised restart (exit 75).
export URNETWORK_INIT=openrc
# Stop schedule. Without retry= a provider that is hung or ignores SIGTERM
# survives \`rc-service stop\` (which still reports success), and the next start
# then runs a second provider with the same identity and state. TERM first with
# room for the 30s connection drain, then KILL.
retry="TERM/40/KILL/5"
# Crash handling. respawn_max=0 means UNLIMITED, which turns a binary that
# cannot start (bad download, corrupt state, missing interface) into a 5-second
# restart loop that floods /var/log forever and never tells anyone. The systemd
# path is bounded - Restart=on-failure still hits the default StartLimitBurst -
# so this matches it: restart promptly, back off as failures repeat, then give
# up so the operator can see a stopped service instead of a spinning one.
respawn_delay=5
respawn_delay_step=5
respawn_delay_cap=60
respawn_max=10
respawn_period=3600
# Logs live under /var/log, NOT in the service user's home.
# supervise-daemon opens these files AFTER dropping to command_user, so they
# must be OWNED by that user or the child cannot start at all. That stays safe
# because the safety property is the DIRECTORY: /var/log is root-owned, so the
# service user cannot create or replace a name in it (a planted symlink is
# impossible) - they can only write the file they were given.
# /var/log is also the OpenRC convention, and it makes \`urnet-tools logs\` able
# to tail the file directly even when the service is stopped (a provider with no
# live process has no /proc/<pid>/fd/1 to read).
output_log="/var/log/urnetwork.log"
error_log="/var/log/urnetwork.err"

# supervise-daemon --stop busy-loops FOREVER when the pidfile is empty
# (OpenRC 0.63: an unparsed pid becomes 0, kill(0,0) probes the caller's own
# process group, which is always alive, so the wait never ends). stop on an
# already-stopped, never-started, or crashed-clean service must be a no-op,
# not a hang. Stop of a live service is bounded by respawn_max and the
# normal signal path; the pidfile check below is the guard for everything
# else.
stop() {
    if [ ! -s /var/run/supervise-urnetwork.pid ]; then
        ebegin "Stopping urnetwork (already stopped)"
        eend 0
        return 0
    fi
    default_stop
}

depend() {
    use net
    after firewall
}
EOF
    if ! chmod 755 "$openrc_staged"; then
        pr_err "Failed to make %s executable" "$openrc_staged"
        exit 1
    fi

    # A unit whose command_user cannot be resolved fails at every start, so
    # do NOT install/enable one: hand the operator the exact steps instead.
    if ! id "$openrc_user" > /dev/null 2>&1; then
        pr_warn "User '%s' does not exist; the service is NOT installed (a unit with an unresolvable command_user fails at every start)." "$openrc_user"
        pr_info "Create the service user and install as it:"
        pr_info "    useradd -m -s /bin/sh %s    # or: adduser -D %s" "$openrc_user" "$openrc_user"
        pr_info "    su - %s -c 'curl -fSsL %s | sh'" "$openrc_user" "$urnet_install_url"
        pr_info "The service script is staged at %s if you prefer to finish by hand." "$openrc_staged"
        return 0
    fi

    # Same rule for a user whose home directory does not exist: the service's
    # logs and state live there (and command= may point into it), so the unit
    # would fail at every start.
    if [ ! -d "$openrc_home" ]; then
        pr_warn "User '%s' has no home directory (%s); the service is NOT installed (its logs and state live there)." "$openrc_user" "$openrc_home"
        pr_info "Fix the home directory (usermod -m -d %s %s, or recreate the user with useradd -m) and re-run." "$openrc_home" "$openrc_user"
        pr_info "The service script is staged at %s if you prefer to finish by hand." "$openrc_staged"
        return 0
    fi

    # The privileged steps (install, enable, finalize paths, start)
    # prepare the service before starting it.
    # Requiring them by hand made a first-run install a two-stage ritual for no
    # security gain: the tree is root-owned either way, and the user consented
    # to a system service by running the installer at all. So when the installer
    # CAN elevate - already root, or under a sudo that works non-interactively
    # (the usual `curl ... | sudo sh` shape) - it does the work itself and says
    # what it did.
    #
    # Where it cannot elevate (a bare `su - urnet` with no sudo on the box) the
    # exact commands are still printed, so that path is never a dead end.
    if [ "$(id -u)" -ne 0 ]; then
        if command -v sudo > /dev/null 2>&1 && sudo -n true > /dev/null 2>&1; then
            pr_info "Completing the service setup with sudo."
            if ! SUDO='sudo -n' openrc_finalize_root_paths; then
                pr_err "OpenRC path preparation failed; the new provider binary is installed, service setup is incomplete and the service may be stopped. Fix the error above and rerun the installer; start the service with: sudo rc-service urnetwork start"
                return 1
            fi
            if sudo -n cp "$openrc_staged" "$openrc_initd_file" \
               && sudo -n chmod 755 "$openrc_initd_file" \
               && sudo -n rc-update add urnetwork default \
               && sudo -n rc-service urnetwork start; then
                SUDO='sudo -n' openrc_install_revive
                pr_info "Service urnetwork installed, enabled and started."
                return 0
            fi
            pr_err "OpenRC service setup failed after path preparation; the new provider binary is installed, the service may be stopped and the init script or runlevel may have changed. Check the error above and rerun the installer."
            return 1
        fi
        pr_warn "Installing a system service needs root, and sudo could not run non-interactively."
        pr_info "To finish, run these commands:"
        pr_info "    sudo cp %s %s" "$openrc_staged" "$openrc_initd_file"
        pr_info "    sudo chmod +x %s" "$openrc_initd_file"
        pr_info "    sudo rc-update add urnetwork default"
        pr_info "    sudo rc-service urnetwork start"
        openrc_revive_staged="$(dirname "$openrc_staged")/urnetwork-revive"
        if openrc_revive_target && openrc_revive_script > "$openrc_revive_staged"; then
            pr_info "To have a provider that keeps crashing retried every hour, also run:"
            pr_info "    sudo install -m 755 %s %s/urnetwork-revive" "$openrc_revive_staged" "$openrc_revive_dir"
            pr_info "    sudo rc-update add %s default && sudo rc-service %s start" "$openrc_revive_cron" "$openrc_revive_cron"
        fi
        return 0
    fi

    if ! openrc_finalize_root_paths; then
        pr_err "OpenRC path preparation failed; the new provider binary is installed, service setup is incomplete and the service may be stopped. Fix the error above and rerun the installer; start the service with: rc-service urnetwork start"
        return 1
    fi

    if ! cp "$openrc_staged" "$openrc_initd_file"; then
        pr_err "Failed to install %s" "$openrc_initd_file"
        exit 1
    fi
    if ! chmod 755 "$openrc_initd_file"; then
        pr_err "Failed to make %s executable" "$openrc_initd_file"
        exit 1
    fi

    pr_info "Enabling urnetwork in the default runlevel"
    if ! rc-update add urnetwork default; then
        pr_err "Failed to enable the urnetwork service (rc-update add urnetwork default)"
        exit 1
    fi
    openrc_install_revive

    if [ "$openrc_units_stopped" -eq 1 ]; then
        provider_start_due=0
        if ! rc-service urnetwork start; then
            pr_err "Failed to restart urnetwork after update"
            if [ -f "$install_path/bin/urnetwork.old" ]; then
                if ${SUDO:-} mv -f "$install_path/bin/urnetwork.old" "$install_path/bin/urnetwork" 2>/dev/null; then
                    ensure_extender_cap "$install_path/bin/urnetwork" || {
                        pr_err "Could not verify provider file capabilities; update stopped. Previous binary was restored but service is stopped."
                        exit 1
                    }
                    pr_err "Restored previous binary after service restart failure"
                    if ! rc-service urnetwork start; then
                        pr_err "Failed to restart urnetwork after restoring the previous binary; run: sudo rc-service urnetwork start"
                    else
                        pr_info "The restored provider service started."
                    fi
                else
                    if [ -f "$install_path/bin/urnetwork.old" ] && [ -f "$install_path/bin/urnetwork" ]; then
                        pr_err "Failed to restore previous binary; backup remains at %s and replacement at %s" "$install_path/bin/urnetwork.old" "$install_path/bin/urnetwork"
                    else
                        pr_err "Failed to restore previous binary; check backup at %s and installed binary at %s" "$install_path/bin/urnetwork.old" "$install_path/bin/urnetwork"
                    fi
                fi
            fi
            exit 1
        fi
        provider_restarted=1
        ${SUDO:-} rm -f "$install_path/bin/urnetwork.old" 2>/dev/null || true
        openrc_remove_legacy_tree
    elif openrc_service_running; then
        # The service was left running (the non-forced update path): starting
        # it would print "already started" while the OLD binary is still live.
        pr_info "The service is still running the previous binary; restart it to apply: rc-service urnetwork restart"
    else
        openrc_remove_legacy_tree
        pr_info "Start the service: rc-service urnetwork start"
    fi
}

# Run a command string as another user with HOME and the per-user systemd bus
# reachable. Prefers 'runuser', which works on SELinux-enforcing hosts where a
# root 'su' is denied ("failed to execute shell: Permission denied"); falls back
# to 'su' only when runuser is unavailable. Usage: func_run_as_user USER "CMD".
func_run_as_user ()
{
    _ru_user="$1"; shift
    _ru_home="$(getent passwd "$_ru_user" | cut -d: -f6)"; [ -n "$_ru_home" ] || _ru_home="/home/$_ru_user"
    _ru_uid="$(id -u "$_ru_user")"; _ru_rt="/run/user/$_ru_uid"
    if command -v runuser >/dev/null 2>&1; then
        # runuser preserves the caller's cwd (often /root, which the target user
        # cannot enter), so move to the user's home first.
        runuser -u "$_ru_user" -- env HOME="$_ru_home" USER="$_ru_user" LOGNAME="$_ru_user" \
            XDG_RUNTIME_DIR="$_ru_rt" DBUS_SESSION_BUS_ADDRESS="unix:path=$_ru_rt/bus" \
            sh -c "cd \"$_ru_home\" 2>/dev/null || cd /tmp; $*"
    else
        su - "$_ru_user" -c "export XDG_RUNTIME_DIR='$_ru_rt'; export DBUS_SESSION_BUS_ADDRESS='unix:path=$_ru_rt/bus'; $*"
    fi
}

# installer_linger_tty_askable reports whether the installation can ask its
# question on a terminal. The test is the open of the device: /dev/tty does not
# open at all when the process has no controlling terminal, which is the case
# for a job with no session behind it. The file mode of the node is not a
# usable test, because devtmpfs creates /dev/tty as 0620 root:tty while the
# person's own terminal opens for them.
installer_linger_tty_askable ()
{
    linger_ask_tty="${linger_tty:-/dev/tty}"
    ( : < "$linger_ask_tty" ) 2>/dev/null
}

# Enable lingering without prompting unless explicitly offered during installation.
installer_enable_linger ()
{
    linger_user="$1"
    linger_mode="${2:-quiet}"
    if ! command -v loginctl >/dev/null 2>&1; then
        pr_warn "loginctl not found; install it, then run: sudo loginctl enable-linger %s" "$linger_user"
        return 1
    fi
    if [ "$(loginctl show-user "$linger_user" -p Linger --value 2>/dev/null)" = yes ]; then
        pr_info "Systemd lingering already enabled for %s." "$linger_user"
        return 0
    fi
    if loginctl enable-linger --no-ask-password "$linger_user" && [ "$(loginctl show-user "$linger_user" -p Linger --value 2>/dev/null)" = yes ]; then
        pr_info "Systemd lingering enabled for %s." "$linger_user"
        return 0
    fi
    if [ "$linger_mode" = install ] && command -v sudo >/dev/null 2>&1; then
        # A curl | sh run has no terminal on stdin, but the person is still at
        # one, so the question is offered whenever the controlling terminal can
        # be opened. The answer is read from that terminal, which is the same
        # terminal as stdin when stdin is one.
        if [ "${FORCE:-0}" != 1 ] && installer_linger_tty_askable; then
            printf 'I can enable it with one command: sudo loginctl enable-linger %s. This asks for your sudo password. Run it now? [y/N] ' "$linger_user"
            linger_answer=""
            read -r linger_answer < "$linger_ask_tty" || linger_answer=""
            case "$linger_answer" in
                [Yy]|[Yy][Ee][Ss]) sudo loginctl enable-linger "$linger_user" || : ;;
            esac
        elif [ "${URNET_INSTALL_LINGER:-}" = sudo ]; then
            sudo -n loginctl enable-linger "$linger_user" || :
        fi
        if [ "$(loginctl show-user "$linger_user" -p Linger --value 2>/dev/null)" = yes ]; then
            pr_info "Systemd lingering enabled for %s." "$linger_user"
            return 0
        fi
    fi
    if command -v sudo >/dev/null 2>&1; then
        pr_warn "Lingering is OFF for %s. The provider will STOP when your last login session closes. Fix: sudo loginctl enable-linger %s" "$linger_user" "$linger_user"
    else
        pr_warn "Lingering is OFF for %s. The provider will STOP when your last login session closes. Run as root: loginctl enable-linger %s" "$linger_user" "$linger_user"
    fi
    return 1
}

installer_linger_summary ()
{
    linger_user="$1"
    if command -v loginctl >/dev/null 2>&1 && [ "$(loginctl show-user "$linger_user" -p Linger --value 2>/dev/null)" = yes ]; then
        pr_info "Systemd lingering is on for %s." "$linger_user"
    elif want_system_service; then
        pr_warn "Lingering is off for %s: the system service keeps running, but automatic updates stop at logout. Fix: sudo loginctl enable-linger %s" "$linger_user" "$linger_user"
    else
        pr_warn "WARNING: lingering is OFF for %s. The provider will STOP when your last login session closes. Fix: sudo loginctl enable-linger %s" "$linger_user" "$linger_user"
    fi
    return 0
}

# installer_linger_final_check prints the read-only lingering summary for a run
# that has nothing to install, so a rerun that finds the installed version
# current still tells a provider with lingering off. It never prompts, never
# runs sudo, never reinstalls, and it completes with status 0 so it cannot
# change the installer's own exit status.
installer_linger_final_check ()
{
    [ "${has_systemd:-0}" -eq 1 ] || return 0
    linger_final_user="$(id -un)"
    installer_linger_summary "$linger_final_user"
    return 0
}

# Distro-agnostic creation of a dedicated unprivileged user, then finish the
# install in that user's systemd context. Called only from the interactive
# root path; exits the script.
func_assisted_user_setup ()
{
    printf "Username to create [urnet]: "
    read -r newuser < /dev/tty
    [ -n "$newuser" ] || newuser="urnet"
    case "$newuser" in
        *[!a-z0-9_-]*) pr_err "Invalid username '%s' (use lowercase letters, digits, '-' or '_')." "$newuser"; exit 1 ;;
    esac

    if id "$newuser" >/dev/null 2>&1; then
        pr_info "User '%s' already exists; reusing it." "$newuser"
    elif command -v useradd >/dev/null 2>&1; then
        useradd -m -s /bin/sh "$newuser" || { pr_err "useradd failed for '%s'." "$newuser"; exit 1; }
        pr_info "Created user '%s'." "$newuser"
    elif command -v adduser >/dev/null 2>&1; then
        adduser -D "$newuser" 2>/dev/null || adduser "$newuser" || { pr_err "adduser failed for '%s'." "$newuser"; exit 1; }
        pr_info "Created user '%s'." "$newuser"
    else
        pr_err "No 'useradd' or 'adduser' found. Create a user manually and re-run as them."
        exit 1
    fi

    # Grant admin group membership so the user can later run 'urnet-tools optimize'.
    for grp in sudo wheel; do
        if getent group "$grp" >/dev/null 2>&1; then
            if command -v usermod >/dev/null 2>&1; then
                usermod -aG "$grp" "$newuser" 2>/dev/null && pr_info "Added '%s' to group '%s'." "$newuser" "$grp"
            elif command -v addgroup >/dev/null 2>&1; then
                addgroup "$newuser" "$grp" 2>/dev/null && pr_info "Added '%s' to group '%s'." "$newuser" "$grp"
            fi
            break
        fi
    done

    uid="$(id -u "$newuser")"
    runtime="/run/user/$uid"

    # Lingering starts the user's systemd + D-Bus without a login session.
    installer_enable_linger "$newuser" || :

    # Wait for the per-user bus socket to appear (logind creates it asynchronously).
    i=0
    while [ ! -S "$runtime/bus" ] && [ "$i" -lt 15 ]; do
        sleep 1
        i=$((i + 1))
    done

    if [ -S "$runtime/bus" ]; then
        pr_info "Finishing the install as '%s'..." "$newuser"
        func_run_as_user "$newuser" "curl -fSsL '$urnet_install_url' | sh" || true

        if func_run_as_user "$newuser" "systemctl --user is-enabled urnetwork.service >/dev/null 2>&1"; then
            pr_info "Done. The provider is installed as a user service under '%s'." "$newuser"
            installer_linger_user="$newuser"
            installer_linger_summary "$installer_linger_user"
            exit 0
        fi
        pr_warn "Could not confirm the user service from this session."
    else
        pr_warn "The user session bus for '%s' did not come up in time." "$newuser"
    fi

    # Bulletproof fallback: a real login session always sets up the bus correctly.
    pr_info "Log in as '%s' (a fresh SSH or console session) and run:" "$newuser"
    pr_info "    curl -fSsL %s | sh" "$urnet_install_url"
    exit 0
}

# When run as root, the user-level systemd service cannot be set up (root has no
# user session bus). Guide the operator rather than silently leaving a broken
# install. Non-systemd hosts (e.g. containers) are unaffected and proceed.
func_root_guard ()
{
    [ "$(id -u)" -eq 0 ] || return 0
    [ "$has_systemd" -eq 1 ] || return 0

    pr_warn "You are running the installer as root."
    pr_info "The provider runs as a user-level systemd service (systemctl --user), which"
    pr_info "needs a session bus that root lacks. As root the service cannot be enabled"
    pr_info "and you will hit 'Failed to connect to bus' errors."

    # Non-interactive (curl | sh with no terminal, -f, or a container whose
    # /dev/tty node exists but cannot be opened): cannot prompt. Preserve the
    # documented root tools-only path, but warn loudly and show the fix.
    # `[ -r /dev/tty ]` is not enough: under `docker run` the node is readable
    # but opening it fails with ENXIO, so the old guard fell through to a read
    # that returned an empty choice and exited 1. Probe by OPENING it.
    if [ "${FORCE:-0}" = "1" ] || ! { : < /dev/tty ; } 2>/dev/null; then
        pr_warn "No interactive terminal; continuing with tools only (no service)."
        pr_info "To run the provider service, create a user and install as them:"
        pr_info "    useradd -m -s /bin/sh urnet && loginctl enable-linger urnet"
        pr_info "    su - urnet -c 'curl -fSsL %s | sh'" "$urnet_install_url"
        return 0
    fi

    printf "\n  1) Create a dedicated user now and finish as them (recommended)\n"
    printf "  2) Show the manual steps and exit\n"
    printf "  3) Continue as root (install tools only, no service)\n"
    printf "Choose [1/2/3]: "
    read -r choice < /dev/tty
    printf "\n"

    case "$choice" in
        1) func_assisted_user_setup ;;
        2)
            pr_info "Run these as your normal (non-root) user:"
            pr_info "    sudo useradd -m -s /bin/sh urnet && sudo loginctl enable-linger urnet"
            pr_info "    su - urnet -c 'curl -fSsL %s | sh'" "$urnet_install_url"
            exit 0
            ;;
        3) pr_warn "Continuing as root: tools only, the user service will be skipped." ;;
        *) pr_err "Invalid choice '%s'." "$choice"; exit 1 ;;
    esac
}

download_asset ()
{
    url="$1"
    output="$2"
    
    # Try curl first
    if command -v curl > /dev/null; then
        # --retry 3: retry on transient errors (500, 502, 503, 504, 408)
        # --retry-connrefused: retry even if connection is refused
        # --retry-delay 2: wait 2 seconds between retries
        opts="--progress-bar --connect-timeout 10 --retry 3 --retry-delay 2 --retry-connrefused -fL"
        if [ "$FORCE_IPV4" -eq 1 ]; then
            opts="-4 $opts"
        fi
        
        if curl $opts "$url" -o "$output"; then
            return 0
        fi
        pr_warn "curl failed to download asset, trying wget fallback..."
    fi

    # Try wget fallback. BusyBox wget REJECTS GNU-only options outright (it
    # spells the connect timeout -T, not --connect-timeout), so probing for
    # GNU flags and then passing them aborted the download before any network
    # attempt was made. wget_retry_download passes only portable flags.
    if command -v wget > /dev/null; then
        if wget_retry_download "$url" "$output"; then
            return 0
        fi
    fi

    return 1
}

install_downloaded_tool ()
{
    tool_source="$1"
    tool_target="$install_path/bin/urnet-tools"
    if [ -e "$tool_target" ]; then
        if ! mv -f "$tool_target" "$tool_target.old"; then
            pr_err "Could not back up urnet-tools. The provider binary is installed; service setup has not finished and the service may be stopped. Run: sudo mv -f '%s' '%s'" "$tool_target" "$tool_target.old"
            return 1
        fi
    fi
    if ! cp "$tool_source" "$tool_target"; then
        pr_err "Could not copy urnet-tools. The provider binary is installed; service setup has not finished and the service may be stopped. Previous tool, if any, is at %s. Fix the copy error and rerun the installer." "$tool_target.old"
        return 1
    fi
    if ! chmod 755 "$tool_target"; then
        pr_err "Could not make urnet-tools executable. The provider binary and tool are installed; service setup has not finished and the service may be stopped. Run: sudo chmod 755 '%s'" "$tool_target"
        return 1
    fi
    if [ -e "$tool_target.old" ]; then
        rm -f "$tool_target.old" || pr_warn "Could not remove the old tool backup; run: sudo rm -f '%s'" "$tool_target.old"
    fi
}

# Standalone installers are piped to sh. Keep this block identical across Unix.
release_bytes() {
    _size=
    if command -v release_asset_scan >/dev/null 2>&1; then
        _size=$(release_asset_scan "$release_json" "$provider_asset" size)
    elif command -v jq >/dev/null 2>&1; then
        _size=$(printf '%s' "$release_json" | jq -r --arg a "$provider_asset" '
            [.assets[] | select(.name == $a)] | select(length == 1) |
            .[0].size | numbers' 2>/dev/null)
    elif command -v python3 >/dev/null 2>&1; then
        _size=$(printf '%s' "$release_json" | python3 -c '
import json,sys
asset, = (a for a in json.load(sys.stdin)["assets"] if a["name"] == sys.argv[1])
if type(asset["size"]) is int: print(asset["size"])' "$provider_asset" 2>/dev/null)
    fi
    case $_size in ''|0*|*[!0-9]*|????????????????*) ;; *) echo "$_size"; return ;; esac
    for _url_size in "$1" "$2"; do
        if command -v curl >/dev/null 2>&1; then
            _headers=$(curl -fsSIL "$_url_size" 2>/dev/null) || continue
        elif command -v fetch >/dev/null 2>&1; then
            _headers="Content-Length: $(fetch -qs "$_url_size" 2>/dev/null)" || continue
        else
            _headers=$(wget --spider -S "$_url_size" 2>&1) || continue
        fi
        _size=$(printf '%s\n' "$_headers" | awk '
            $1 ~ /^HTTP\// { n="" }
            tolower($1)=="content-length:" { n=$2; sub(/\r$/, "", n) }
            END { if (n ~ /^[1-9][0-9]*$/ && length(n)<16) print n }')
        if [ -n "$_size" ]; then echo "$_size"; return; fi
    done
    pr_err "Cannot determine download size for %s from metadata or Content-Length" "$provider_asset" >&2
    return 1
}

available_bytes() {
    _df=$(LC_ALL=C df -Pk "$1" 2>/dev/null) || return 0
    printf '%s\n' "$_df" | awk '
        NR==2 && $4 ~ /^-?[0-9]+$/ { printf "%.0f", ($4>0 ? $4*1024 : 0) }'
}

# GNU tar uses owner/group, BSD tar uses separate owner and group fields.
# Emit only validated regular file names. Reject duplicate entries.
selected_members() {
    _listing=$(LC_ALL=C tar -tzvf "$tarball") || return 1
    printf '%s\n' "$_listing" | awk -v platform="$1" -v flat="$2" '
        /^-/ {
            path=$NF; sub(/^\.\//,"",path)
            if (path==platform "/provider" || (flat && path=="provider")) {
                if (++providers>1) exit 1
                binary=$NF
            } else if (path=="urnet-tools") {
                if (tool!="") exit 1
                tool=$NF
            } else next
            bytes=($2 ~ /\// ? $3 : $5)
            if (bytes !~ /^[0-9]+$/ || (!bytes && path!="urnet-tools")) exit 1
            total+=bytes
        }
        END {
            if (!providers) exit 1
            printf "%.0f %s %s\n",total,binary,tool
        }'
}

prepare_release() {
    _platform=$1
    _flat=$2
    _advisory_bytes=1073741824
    _compressed=$(release_bytes "$3" "$4") || exit 1
    if [ -n "${TMPDIR:-}" ]; then
        set -- "$TMPDIR"
    else
        set -- /var/tmp "$(dirname "$install_path")" /tmp
    fi
    _deferred=
    for _pass in measured unknown; do
        [ "$_pass" = measured ] || [ -n "$_deferred" ] || break
        _index=0
        for _base do
            _index=$((_index+1))
            if [ "$_pass" = unknown ]; then
                case " $_deferred " in *" $_index "*) ;; *) continue ;; esac
            fi
            case $_base in /*) ;; *) _base=$PWD/$_base ;; esac
            if ! tmpdir=$(mktemp -d "$_base/urnetwork.XXXXXXXX"); then
                pr_warn "%s missing or unwritable (download requires %s bytes)" "$_base" "$_compressed" >&2
                continue
            fi
            tarball=$tmpdir/provider.tar.gz
            _before=$(available_bytes "$tmpdir")
            _free=$_before
            _need=$_compressed
            for _stage in download extraction; do
                if [ -z "$_free" ]; then
                    pr_warn "%s free space unknown for %s (requires %s bytes)" "$_base" "$_stage" "$_need" >&2
                    if [ "$_pass" = measured ]; then
                        _deferred="$_deferred $_index"
                        break
                    fi
                elif [ "$_free" -lt "$_need" ]; then
                    pr_warn "%s has %s bytes available, %s requires %s bytes" "$_base" "$_free" "$_stage" "$_need" >&2
                    break
                fi
                if [ "$_stage" = download ]; then
                    fetch_provider || exit 1
                    _members=$(selected_members "$_platform" "$_flat") || {
                        pr_err "Cannot inspect %s or missing valid provider for %s" "$tarball" "$_platform"
                        exit 1
                    }
                    _need=${_members%% *}
                    _free=$(available_bytes "$tmpdir")
                    continue
                fi
                if [ -n "$_before" ] && [ "$_before" -lt "$_advisory_bytes" ]; then
                    pr_warn "Low space at %s (%s bytes free before download, below 1 GiB), continuing" "$_base" "$_before" >&2
                fi
                # Only the fixed paths accepted by selected_members can reach tar.
                # shellcheck disable=SC2086
                set -- ${_members#* }
                if ! tar -xzf "$tarball" -C "$tmpdir" "$@" || [ ! -f "$tmpdir/$1" ] || [ ! -s "$tmpdir/$1" ]; then
                    pr_err "Failed to extract provider from %s into %s" "$tarball" "$tmpdir"
                    exit 1
                fi
                rm -f "$tarball" || exit 1
                return 0
            done
            rm -rf "$tmpdir" || exit 1
            tmpdir=
        done
    done
    pr_err "No usable work directory. Set TMPDIR to a writable filesystem with enough space. A nonempty TMPDIR is binding."
    exit 1
}
# End release preflight

do_install ()
{
    : "${tag:=latest}"
    : "${no_modify_bashrc:=0}"
    original_operation="$operation"

    install_logo

    # OpenRC hosts run the provider as a system service under the service
    # user (default 'urnet'). When root installs with the DEFAULT install
    # path, land the install inside that user's home: the supervised process
    # must be able to execute the binary, and `urnet-tools update` run by
    # that user must be able to replace it — neither works from root's home.
    # An explicit -i/--install path always wins. do_uninstall resolves the
    # same path through the same helper.
    openrc_path_before="$install_path"
    # Refuse an unsafe state symlink before the migration below, so a refusal
    # changes nothing at all.
    if [ "$has_systemd" -eq 0 ] && [ "$has_openrc" -eq 1 ] && [ "$(id -u)" -eq 0 ] &&
        openrc_state_symlink_refused "$(openrc_user_home)"; then
        pr_err "The provider stays as it was."
        exit 1
    fi
    openrc_migrating=1
    openrc_maybe_redirect_install_path
    if [ "$install_path" != "$openrc_path_before" ]; then
        pr_info "OpenRC service user '%s': installing under %s" "$openrc_user" "$install_path"
    elif [ "$has_openrc" -eq 1 ] && [ "$(id -u)" -eq 0 ] && [ "$install_path_explicit" -eq 0 ]; then
        pr_warn "Service user '%s' has no home directory (%s); installing to %s." "$openrc_user" "$(openrc_user_home)" "$install_path"
    fi

    # Dependency Check
    if ! command -v curl > /dev/null && ! command -v wget > /dev/null; then
        pr_info "Neither 'curl' nor 'wget' found; installing a downloader..."
        install_downloader || {
            pr_err "Neither 'curl' nor 'wget' is available, and neither could be installed."
            pr_err "Install one manually (for example 'apt-get install curl' or 'apk add curl') and re-run."
            exit 1
        }
    fi

    if ! install_json_parser; then
        pr_err "Neither 'jq' nor 'python3' is available, and neither could be installed."
        pr_err "Install one manually (for example 'apt-get install jq' or 'apk add jq') and re-run."
        exit 1
    fi

    case "$operation" in
        install)
            case "$0" in
                *"/urnet-tools"|*"/bin/urnet-tools")
                    pr_err "Invalid operation '%s'" "$operation"
                    exit 1
                    ;;
            esac

            func_root_guard

            while [ $# -gt 0 ]; do
                case "$1" in
                    -t|--tag)
                        if [ -z "$2" ]; then
                            opt_requires_arg "$1"
                            exit 1
                        fi

                        tag="$2"

                        if [ "$tag" != "latest" ] && [ "$(echo "$tag" | cut -c -1)" != "v" ]; then
                            tag="v$tag"
                        fi 

                        shift 2
                        ;;

                    -4|--ipv4)
                        FORCE_IPV4=1
                        shift
                        ;;

                    -B|--no_modify_bashrc)
                        no_modify_bashrc=1
                        shift
                        ;;

                    --system)
                        system_service=1
                        shift
                        ;;

                    -*)
                        pr_err "Invalid option '%s'" "$1"
                        exit 1
                        ;;

                    *)
                        pr_err "Invalid argument '%s'" "$1"
                        exit 1
                        ;;
                esac
            done

            ;;

        update)
            no_modify_bashrc=1
            force_update=0

            while [ $# -gt 0 ]; do
                case "$1" in
                    -f|--force)
                        force_update=1
                        FORCE=1
                        shift
                        ;;

                    -t|--tag)
                        if [ -z "$2" ]; then
                            opt_requires_arg "$1"
                            exit 1
                        fi

                        tag="$2"

                        if [ "$tag" != "latest" ] && [ "$(echo "$tag" | cut -c -1)" != "v" ]; then
                            tag="v$tag"
                        fi

                        shift 2
                        ;;

                    -*)
                        pr_warn "Ignoring unknown option '%s'" "$1"
                        shift
                        ;;

                    *)
                        pr_warn "Ignoring unknown argument '%s'" "$1"
                        shift
                        ;;
                esac
            done

            ;;

        reinstall)
            if [ ! -f "$version_file" ]; then
                pr_err "Could not determine the currently installed version"
                exit 1
            fi

	   		tag="$(cat "$version_file")"

            while [ $# -gt 0 ]; do
                case "$1" in
                    -t|--tag)
                        if [ -z "$2" ]; then
                            opt_requires_arg "$1"
                            exit 1
                        fi

                        tag="$2"

                        if [ "$tag" != "latest" ] && [ "$(echo "$tag" | cut -c -1)" != "v" ]; then
                            tag="v$tag"
                        fi 

                        shift 2
                        ;;

                    -4|--ipv4)
                        FORCE_IPV4=1
                        shift
                        ;;

                    -B|--no_modify_bashrc)
                        no_modify_bashrc=1
                        shift
                        ;;

                    --system)
                        system_service=1
                        shift
                        ;;

                    -*)
                        pr_err "Invalid option '%s'" "$1"
                        exit 1
                        ;;

                    *)
                        pr_err "Invalid argument '%s'" "$1"
                        exit 1
                        ;;
                esac
            done
            ;;
    esac

    if [ "$system_service" -eq 1 ]; then
        if [ "$has_systemd" -ne 1 ] || [ ! -d "$systemd_booted_dir" ]; then
            pr_err "--system needs systemd as the init system, and this system doesn't run it"
            exit 1
        fi
        if [ "$(id -u)" -ne 0 ] && ! command -v sudo > /dev/null; then
            pr_err "--system needs root once to install the system service, and there is no sudo here"
            pr_err "Run this again as root, or without --system"
            exit 1
        fi
        if system_unit_foreign; then
            pr_err "A urnetwork system unit in %s was not installed by this installer for %s. It stays as it is." "$system_unit_dir" "$(id -un)"
            exit 1
        fi
    fi

    api_url=""

    if [ "$tag" = "latest" ] || [ -z "$tag" ]; then
        tag=latest
        api_url="$api_base/releases/latest"
    else
        api_url="$api_base/releases/tags/$tag"
    fi

    pr_info "Fetching release information for tag: %s" "$tag"

    release="$(network_fetch "$api_url" 2>/dev/null || true)"

    version_to_install="$(get_version_from_api_response "$release" 2>&1)"
    release_date="$(get_release_date_from_api_response "$release" 2>&1)"

    # If tag was "latest" and API failed to provide a version, try the redirect trick
    if [ "$tag" = "latest" ] && [ -z "$version_to_install" ]; then
        if command -v curl > /dev/null; then
            tag_url=$(curl -Ls -o /dev/null -w %{url_effective} "https://github.com/full-bars/urnetwork-3.23-fix/releases/latest")
            if [ -n "$tag_url" ] && [ "$tag_url" != "https://github.com/full-bars/urnetwork-3.23-fix/releases/latest" ]; then
                version_to_install="${tag_url##*/}"
            fi
        fi
    fi

    # If API failed and a specific tag was requested, just use the requested tag
    if [ "$tag" != "latest" ] && [ -z "$version_to_install" ]; then
        version_to_install="$tag"
    fi

    # Fallback: try dl.fullbars.xyz latest-version endpoint
    if [ -z "$version_to_install" ]; then
        if worker_version="$(network_fetch "$urnet_dl_base/latest-version" 2>/dev/null)"; then
            version_to_install="$(printf "%s" "$worker_version" | tr -d '[:space:]')"
        fi
    fi

    if [ -z "$version_to_install" ]; then
        pr_err "Failed to fetch release information for tag: %s" "$tag"
        exit 1
    fi

    # Resolve tag to the actual version for subsequent asset URL logic
    if [ "$tag" = "latest" ] && [ -n "$version_to_install" ]; then
        tag="$version_to_install"
    fi

    if [ "$operation" = "update" ] && [ -f "$install_path/.date" ] && [ -f "$install_path/.version" ]; then
        install_release_date="$(cat "$install_path/.date")"
        installed_version="$(cat "$install_path/.version")"

        # If release_date could not be parsed, fall back to version string comparison
        if [ -z "$release_date" ]; then
            pr_info "Unable to parse release date from API; using version string comparison"
            if [ "$force_update" = "1" ]; then
                pr_info "Force flag enabled, reinstalling version %s" "$version_to_install"
            elif [ "$version_to_install" != "$installed_version" ]; then
                pr_info "Version %s differs from installed version %s, continuing upgrade" "$version_to_install" "$installed_version"
            else
                pr_info "Installed version %s is already up-to-date" "$installed_version"
                installer_linger_final_check
                exit 0
            fi
        else
            # Validate dates are numeric before comparison
            if ! printf '%s' "$install_release_date" | grep -qE '^[0-9]+$' || ! printf '%s' "$release_date" | grep -qE '^[0-9]+$'; then
                pr_info "Invalid date format from API; using version string comparison"
                if [ "$force_update" = "1" ]; then
                    pr_info "Force flag enabled, reinstalling version %s" "$version_to_install"
                elif [ "$version_to_install" != "$installed_version" ]; then
                    pr_info "Version %s differs from installed version %s, continuing upgrade" "$version_to_install" "$installed_version"
                else
                    pr_info "Installed version %s is already up-to-date" "$installed_version"
                    installer_linger_final_check
                    exit 0
                fi
            else
                if [ "$force_update" = "1" ]; then
                    pr_info "Force flag enabled, reinstalling version %s" "$version_to_install"
                elif [ "$install_release_date" -lt "$release_date" ]; then
                    pr_info "Version %s is newer than the installed version %s" "$version_to_install" "$installed_version"
                    pr_info "Continuing upgrade"
                else
                    pr_info "Installed version is up-to-date"
                    installer_linger_final_check
                    exit 0
                fi
            fi
        fi
    fi

    # Construct download URL directly from GitHub release pattern
    # instead of parsing potentially malformed API JSON.
    # We MUST have a real tag name here; "latest" is not a valid download tag.
    if [ "$tag" = "latest" ]; then
        pr_err "Could not resolve 'latest' tag to a specific version. GitHub API might be unreachable."
        exit 1
    fi
    dl_url="$urnet_dl_base/releases/download/$tag/urnetwork-provider-$tag.tar.gz"
    mirror_url="$urnet_github_dl_base/$tag/urnetwork-provider-$tag.tar.gz"
    provider_asset="urnetwork-provider-$tag.tar.gz"
    
    # The release listing is required even when the asset has no digest.
    if ! command -v jq >/dev/null 2>&1 && ! command -v python3 >/dev/null 2>&1; then
        pr_err "Neither jq nor python3 is installed; cannot read release metadata for %s (%s). Refusing to install. Install jq or python3 and retry." "$tag" "$provider_asset"
        exit 1
    fi
    release_json="${release_json:-${release:-}}"
    if ! release_lists_asset "$release_json" "$provider_asset"; then
        release_json_tag="$(network_fetch "$api_base/releases/tags/$tag" 2>/dev/null || true)"
        release_lists_asset "$release_json_tag" "$provider_asset" && release_json="$release_json_tag"
    fi
    if ! release_lists_asset "$release_json" "$provider_asset"; then
        if [ -z "$release_json" ]; then
            pr_err "Could not fetch release metadata for %s to verify asset %s (GitHub API unreachable or rate-limited); refusing to install." "$tag" "$provider_asset"
        else
            pr_err "Release metadata for %s does not list asset %s; refusing to install." "$tag" "$provider_asset"
        fi
        exit 1
    fi
    provider_digest="$(get_asset_digest_from_api_response "$release_json" "$provider_asset")"

    pr_info "Downloading: %s" "$dl_url"
    
    tmpdir=
    provider_start_due=0
    provider_restarted=0
    trap 'restart_stopped_provider; [ -z "$tmpdir" ] || rm -rf "$tmpdir"' EXIT
    trap 'install_interrupted' HUP INT TERM
    user_unit_stopped=0
    system_took_over=0
    system_installed=0
    provider_swap_pending=0
    install_failed=0
    fetch_provider() {
        if ! download_asset "$dl_url" "$tarball"; then
            pr_warn "Primary download failed, trying GitHub mirror..."
            if ! download_asset "$mirror_url" "$tarball"; then
                pr_err "Failed to download from both primary and mirror"
                exit 1
            fi
        fi

        if [ -n "$provider_digest" ]; then
            if ! verify_sha256_file "$tarball" "$provider_digest"; then
                actual="$(compute_sha256_file "$tarball")"
                pr_err "SHA-256 digest mismatch for provider asset '%s': expected %s, got %s" "$provider_asset" "$provider_digest" "${actual:-<unknown>}"
                exit 1
            fi
            pr_info "Provider asset sha256 verified (%s)" "$provider_asset"
        else
            pr_warn "Release %s has no sha256 digest for '%s'; continuing without verification" "$tag" "$provider_asset"
        fi
    }
    if [ -z "$URNETWORK_NO_DOWNLOAD_TARBALL" ]; then
        prepare_release "linux/$arch" 0 "$dl_url" "$mirror_url"
    else
        tmpdir=$(mktemp -d) || exit 1
    fi
    workdir=$tmpdir
    bindir="$workdir/linux/$arch"
    bin_program="$bindir/provider"
    cd "$workdir" || exit 1

    # the user unit's state, before the install stops it, for the system
    # service that takes it over (either --system or the port 443 offer)
    user_unit_was_active=0

    if [ "$has_systemd" -eq 1 ]; then
        install_systemd_units prepare
        if [ -f "$systemd_service" ]; then
            systemctl --user is-active --quiet urnetwork.service 2>/dev/null && user_unit_was_active=1
        fi
        # ask for the sudo password before stopping a running provider, so a
        # refused password leaves it untouched
        if [ "$system_service" -eq 1 ] && [ "$user_unit_was_active" -eq 1 ] &&
            [ "$(id -u)" -ne 0 ] && command -v sudo > /dev/null 2>&1; then
            if ! sudo true; then
                pr_err "Could not run sudo, so the system service is not set up. The provider stays as it was."
                exit 1
            fi
        fi
        [ -f "$systemd_service" ] && user_unit_stopped=1
        stop_systemd_units
    fi

    if [ "$has_systemd" -eq 0 ] && [ "$has_openrc" -eq 1 ]; then
        stop_openrc_units
    fi

    if [ -d "$install_path" ] && [ "$operation" = "install" ]; then
        pr_info "Found existing installation in $install_path, updating instead"
        operation=update
        no_modify_bashrc=1
    else
        if [ ! -d "$install_path" ]; then
            pr_info "Creating directory '%s'" "$install_path"

            if ! mkdir -p "$install_path"; then
                pr_err "Failed to create directory '%s'" "$install_path"
                exit 1
            fi
        fi

        if ! mkdir -p "$install_path/bin"; then
            pr_err "Failed to create directory '%s'" "$install_path/bin"
            exit 1
        fi
    fi

    if [ -z "$URNETWORK_NO_DOWNLOAD_TARBALL" ]; then
        staged_bin="$install_path/bin/.urnetwork.new.$$"
        if ! ${SUDO:-} cp "$bin_program" "$staged_bin"; then
            pr_err "Failed to stage provider binary"
            ${SUDO:-} rm -f "$staged_bin" 2>/dev/null || true
            exit 1
        fi
        if ! ${SUDO:-} chmod 755 "$staged_bin"; then
            pr_err "Failed to chmod staged provider binary"
            ${SUDO:-} rm -f "$staged_bin" 2>/dev/null || true
            exit 1
        fi

        provider_swap_pending=0
        if [ -f "$install_path/bin/urnetwork" ]; then
            if ${SUDO:-} cp -p "$install_path/bin/urnetwork" "$install_path/bin/urnetwork.old" 2>/dev/null || \
               ${SUDO:-} cp "$install_path/bin/urnetwork" "$install_path/bin/urnetwork.old" 2>/dev/null; then
                provider_swap_pending=1
            else
                # No backup means a failed start could not be rolled back, so
                # the live binary is left untouched.
                pr_err "Could not back up the current binary to %s; refusing to replace it" "$install_path/bin/urnetwork.old"
                ${SUDO:-} rm -f "$install_path/bin/urnetwork.old" "$staged_bin" 2>/dev/null || true
                exit 1
            fi
        fi

        if ! ${SUDO:-} mv -f "$staged_bin" "$install_path/bin/urnetwork"; then
            pr_err "Failed to install provider binary"
            ${SUDO:-} rm -f "$staged_bin" 2>/dev/null || true
            if [ "$provider_swap_pending" -eq 1 ] && [ ! -f "$install_path/bin/urnetwork" ] && [ -f "$install_path/bin/urnetwork.old" ]; then
                if ${SUDO:-} mv -f "$install_path/bin/urnetwork.old" "$install_path/bin/urnetwork" 2>/dev/null; then
                    ensure_extender_cap "$install_path/bin/urnetwork" || { pr_err "Could not verify provider file capabilities; update stopped"; exit 1; }
                fi
            fi
            exit 1
        fi
        ensure_extender_cap "$install_path/bin/urnetwork" quiet || {
            pr_err "Could not verify provider file capabilities. The new provider binary is installed; service setup has not finished and the service may be stopped. Run: sudo setcap cap_net_bind_service=+ep '%s'" "$install_path/bin/urnetwork"
            exit 1
        }
    fi
    cd "$script_rundir" || {
        pr_err "Could not return to initial working directory. The new provider binary is installed; service setup has not finished and the service may be stopped."
        exit 1
    }

    # --- urnet-tools install ---
    # The tool is now a Go binary shipped as a standalone release asset
    # (urnet-tools-<os>-<arch>, v3.23.0-fix.28+). Prefer it — digest-verified
    # against the release API — and fall back to the legacy self-copy shell
    # script only for releases that predate the Go asset. The Go tool is
    # self-updating (`urnet-tools update` refreshes its own binary), so this
    # shell path is a one-time handoff.
    tool_installed=0
    if [ -n "$tag" ] && [ "$tag" != "latest" ]; then
        tool_asset="urnet-tools-linux-$arch"
        tool_dl_url="$urnet_dl_base/releases/download/$tag/$tool_asset"
        tool_mirror_url="$urnet_github_dl_base/$tag/$tool_asset"

        # Resolve the digest from the release API. Empty digest = the release
        # predates tool assets (or the asset is missing) → fall back to shell.
        tool_digest=""
        if release_json="$(network_fetch "$api_base/releases/tags/$tag" 2>/dev/null)"; then
            tool_digest="$(get_asset_digest_from_api_response "$release_json" "$tool_asset")"
        fi

        if [ -n "$tool_digest" ]; then
            pr_info "Installing Go urnet-tools binary (%s)..." "$tool_asset"
            if download_asset "$tool_dl_url" "$workdir/$tool_asset"; then
                if verify_sha256_file "$workdir/$tool_asset" "$tool_digest"; then
                    install_downloaded_tool "$workdir/$tool_asset" || exit 1
                    tool_installed=1
                else
                    pr_warn "urnet-tools sha256 mismatch, falling back to shell script"
                fi
            else
                pr_warn "Primary tool download failed, trying GitHub mirror..."
                if download_asset "$tool_mirror_url" "$workdir/$tool_asset"; then
                    if verify_sha256_file "$workdir/$tool_asset" "$tool_digest"; then
                        install_downloaded_tool "$workdir/$tool_asset" || exit 1
                        tool_installed=1
                    else
                        pr_warn "urnet-tools sha256 mismatch (mirror), falling back to shell script"
                    fi
                else
                    pr_warn "Mirror tool download failed, falling back to shell script"
                fi
            fi
        fi
    fi

    if [ "$tool_installed" -ne 1 ]; then
        # Legacy fallback: self-copy the shell script (releases that predate
        # the Go tool asset, or 386 hosts with no Go asset).
        # Priority: tarball-bundled script > GitHub fetch > running script
        script=""
        if [ -f "$workdir/urnet-tools" ]; then
            script="$(cat "$workdir/urnet-tools" 2>/dev/null)"
        fi

        if [ -z "$script" ]; then
            if [ "$original_operation" = "update" ] || [ "$original_operation" = "reinstall" ]; then
                pr_info "Fetching latest urnet-tools from GitHub..."
                if ! script="$(network_fetch "$urnet_install_url")"; then
                    pr_err "Failed to fetch latest urnet-tools from GitHub, using current version"
                    script="$(cat "$0" 2>/dev/null)"
                fi
            fi
        fi

        if [ -z "$script" ]; then
            script="$(cat "$0" 2>/dev/null)"
            if [ -z "$script" ]; then
                pr_info "Fetching urnet-tools from GitHub..."
                script="$(network_fetch "$urnet_install_url")"
            fi
        fi

        cd "$workdir" || {
            pr_err "Could not enter temporary work directory. The new provider binary is installed; service setup has not finished and the service may be stopped."
            exit 1
        }

        if [ -f "urnet-tools" ]; then
            script_override="$(cat "urnet-tools" 2>/dev/null)"
            if [ -n "$script_override" ]; then
                script="$script_override"
            fi
        fi

        if [ -z "$script" ]; then
            pr_err "Could not read urnet-tools script. The new provider binary is installed; service setup has not finished and the service may be stopped."
            exit 1
        fi

        staged_tool="$install_path/bin/.urnet-tools.new.$$"
        tool_target="$install_path/bin/urnet-tools"
        if ! printf "%s\n" "$script" > "$staged_tool"; then
            pr_err "Could not write urnet-tools script. The new provider binary is installed; service setup has not finished and the service may be stopped."
            rm -f "$staged_tool" 2>/dev/null || true
            exit 1
        fi
        if ! chmod 755 "$staged_tool"; then
            pr_err "Could not make urnet-tools executable. The new provider binary is installed; service setup has not finished and the service may be stopped. Run: sudo chmod 755 '%s'" "$tool_target"
            rm -f "$staged_tool" 2>/dev/null || true
            exit 1
        fi
        if [ -e "$tool_target" ]; then
            if ! mv -f "$tool_target" "$tool_target.old"; then
                pr_err "Could not back up urnet-tools. The new provider binary is installed; service setup has not finished and the service may be stopped. Run: sudo mv -f '%s' '%s'" "$tool_target" "$tool_target.old"
                rm -f "$staged_tool" 2>/dev/null || true
                exit 1
            fi
        fi
        if ! mv -f "$staged_tool" "$tool_target"; then
            pr_err "Could not install urnet-tools. The new provider binary is installed; service setup has not finished and the service may be stopped. Run: sudo mv -f '%s' '%s'" "$staged_tool" "$tool_target"
            exit 1
        fi
        rm -f "$tool_target.old" 2>/dev/null || true

        # Note: the GitHub-fetched script above (from main branch) is the canonical
        # version. The tarball copy is NOT used here to avoid overwriting with stale
        # bundled content that may lack the latest fix.
    fi

    # after the tool is installed: both depend on what it can do
    drop_system_service_for_old_tool
    report_extender_port "$install_path/bin/urnetwork" || true
    extender_offer_system=0
    offer_status=0
    offer_extender_capability "$install_path/bin/urnetwork" || offer_status=$?
    if [ "$offer_status" -eq 10 ]; then
        # accepted the port 443 offer: run the same setup as --system below
        system_service=1
        extender_offer_system=1
    fi

    if [ "$has_systemd" -eq 1 ]; then
        install_systemd_units
        if [ -n "$installer_linger_user" ]; then
            installer_enable_linger "$installer_linger_user" install || :
        fi
    fi

    if [ "$system_service" -eq 1 ]; then
        if ! setup_system_service; then
            binary_failed=0
            restore_system_binary || binary_failed=1
            restore_failed=0
            restore_user_service || restore_failed=1
            if [ "$binary_failed" -eq 1 ]; then
                pr_err "warning: The system service was not set up, and the provider could not be fully restored. See the messages above. The rest of the install continues."
            elif [ "$restore_failed" -eq 0 ]; then
                pr_err "warning: The system service was not set up. The provider stays as it was, and the rest of the install continues."
            else
                pr_err "warning: The system service was not set up, and the user service or update timer could not be restored. See the commands above. The rest of the install continues."
            fi
            install_failed=1
        elif [ "${extender_offer_system:-0}" -eq 1 ]; then
            pr_info "Extender: port 443 is allowed. It takes effect when the provider next starts."
            extender_ports_note
            pr_info "Updates keep this permission: the system service grants TCP 443 at every start."
        fi
    elif [ "$operation" = "update" ] && system_unit_ours; then
        # this user may not restart the system service: the request file has
        # the root path unit do it, with the same prompt-free -y the timer uses
        if [ "$FORCE" = "1" ]; then
            pr_info "Restarting urnetwork.service on the new version"
            system_service_restart || pr_err "warning: Could not ask for a restart; run: urnet-tools restart"
        else
            pr_info "urnetwork.service is running the previous version until it restarts: %s" "$(urnetwork_service_restart_hint)"
        fi
    fi

    if [ "$has_systemd" -eq 0 ] && [ "$has_openrc" -eq 1 ]; then
        install_openrc_units || exit 1
    fi

    # a restored binary is still the previous release, so keep its version
    # and date and let the next update try again
    if [ "${binary_restored:-0}" -ne 1 ]; then
        echo "$version_to_install" > "$install_path/.version"
        echo "$release_date" > "$install_path/.date"
    fi

    # The symlinks are not a shell-startup edit, so they are made regardless of
    # -B; the rc-file blocks honour it.
    ensure_tools_on_path "$install_path"
    if [ "$no_modify_bashrc" -eq 0 ]; then
        add_path_blocks "$install_path"
    fi

    case "$operation" in
        install)
            pr_info "Installation complete (Systemd check: %s)" "$has_systemd"
            printf "\n"
            printf "\e[1;32mCustom Build Improvements:\e[0m\n"
            printf " - Logs: [net][s]select promoted to INFO (High-signal monitoring).\n"
            printf " - Throughput: InitialContractTransferByteCount increased to 256 KiB.\n"
            printf " - Stability: IP Buffer Depth quadrupled to 256 for burst protection.\n"
            printf " - Scaling: Accordion TCP window scaling (4KB idle -> 1MB active).\n"
            printf "\n"
            printf "Reload shell:          \e[1msource ~/.bashrc\e[0m           # or restart your terminal\n"
            # Only suggest the bare `urnetwork auth` / `urnetwork provide`
            # commands when the provider really will run as the invoking user.
            # Under OpenRC the service runs as the dedicated $openrc_user, so
            # running either as root would write the JWT to the wrong home
            # (invisible to the service) and start a SECOND provider as root.
            # The OpenRC block below prints the correct service-user commands.
            if [ "$has_openrc" -eq 0 ]; then
                printf "First run:             \e[1murnetwork auth\e[0m             # auth code can be found at <https://ur.io>\n"
                printf "Start:                 \e[1murnetwork provide\e[0m          # in foreground\n"
            fi

            if [ "$has_systemd" -eq 1 ] && system_unit_ours; then
                printf "Start service:         \e[1murnet-tools start\e[0m      # runs as %s, may listen on TCP 443\n" "$(id -un)"
                printf "Disable service:       \e[1murnet-tools auto-start off\e[0m\n"
                printf "Disable auto-updates:  \e[1msystemctl --user disable urnetwork-update.timer\e[0m\n"
                printf "\n"
                printf "\e[1;33mNote:\e[0m Run \e[1murnet-tools optimize\e[0m to apply OS-level optimizations.\n"
                printf "\n"
                printf "\e[1mRefer to <https://docs.ur.io/provider#linux-and-macos> for more detailed instructions.\e[0m\n"
            elif [ "$has_systemd" -eq 1 ]; then
                printf "Start service:         \e[1msystemctl --user start urnetwork\e[0m\n"
                printf "Disable service:       \e[1msystemctl --user disable urnetwork\e[0m\n"
                printf "Disable auto-updates:  \e[1msystemctl --user disable urnetwork-update.timer\e[0m\n"
                
                
                printf "\n"
                printf "\e[1;33mNote:\e[0m Run \e[1murnet-tools optimize\e[0m to apply OS-level optimizations.\n"
                printf "\n"
                printf "\e[1mRefer to <https://docs.ur.io/provider#linux-and-macos> for more detailed instructions.\e[0m\n"
            fi

            if [ "$has_systemd" -eq 0 ] && [ "$has_openrc" -eq 1 ]; then
                if [ "$(id -u)" -eq 0 ] && id "$openrc_user" > /dev/null 2>&1 && [ -f "$openrc_initd_file" ]; then
                    openrc_prompt_auth
                    printf "Start service:         \e[1mrc-service urnetwork start\e[0m\n"
                    printf "Disable service:       \e[1mrc-update del urnetwork default && rc-service urnetwork stop\e[0m\n"
                    printf "Enable auto-updates:   \e[1murnet-tools auto-update weekly\e[0m    # needs busybox crond\n"
                    printf "Disable auto-updates:  \e[1murnet-tools auto-update off\e[0m\n"
                else
                    printf "OpenRC service not installed yet — finish with the steps printed above.\n"
                fi
                printf "\n"
                printf "\e[1;33mNote:\e[0m zero-downtime updates are unavailable under OpenRC (no sd_notify);\n"
                printf "\e[1murnet-tools update\e[0m performs a stop/start service restart.\n"
                printf "\n"
                printf "\e[1mRefer to <https://docs.ur.io/provider#linux-and-macos> for more detailed instructions.\e[0m\n"
            fi

            if [ "$has_systemd" -eq 0 ] && [ "$has_openrc" -eq 0 ]; then
                printf "\nNo service supervisor (systemd or OpenRC) found: tools only, no autostart or update service.\n"
                printf "Run the provider in the foreground, or under your own supervisor: \e[1murnetwork provide\e[0m\n"
            fi
            ;;

        reinstall)
            pr_info "Reinstallation successful"
            ;;

        update)
            pr_info "Updated successfully"
            ;;
    esac
    if [ -n "${installer_linger_user:-}" ]; then
        installer_linger_summary "$installer_linger_user"
    fi
    if [ "${install_failed:-0}" -eq 1 ]; then
        pr_err "The install finished without the system service. Run it again with --system once the problem is fixed."
        exit 1
    fi
}

do_uninstall ()
{
    no_modify_bashrc=0

    while [ $# -gt 0 ]; do
        case "$1" in
            -B|--no_modify_bashrc)
                no_modify_bashrc=1
                shift
                ;;

            -*)
                pr_err "Invalid option '%s'" "$1"
                exit 1
                ;;

            *)
                pr_err "Invalid argument '%s'" "$1"
                exit 1
                ;;
        esac
    done

    # Resolve the same path the install used: on an OpenRC host a root install
    # lands in the root-owned location (see do_install), so a root uninstall
    # must look there too. openrc_migrating stays 0 here so the redirect does
    # NOT migrate a legacy tree — uninstalling should never copy the old tree
    # into the new location just to delete it seconds later.
    openrc_migrating=0
    openrc_maybe_redirect_install_path

    if [ ! -d "$install_path" ]; then
        # On OpenRC the service must still be removed even when the tools
        # directory is gone: a live service keeps respawning a provider whose
        # binary may no longer exist, and its runlevel entry would restart it
        # on every boot.
        if [ "$has_systemd" -eq 0 ] && [ "$has_openrc" -eq 1 ]; then
            pr_warn "Directory '%s' was not found; removing the OpenRC service anyway." "$install_path"
            openrc_teardown_service
        fi
        pr_err "Directory '%s' could not be found, are you sure you have URnetwork installed?" "$install_path"
        exit 1
    fi

    if system_unit_ours; then
        pr_info "Stopping and removing the system service (asks for sudo)"
        if ! as_root systemctl disable --now urnetwork.service > /dev/null 2>&1; then
            pr_err "Could not stop the system service, so nothing was removed. Run uninstall again with sudo available."
            exit 1
        fi
        for verb in $system_request_verbs; do
            as_root systemctl disable --now "urnetwork-$verb.path" > /dev/null 2>&1
            as_root rm -f "$system_unit_dir/urnetwork-$verb.path" "$system_unit_dir/urnetwork-$verb.service"
        done
        as_root rm -f "$system_service_file"
        as_root rm -rf "$system_request_dir"
        as_root systemctl daemon-reload
        as_root systemctl reset-failed urnetwork.service > /dev/null 2>&1
        pr_info "Lingering stays on for %s, other services may use it. To turn it off: sudo loginctl disable-linger %s" "$(id -un)" "$(id -un)"
    fi

    # the user service stops before its files go, like the system service above
    user_service_file="$HOME/.config/systemd/user/urnetwork.service"
    if [ "$has_systemd" -eq 1 ] && [ -f "$user_service_file" ]; then
        if ! systemctl --user disable --now urnetwork.service; then
            pr_err "Could not stop the user service, so its files and the provider were kept. Run uninstall from your own login session. If this host has no user services, stop the provider, delete '%s' and run uninstall again." "$user_service_file"
            exit 1
        fi
    fi

    pr_info "Removing: %s" "$install_path"
    
    if ! rm -r "$install_path"; then
        pr_err "Failed to completely remove '%s'" "$install_path"
        exit 1
    fi

    pr_info "Removing: %s" "$HOME/.urnetwork"
    rm -rf "$HOME/.urnetwork"


    if [ "$has_systemd" -eq 1 ]; then
        pr_info "Removing systemd unit files"
        systemctl --user disable --now urnetwork-update.timer
        rm -f "$HOME/.config/systemd/user/urnetwork.service"
        rm -f "$HOME/.config/systemd/user/urnetwork-update.service"
        rm -f "$HOME/.config/systemd/user/urnetwork-update.timer"
    fi

    if [ "$has_systemd" -eq 0 ] && [ "$has_openrc" -eq 1 ]; then
        openrc_teardown_service
    fi

    remove_tool_links "$install_path"
    if [ "$no_modify_bashrc" -eq 0 ]; then
        if command -v awk > /dev/null; then
            pr_info "Removing PATH exports from ~/.bashrc, ~/.profile and ~/.zshenv"
            remove_path_block "$HOME/.bashrc"
            remove_path_block "$HOME/.profile"
            remove_path_block "$HOME/.zshenv"
        else
            pr_err "warning: awk not found, cannot update shell startup files"
            pr_err "Please manually remove the urnetwork-provider PATH block from ~/.bashrc, ~/.profile and ~/.zshenv"
        fi
    fi

    pr_info "Uninstallation successful"
}

change_auto_update_prefs ()
{
    mode=""
    interval="weekly"

    while [ $# -gt 0 ]; do
        case "$1" in
            --interval)
                if [ -z "$2" ]; then
                    opt_requires_arg "$1"
                    exit 1
                fi

                if [ "$2" != "daily" ] && [ "$2" != "weekly" ] && [ "$2" != "monthly" ]; then
                    pr_err "Invalid update interval '%s': Must be one of these: daily, weekly, monthly" "$1"
                    exit 1
                fi
                
                interval="$2"
                shift 2
                ;;

            -*)
                pr_err "Invalid option '%s'" "$1"
                exit 1
                ;;

            *)
                if [ -n "$mode" ]; then
                    pr_err "Unexpected argument '%s'" "$1"
                    exit 1
                fi

                if [ "$1" != "on" ] && [ "$1" != "off" ]; then
                    pr_err "Invalid argument '%s': Must be either 'on' or 'off'" "$1"
                    exit 1
                fi

                mode="$1"
                shift
                ;;
        esac
    done

    if [ "$has_systemd" -eq 0 ]; then
        pr_err "This system doesn't seem to have systemd"
        exit 1
    fi

    state="$(systemctl --user is-enabled urnetwork-update.timer)"

    if [ -z "$mode" ]; then
        pr_info "Auto update state: $state"
        exit 0
    fi

    case "$mode" in
        on)
            pr_info "Updating systemd unit files"

            case "$interval" in
                daily)   new_calendar="daily" ;;
                weekly)  new_calendar="Sun *-*-* 00:00:00 UTC" ;;
                monthly) new_calendar="monthly" ;;
            esac

            if ! sed -e "s|^OnCalendar=.*|OnCalendar=$new_calendar|" -i "$HOME/.config/systemd/user/urnetwork-update.timer"; then
                pr_err "Failed to update auto update interval: sed substitution failed"
                exit 1
            fi

            pr_info "Executing \`systemctl --user daemon-reload'"

            if ! systemctl --user daemon-reload; then
                pr_err "Failed to turn on auto updates: systemctl daemon reload failed"
                exit 1
            fi

            pr_info "Executing \`systemctl --user enable --now urnetwork-update.timer'"

            if ! systemctl --user enable --now urnetwork-update.timer; then
                pr_err "Failed to turn on auto updates: systemctl command failed"
                exit 1
            fi
            ;;

        off)
            pr_info "Executing \`systemctl --user disable --now urnetwork-update.timer'"

            if ! systemctl --user disable --now urnetwork-update.timer; then
                pr_err "Failed to turn off auto updates: systemctl command failed"
                exit 1
            fi
            ;;
    esac
}

toggle_auto_start ()
{
	if test -z "$1"; then
		pr_err "Must provide an argument: Either 'on' or 'off'"
		exit 1
	fi

	if test "$1" != on && test "$1" != off; then
		pr_err "Invalid value: %s, must be either on or off" "$1"
		exit 1
	fi

	if system_unit_ours; then
		# a system service starts at boot, not at login: no linger needed
		if test "$1" = on; then
			if [ "$(systemctl is-enabled urnetwork.service 2>/dev/null)" = "enabled" ]; then
				pr_info "urnetwork.service is already enabled at boot"
			else
				pr_info "Enabling urnetwork.service (at boot)"
				as_root systemctl enable urnetwork.service
			fi
		else
			if [ "$(systemctl is-enabled urnetwork.service 2>/dev/null)" != "enabled" ]; then
				pr_info "urnetwork.service is already disabled"
			else
				pr_info "Disabling urnetwork.service"
				as_root systemctl disable urnetwork.service
			fi
		fi
		return $?
	fi

	if test "$1" = on; then
        auto_start_user="$(id -un)"
        if command -v loginctl >/dev/null 2>&1; then
            if auto_start_linger="$(loginctl show-user "$auto_start_user" -p Linger --value 2>/dev/null)"; then
                if [ "$auto_start_linger" != yes ]; then
                    pr_err "linger is not enabled for %s; run sudo loginctl enable-linger %s before enabling this unit" "$auto_start_user" "$auto_start_user"
                    return 1
                fi
            else
                pr_warn "setAutoStart: warning: cannot check linger for %s" "$auto_start_user"
            fi
        fi
		if systemctl --user is-enabled --quiet urnetwork.service; then
			pr_info "urnetwork.service is already enabled on login"
			exit 0
	    else
			pr_info "Enabling urnetwork.service (on login)"
			systemctl --user enable urnetwork.service
	    fi
	else
		if ! systemctl --user is-enabled --quiet urnetwork.service; then
			pr_info "urnetwork.service is already disabled"
			exit 0
	    else
			pr_info "Disabling urnetwork.service"
			systemctl --user disable urnetwork.service
	    fi
	fi
}

do_start ()
{
    if ! urnetwork_service_is_active; then
		pr_info "Starting urnetwork.service"
		urnetwork_service_start || { pr_err "Failed to start urnetwork.service"; exit 1; }
    else
		pr_info "Service urnetwork.service is already active"
		exit 1
    fi
}

do_stop ()
{
    if urnetwork_service_is_active; then
		pr_info "Stopping urnetwork.service"
		urnetwork_service_stop || { pr_err "Failed to stop urnetwork.service"; exit 1; }
    else
		pr_info "Service urnetwork.service is not active"
		exit 1
    fi
}

confirm_restart ()
{
    action="${1:-Executing this command will trigger a full restart of the URNetwork provider.}"
    if [ "$FORCE" = "1" ]; then
        return 0
    fi
    if ! ( : < /dev/tty ) 2>/dev/null; then
        if [ "$operation" = "restart" ]; then
            pr_err "Cannot ask for restart confirmation without a terminal; rerun interactively or pass -y before the subcommand (e.g. urnet-tools -y restart) or after restart (e.g. urnet-tools restart -y) to approve. The provider was not restarted."
        elif [ "$operation" = "optimize" ]; then
            pr_err "Cannot ask for restart confirmation without a terminal; rerun interactively or pass -y (e.g. urnet-tools -y optimize or urnet-tools optimize -y) to approve. The provider was not restarted."
        elif [ "$operation" = "update" ]; then
            pr_err "Cannot ask for restart confirmation without a terminal; rerun interactively or pass --force (e.g. urnet-tools update --force) to approve. The provider was not restarted."
        elif [ "$operation" = "install" ]; then
            pr_err "Cannot ask for restart confirmation without a terminal; rerun interactively or pass -y (e.g. curl -fSsL %s | sh -s -- -y%s) to approve. The provider was not restarted." "$urnet_install_url" "${rerun_args:-}"
        elif [ -n "$operation" ]; then
            pr_err "Cannot ask for restart confirmation without a terminal; rerun interactively or pass -y before the subcommand (e.g. urnet-tools -y %s) to approve. The provider was not restarted." "$operation"
        else
            pr_err "Cannot ask for restart confirmation without a terminal; rerun interactively or pass -y before the subcommand (e.g. urnet-tools -y ...) to approve. The provider was not restarted."
        fi
        exit 1
    fi

    if hot_restart_is_enabled; then
        printf "\n\e[1;33m🔄 WARNING: A Hot Restart Will Be Attempted 🔄\e[0m\n"
        printf "\e[1m%s\n" "$action"
        printf "Hot-restart is enabled — client JWT identities and warmup state *may* be preserved, but this is not guaranteed (provider binary upgrades, internal state resets, or other factors can force a cold restart).\e[0m\n\n"
    else
        printf "\n\e[1;31m🛑 WARNING: This Command Triggers a Cold Restart 🛑\e[0m\n"
        printf "\e[1m%s\n" "$action"
        printf "This will instantly drop all active connections and reset your proxy warmup state (which typically requires a minimum of 8-12 hours).\e[0m\n\n"
    fi
    
    while true; do
        printf "\e[1mAre you absolutely sure you want to proceed and restart the provider? (y/N): \e[0m"
        read -r yn < /dev/tty
        case $yn in
            [Yy]* ) return 0;;
            [Nn]* | "" ) pr_info "Command aborted. Provider was NOT restarted and your warmup is safe."; exit 1;;
            * ) echo "Please answer yes or no.";;
        esac
    done
}

do_restart ()
{
    confirm_restart
    pr_info "Restarting urnetwork.service..."
    urnetwork_service_restart || { pr_err "Failed to restart urnetwork.service"; exit 1; }
    pr_info "Service successfully restarted."
}

show_status ()
{
	if [ "$has_openrc" -eq 1 ] && [ -f /etc/init.d/urnetwork ]; then
		rc-service urnetwork status
		# rc-service status is one line; show where the logs are, since that is
		# the next thing anyone wants after reading it.
		pr_info "Logs: /var/log/urnetwork.log (or: urnet-tools logs)"
		return 0
	fi
	if system_unit_ours; then
		systemctl status urnetwork.service
		return $?
	fi
	systemctl --user status urnetwork.service
}

show_logs ()
{
    mode="$1"

    # The "important" buffer is a separate small /dev/shm file holding only
    # high-value lines (profit/earn/health/outage/evictions), so the earnings
    # signal survives for hours even when the main ramlog floods.
    if [ "$mode" = "important" ] || [ "$mode" = "--important" ] || [ "$mode" = "-i" ]; then
        # The important log is on disk in the SERVICE user's state dir (the OpenRC
        # service user's home when urnet-tools runs as someone else; the RAM file
        # is the fallback for a box with no usable state dir). Take the newest.
        important_state="$HOME/.urnetwork"
        if [ "$has_openrc" -eq 1 ] && [ -f /etc/init.d/urnetwork ]; then
            important_state="$(openrc_user_home)/.urnetwork"
        fi
        important_log=""
        for candidate in "$important_state/important.log" /dev/shm/urnetwork-important.log; do
            if [ -f "$candidate" ] && { [ -z "$important_log" ] || [ "$candidate" -nt "$important_log" ]; }; then
                important_log="$candidate"
            fi
        done
        if [ -z "$important_log" ]; then
            pr_err "Important log not found. Is the provider running with RAM logs (urnet-tools ramlogs on)?"
            exit 1
        fi
        pr_info "Streaming high-value lines ($important_log)"
        # -F follows the name, so the follow survives the provider rotating the file
        tail -n 1000 -F "$important_log"
        return
    fi

    override_dir="$HOME/.config/systemd/user/urnetwork.service.d"
    is_ramlog=0
    if [ -d "$override_dir" ]; then
        if grep -q -s "URNETWORK_PROFILE=lowmem" "$override_dir"/*.conf || grep -q -s "URNETWORK_PROFILE=eco" "$override_dir"/*.conf || grep -q -s "URNETWORK_RAMLOGS=1" "$override_dir"/*.conf; then
            is_ramlog=1
        fi
    fi

    if [ "$is_ramlog" -eq 1 ]; then
        pr_info "Streaming from RAM disk (/dev/shm/urnetwork.log)"
        if [ ! -f "/dev/shm/urnetwork.log" ]; then
            pr_err "Log file not found. Is the provider running?"
            exit 1
        fi
        if [ "$mode" = "full" ] || [ "$mode" = "all" ]; then
            tail -n +1 -f /dev/shm/urnetwork.log
        elif [ "$mode" = "dump" ]; then
            cp /dev/shm/urnetwork.log "$HOME/urlogs.txt"
            pr_info "Logs successfully dumped to $HOME/urlogs.txt"
            exit 0
        else
            tail -n 1000 -f /dev/shm/urnetwork.log
        fi
    elif [ "$has_openrc" -eq 1 ] && [ -f /etc/init.d/urnetwork ]; then
        # OpenRC: supervise-daemon redirects the provider's stdout/stderr to the
        # root-owned files named in the unit's output_log/error_log. There is no
        # journal and no /proc/<pid>/fd/1 to fall back on, so read the file -
        # which also works while the service is stopped.
        if [ "$mode" = "dump" ]; then
            cat /var/log/urnetwork.log > "$HOME/urlogs.txt" 2>/dev/null
            pr_info "Logs successfully dumped to $HOME/urlogs.txt"
            exit 0
        fi
        if [ ! -f /var/log/urnetwork.log ]; then
            pr_err "Log file not found (/var/log/urnetwork.log). Has the service ever started?"
            exit 1
        fi
        pr_info "Streaming from /var/log/urnetwork.log (OpenRC service urnetwork)"
        tail -n 1000 -f /var/log/urnetwork.log
    else
        if [ "$mode" = "dump" ]; then
            journalctl $(system_unit_ours || echo --user) -u urnetwork.service > "$HOME/urlogs.txt"
            pr_info "Logs successfully dumped to $HOME/urlogs.txt"
            exit 0
        fi
        pr_info "Streaming from journald"
        journalctl $(system_unit_ours || echo --user) -fu urnetwork.service
    fi
}

# override_set_env was retired: every call site that used to write
# URNETWORK_PROFILE/RAMLOGS/HOT_RESTART/GOMEMLIMIT/GOGC/REPORT_URL into
# override.conf now goes through queue_pending_override/queue_pending_clear
# instead (see below) — the control-socket pending-overrides queue the
# provider itself owns, rather than hand-edited systemd drop-in text.
# override_rm_env is kept: two call sites still use it for one-time cleanup
# of a stale URNETWORK_REPORT_URL an older urnet-tools version may have left behind.

# override_rm_env KEY
# Removes Environment="KEY=..." from override.conf. Cleans up empty files.
override_rm_env() {
    local key="$1"
    local override_dir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/urnetwork.service.d"
    local override_file="$override_dir/override.conf"
    if [ -f "$override_file" ]; then
        sed -i '/^Environment="'"$key"'=/d' "$override_file"
        # If file only has [Service] header, remove it entirely
        if [ "$(grep -cvE '(^\[)|(^$)' "$override_file")" -eq 0 ]; then
            rm -f "$override_file"
            rmdir "$override_dir" 2>/dev/null || true
        fi
    fi
}

# _append_pending_op JSON_OBJECT [HOME_DIR]
# Appends one entry to HOME_DIR/.urnetwork/pending_overrides.json's JSON
# array — the exact file and format the provider's own
# mergePendingOverrides() consumes (provider/pending_overrides.go) and
# urnet-tools' control-socket client writes when it can't reach the
# provider's live socket (internal/urnettools/control_client.go). Both of
# those also write this file (mergePendingOverrides reads-then-deletes it at
# provider startup; urnet-tools queues to it from a separate invocation), so
# this function holds the same pending_overrides.json.lock they do for the
# whole read-modify-write, and writes via a unique same-directory temp file
# + atomic rename so a reader never observes a half-written array.
_append_pending_op() {
    local entry="$1"
    local home="${2:-$HOME}"
    local dir="$home/.urnetwork"
    local file="$dir/pending_overrides.json"
    local lock="$dir/pending_overrides.json.lock"
    mkdir -p "$dir"
    (
        # dash only supports single-digit fds (SC3023), so this uses fd 9
        # rather than the more conventional 200.
        flock -x 9
        local tmp
        tmp=$(mktemp "$dir/.pending_overrides.json.tmp-XXXXXX") || exit 1
        # An empty array ("[]" on one line, however it is spaced) counts as
        # empty: its only line is the whole array, so dropping the last line
        # below would leave ",\n  entry\n]", invalid JSON the provider
        # cannot parse, and every queued override would be lost.
        if [ -s "$file" ] && [ "$(tr -d ' \t\r\n' < "$file")" != "[]" ]; then
            # The last line is exactly "]": this function writes that shape
            # (see the else branch and the append below), and urnet-tools
            # writes the file with json.MarshalIndent. Safe to drop it and
            # re-close the array.
            sed '$d' "$file" > "$tmp" && printf ',\n  %s\n]\n' "$entry" >> "$tmp"
        else
            printf '[\n  %s\n]\n' "$entry" > "$tmp"
        fi
        mv "$tmp" "$file"
    ) 9>"$lock"
}

# json_string STRING
# Emits STRING as a COMPLETE, quoted JSON string literal (surrounding
# double quotes included, with backslash, double-quote, tab, and CR
# backslash-escaped) for embedding into pending_overrides.json. Deliberately
# named json_string (not json_escape) and returns a full literal rather than
# just escaped contents: a helper that hands back bare escaped text invites
# a caller to forget the surrounding quotes, which is exactly the bug this
# replaced (queue_pending_override used to emit `"key": ramlogs` — value
# unquoted — which is not valid JSON at all, so every queued override was
# silently unparseable and mergePendingOverrides() never applied it).
# Values here can carry ", \ or a newline (e.g. a node_name with a query
# string); an unescaped one silently corrupts the queue file the provider
# parses at startup. Parity with urnet-tools' Go json.Marshal. POSIX sh only
# (no ANSI-C $'...' quoting — this script runs under dash).
json_string() {
    printf '"%s"' "$(printf '%s' "$1" | sed -e 's/\\/\\\\/g' \
        -e 's/"/\\"/g' \
        -e 's/	/\\t/g' \
        -e 's/\r/\\r/g')"
    # Embedded newlines are not handled here (sed is line-oriented); callers
    # pass single-line values (keys, profile names, toggles).
}

# queue_pending_override KEY VALUE [HOME_DIR]
# Queues a control-socket "set" for KEY, applied on the provider's next
# start. HOME_DIR defaults to $HOME — pass the provider user's actual home
# explicitly when running under sudo (e.g. `$actual_home`), since $HOME is
# root's under sudo and the provider resolves its queue via its own
# os.UserHomeDir(), not root's.
queue_pending_override() {
    local key="$1" value="$2" home="${3:-$HOME}"
    _append_pending_op "{\"op\": \"set\", \"key\": $(json_string "$key"), \"value\": $(json_string "$value")}" "$home"
}

# queue_pending_clear KEY [HOME_DIR]
# Queues a control-socket "clear" for KEY (revert to startup default),
# applied on the provider's next start. See queue_pending_override for
# HOME_DIR.
queue_pending_clear() {
    local key="$1" home="${2:-$HOME}"
    _append_pending_op "{\"op\": \"clear\", \"key\": $(json_string "$key")}" "$home"
}

# repair_pending_overrides_ownership HOME_DIR OWNER
# Restores OWNER:OWNER ownership on the pending-overrides queue file, its
# lock file, and the containing .urnetwork directory. MUST be called after
# every queue_pending_override/queue_pending_clear invoked from a
# root/sudo context on another user's behalf (e.g. do_optimize, which
# re-execs itself under sudo): _append_pending_op creates
# pending_overrides.json (mode 0600) and pending_overrides.json.lock as
# whatever UID is currently running — root — while the provider itself
# runs as OWNER and opens both via its own os.UserHomeDir() during
# mergePendingOverrides. Root-owned queue/lock files mean the provider can
# neither take the lock nor read the queue, so the queued override is
# silently never applied. Safe to call even if nothing was created yet
# (e.g. the disk-benchmark branch in do_optimize only queues
# conditionally).
repair_pending_overrides_ownership() {
    local home="$1" owner="$2"
    local dir="$home/.urnetwork"
    [ -n "$owner" ] || return 0
    [ -d "$dir" ] || return 0
    chown "$owner":"$owner" "$dir" 2>/dev/null || true
    [ -f "$dir/pending_overrides.json" ] && chown "$owner":"$owner" "$dir/pending_overrides.json" 2>/dev/null
    [ -f "$dir/pending_overrides.json.lock" ] && chown "$owner":"$owner" "$dir/pending_overrides.json.lock" 2>/dev/null
    return 0
}

# read_control_value KEY
# Best-effort current value for KEY, for status display only (the running
# provider's own in-memory state, if reachable, is the real source of
# truth — this script doesn't dial the control socket). A pending
# (not-yet-applied) queue entry wins over the last-persisted value, same
# order the provider itself applies them in: a queued "clear" is
# definitively unset (prints nothing) rather than falling through to a
# stale persisted value; a queued "set" prints its value; no pending entry
# at all falls through to provider_state.json.
read_control_value() {
    local key="$1"
    local pending_file="$HOME/.urnetwork/pending_overrides.json"
    local persisted_file="$HOME/.urnetwork/provider_state.json"
    if [ -f "$pending_file" ]; then
        local last
        last=$(grep '"key": "'"$key"'"' "$pending_file" 2>/dev/null | tail -1)
        if [ -n "$last" ]; then
            case "$last" in
                *'"op": "clear"'*) return 0 ;;
                *) printf '%s' "$last" | sed -n 's/.*"value": "\([^"]*\)".*/\1/p'; return 0 ;;
            esac
        fi
    fi
    [ -f "$persisted_file" ] || return 0
    grep '"'"$key"'":' "$persisted_file" 2>/dev/null | sed -n 's/.*"'"$key"'": *"\([^"]*\)".*/\1/p' | head -1
}

# hot_restart_is_enabled
# Reports whether hot-restart is enabled: on by default unless the
# control-socket "hot_restart" key is explicitly "off" — matches
# provider/main.go's hotRestartEnabled(). Single source of truth so
# confirm_restart() and toggle_hotrestart() can't drift.
hot_restart_is_enabled() {
    if [ "$(read_control_value hot_restart)" = "off" ]; then
        return 1
    fi
    return 0
}

# firewall_hint PORT [PROTO]
# Detects the local firewall and prints the command to open the port.
# Does NOT execute anything — the operator runs it with sudo.
firewall_hint() {
    port="$1"
    proto="${2:-tcp}"

    if command -v firewall-cmd > /dev/null; then
        if firewall_state=$(firewall-cmd --state); then
            if [ "$firewall_state" = running ]; then
                printf '  sudo firewall-cmd --add-port=%s/%s --permanent && sudo firewall-cmd --reload\n' "$port" "$proto"
                return 0
            fi
        else
            printf '  Firewall state check failed; inspect with: sudo firewall-cmd --state\n' >&2
        fi
    fi

    if command -v ufw > /dev/null; then
        printf '  sudo ufw allow %s/%s\n' "$port" "$proto"
        return 0
    fi

    if command -v iptables > /dev/null; then
        printf '  sudo iptables -I INPUT -p %s --dport %s -j ACCEPT\n' "$proto" "$port"
        return 0
    fi

    if command -v nft > /dev/null; then
        if nft_tables=$(nft list tables); then
            if [ -n "$nft_tables" ]; then
                printf '  Inspect the active rules and add an appropriate rule for %s/%s: sudo nft list ruleset\n' "$port" "$proto"
                return 0
            fi
        else
            printf '  nftables query failed; inspect with: sudo nft list tables\n' >&2
        fi
    fi

    return 1
}

toggle_ramlogs ()
{
    mode="$1"

    case "$mode" in
        on)
            confirm_restart "Enabling RAM logging requires restarting the URNetwork provider."
            pr_info "Enabling RAM logging..."
            queue_pending_override "ramlogs" "on"
            urnetwork_service_restart
            pr_info "RAM logging enabled and service restarted."
            ;;
        off)
            confirm_restart "Disabling RAM logging requires restarting the URNetwork provider."
            pr_info "Disabling RAM logging..."
            queue_pending_override "ramlogs" "off"
            urnetwork_service_restart
            pr_info "RAM logging disabled and service restarted."
            ;;
        "")
            if [ "$(read_control_value ramlogs)" = "on" ]; then
                pr_info "RAM logging is enabled."
            else
                pr_info "RAM logging is off."
            fi
            ;;
        *)
            pr_err "Usage: urnet-tools ramlogs <on|off>"
            exit 1
            ;;
    esac
}

# Returns the effective RAM ceiling in MiB.
# Checks cgroup v2, cgroup v1, then /proc/meminfo MemTotal.
detect_mem_limit_mib ()
{
    # cgroup v2 (Docker with --memory, modern systemd slices)
    if [ -f /sys/fs/cgroup/memory.max ]; then
        cg_val=$(cat /sys/fs/cgroup/memory.max 2>/dev/null)
        if [ -n "$cg_val" ] && [ "$cg_val" != "max" ]; then
            echo $(( cg_val / 1024 / 1024 ))
            return
        fi
    fi
    # cgroup v1 — sentinel for "no limit" is near max int64; ignore anything >= 1 TiB
    if [ -f /sys/fs/cgroup/memory/memory.limit_in_bytes ]; then
        cg_val=$(cat /sys/fs/cgroup/memory/memory.limit_in_bytes 2>/dev/null)
        if [ -n "$cg_val" ] && [ "$cg_val" -lt 1099511627776 ] 2>/dev/null; then
            echo $(( cg_val / 1024 / 1024 ))
            return
        fi
    fi
    # Fall back to MemTotal
    total_ram_kb=$(awk '/MemTotal/ {print $2}' /proc/meminfo 2>/dev/null)
    if [ -n "$total_ram_kb" ]; then
        echo $(( total_ram_kb / 1024 ))
        return
    fi
    echo 850
}

toggle_lowmode ()
{
    mode="$1"

    case "$mode" in
        on)
            confirm_restart "Enabling lowmode requires restarting the URNetwork provider."
            pr_info "Enabling lowmode..."
            ram_mib=$(detect_mem_limit_mib)
            gomem_mib=$(( ram_mib * 85 / 100 ))
            pr_info "Dynamic GOMEMLIMIT set to ${gomem_mib}MiB (85%% of ${ram_mib}MiB detected RAM)"
            queue_pending_override "profile" "lowmem"
            queue_pending_override "gomemlimit" "${gomem_mib}MiB"
            queue_pending_override "gogc" "50"
            urnetwork_service_restart
            pr_info "Lowmode enabled and service restarted."
            ;;
        off)
            confirm_restart "Disabling lowmode requires restarting the URNetwork provider."
            pr_info "Disabling lowmode..."
            queue_pending_clear "profile"
            queue_pending_clear "gomemlimit"
            queue_pending_clear "gogc"
            urnetwork_service_restart
            pr_info "Lowmode disabled and service restarted."
            ;;
        "")
            if [ "$(read_control_value profile)" = "lowmem" ]; then
                gomem=$(read_control_value gomemlimit)
                gogc=$(read_control_value gogc)
                pr_info "Lowmode is enabled. (GOMEMLIMIT=${gomem:-?}, GOGC=${gogc:-?})"
            else
                pr_info "Lowmode is off."
            fi
            ;;
        *)
            pr_err "Usage: urnet-tools lowmode <on|off>"
            exit 1
            ;;
    esac
}

toggle_hotrestart ()
{
    mode="$1"

    case "$mode" in
        on)
            confirm_restart "Enabling hot-restart requires restarting the URNetwork provider."
            pr_info "Enabling hot-restart..."
            queue_pending_override "hot_restart" "on"
            urnetwork_service_restart
            pr_info "Hot-restart enabled and service restarted."
            ;;
        off)
            confirm_restart "Disabling hot-restart requires restarting the URNetwork provider."
            pr_info "Disabling hot-restart..."
            queue_pending_override "hot_restart" "off"
            urnetwork_service_restart
            pr_info "Hot-restart disabled and service restarted."
            ;;
        "")
            if hot_restart_is_enabled; then
                pr_info "Hot-restart is enabled."
            else
                pr_info "Hot-restart is off."
            fi
            ;;
        *)
            pr_err "Usage: urnet-tools hot-restart <on|off>"
            exit 1
            ;;
    esac
}

toggle_ecomode ()
{
    mode="$1"

    case "$mode" in
        on)
            confirm_restart "Enabling eco mode requires restarting the URNetwork provider."
            pr_info "Enabling eco mode..."
            ram_mib=$(detect_mem_limit_mib)
            gomem_mib=$(( ram_mib * 75 / 100 ))
            pr_info "Dynamic GOMEMLIMIT set to ${gomem_mib}MiB (75%% of ${ram_mib}MiB detected RAM)"
            queue_pending_override "profile" "eco"
            queue_pending_override "gomemlimit" "${gomem_mib}MiB"
            queue_pending_override "gogc" "50"
            urnetwork_service_restart
            pr_info "Eco mode enabled and service restarted."
            ;;
        off)
            confirm_restart "Disabling eco mode requires restarting the URNetwork provider."
            pr_info "Disabling eco mode..."
            queue_pending_clear "profile"
            queue_pending_clear "gomemlimit"
            queue_pending_clear "gogc"
            urnetwork_service_restart
            pr_info "Eco mode disabled and service restarted."
            ;;
        "")
            if [ "$(read_control_value profile)" = "eco" ]; then
                gomem=$(read_control_value gomemlimit)
                gogc=$(read_control_value gogc)
                pr_info "Eco mode is enabled. (GOMEMLIMIT=${gomem:-?}, GOGC=${gogc:-?})"
            else
                pr_info "Eco mode is off."
            fi
            ;;
        *)
            pr_err "Usage: urnet-tools eco <on|off>"
            exit 1
            ;;
    esac
}

toggle_automode ()
{
    mode="$1"

    case "$mode" in
        on)
            confirm_restart "Enabling auto-tune profile requires restarting the URNetwork provider."
            pr_info "Enabling auto-tune profile..."
            queue_pending_override "profile" "auto"
            urnetwork_service_restart
            pr_info "Auto-tune enabled and service restarted."
            ;;
        off)
            confirm_restart "Disabling auto-tune profile requires restarting the URNetwork provider."
            pr_info "Disabling auto-tune profile..."
            queue_pending_clear "profile"
            urnetwork_service_restart
            pr_info "Auto-tune disabled and service restarted."
            ;;
        "")
            if [ "$(read_control_value profile)" = "auto" ]; then
                pr_info "Auto-tune is currently enabled."
            else
                pr_info "Auto-tune is currently off."
            fi
            ;;
        *)
            pr_err "Usage: urnet-tools auto <on|off>"
            exit 1
            ;;
    esac
}

toggle_turbomode ()
{
    mode="$1"

    case "$mode" in
        v4|v8)
            confirm_restart "Enabling turbo mode requires restarting the URNetwork provider."
            pr_info "Enabling turbo %s..." "$mode"
            queue_pending_override "profile" "turbo-${mode}"
            urnetwork_service_restart
            pr_info "Turbo %s enabled and service restarted." "$mode"
            ;;
        off)
            confirm_restart "Disabling turbo mode requires restarting the URNetwork provider."
            pr_info "Disabling turbo mode..."
            queue_pending_clear "profile"
            urnetwork_service_restart
            pr_info "Turbo mode disabled and service restarted."
            ;;
        "")
            current=$(read_control_value profile)
            case "$current" in
                turbo-*)
                    pr_info "Turbo mode is enabled: %s" "${current#turbo-}"
                    ;;
                *)
                    pr_info "Turbo mode is off."
                    ;;
            esac
            ;;
        *)
            pr_err "Usage: urnet-tools turbo <v4|v8|off>"
            exit 1
            ;;
    esac
}

setup_zram_manual () {
    pr_info "Attempting manual ZRAM setup (kernel direct)..."

    # First, ensure zram module is loaded with enough devices
    # For upgraded systems, try num_devices=0 (dynamic) first, then static
    modprobe -r zram 2>/dev/null || true
    sleep 0.5

    if ! modprobe zram num_devices=0 2>/dev/null; then
        # Fallback to static device if dynamic fails
        if ! modprobe zram num_devices=1 2>/dev/null; then
            pr_warn "Failed to load 'zram' kernel module. ZRAM is likely not supported by your kernel or restricted by the environment."
            return 1
        fi
    fi

    sleep 1

    # Find or create zram device
    zdev=""
    for d in /dev/zram0 /dev/zram1; do
        if [ -b "$d" ]; then zdev="$d"; break; fi
    done

    if [ -z "$zdev" ]; then
        # Try to create it via zram-control (newer systems)
        if [ -w /sys/class/zram-control/hot_add ]; then
            echo 0 > /sys/class/zram-control/hot_add 2>/dev/null
            sleep 0.5
            [ -b /dev/zram0 ] && zdev="/dev/zram0"
        fi
    fi

    if [ -z "$zdev" ] || [ ! -b "$zdev" ]; then
        pr_warn "Could not find or create a ZRAM device (/dev/zram*). Your environment may lack device-creation permissions."
        return 1
    fi

    # Determine size (80% of total RAM)
    ram_kb=$(grep MemTotal /proc/meminfo | awk '{print $2}')
    zram_bytes=$(( ram_kb * 8 / 10 * 1024 ))
    zdev_name=$(basename "$zdev")

    # Apply configuration with proper error handling for upgraded systems
    pr_info "Configuring $zdev (${zram_bytes} bytes)..."

    swapoff "$zdev" 2>/dev/null || true
    sleep 0.2

    # Reset device (if it has residual config)
    if [ -w "/sys/block/$zdev_name/reset" ]; then
        echo 1 > "/sys/block/$zdev_name/reset" 2>/dev/null || true
        sleep 0.2
    fi

    # Set compression algorithm (zstd preferred, lz4 fallback)
    if [ -w "/sys/block/$zdev_name/comp_algorithm" ]; then
        echo zstd > "/sys/block/$zdev_name/comp_algorithm" 2>/dev/null || \
        echo lz4 > "/sys/block/$zdev_name/comp_algorithm" 2>/dev/null || true
    fi

    # Set disksize — this may fail if device is already in use
    if ! echo "$zram_bytes" > "/sys/block/$zdev_name/disksize" 2>/dev/null; then
        pr_warn "Failed to set ZRAM disksize. Device may be in use or already configured."
        # Try unloading and reloading the module to force a clean state
        modprobe -r zram 2>/dev/null || true
        sleep 1
        if ! modprobe zram num_devices=1 2>/dev/null; then
            return 1
        fi
        sleep 0.5
        if ! echo "$zram_bytes" > "/sys/block/$zdev_name/disksize" 2>/dev/null; then
            pr_warn "Still unable to set disksize after module reload."
            return 1
        fi
    fi

    sleep 0.2

    # Format and enable swap
    if ! mkswap "$zdev" >/dev/null 2>&1; then
        pr_warn "Failed to mkswap on $zdev. Device may not be properly initialized."
        return 1
    fi

    if ! swapon -p 100 "$zdev" >/dev/null 2>&1; then
        pr_warn "Failed to swapon $zdev."
        return 1
    fi

    sleep 0.5

    if swapon --show | grep -q "$zdev_name"; then
        pr_info "ZRAM device $zdev is now active"
        return 0
    fi
    return 1
}

do_self_heal ()
{
    file="$HOME/.urnetwork/proxy_self_heal"
    case "${1:-}" in
        on)
            mkdir -p "$HOME/.urnetwork"
            printf '%s\n' "on" > "$file"
            pr_info "Self-heal enabled (load gate + auto cleanup active)"
            ;;
        off)
            mkdir -p "$HOME/.urnetwork"
            printf '%s\n' "off" > "$file"
            pr_info "Self-heal disabled (load gate + auto cleanup turned off)"
            ;;
        status|"")
            if [ -f "$file" ] && [ "$(cat "$file" 2>/dev/null)" = "on" ]; then
                pr_info "self-heal: on"
            elif [ -f "$file" ]; then
                pr_info "self-heal: off"
            else
                pr_info "self-heal: off (default; enable with 'urnet-tools self-heal on' or URNETWORK_SELF_HEAL=1)"
            fi
            if [ -f "$HOME/.urnetwork/pressure_status" ]; then
                if command -v jq >/dev/null 2>&1; then
                    pr_info "$(jq -r '"pressure: \(.score) (target_pool=\(.target_pool), updated=\(.updated))"' \
                        "$HOME/.urnetwork/pressure_status" 2>/dev/null)"
                else
                    cat "$HOME/.urnetwork/pressure_status"
                fi
            fi
            ;;
        *)
            pr_err "Usage: urnet-tools self-heal [on|off|status]"
            exit 1
            ;;
    esac
}

do_fast_auth ()
{
    file="$HOME/.urnetwork/fast_auth"
    case "${1:-}" in
        on)
            mkdir -p "$HOME/.urnetwork"
            touch "$file"
            pr_info "Auth rate limiter bypassed. Takes effect immediately (same as URNETWORK_AUTH_UNLIMITED=true)."
            ;;
        off)
            rm -f "$file"
            pr_info "Auth rate limiter re-enabled. Takes effect immediately."
            ;;
        "")
            if [ -f "$file" ]; then
                pr_info "fast-auth: on (rate limiter bypassed)"
            else
                pr_info "fast-auth: off (rate limiter active)"
            fi
            ;;
        *)
            pr_err "Usage: urnet-tools fast-auth [on|off]"
            exit 1
            ;;
    esac
}

# _set_key_to_file maps a user-facing key name to its ~/.urnetwork/ filename.
# Prints the filename on success, nothing on unknown key.
_set_key_to_file ()
{
    case "$1" in
        node-name)         echo "node_name" ;;
        proxy-url-max)     echo "proxy_url_max" ;;
        proxy-url-refresh) echo "proxy_url_refresh" ;;
        cleanup-scope)     echo "proxy_dead_cleanup_scope" ;;
        cleanup-interval)  echo "proxy_dead_cleanup_interval" ;;
        fast-auth)         echo "fast_auth" ;;
        *)                 ;;
    esac
}

do_set ()
{
    base_dir="$HOME/.urnetwork"
    key="${1:-}"
    value="${2:-}"

    if [ "$key" = "help" ]; then
        echo "Usage: urnet-tools set <key> [<value>|off]"
        echo ""
        echo "Runtime overrides — files read by the provider at runtime from ~/.urnetwork/."
        echo "Changes take effect on the next provider tick (no restart needed)."
        echo "Set a value:  urnet-tools set <key> <value>"
        echo "Show current: urnet-tools set <key>"
        echo "Clear it:     urnet-tools set <key> off"
        echo ""
        echo "Available keys:"
        echo ""
        echo "  node-name           <string>    Node name reported to the fleet (default: hostname)"
        echo "  proxy-url-max       <int>       Max proxies from URL feeds, 0 = unlimited (default: 0)"
        echo "  proxy-url-refresh   <duration>  URL proxy list refresh interval (default: 1h, min: 10s)"
        echo "  cleanup-scope       none|url|all  Dead proxy auto-cleanup scope (default: none)"
        echo "  cleanup-interval    <duration>  Dead proxy cleanup interval (default: 24h, min: 1m)"
        echo "  fast-auth           on|off      Bypass auth rate limiter (marker file)"
        echo ""
        echo "Duration format: Go-style, e.g. 30s, 5m, 1h, 24h."
        return
    fi

    if [ -z "$key" ]; then
        # Show all active overrides
        pr_info "Runtime overrides (%s/):" "$base_dir"
        found=0
        for name in node_name proxy_url_max proxy_url_refresh \
                    proxy_dead_cleanup_scope proxy_dead_cleanup_interval fast_auth; do
            file="$base_dir/$name"
            [ -f "$file" ] || continue
            found=$((found + 1))
            if [ "$name" = "fast_auth" ]; then
                printf "  %-32s %s\n" "$name" "on"
            else
                printf "  %-32s %s\n" "$name" "$(cat "$file")"
            fi
        done
        [ "$found" -eq 0 ] && pr_info "No runtime overrides set (all using startup defaults)."
        return
    fi

    filename=$(_set_key_to_file "$key")
    if [ -z "$filename" ]; then
        pr_err "Unknown key: %s" "$key"
        pr_err "Valid keys: node-name, proxy-url-max, proxy-url-refresh,"
        pr_err "            cleanup-scope, cleanup-interval, fast-auth"
        exit 1
    fi

    file="$base_dir/$filename"

    # No value: show current
    if [ -z "$value" ]; then
        if [ "$filename" = "fast_auth" ]; then
            [ -f "$file" ] && pr_info "fast-auth: on" || pr_info "fast-auth: off (not set)"
        elif [ -f "$file" ]; then
            pr_info "%s: %s" "$key" "$(cat "$file")"
        else
            pr_info "%s: not set (using startup default)" "$key"
        fi
        return
    fi

    # off: clear the override
    if [ "$value" = "off" ]; then
        rm -f "$file"
        pr_info "%s cleared — reverts to startup default on next tick." "$key"
        return
    fi

    # fast-auth is existence-based; route through do_fast_auth for consistent messaging
    if [ "$filename" = "fast_auth" ]; then
        do_fast_auth "$value"
        return
    fi

    mkdir -p "$base_dir"
    printf '%s' "$value" > "$file"
    pr_info "%s set to %s — takes effect on next provider tick." "$key" "$value"
}

do_proxy () {
    cmd="$1"
    shift
    
    provider_bin="$install_path/bin/urnetwork"
    if [ ! -f "$provider_bin" ]; then
        pr_err "URnetwork binary not found at %s. Is it installed?" "$provider_bin"
        exit 1
    fi

    case "$cmd" in
        add)
            proxy_file="$1"
            if [ -z "$proxy_file" ]; then
                pr_err "Usage: urnet-tools proxy add <path_to_proxies.txt>"
                exit 1
            fi
            if [ ! -f "$proxy_file" ]; then
                pr_err "Proxy file not found: %s" "$proxy_file"
                exit 1
            fi
            pr_info "Adding proxies from %s..." "$proxy_file"
            "$provider_bin" proxy add --proxy_file="$proxy_file" -f
            ;;
        clear)
            pr_info "Clearing all proxies..."
            "$provider_bin" proxy remove --all
            # Also strip PROXY_URL from systemd override drop-ins so the env var
            # doesn't re-populate URL sources on next restart.
            sd_override_dir="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/urnetwork.service.d"
            if [ -d "$sd_override_dir" ]; then
                for conf in "$sd_override_dir"/*.conf; do
                    [ -f "$conf" ] || continue
                    if grep -q '^Environment="PROXY_URL=' "$conf" 2>/dev/null; then
                        grep -v '^Environment="PROXY_URL=' "$conf" > "${conf}.tmp" && mv "${conf}.tmp" "$conf"
                        pr_info "Removed PROXY_URL from $(basename "$conf")"
                    fi
                done
                systemctl --user daemon-reload 2>/dev/null || true
            fi
            ;;
        health)
            health_dir="${URNETWORK_PROXY_HEALTH_DIR:-$HOME/.urnetwork}"
            state_file="$health_dir/proxy_health.state"
            log_file="$health_dir/proxy_health.log"
            if [ -f "$state_file" ]; then
                pr_info "Current proxy health ($state_file):"
                cat "$state_file"
            else
                pr_warn "No snapshot yet at %s (waiting for first heartbeat?)." "$state_file"
            fi
            if [ -f "$log_file" ]; then
                echo
                pr_info "Streaming proxy health events ($log_file). Ctrl-C to stop."
                tail -n 20 -f "$log_file"
            else
                pr_warn "No event log yet at %s." "$log_file"
            fi
            ;;
        traffic)
            health_dir="${URNETWORK_PROXY_HEALTH_DIR:-$HOME/.urnetwork}"
            state_file="$health_dir/proxy_traffic.state"
            if [ -f "$state_file" ]; then
                pr_info "Current proxy traffic ($state_file):"
                cat "$state_file"
            else
                pr_warn "No traffic snapshot yet at %s." "$state_file"
            fi
            ;;
        refresh)
            "$provider_bin" proxy refresh "$@"
            ;;
        remove-dead)
            "$provider_bin" proxy remove-dead "$@"
            ;;
        summary)
            "$provider_bin" proxy summary
            ;;
        *)
            pr_err "Unknown proxy command: %s (Try 'add', 'clear', 'health', 'traffic', 'refresh', 'remove-dead', or 'summary')" "$cmd"
            exit 1
            ;;
    esac
}

do_auth ()
{
    provider_bin="$install_path/bin/urnetwork"
    if [ ! -f "$provider_bin" ]; then
        pr_err "URnetwork binary not found at %s. Is it installed?" "$provider_bin"
        exit 1
    fi

    if [ "$#" -ge 1 ]; then
        auth_code="$1"
        "$provider_bin" auth "$auth_code" -f
    else
        "$provider_bin" auth -f
    fi
    exit_code=$?
    if [ "$exit_code" -eq 0 ]; then
        pr_info "Authentication successful."
    else
        pr_err "Authentication failed with code $exit_code."
    fi
    exit "$exit_code"
}

installer_apply_sysctl_config ()
{
    sysctl_file="$1"
    if sysctl -p "$sysctl_file" >/dev/null; then
        pr_info "sysctl settings applied."
    elif sysctl --system >/dev/null; then
        pr_info "sysctl settings applied (system-wide)."
    else
        pr_warn "Some sysctl settings could not be applied. Check and retry: sudo sysctl -p '%s'" "$sysctl_file"
        return 1
    fi
}

installer_apply_immediate_sysctls ()
{
    for setting in fs.inotify.max_user_watches=524288 fs.inotify.max_user_instances=512 fs.file-max=2097152; do
        # never lower: leave a value that is already at least this high
        current=$(sysctl -n "${setting%%=*}" 2>/dev/null)
        case "$current" in
            ''|*[!0-9]*) ;;
            *) [ "$current" -lt "${setting#*=}" ] 2>/dev/null || continue ;;
        esac
        if ! sysctl -w "$setting" >/dev/null; then
            pr_warn "Could not apply immediate kernel setting; run: sudo sysctl -w %s" "$setting"
            if command -v record_opt_failure >/dev/null 2>&1; then
                record_opt_failure "Immediate kernel setting ($setting)" "sudo sysctl -w $setting"
            fi
        fi
    done
}

do_optimize ()
{
    while [ "$#" -gt 0 ]; do
        case "$1" in
            -y|--yes|-f|--force) FORCE=1 ;;
            *) pr_err "Unknown optimize option: %s" "$1"; return 1 ;;
        esac
        shift
    done
    if [ "$(id -u)" -ne 0 ]; then
        pr_info "Elevation required. Re-running with sudo..."
        if [ "$FORCE" = "1" ]; then set -- -y; else set --; fi
        if [ -t 0 ] && [ -t 1 ]; then
            sudo "$0" "$@" "$operation"
            return $?
        fi
        if sudo -n "$0" "$@" "$operation"; then return 0; fi
        if [ "$FORCE" = "1" ]; then
            pr_err "Non-interactive sudo failed. Run from a terminal: sudo '%s' -y %s" "$0" "$operation"
        else
            pr_err "Non-interactive sudo failed. Run from a terminal: sudo '%s' %s" "$0" "$operation"
        fi
        return 1
    fi

    # Detect if we are in a container
    is_container=0
    if [ -f "/.dockerenv" ] || grep -qa container= /proc/1/environ 2>/dev/null; then
        is_container=1
    fi

    # When running via sudo, we need to find the original user's home
    actual_user=$(logname 2>/dev/null || echo "$SUDO_USER" || echo "$USER")
    actual_home=$(getent passwd "$actual_user" | cut -d: -f6)

    # Check if service is active and warn about restart before doing any work
    if system_unit_ours && systemctl is-active --quiet urnetwork.service 2>/dev/null; then
        confirm_restart "Applying kernel limits and OS optimizations requires restarting the URNetwork provider to bind the new system ulimits."
    elif sudo -u "$actual_user" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$(id -u $actual_user)/bus" systemctl --user is-active --quiet urnetwork.service 2>/dev/null; then
        confirm_restart "Applying kernel limits and OS optimizations requires restarting the URNetwork provider to bind the new system ulimits."
    fi

    opt_failed=0
    opt_completed=""
    opt_skipped=""
    opt_failed_ops=""
    opt_retry_cmds=""

    record_opt_success () {
        opt_completed="${opt_completed}\n  - $1"
    }
    record_opt_skipped () {
        opt_skipped="${opt_skipped}\n  - $1: $2"
    }
    record_opt_failure () {
        opt_failed=$((opt_failed + 1))
        opt_failed_ops="${opt_failed_ops}\n  - $1"
        if [ -n "$2" ]; then
            opt_retry_cmds="${opt_retry_cmds}\n  $2"
        fi
    }

    ulimit -n 1048576 2>/dev/null || true
    installer_apply_immediate_sysctls

    pr_info "⚡ Starting System Optimizer..."

    if [ "$is_container" -eq 1 ]; then
        pr_warn "Container environment detected. OS-level kernel tuning (ZRAM, Sysctl) should be run on the HOST machine for best results."
    fi

    # Helper for interactive confirmation
    confirm () {
        if [ "$FORCE" = "1" ]; then return 0; fi
        if [ ! -t 0 ] || [ ! -t 1 ]; then
            pr_warn "Skipping confirmation without a terminal; rerun interactively or pass -y (e.g. urnet-tools -y optimize or urnet-tools optimize -y) to approve."
            return 1
        fi
        printf "  [?] " && printf '%s [y/N]: ' "$1"
        read -r response || return 1
        case "$response" in
            [yY][eE][sS]|[yY]) return 0 ;;
            *) return 1 ;;
        esac
    }

    # 1. Dependency Check & Module Loading
    pr_info "Ensuring kernel modules are loaded..."
    modprobe nf_conntrack >/dev/null 2>&1

    if [ ! -d "/proc/sys/net/netfilter" ] || ! command -v jq >/dev/null; then
        pr_info "System utilities missing (conntrack/jq). Attempting to install..."
        if [ -f /etc/os-release ]; then
            . /etc/os-release
            case "$ID" in
                arch)
                    pacman -Sy --noconfirm conntrack-tools jq
                    ;;
                debian|ubuntu|linuxmint)
                    apt-get update && apt-get install -y conntrack jq
                    ;;
                fedora|rhel|centos|rocky|almalinux|amzn)
                    dnf install -y conntrack-tools jq
                    ;;
                alpine)
                    apk add conntrack-tools jq
                    ;;
                opensuse*|sles)
                    zypper install -y conntrack-tools jq
                    ;;
                *)
                    pr_warn "Unsupported distro ID: %s. Please install 'conntrack' and 'jq' manually." "$ID"
                    ;;
            esac
        else
            # Fallback for older systems
            if [ -f /etc/arch-release ]; then
                pacman -Sy --noconfirm conntrack-tools jq
            elif [ -f /etc/debian_version ]; then
                apt-get update && apt-get install -y conntrack jq
            elif [ -f /etc/redhat-release ]; then
                dnf install -y conntrack-tools jq
            fi
        fi
        modprobe nf_conntrack >/dev/null 2>&1 || pr_warn "Warning: Failed to load nf_conntrack module."
    fi

    # Persistence for module (solves race condition on reboot)
    pr_info "Configuring early module loading..."
    modules_load_dir="${MODULES_LOAD_DIR:-/etc/modules-load.d}"
    mkdir -p "$modules_load_dir" 2>/dev/null || true
    if echo "nf_conntrack" > "$modules_load_dir/urnetwork.conf" 2>/dev/null; then
        record_opt_success "Early module loading (nf_conntrack)"
    else
        record_opt_failure "Early module loading" "echo nf_conntrack | sudo tee /etc/modules-load.d/urnetwork.conf"
    fi

    # 2. ZRAM Optimization
    pr_info "Checking for ZRAM (Compressed RAM Swap)..."
    skip_zram=0

    # Check if kernel supports zram module
    if ! modprobe -n zram >/dev/null 2>&1; then
        pr_warn "Your kernel does not support ZRAM. Skipping compressed memory optimization."
        skip_zram=1
        record_opt_skipped "ZRAM" "kernel does not support zram module"
    elif swapon --show | grep -q "zram"; then
        pr_info "ZRAM is already active."
        if ! confirm "ZRAM is already configured. Re-apply URNetwork's 80% zstd optimization?"; then
            pr_info "Skipping ZRAM configuration (respecting existing setup)."
            skip_zram=1
            record_opt_skipped "ZRAM" "existing configuration retained"
        fi
    fi

    if [ "$skip_zram" -eq 0 ]; then
        pr_info "Applying ZRAM configuration (80% RAM, zstd)..."
        if [ -f /etc/os-release ]; then
            . /etc/os-release
            case "$ID" in
                arch)
                    pacman -Sy --noconfirm zram-generator
                    [ -f /etc/systemd/zram-generator.conf ] || printf "[zram0]\nzram-size = ram * 0.8\ncompression-algorithm = zstd\n" > /etc/systemd/zram-generator.conf
                    systemctl daemon-reload 2>/dev/null || true
                    systemctl start /dev/zram0 2>/dev/null || true
                    ;;
                debian|ubuntu|linuxmint)
                    apt-get update && apt-get install -y zram-tools 2>/dev/null || true
                    ram_kb=$(grep MemTotal /proc/meminfo | awk '{print $2}')
                    zram_mb=$(( ram_kb * 8 / 10 / 1024 ))
                    # keep a larger size that is already configured
                    old_mb=$(sed -n 's/^ZRAM_SIZE=\([0-9][0-9]*\).*/\1/p' /etc/default/zramswap 2>/dev/null | tail -n 1)
                    [ -n "$old_mb" ] && [ "$old_mb" -gt "$zram_mb" ] && zram_mb=$old_mb
                    echo "ZRAM_SIZE=$zram_mb" > /etc/default/zramswap
                    echo "ZRAM_ALGORITHM=zstd" >> /etc/default/zramswap
                    systemctl restart zramswap 2>/dev/null || true
                    ;;
                fedora|rhel|centos|rocky|almalinux|amzn)
                    dnf install -y zram-generator
                    [ -f /etc/systemd/zram-generator.conf ] || printf "[zram0]\nzram-size = ram * 0.8\ncompression-algorithm = zstd\n" > /etc/systemd/zram-generator.conf
                    systemctl daemon-reload 2>/dev/null || true
                    systemctl start /dev/zram0 2>/dev/null || true
                    ;;
            esac
        fi

        # Verify ZRAM activation, with manual fallback
        if swapon --show | grep -q "zram"; then
            pr_info "ZRAM enabled successfully."
            record_opt_success "ZRAM compressed RAM swap (80% RAM, zstd)"
        else
            if setup_zram_manual; then
                pr_info "ZRAM enabled via manual fallback."
                record_opt_success "ZRAM compressed RAM swap (fallback)"
            else
                pr_warn "ZRAM could not be auto-enabled. You may need to restart the zram service manually."
                record_opt_failure "ZRAM auto-enable" "sudo systemctl restart zramswap 2>/dev/null || sudo modprobe zram"
            fi
        fi
    fi

    # 3. Sysctl Optimization
    ram_mib=$(detect_mem_limit_mib)
    ct_max=2097152
    ct_buckets=$(( ct_max / 4 ))
    timeout=3600
    ulimit_val=1048576

    sysctl_conf="${SYSCTL_CONF:-/etc/sysctl.d/99-urnetwork.conf}"
    skip_sysctl=0

    # Check if a non-URNetwork file already has high conntrack settings
    current_max=$(cat /proc/sys/net/netfilter/nf_conntrack_max 2>/dev/null || echo 0)
    if [ "$current_max" -ge "$ct_max" ] && [ ! -f "$sysctl_conf" ]; then
        pr_info "Pre-optimized state detected (conntrack_max is already %s)." "$current_max"
        if ! confirm "System already has high limits. Apply URNetwork's specific sysctl overrides anyway?"; then
            pr_info "Skipping sysctl configuration (respecting existing tuning)."
            skip_sysctl=1
            record_opt_skipped "Sysctl tuning" "existing high limits retained"
        fi
    fi

    if [ "$skip_sysctl" -eq 0 ]; then
        pr_info "Writing sysctl config to %s..." "$sysctl_conf"
        sysctl_targets="net.netfilter.nf_conntrack_max = $ct_max
net.netfilter.nf_conntrack_buckets = $ct_buckets
net.netfilter.nf_conntrack_tcp_timeout_established = $timeout
net.ipv4.tcp_fin_timeout = 10
net.ipv4.ip_local_port_range = 1024 65535
net.ipv4.tcp_tw_reuse = 1
net.core.default_qdisc = fq
net.ipv4.tcp_congestion_control = bbr
fs.file-max = 2097152
fs.inotify.max_user_watches = 524288
fs.inotify.max_user_instances = 512"
        installer_write_sysctl_config "$sysctl_conf" "$sysctl_targets"
        # BusyBox sysctl has no --system (that is a procps/GNU flag), so on
        # Alpine --system failed silently and the settings only took effect at
        # the next boot. Apply the file we just wrote instead: -p FILE is
        # supported by both BusyBox and procps. Fall back to --system for the
        # case where a host has procps and reads other drop-ins too.
        if installer_apply_sysctl_config "$sysctl_conf"; then
            record_opt_success "Persistent sysctl ($sysctl_conf)"
        else
            record_opt_failure "Persistent sysctl ($sysctl_conf)" "sudo sysctl -p '$sysctl_conf'"
        fi
    fi

    # 4. Apply Ulimits — backend-aware.
    #
    # systemd takes them from a drop-in (LimitNOFILE=). OpenRC has no drop-ins:
    # the equivalent is rc_ulimit, read from /etc/conf.d/<service> which
    # openrc-run sources automatically. Writing the systemd file on an OpenRC
    # host was silently useless — the service never saw the limit.
    if [ "$has_openrc" -eq 1 ] && [ -f /etc/init.d/urnetwork ]; then
        conf_d="/etc/conf.d/urnetwork"
        mkdir -p /etc/conf.d
        installer_set_rc_ulimit "$conf_d" "$ulimit_val"
        chmod 0644 "$conf_d"
        pr_info "Ulimit %s written to %s (rc_ulimit)." "$ulimit_val" "$conf_d"
        record_opt_success "File descriptor limit ($ulimit_val in $conf_d)"
        override_file=""   # nothing else may try to use it
    else
        # Ensure everything in the home folder touched by root is restored to user ownership
        if [ -d "$actual_home/.urnetwork" ]; then
            chown -R "$actual_user":"$actual_user" "$actual_home/.urnetwork"
        fi

        override_system=0
        if system_unit_ours; then
            override_system=1
            override_dir="$system_unit_dir/urnetwork.service.d"
        else
            override_dir="$actual_home/.config/systemd/user/urnetwork.service.d"
        fi
        override_file="$override_dir/override.conf"
    fi

    # 5. Disk Benchmark
    pr_info "Running disk benchmark (1GB sync test)..."
    test_file="/tmp/.io-test-optimize"
    res=$(dd if=/dev/zero of="$test_file" bs=1M count=1024 oflag=dsync 2>&1)
    speed_mb=$(echo "$res" | grep -oE '[0-9.]+[[:space:]]+MB/s' | awk '{print int($1)}')
    rm -f "$test_file"

    if [ -n "$speed_mb" ]; then
        pr_info "Disk write speed: ${speed_mb} MB/s"
        if [ "$speed_mb" -lt 50 ]; then
            pr_info "Slow disk detected (< 50 MB/s). High-volume logs will bottleneck your server."
            pr_info "Automatically enabling permanent RAM logging for performance..."

            queue_pending_override "ramlogs" "on" "$actual_home"
            repair_pending_overrides_ownership "$actual_home" "$actual_user"
        fi
    fi

    # Update ulimits in the systemd drop-in (skipped when the OpenRC rc_ulimit
    # path above already handled it).
    if [ -n "$override_file" ]; then
        dropin_ok=1
        if ! mkdir -p "$override_dir"; then
            pr_warn "Could not create systemd override directory: %s" "$override_dir"
            record_opt_failure "File descriptor limit ($override_dir)" "sudo mkdir -p '$override_dir'"
            dropin_ok=0
        fi

        if [ "$dropin_ok" -eq 1 ] && [ ! -f "$override_file" ]; then
            if ! printf "[Service]\n" > "$override_file"; then
                pr_warn "Could not initialize systemd override file: %s" "$override_file"
                record_opt_failure "File descriptor limit ($override_file)" "printf '[Service]\\n' | sudo tee '$override_file'"
                dropin_ok=0
            fi
        fi

        if [ "$dropin_ok" -eq 1 ]; then
            ulimit_val=$(installer_highest_nofile "$ulimit_val" "${override_dir%.d}" "$override_dir"/*.conf)
            if ! grep -q "LimitNOFILE=" "$override_file"; then
                if ! sed -i "/\[Service\]/a LimitNOFILE=$ulimit_val" "$override_file"; then
                    pr_warn "Could not set LimitNOFILE in %s" "$override_file"
                    record_opt_failure "File descriptor limit ($override_file)" "sudo sed -i '/\\[Service\\]/a LimitNOFILE=$ulimit_val' '$override_file'"
                    dropin_ok=0
                fi
            else
                if ! sed -i "s|LimitNOFILE=.*|LimitNOFILE=$ulimit_val|" "$override_file"; then
                    pr_warn "Could not update LimitNOFILE in %s" "$override_file"
                    record_opt_failure "File descriptor limit ($override_file)" "sudo sed -i 's|LimitNOFILE=.*|LimitNOFILE=$ulimit_val|' '$override_file'"
                    dropin_ok=0
                fi
            fi
        fi

        if [ "$dropin_ok" -eq 1 ]; then
            if [ "${override_system:-0}" -eq 1 ]; then
                if ! chmod 0644 "$override_file"; then
                    pr_warn "Could not set %s to mode 0644" "$override_file"
                    record_opt_failure "File descriptor limit ($override_file permissions)" "sudo chmod 0644 '$override_file'"
                    dropin_ok=0
                fi
            elif ! chown "$actual_user":"$actual_user" "$override_file"; then
                pr_warn "Could not set ownership of %s to %s" "$override_file" "$actual_user"
                record_opt_failure "File descriptor limit ($override_file ownership)" "sudo chown '$actual_user':'$actual_user' '$override_file'"
                dropin_ok=0
            else
                chown -R "$actual_user":"$actual_user" "$actual_home/.config/systemd" 2>/dev/null || true
            fi
        fi

        if [ "$dropin_ok" -eq 1 ] && [ "${override_system:-0}" -eq 1 ]; then
            if ! as_root systemctl daemon-reload; then
                pr_warn "Could not reload systemd units; run: sudo systemctl daemon-reload"
                record_opt_failure "Systemd daemon-reload" "sudo systemctl daemon-reload"
            fi
        fi

        if [ "$dropin_ok" -eq 1 ]; then
            record_opt_success "File descriptor limit ($ulimit_val in $override_file)"
        fi
    fi

    if [ "$has_openrc" -eq 1 ] && [ -f /etc/init.d/urnetwork ]; then
        # OpenRC: restart through rc-service as root. rc_ulimit is read by
        # openrc-run at start, so the restart is what binds the new limit.
        pr_info "Restarting the urnetwork service to apply ulimits..."
        if rc-service urnetwork restart >/dev/null 2>&1 || rc-service urnetwork start >/dev/null 2>&1; then
            pr_info "Service restarted with the new limits."
            record_opt_success "Service restart (OpenRC)"
        else
            pr_warn "Could not restart the service; run: rc-service urnetwork restart"
            record_opt_failure "Service restart (OpenRC)" "sudo rc-service urnetwork restart"
        fi
        # No lingering equivalent exists (and none is needed): OpenRC has no
        # per-user service manager, and the service lives in the default
        # runlevel, which starts at boot with no login session.
    else
        pr_info "Restarting URnetwork service to apply ulimits..."

        if system_unit_ours; then
            # the system service is root's to restart; there is no user bus
            if ! systemctl is-active --quiet urnetwork.service 2>/dev/null; then
                pr_info "Note: Service not running; ulimits will apply on next start."
                record_opt_skipped "Service restart" "service not running; ulimits will apply on next start"
            elif as_root systemctl restart urnetwork.service; then
                pr_info "Service restarted with the new limits."
                record_opt_success "Service restart (systemd)"
            else
                pr_warn "Could not restart urnetwork.service; run: sudo systemctl restart urnetwork.service"
                record_opt_failure "Service restart (systemd)" "sudo systemctl restart urnetwork.service"
            fi
        else
        # Run as the actual user to access their systemd bus
        sudo -u "$actual_user" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$(id -u $actual_user)/bus" systemctl --user daemon-reload 2>/dev/null || true
        if sudo -u "$actual_user" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$(id -u $actual_user)/bus" systemctl --user is-active --quiet urnetwork.service 2>/dev/null; then
            if sudo -u "$actual_user" DBUS_SESSION_BUS_ADDRESS="unix:path=/run/user/$(id -u $actual_user)/bus" systemctl --user restart urnetwork.service; then
                pr_info "Service restarted with the new limits."
                record_opt_success "Service restart (systemd)"
            else
                pr_warn "Could not restart urnetwork.service; run: sudo -u '%s' DBUS_SESSION_BUS_ADDRESS=\"unix:path=/run/user/\$(id -u '%s')/bus\" systemctl --user restart urnetwork.service" "$actual_user" "$actual_user"
                record_opt_failure "Service restart (systemd)" "sudo -u '$actual_user' DBUS_SESSION_BUS_ADDRESS=\"unix:path=/run/user/\$(id -u '$actual_user')/bus\" systemctl --user restart urnetwork.service"
            fi
        else
            pr_info "Note: Service not running; ulimits will apply on next start."
            record_opt_skipped "Service restart" "service not running; ulimits will apply on next start"
        fi
        fi

        # Enable lingering for the user so services persist after logout
        if installer_enable_linger "$actual_user"; then
            pr_info "✓ Systemd lingering enabled for '$actual_user' (provider will persist after logout)"
            record_opt_success "Systemd lingering ($actual_user)"
        else
            record_opt_failure "Systemd lingering ($actual_user)" "sudo loginctl enable-linger '$actual_user'"
        fi
    fi

    printf "\n"
    if [ "$opt_failed" -eq 0 ]; then
        pr_info "Optimization applied successfully."
        if [ -n "$opt_skipped" ]; then
            printf "Skipped operations:%b\n" "$opt_skipped"
        fi
        return 0
    fi

    pr_warn "Optimization completed with partial success (%d failed operation(s))." "$opt_failed"
    if [ -n "$opt_completed" ]; then
        printf "Completed operations:%b\n" "$opt_completed"
    fi
    if [ -n "$opt_skipped" ]; then
        printf "Skipped operations:%b\n" "$opt_skipped"
    fi
    printf "Failed operations:%b\n" "$opt_failed_ops"
    if [ -n "$opt_retry_cmds" ]; then
        printf "\nTo retry failed operations, run:%b\n" "$opt_retry_cmds"
    fi
    return 1
}

# The optimizer never lowers what the operator has. A limit where more is better
# is written as the larger of our value and the live one, and left out of our
# file when another sysctl file already sets at least our value. Anything else
# is left alone when the operator configured it.

# installer_largest FIRST OTHER...: the highest plain number given.
installer_largest ()
{
    best="$1"
    shift
    for v in "$@"; do
        case "$v" in ''|*[!0-9]*) continue ;; esac
        if [ "$v" -gt "$best" ] 2>/dev/null; then best="$v"; fi
    done
    printf '%s\n' "$best"
}

# installer_sysctl_configured KEY OWN_NAME DIRS: the value the other sysctl
# files set, in the order systemd applies them. /etc/sysctl.conf is last.
installer_sysctl_configured ()
{
    for d in $3; do
        for f in "$d"/*.conf; do
            [ -e "$f" ] && printf '%s %s\n' "${f##*/}" "$f"
        done
    done | awk -v own="$2" '$1 != own && !seen[$1]++' | LC_ALL=C sort -k1,1 | {
        want="$1"
        set --
        while read -r _ f; do set -- "$@" "$f"; done
        etc_conf="${SYSCTL_ETC_CONF:-/etc/sysctl.conf}"
        [ -f "$etc_conf" ] && set -- "$@" "$etc_conf"
        [ "$#" -gt 0 ] || exit 0
        awk -v want="$want" '
            /^[ \t]*[#;]/ { next }
            {
                sub(/#.*/, "")
                i = index($0, "=")
                if (!i) next
                key = substr($0, 1, i - 1)
                value = substr($0, i + 1)
                gsub(/^[ \t-]+|[ \t\r]+$/, "", key)
                gsub(/\//, ".", key)
                gsub(/^[ \t]+|[ \t\r]+$/, "", value)
                if (key == want) last = value
            }
            END { if (last != "") print last }
        ' "$@"
    }
}

installer_sysctl_live ()
{
    sysctl -n "$1" 2>/dev/null | tr '\t' ' '
}

# installer_write_sysctl_config FILE TARGETS: writes "key = value" lines.
installer_write_sysctl_config ()
{
    conf_file="$1"
    own_name="${conf_file##*/}"
    all_dirs="${SYSCTL_DIRS:-/etc/sysctl.d /run/sysctl.d /usr/local/lib/sysctl.d /usr/lib/sysctl.d /lib/sysctl.d}"
    admin_dirs="${SYSCTL_ADMIN_DIRS:-/etc/sysctl.d /run/sysctl.d /usr/local/lib/sysctl.d}"
    # keys an earlier run wrote that this one does not stay in the file
    extras=""
    if [ -f "$conf_file" ]; then
        extras=$(printf '%s\n' "$2" | awk -F'[ \t]*=[ \t]*' '
            NR == FNR { target[$1] = 1; next }
            /^[ \t]*[#;]/ || NF < 2 { next }
            !($1 in target) { print $1 " = " $2 }
        ' - "$conf_file")
    fi
    body="# URNetwork Optimized Network Settings
# A higher value set elsewhere on this host is kept and left out of this file."
    while IFS= read -r line; do
        [ -n "$line" ] || continue
        key="${line%% = *}"
        value="${line#* = }"
        live=$(installer_sysctl_live "$key")
        case "$key" in
            net.core.rmem_max|net.core.wmem_max|fs.file-max|fs.inotify.max_user_watches|fs.inotify.max_user_instances|net.netfilter.nf_conntrack_max|net.netfilter.nf_conntrack_buckets)
                other=$(installer_sysctl_configured "$key" "$own_name" "$all_dirs")
                if [ -n "$other" ] && [ "$(installer_largest "$value" "$other")" = "$other" ]; then
                    pr_info "%s is set to %s elsewhere; keeping it." "$key" "$other"
                    # restore it if an earlier run lowered the live value
                    if [ -n "$live" ] && [ "$(installer_largest "$live" "$other")" != "$live" ]; then
                        sysctl -w "$key=$other" >/dev/null 2>&1 || pr_warn "Could not restore %s; run: sudo sysctl -w %s=%s" "$key" "$key" "$other"
                    fi
                    continue
                fi
                value=$(installer_largest "$value" "$live")
                ;;
            *)
                other=$(installer_sysctl_configured "$key" "$own_name" "$admin_dirs")
                if [ -n "$other" ]; then
                    pr_info "%s is set to %s by this host's configuration; leaving it." "$key" "$other"
                    continue
                fi
                if [ "$key" = net.ipv4.ip_local_port_range ]; then
                    low="${value% *}"
                    live_low="${live%% *}"
                    case "$live_low" in
                        ''|*[!0-9]*) ;;
                        *) [ "$live_low" -lt "$low" ] && low="$live_low" ;;
                    esac
                    value="$low $(installer_largest "${value#* }" "${live##* }")"
                fi
                ;;
        esac
        body="$body
$key = $value"
    done <<EOF
$2
$extras
EOF
    printf '%s\n' "$body" > "$conf_file"
}

# installer_highest_nofile VALUE FILE...: VALUE, or a higher LimitNOFILE that a
# unit file already sets.
installer_highest_nofile ()
{
    best="$1"
    shift
    for f in "$@"; do
        [ -f "$f" ] || continue
        for v in $(sed -n 's/^[[:space:]]*LimitNOFILE=//p' "$f" | tr ':' ' '); do
            if [ "$v" = infinity ]; then
                printf 'infinity\n'
                return 0
            fi
            best=$(installer_largest "$best" "$v")
        done
    done
    printf '%s\n' "$best"
}

# installer_set_rc_ulimit FILE VALUE: raises the open-files limit in rc_ulimit
# and keeps the other flags.
installer_set_rc_ulimit ()
{
    if [ -f "$1" ] && grep -q '^rc_ulimit=' "$1"; then
        current=$(sed -n 's/^rc_ulimit=.*-n  *\([0-9a-z]*\).*/\1/p' "$1" | tail -n 1)
        case "$current" in
            unlimited) return 0 ;;
            '') sed -i "s|^rc_ulimit=\"\(.*\)\"|rc_ulimit=\"\1 -n $2\"|" "$1" ;;
            *) [ "$current" -ge "$2" ] 2>/dev/null || sed -i "s|^\(rc_ulimit=.*-n  *\)[0-9]*|\1$2|" "$1" ;;
        esac
    else
        # Preserve anything already there (a user's own settings) and append.
        printf '\n# Added by urnet-tools optimize: open files limit for the provider\nrc_ulimit="-n %s"\n' "$2" >> "$1"
    fi
}

do_session ()
{
    action="$1"
    file="$2"
    state_dir="$HOME/.urnetwork"
    staging_dir="$state_dir/.session-staging"
    provider_bin="$install_path/bin/urnetwork"

    case "$action" in
        save)
            if [ -z "$file" ]; then
                pr_err "Usage: urnet-tools session save <file>"
                exit 1
            fi

            pr_info "WARNING: This bundle contains full identity and reputation"
            pr_info "credentials for this provider's fleet. Treat it like a password."
            printf "\n"

            printf "Enter encryption passphrase (will NOT echo): "
            stty -echo
            read -r pass1 < /dev/tty
            stty echo
            printf "\n"
            printf "Confirm passphrase: "
            stty -echo
            read -r pass2 < /dev/tty
            stty echo
            printf "\n"
            if [ "$pass1" != "$pass2" ]; then
                pr_err "Passphrases do not match."
                exit 1
            fi

            files=""
            for f in .client_jwts.json jwt jwt_last_refresh .provider.key .provider.cert proxy proxy_url.json proxy.state; do
                if [ -f "$state_dir/$f" ]; then
                    files="$files $f"
                fi
            done

            _pf="$(mktemp /tmp/urnsession-XXXXXX)"
            printf '%s' "$pass1" > "$_pf"
            chmod 600 "$_pf"
            set -o pipefail
            if ! tar -czf - -C "$state_dir" $files 2>/dev/null | openssl enc -aes-256-cbc -pbkdf2 -salt -pass "file:$_pf" -out "$file"; then
                rm -f "$_pf"
                pr_err "Failed to create session bundle."
                exit 1
            fi
            set +o pipefail
            rm -f "$_pf"

            chmod 600 "$file" 2>/dev/null
            pr_info "Session saved to %s" "$file"
            ;;

        load)
            if [ -z "$file" ]; then
                pr_err "Usage: urnet-tools session load <file>"
                exit 1
            fi
            if [ ! -f "$file" ]; then
                pr_err "Session file '%s' not found." "$file"
                exit 1
            fi

            if [ ! -x "$provider_bin" ]; then
                pr_err "Provider binary not found at %s. Is it installed?" "$provider_bin"
                exit 1
            fi

            # Scan trailing args for --force/-f (global --force is consumed
            # before the operation word; the session subcommand sees $3+).
            shift 2
            for arg in "$@"; do
                if [ "$arg" = "--force" ] || [ "$arg" = "-f" ]; then
                    FORCE=1
                fi
            done

            printf "Enter passphrase: "
            stty -echo
            read -r pass < /dev/tty
            stty echo
            printf "\n"

            tmpdir="$state_dir/.session-tmp-$$"
            mkdir -p "$tmpdir"

            _pf="$(mktemp /tmp/urnsession-XXXXXX)"
            printf '%s' "$pass" > "$_pf"
            chmod 600 "$_pf"
            set -o pipefail
            if ! openssl enc -d -aes-256-cbc -pbkdf2 -pass "file:$_pf" -in "$file" | tar -xzf - -C "$tmpdir"; then
                rm -f "$_pf"
                rm -rf "$tmpdir"
                pr_err "Failed to decrypt session bundle (wrong passphrase or corrupt file)."
                exit 1
            fi
            set +o pipefail
            rm -f "$_pf"

            if [ ! -f "$tmpdir/jwt" ]; then
                pr_err "Session bundle is missing 'jwt' file. Is this a valid session bundle?"
                rm -rf "$tmpdir"
                exit 1
            fi

            current_id=""
            if [ -f "$state_dir/jwt" ]; then
                current_id="$("$provider_bin" print-network-id "$state_dir/jwt" 2>/dev/null)"
            fi
            new_id="$("$provider_bin" print-network-id "$tmpdir/jwt" 2>/dev/null)"

            if [ -z "$new_id" ]; then
                pr_err "Could not extract network_id from the session bundle's JWT."
                pr_err "The bundle may be corrupted or the JWT is invalid."
                rm -rf "$tmpdir"
                exit 1
            fi

            if [ -n "$current_id" ] && [ "$new_id" != "$current_id" ]; then
                pr_err "Network ID mismatch."
                pr_err "  Current account: %s" "$current_id"
                pr_err "  Session account: %s" "$new_id"
                pr_err "Session bundles can only be loaded under the same URnetwork account."
                if [ "$FORCE" != "1" ]; then
                    rm -rf "$tmpdir"
                    exit 1
                fi
                pr_info "Proceeding anyway (--force)."
            fi

            backup_dir="$state_dir/.session-backup-$(date +%Y%m%d-%H%M%S)"
            mkdir -p "$backup_dir"
            for f in .client_jwts.json jwt jwt_last_refresh .provider.key .provider.cert proxy proxy_url.json proxy.state; do
                if [ -f "$state_dir/$f" ]; then
                    cp "$state_dir/$f" "$backup_dir/$f"
                fi
            done
            pr_info "Backed up current session to %s" "$backup_dir"

            rm -rf "$staging_dir"
            mkdir -p "$staging_dir"
            for f in .client_jwts.json jwt jwt_last_refresh .provider.key .provider.cert proxy proxy_url.json proxy.state; do
                if [ -f "$tmpdir/$f" ]; then
                    mv "$tmpdir/$f" "$staging_dir/$f"
                fi
            done
            rm -rf "$tmpdir"

            touch "$state_dir/.session-pending"

            # Warn about entries near the 30-day stale cutoff
            if [ -f "$staging_dir/.client_jwts.json" ]; then
                mint_count=$(grep -c '"minted_at"' "$staging_dir/.client_jwts.json" 2>/dev/null || echo 0)
                pr_info "Session contains %s client JWT entries." "$mint_count"
                pr_info "Note: entries older than 30 days will be automatically pruned"
                pr_info "on next startup."
            fi

            printf "\n"
            while true; do
                printf "Restart provider now to apply loaded session? (Y/n): "
                read -r yn < /dev/tty
                case $yn in
                    [Nn]*) 
                        pr_info "Session staged. Run 'urnet-tools restart' when ready."
                        break
                        ;;
                    [Yy]* | "")
                        pr_info "Restarting urnetwork.service..."
                        urnetwork_service_restart || { pr_err "Failed to restart urnetwork.service"; exit 1; }
                        pr_info "Service restarted with new session."
                        break
                        ;;
                    *) printf "Please answer yes or no.\n" ;;
                esac
            done
            ;;
    
        *)
            pr_err "Usage: urnet-tools session <save|load> <file>"
            exit 1
            ;;
    esac
}

case "$operation" in
    install|update|reinstall)
        do_install "$@"
        exit 0
        ;;

    uninstall)
        do_uninstall "$@"
        exit 0
        ;;

    auto-update)
        change_auto_update_prefs "$@"
        exit 0
        ;;

    auto-start)
		toggle_auto_start "$@"
		exit 0
		;;

    start)
		do_start
		exit 0
		;;

    stop)
		do_stop
		exit 0
		;;

    restart)
        # Parse -y/-f/--yes/--force flags after the subcommand
        _restart_force=0
        while [ $# -gt 0 ]; do
            case "$1" in
                -y|--yes|-f|--force)
                    _restart_force=1
                    shift
                    ;;
                *)
                    pr_err "Unknown option: %s" "$1"
                    exit 1
                    ;;
            esac
        done
        if [ "$_restart_force" = "1" ]; then
            FORCE=1
        fi
        do_restart
        exit 0
        ;;

    status)
		show_status
		exit 0
		;;

    logs)
        show_logs "$@"
        exit 0
        ;;

    ramlogs)
        toggle_ramlogs "$@"
        exit 0
        ;;

    eco)
        toggle_ecomode "$@"
        exit 0
        ;;

    lowmode)
        toggle_lowmode "$@"
        exit 0
        ;;

    hot)
        shift
        case "$1" in
            restart)
                shift
                toggle_hotrestart "$@"
                exit 0
                ;;
            *)
                pr_err "Usage: urnet-tools hot restart <on|off>"
                exit 1
                ;;
        esac
        ;;
    hot-restart)
        toggle_hotrestart "$@"
        exit 0
        ;;

    turbo)
        toggle_turbomode "$@"
        exit 0
        ;;

    auto)
        toggle_automode "$@"
        exit 0
        ;;

    optimize)
        do_optimize "$@"
        exit $?
        ;;

    auth)
        do_auth "$@"
        exit 0
        ;;

    proxy)
        do_proxy "$@"
        exit 0
        ;;

    fast)
        shift
        case "$1" in
            auth)
                shift
                do_fast_auth "$@"
                exit 0
                ;;
            *)
                pr_err "Usage: urnet-tools fast auth [on|off]"
                exit 1
                ;;
        esac
        ;;
    fast-auth)
        do_fast_auth "$@"
        exit 0
        ;;

    self-heal)
        do_self_heal "$@"
        exit 0
        ;;

    set)
        do_set "$@"
        exit 0
        ;;

    session)
        do_session "$@"
        exit 0
        ;;

    *)
        pr_err "Invalid operation '%s'" "$operation"
        exit 1
        ;;
esac
