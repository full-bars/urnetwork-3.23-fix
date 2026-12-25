#!/bin/sh
# urnet-tools: URnetwork provider manager (macOS)
# Author: full-bars (GitHub), onlyinthe707 / "mesocyclone" (Discord)
# Based on: Ar Rakin, Ryan Mello (original)
# https://github.com/full-bars/urnetwork-3.23-fix

me="$(basename "$0")"

show_help() {
    echo "Usage: $me [options] <command>"
    echo ""
    echo "Core Commands:"
    echo "  install [<version>]      Download and install the provider + launchd service"
    echo "  start                     Start the provider"
    echo "  stop                      Stop the provider"
    echo "  restart                   Restart the provider"
    echo "  status                    Show provider service status"
    echo "  update [<version>]        Upgrade to latest (or specified version)"
    echo "  version                   Show installed version"
    echo ""
    echo "Performance & Tuning:"
    echo "  hot-restart <on|off>      Reuse client JWT identities across restarts"
    echo "  self-heal [on|off]        Auto-regulate proxies (load gate + cleanup) (default: off)"
    echo ""
    echo "Session:"
    echo "  session save <file>       Export identity+proxy state (encrypted)"
    echo "  session load <file>       Import identity+proxy state, then restart"
    echo ""
    echo "Proxy Management:"
    echo "  proxy refresh             Re-read configs and hot-reload proxies"
    echo "  proxy remove-dead         Interactively prune dead/degraded/failing"
    echo "  proxy summary             Fleet summary (sources, health, counts)"
    echo ""
    echo "Options:"
    echo "  -h, --help                Show this help"
    echo "  -v, --version             Show version"
    echo "  -f, --force               Skip confirmation prompts"
    echo ""
    echo "https://github.com/full-bars/urnetwork-3.23-fix"
}

# --- helpers ---

pr_err() {
    fmt="$1"; shift
    printf "%s: $fmt\n" "$me" "$@" >&2
}

pr_info() {
    fmt="$1"; shift
    printf "%s: $fmt\n" "$me" "$@"
}

pr_warn() {
    fmt="$1"; shift
    printf "%s: $fmt\n" "$me" "$@" >&2
}

# --- paths ---

install_path="$HOME/.local/share/urnetwork-provider"
provider_bin="$install_path/bin/urnetwork"
plist_path="$HOME/Library/LaunchAgents/com.urnetwork.provider.plist"
label="com.urnetwork.provider"
state_dir="$HOME/.urnetwork"
log_dir="$HOME/Library/Logs/$label"
github_api="https://api.github.com/repos/full-bars/urnetwork-3.23-fix"
github_raw="https://raw.githubusercontent.com/full-bars/urnetwork-3.23-fix/refs/heads/main"

# --- provider alias ---

link_provider() {
    _link="$install_path/bin/provider"
    if [ -e "$_link" ] && [ ! -L "$_link" ]; then
        pr_warn "%s exists and is not a symlink; leaving it alone" "$_link"
        return 0
    fi
    ln -sfn urnetwork "$_link" || {
        pr_warn "Could not link %s -> urnetwork" "$_link"
        return 1
    }
}

remove_provider_link() {
    _link="$install_path/bin/provider"
    [ -L "$_link" ] || return 0
    if [ "$(readlink "$_link" 2>/dev/null)" = "urnetwork" ]; then
        rm -f "$_link"
    fi
}

# --- launchd ---

launchd_domain="gui/$(id -u)"

load_service() {
    # launchd can still refuse for a moment after the previous job is gone
    _try=0
    while [ "$_try" -lt 5 ]; do
        launchctl bootstrap "$launchd_domain" "$plist_path" 2>/dev/null && return 0
        _try=$((_try + 1))
        sleep 1
    done
    pr_err "launchd did not start the service. Log in to the macOS desktop as this user, then run: urnet-tools start"
    return 1
}

unload_service() {
    launchctl bootout "$launchd_domain/$label" 2>/dev/null
    # bootout can return while the provider still drains, and launchd refuses to
    # load the job again until it is gone.
    _waited=0
    while service_running; do
        if [ "$_waited" -ge 45 ]; then
            pr_err "The provider did not stop. Check: launchctl print %s/%s" "$launchd_domain" "$label"
            return 1
        fi
        _waited=$((_waited + 1))
        sleep 1
    done
}

restart_service() {
    unload_service && load_service
}

service_running() {
    launchctl print "$launchd_domain/$label" >/dev/null 2>&1
}

# true when the provider process itself runs. A loaded job whose program exits
# is still loaded: launchd only waits before it starts it again.
provider_alive() {
    launchctl print "$launchd_domain/$label" 2>/dev/null | grep -q 'state = running'
}

# --- plist ---

write_plist() {
    # Written beside the target and renamed, so a full disk cannot leave a
    # truncated plist that launchd refuses.
    cat > "$plist_path.new" <<PLIST && mv -f "$plist_path.new" "$plist_path"
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>$label</string>
    <key>ProgramArguments</key>
    <array>
        <string>$provider_bin</string>
        <string>provide</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>$log_dir/stdout.log</string>
    <key>StandardErrorPath</key>
    <string>$log_dir/stderr.log</string>
    <key>EnvironmentVariables</key>
    <dict>
        <key>HOME</key>
        <string>$HOME</string>
    </dict>
    <key>WorkingDirectory</key>
    <string>$HOME</string>
</dict>
</plist>
PLIST
}

plist_set_env() {
    _key="$1"
    _val="$2"
    /usr/libexec/PlistBuddy -c "Set :EnvironmentVariables:$_key $_val" "$plist_path" 2>/dev/null || \
    /usr/libexec/PlistBuddy -c "Add :EnvironmentVariables:$_key string $_val" "$plist_path" 2>/dev/null
}

plist_rm_env() {
    _key="$1"
    /usr/libexec/PlistBuddy -c "Delete :EnvironmentVariables:$_key" "$plist_path" 2>/dev/null
}

# --- install ---

# check_provider_digest <file> <expected "sha256:<hex>" or ""> stops the
# install on a mismatch. A release with no digest is reported and accepted.
check_provider_digest() {
    _want=${2#sha256:}
    case $_want in ''|null|None)
        pr_warn "No sha256 digest for the provider archive; continuing without verification"
        return 0 ;;
    esac
    if command -v shasum >/dev/null 2>&1; then
        _got=$(shasum -a 256 "$1" | awk '{print $1}')
    else
        _got=$(openssl dgst -sha256 "$1" | awk '{print $NF}')
    fi
    if [ "$_got" != "$_want" ]; then
        pr_err "SHA-256 digest mismatch for the provider archive: expected %s, got %s. Nothing was installed." "$_want" "${_got:-<unknown>}"
        return 1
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

# puts the previous binary back, and starts it again if it ran before
rollback_provider() {
    _backup="$provider_backup"
    provider_backup=""
    if [ "$_backup" -ef "$provider_bin" ]; then
        # two links to one file: the new binary never replaced it
        rm -f "$_backup"
        return 0
    fi
    if ! mv -f "$_backup" "$provider_bin"; then
        pr_err "Could not restore the previous binary; it is at %s" "$_backup"
        return 1
    fi
    if [ "$service_touched" -eq 1 ] && [ "$was_alive" -eq 1 ]; then
        { ! service_running || unload_service; } && load_service || return 1
        pr_warn "The previous version was put back and started"
    else
        pr_warn "The previous version was put back"
    fi
}

# Runs on every exit of the install. A backup that still exists here means the
# new version was never confirmed.
install_cleanup() {
    trap '' HUP INT TERM
    [ -z "$provider_backup" ] || rollback_provider
    [ -z "$staged_bin" ] || rm -f "$staged_bin"
    rm -f "$plist_path.new"
    [ -z "$tmpdir" ] || rm -rf "$tmpdir"
}

do_install() {
    version="${1:-latest}"

    if [ "$version" = "latest" ]; then
        release_url="$github_api/releases/latest"
    else
        release_url="$github_api/releases/tags/$version"
    fi

    pr_info "Fetching release info..."
    release_json="$(curl -fsSL "$release_url" 2>/dev/null)"
    tag="$(echo "$release_json" | python3 -c 'import json,sys; print(json.load(sys.stdin)["tag_name"])' 2>/dev/null)"

    # GitHub API failed or rate-limited: for an explicit version we can trust
    # the caller's tag directly; for "latest" fall back to the dl.fullbars.xyz
    # Worker, which mirrors GitHub's latest-release tag at the edge.
    if [ -z "$tag" ]; then
        if [ "$version" != "latest" ]; then
            tag="$version"
        else
            pr_warn "Trying dl.fullbars.xyz fallback..."
            tag="$(curl -fsSL "https://dl.fullbars.xyz/latest-version" 2>/dev/null | tr -d '[:space:]')"
        fi
    fi

    if [ -z "$tag" ]; then
        pr_err "Could not fetch release info from %s" "$release_url"
        exit 1
    fi

    # Determine arch
    arch="$(uname -m)"
    case "$arch" in
        arm64|aarch64) goarch="arm64" ;;
        x86_64|amd64)   goarch="amd64" ;;
        *)              pr_err "Unsupported architecture: %s" "$arch"; exit 1 ;;
    esac

    tarball_url="https://dl.fullbars.xyz/releases/download/$tag/urnetwork-provider-$tag.tar.gz"
    mirror_url="https://github.com/full-bars/urnetwork-3.23-fix/releases/download/$tag/urnetwork-provider-$tag.tar.gz"
    pr_info "Downloading %s..." "$tarball_url"

    provider_asset="urnetwork-provider-$tag.tar.gz"
    if command -v jq >/dev/null 2>&1; then
        provider_digest=$(printf '%s' "$release_json" | jq -r --arg a "$provider_asset" '.assets[] | select(.name == $a) | .digest // ""' 2>/dev/null) || provider_digest=
    else
        provider_digest=$(printf '%s' "$release_json" | python3 -c 'import sys,json; print(next((a.get("digest") or "" for a in json.load(sys.stdin)["assets"] if a["name"] == sys.argv[1]), ""))' "$provider_asset" 2>/dev/null) || provider_digest=
    fi
    tmpdir=
    staged_bin=""
    provider_backup=""
    service_touched=0
    trap 'install_cleanup' EXIT
    trap 'exit 1' HUP INT TERM
    fetch_provider() {
        if ! curl -fsSL "$tarball_url" -o "$tmpdir/provider.tar.gz"; then
            pr_warn "Primary download failed, trying GitHub mirror..."
            if ! curl -fsSL "$mirror_url" -o "$tmpdir/provider.tar.gz"; then
                pr_err "Failed to download from both primary and mirror"
                rm -rf "$tmpdir"
                exit 1
            fi
        fi
        check_provider_digest "$tmpdir/provider.tar.gz" "$provider_digest" || exit 1
    }
    prepare_release "darwin/$goarch" 0 "$tarball_url" "$mirror_url"

    # Find the darwin binary for our arch
    provider_src="$tmpdir/darwin/$goarch/provider"
    if [ ! -f "$provider_src" ]; then
        pr_err "Darwin/%s binary not found in release tarball" "$goarch"
        rm -rf "$tmpdir"
        exit 1
    fi

    # Install binary
    mkdir -p "$install_path/bin"
    # Staged beside the live binary and renamed over it. Copying into the live
    # file would cut it short on a full disk, and macOS can kill a signed
    # program whose file changes while it runs.
    staged_bin="$install_path/bin/.urnetwork.new.$$"
    if ! cp "$provider_src" "$staged_bin" || ! chmod 755 "$staged_bin"; then
        pr_err "Failed to stage the provider binary; the installed one is unchanged"
        exit 1
    fi
    # Remove quarantine attribute
    xattr -d com.apple.quarantine "$staged_bin" 2>/dev/null || true
    was_alive=0
    provider_alive && was_alive=1
    if [ -f "$provider_bin" ]; then
        _backup="$install_path/bin/.urnetwork.bak.$$"
        if ! ln -f "$provider_bin" "$_backup" 2>/dev/null && ! cp -p "$provider_bin" "$_backup"; then
            rm -f "$_backup"
            pr_err "Could not back up the installed binary; it is unchanged"
            exit 1
        fi
        provider_backup="$_backup"
    fi
    if ! mv -f "$staged_bin" "$provider_bin"; then
        pr_err "Failed to install binary"
        exit 1
    fi
    staged_bin=""
    link_provider || true

    # Install the tool: the Go urnet-tools binary (v3.23.0-fix.28+) shipped
    # as a release asset, digest-verified; fall back to the legacy shell
    # wrapper for releases that predate the Go asset.
    tool_asset="urnet-tools-darwin-$goarch"
    tool_digest=""
    if command -v jq > /dev/null 2>&1; then
        tool_digest="$(curl -fsSL "$github_api/releases/tags/$tag" 2>/dev/null | jq -r --arg a "$tool_asset" '.assets[] | select(.name == $a) | .digest' 2>/dev/null | sed 's/^sha256://' || true)"
    elif command -v python3 > /dev/null 2>&1; then
        tool_digest="$(curl -fsSL "$github_api/releases/tags/$tag" 2>/dev/null | python3 -c 'import sys,json; d=json.load(sys.stdin); print(next((a.get("digest","").replace("sha256:","") for a in d.get("assets",[]) if a.get("name")==sys.argv[1]), ""))' "$tool_asset" 2>/dev/null || true)"
    fi

    if [ -n "$tool_digest" ]; then
        if curl -fsSL "https://github.com/full-bars/urnetwork-3.23-fix/releases/download/$tag/$tool_asset" -o "$tmpdir/$tool_asset" 2>/dev/null; then
            if command -v shasum > /dev/null 2>&1; then
                actual="$(shasum -a 256 "$tmpdir/$tool_asset" | awk '{print $1}')"
            elif command -v openssl > /dev/null 2>&1; then
                actual="$(openssl dgst -sha256 "$tmpdir/$tool_asset" | awk '{print $2}')"
            else
                actual=""
            fi
            if [ -n "$actual" ] && [ "$actual" = "$tool_digest" ]; then
                mv -f "$tmpdir/$tool_asset" "$install_path/bin/urnet-tools"
                chmod 755 "$install_path/bin/urnet-tools"
                xattr -d com.apple.quarantine "$install_path/bin/urnet-tools" 2>/dev/null || true
            else
                pr_warn "urnet-tools sha256 mismatch, falling back to shell wrapper"
                curl -fsSL "$github_raw/scripts/Provider_Install_Mac.sh" -o "$install_path/bin/urnet-tools" 2>/dev/null || true
                chmod 755 "$install_path/bin/urnet-tools" 2>/dev/null || true
            fi
        else
            pr_warn "urnet-tools download failed, falling back to shell wrapper"
            curl -fsSL "$github_raw/scripts/Provider_Install_Mac.sh" -o "$install_path/bin/urnet-tools" 2>/dev/null || true
            chmod 755 "$install_path/bin/urnet-tools" 2>/dev/null || true
        fi
    else
        # Release predates the Go tool asset — legacy wrapper.
        curl -fsSL "$github_raw/scripts/Provider_Install_Mac.sh" -o "$install_path/bin/urnet-tools" 2>/dev/null || true
        chmod 755 "$install_path/bin/urnet-tools" 2>/dev/null || true
    fi

    # Create launchd plist
    mkdir -p "$(dirname "$plist_path")"
    mkdir -p "$log_dir"
    if ! write_plist; then
        pr_err "Could not write %s" "$plist_path"
        exit 1
    fi

    # Start the new version. The backup goes back if it does not start, or if it
    # exits at once where the previous version ran. A first install may exit
    # until the login is done, so it is not checked.
    service_touched=1
    start_failed=0
    { ! service_running || unload_service; } && load_service || start_failed=1
    if [ "$start_failed" -eq 0 ] && [ "$was_alive" -eq 1 ]; then
        sleep 5
        provider_alive || start_failed=1
    fi
    if [ "$start_failed" -eq 1 ]; then
        if [ "$was_alive" -eq 1 ]; then
            pr_err "The new version did not start; the update is not applied"
        else
            # nothing ran before, so there is nothing to go back to
            [ -z "$provider_backup" ] || rm -f "$provider_backup"
            provider_backup=""
            pr_err "The provider %s is on disk, but its service is not running" "$tag"
            echo "$tag" > "$install_path/version"
        fi
        exit 1
    fi
    [ -z "$provider_backup" ] || rm -f "$provider_backup"
    provider_backup=""

    # Add to PATH if not already present
    if ! echo "$PATH" | tr ':' '\n' | grep -qxF "$install_path/bin"; then
        shell_rc=""
        case "$SHELL" in
            */zsh)  shell_rc="$HOME/.zshrc" ;;
            */bash) shell_rc="$HOME/.bash_profile" ;;
        esac
        if [ -n "$shell_rc" ]; then
            echo "export PATH=\"$install_path/bin:\$PATH\"" >> "$shell_rc"
            pr_info "Added %s to PATH in %s" "$install_path/bin" "$shell_rc"
        fi
    fi

    # Written last: until here the previous version is the one that ran.
    echo "$tag" > "$install_path/version" || pr_warn "Could not write %s" "$install_path/version"

    # Clean up
    rm -rf "$tmpdir"

    pr_info "URnetwork provider %s installed" "$tag"
    pr_info "  Binary:  %s" "$provider_bin"
    pr_info "  Config:  %s" "$plist_path"
    pr_info "  Data:    %s" "$state_dir"
    pr_info ""
    pr_info "Commands:  urnet-tools start|stop|restart|status|hot-restart|session|proxy"
    pr_info "Restart your terminal or run 'hash -r' for urnet-tools to be found"
}

# --- runtime commands ---

do_start() {
    if service_running; then
        pr_info "Provider is already running"
        return
    fi
    load_service || exit 1
    pr_info "Provider started"
}

do_stop() {
    unload_service || exit 1
    pr_info "Provider stopped"
}

do_restart() {
    if [ "$FORCE" != "1" ]; then
        printf "Restart the provider? [y/N]: "
        read -r yn < /dev/tty
        case "$yn" in
            [Yy]*) ;;
            *) pr_info "Aborted."; exit 0 ;;
        esac
    fi
    restart_service || exit 1
    pr_info "Provider restarted"
}

do_status() {
    if service_running; then
        pr_info "Provider is running"
    else
        pr_info "Provider is stopped"
    fi
}

do_version() {
    if [ -f "$install_path/version" ]; then
        cat "$install_path/version"
    else
        pr_info "Not installed"
    fi
}

do_update() {
    version="${1:-latest}"
    do_install "$version"
}

# --- hot-restart ---

do_hot_restart() {
    case "$1" in
        on)
            pr_info "Enabling hot-restart (client JWT reuse across restarts)"
            plist_rm_env "URNETWORK_HOT_RESTART"
            if [ "$FORCE" != "1" ]; then
                printf "Restart provider to apply? [y/N]: "
                read -r yn < /dev/tty
                case "$yn" in
                    [Yy]*) restart_service || exit 1; pr_info "Provider restarted with hot-restart enabled" ;;
                    *) pr_info "Change applied. Run 'urnet-tools restart' when ready." ;;
                esac
            else
                restart_service || exit 1
                pr_info "Provider restarted with hot-restart enabled"
            fi
            ;;
        off)
            pr_info "Disabling hot-restart"
            plist_set_env "URNETWORK_HOT_RESTART" "0"
            if [ "$FORCE" != "1" ]; then
                printf "Restart provider to apply? [y/N]: "
                read -r yn < /dev/tty
                case "$yn" in
                    [Yy]*) restart_service || exit 1; pr_info "Provider restarted with hot-restart disabled" ;;
                    *) pr_info "Change applied. Run 'urnet-tools restart' when ready." ;;
                esac
            else
                restart_service || exit 1
                pr_info "Provider restarted with hot-restart disabled"
            fi
            ;;
        "")
            if /usr/libexec/PlistBuddy -c "Print :EnvironmentVariables:URNETWORK_HOT_RESTART" "$plist_path" 2>/dev/null | grep -q "0"; then
                pr_info "Hot-restart is off"
            else
                pr_info "Hot-restart is enabled"
            fi
            ;;
        *)
            pr_err "Usage: urnet-tools hot-restart <on|off>"
            exit 1
            ;;
    esac
}

# --- session save/load ---

do_session() {
    action="$1"
    file="$2"
    staging_dir="$state_dir/.session-staging"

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

            # Scan remaining args for --force/-f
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
                        pr_info "Restarting provider..."
                        restart_service || exit 1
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

# --- proxy ---

do_proxy() {
    if [ ! -x "$provider_bin" ]; then
        pr_err "Provider binary not found. Is it installed?"
        exit 1
    fi

    cmd="${1:-}"
    if [ $# -gt 0 ]; then shift; fi

    case "$cmd" in
        refresh)    "$provider_bin" proxy refresh "$@";;
        remove-dead) "$provider_bin" proxy remove-dead "$@";;
        summary)    "$provider_bin" proxy summary;;
        *)
            pr_err "Usage: urnet-tools proxy <refresh|remove-dead|summary>"
            exit 1
            ;;
    esac
}

# --- arg parsing ---

FORCE=0
while [ $# -gt 0 ]; do
    case "$1" in
        -h|--help)    show_help; exit 0 ;;
        -v|--version) do_version; exit 0 ;;
        -f|--force)   FORCE=1; shift ;;
        *)            break ;;
    esac
done

operation="${1:-}"
[ -n "$operation" ] && shift

case "$operation" in
    install)       do_install "$@" ;;
    update)        do_update "$@" ;;
    start)         do_start ;;
    stop)          do_stop ;;
    restart)       do_restart ;;
    status)        do_status ;;
    version)       do_version ;;
    hot-restart)   do_hot_restart "$@" ;;
    self-heal)
        file="$HOME/.urnetwork/proxy_self_heal"
        case "${1:-}" in
            on) mkdir -p "$HOME/.urnetwork"; printf '%s\n' "on" > "$file"; pr_info "Self-heal enabled" ;;
            off) mkdir -p "$HOME/.urnetwork"; printf '%s\n' "off" > "$file"; pr_info "Self-heal disabled" ;;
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
            *) pr_err "Usage: urnet-tools self-heal [on|off|status]"; exit 1 ;;
        esac
        ;;
    session)       do_session "$@" ;;
    proxy)         do_proxy "$@" ;;
    auth)          "$provider_bin" auth "$@" ;;
    logs)          "$provider_bin" logs "$@" ;;
    "")
        show_help
        exit 0
        ;;
    *)
        pr_err "Unknown command: %s" "$operation"
        echo "Run '$me --help' for usage."
        exit 1
        ;;
esac