#!/bin/sh

me="$0"
SCRIPT_VERSION="1.0.0"

if [ "$me" = "sh" ] || [ "$me" = "bash" ] || [ "$me" = "zsh" ]; then
    me="urnetwork-uninstaller"
fi

show_help() {
    echo "Usage: "
    echo "  $me [options]"
    echo ""
    echo "Uninstalls Urnetwork for the current user."
    echo ""
    echo "Options:"
    echo "  -h, --help              Show this help and exit"
    echo "  -v, --version           Show the version of this script"
    echo "  -d, --dest=[PATH]       Installation destination"
    echo "  -B, --no-modify-bashrc  Do not modify ~/.bashrc"
    echo ""
    echo "Refer to the online documentation for more help."
}

show_version() {
    echo "Urnetwork uninstaller $SCRIPT_VERSION"
}

require_arg() {
    if [ -z "$2" ]; then
	echo "$me: Option '$1' requires an argument" >&1
	exit 1
    fi
}

install_path="$HOME/.local/share/urnetwork-provider"
no_modify_bashrc=0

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

	-d|--dest)
	    require_arg "$1" "$2"
	    install_path="$2"
	    shift 2
	    ;;

	# the uninstaller asks nothing; accept the installer's flags
	-y|--yes|-f|--force)
	    shift
	    ;;

	-B|--no-modify-bashrc)
	    no_modify_bashrc=1
	    shift
	    ;;
	
	--)
	    shift
	    break
	    ;;
	
	-*)
	    echo "$me: Invalid option '$1'" >&1
	    exit 1
	    ;;
	
	*)
	    break
	    ;;
    esac
done

if [ $# -gt 0 ]; then
    echo "$me: Invalid argument '$1'" >&1
    exit 1
fi

if [ ! -d "$install_path" ]; then
    echo "$me: Path '$install_path' does not exist - are you sure you have had Urnetwork installed?" >&2
    exit 1
fi

# the services go first: a provider that cannot be stopped keeps its files
if command -v systemctl > /dev/null; then
    # the system service of `urnet-tools reinstall --system`, when it is this user's
    system_service_path="/etc/systemd/system/urnetwork.service"
    if [ -f "$system_service_path" ] &&
        [ "$(head -n1 "$system_service_path" | cut -d. -f1)" = "# Installed by urnet-tools --system" ] &&
        [ "$(sed -n 's/^User=//p' "$system_service_path" | head -n1)" = "$(id -un)" ]; then
	echo "$me: Removing the system service - urnetwork.service (asks for sudo)"
	if [ "$(id -u)" -eq 0 ]; then as_root=""; else as_root="sudo"; fi
	if ! $as_root systemctl disable --now urnetwork.service; then
	    echo "$me: Could not stop the system service, so nothing was removed. Run this again with sudo available." >&2
	    exit 1
	fi
	for verb in restart start stop enable disable uninstall; do
	    $as_root systemctl disable --now "urnetwork-$verb.path" 2>/dev/null
	    $as_root rm -f "/etc/systemd/system/urnetwork-$verb.path" "/etc/systemd/system/urnetwork-$verb.service"
	done
	$as_root rm -f "$system_service_path"
	$as_root rm -rf /var/lib/urnetwork-requests
	$as_root systemctl daemon-reload
	echo "$me: Lingering stays on for $(id -un), other services may use it. To turn it off: sudo loginctl disable-linger $(id -un)"
    fi

    service_path="$HOME/.config/systemd/user/urnetwork.service"
    update_service_path="$HOME/.config/systemd/user/urnetwork-update.service"
    update_timer_path="$HOME/.config/systemd/user/urnetwork-update.timer"

    if [ -f "$service_path" ]; then
	echo "$me: Removing systemd service - urnetwork.service"
	if ! systemctl --user disable --now urnetwork.service; then
	    echo "$me: Could not stop the user service, so its files and the provider were kept. Run this from your own login session. If this host has no user services, stop the provider, delete '$service_path' and run this again." >&2
	    exit 1
	fi
	rm -f "$service_path"
    fi

    if [ -f "$update_timer_path" ]; then
	echo "$me: Removing systemd timer - urnetwork-update.timer"
	systemctl --user disable --now urnetwork-update.timer
	rm -f "$update_timer_path"
    fi

    if [ -f "$update_service_path" ]; then
	echo "$me: Removing systemd service - urnetwork-update.service"
	rm -f "$update_service_path"
    fi
    
    systemctl --user daemon-reload
fi

# the installer links its commands into these directories. Remove only the
# links that point into this installation.
for link_dir in "$HOME/.local/bin" /usr/local/bin; do
    for name in urnet-tools urnetwork provider urtop urlogs; do
	link="$link_dir/$name"
	[ -L "$link" ] || continue
	case "$(readlink "$link")" in
	    "${install_path%/}"/*) ;;
	    *) continue ;;
	esac
	rm -f "$link" 2>/dev/null || sudo -n rm -f "$link" 2>/dev/null ||
	    echo "$me: warning: could not remove '$link'. Remove it with: sudo rm '$link'" >&2
    done
done

# the launchers that start root's own copy of urnet-tools. Those of another
# installation stay, and root's copy with them.
keep_root_tool=1
for name in urnet-tools urtop urlogs; do
    link="/usr/local/bin/$name"
    [ -f "$link" ] && [ ! -L "$link" ] && grep -qxF "# urnet-tools launcher, written by the installer" "$link" 2>/dev/null || continue
    if ! grep -qxF "bin='${install_path%/}/bin'" "$link"; then
	keep_root_tool=1
	break
    fi
    keep_root_tool=0
    rm -f "$link" 2>/dev/null || sudo -n rm -f "$link" 2>/dev/null || {
	keep_root_tool=1
	echo "$me: warning: could not remove '$link'. Remove it with: sudo rm '$link'" >&2
	break
    }
done
if [ "$keep_root_tool" -eq 0 ]; then
    link=/usr/local/libexec/urnetwork/urnet-tools
    rm -f "$link" 2>/dev/null || sudo -n rm -f "$link" 2>/dev/null ||
	echo "$me: warning: could not remove '$link'. Remove it with: sudo rm '$link'" >&2
    rmdir "${link%/*}" 2>/dev/null || sudo -n rmdir "${link%/*}" 2>/dev/null || true
fi

echo "$me: Removing '$install_path'"
rm -r "$install_path"

echo "$me: Removing '~/.urnetwork'"
rm -rf "$HOME/.urnetwork"

if [ "$no_modify_bashrc" -eq 0 ]; then
    if ! command -v awk > /dev/null; then
	echo "$me: warning: awk not found, cannot modify ~/.bashrc" >&2
    else
	echo "$me: Removing PATH exports from the shell startup files"
	for rc in "$HOME/.bashrc" "$HOME/.profile" "$HOME/.zshrc"; do
	    [ -f "$rc" ] && grep -q '# == urnetwork-provider start' "$rc" || continue
	    # a block without its end line is left alone, so nothing after it is lost
	    grep -q '# == urnetwork-provider end' "$rc" || continue
	    cp "$rc" "$rc.backup.old"
	    awk '/# == urnetwork-provider start/ { pr=1 } pr == 0 { print } /# == urnetwork-provider end/ { pr=0 }' "$rc" > "$rc.new" &&
		cat "$rc.new" > "$rc"
	    rm -f "$rc.new"
	done
    fi
fi

echo "$me: Uninstallation successful"
