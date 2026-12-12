#!/usr/bin/env bash
# Shared offline validation. No download, secret provisioning or activation.
set -euo pipefail
export LC_ALL=C
umask 077
shopt -s nullglob dotglob
ACCOUNT=vod-automation
UNIT=vod-automation.service
MAX_BUNDLE=$((2 * 1024 * 1024 * 1024))
RESERVE_KIB=65536

fail() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
note() { printf '%s\n' "$*"; }
exists() { [[ -e "$1" || -L "$1" ]]; }
is_sha() { [[ "$1" =~ ^[a-f0-9]{64}$ ]]; }
((BASH_VERSINFO[0] >= 5)) || fail 'Bash 5 or newer required.'
usage() {
    cat <<'EOF'
Offline Linux setup / Cevrimdisi Linux kurulumu
  preflight.sh --dry-run --root ROOT --bundle BUNDLE --sums-sha256 HASH [--require-media]
  preflight.sh --check-host --bundle BUNDLE --sums-sha256 HASH [--require-media]
  install.sh --dry-run --root ROOT --bundle BUNDLE --sums-sha256 HASH [--require-media]
  install.sh --apply --bundle BUNDLE --sums-sha256 HASH [--confirm-install] [--backup-reviewed]
  uninstall.sh --dry-run --root ROOT --sums-sha256 HASH
  uninstall.sh --apply --sums-sha256 HASH [--confirm-retain-data] [--backup-reviewed]
ROOT and BUNDLE must be absolute, canonical, separate directories.
HASH is the independently reviewed SHA-256 of the bundle SHA256SUMS.txt.
Dry-run reads a fixture only; it never invokes systemd, accounts or binaries.
Apply requires root, explicit confirmation and a stopped, disabled service.
EOF
}

parse_args() {
    action=$1; shift
    mode= root= bundle= sums_pin=
    require_media=0 install_confirm=0 retain_confirm=0 backup_confirm=0
    local -A seen=()
    local arg
    while (($#)); do
        arg=$1; shift
        case "$arg" in
            --help) usage; exit 0 ;;
            --dry-run|--check-host|--apply)
                [[ -z "$mode" ]] || fail 'Choose exactly one mode.'
                mode=$arg ;;
            --root|--bundle|--sums-sha256)
                [[ ! ${seen[$arg]+yes} && $# -gt 0 && "$1" != --* ]] || fail 'Missing or duplicate argument.'
                seen[$arg]=1
                case "$arg" in --root) root=$1 ;; --bundle) bundle=$1 ;; --sums-sha256) sums_pin=$1 ;; esac
                shift ;;
            --require-media|--confirm-install|--confirm-retain-data|--backup-reviewed)
                [[ ! ${seen[$arg]+yes} ]] || fail 'Duplicate option.'
                seen[$arg]=1
                case "$arg" in
                    --require-media) require_media=1 ;;
                    --confirm-install) install_confirm=1 ;;
                    --confirm-retain-data) retain_confirm=1 ;;
                    --backup-reviewed) backup_confirm=1 ;;
                esac ;;
            *) fail 'Unknown option.' ;;
        esac
    done
    is_sha "$sums_pin" || fail 'An independently reviewed lowercase SHA-256 pin is required.'
    case "$mode:$action" in
        --dry-run:*) [[ -n "$root" ]] || fail 'Dry-run requires an explicit fixture root.' ;;
        --check-host:preflight|--apply:install|--apply:uninstall)
            [[ -z "$root" ]] || fail 'Alternate roots are dry-run only.'
            [[ $EUID -eq 0 ]] || fail 'Native host operation requires root.'
            root=/
            export PATH=/usr/sbin:/usr/bin:/sbin:/bin
            unset SYSTEMD_BUS_ADDRESS DBUS_SYSTEM_BUS_ADDRESS SYSTEMD_UNIT_PATH SYSTEMD_OFFLINE
            export SYSTEMD_PAGER=cat SYSTEMD_COLORS=0 ;;
        *) fail 'Explicit --dry-run, --check-host or --apply is required.' ;;
    esac
    if [[ "$action" == uninstall ]]; then
        [[ -z "$bundle" && $require_media -eq 0 && $install_confirm -eq 0 ]] || fail 'Invalid uninstall option.'
    else
        [[ -n "$bundle" && $retain_confirm -eq 0 ]] || fail 'An explicit bundle is required.'
    fi
    if [[ "$mode" != --apply ]]; then
        [[ $install_confirm -eq 0 && $retain_confirm -eq 0 && $backup_confirm -eq 0 ]] || fail 'Confirmation flags are apply-only.'
    fi
}

# Reject aliases at every component. Native root-controlled ancestors are
# mandatory; shell checks assume a quiescent trusted local host.
canonical_dir() {
    local path=$1 current=/ part
    local -a parts
    [[ "$path" == /* && "$path" != *$'\n'* && "$path" != *$'\r'* &&
        "$path" != *\\* && "$path" != *//* && "$path" != */./* &&
        "$path" != */../* && "$path" != */. && "$path" != */.. ]] || return 1
    [[ "$path" == / || "$path" != */ ]] || return 1
    [[ -d "$path" && ! -L "$path" && $(realpath -e -- "$path") == "$path" ]] || return 1
    [[ "$path" == / ]] && return 0
    IFS=/ read -r -a parts <<< "${path#/}"
    for part in "${parts[@]}"; do
        [[ -n "$part" && "$part" != . && "$part" != .. && "${part,,}" != .legacy-local ]] || return 1
        current="${current%/}/$part"
        [[ -d "$current" && ! -L "$current" ]] || return 1
    done
}
under() { printf '%s/%s' "${root%/}" "$1"; }
confined_regular() {
    local file=$1
    [[ "$file" == "${root%/}/"* && -f "$file" && ! -L "$file" ]] || return 1
    canonical_dir "${file%/*}" || return 1
    [[ $(stat -c '%h' -- "$file") == 1 ]]
}
regular_file() {
    local file=$1
    [[ -f "$file" && ! -L "$file" ]] || fail 'Missing, linked or non-regular file.'
    canonical_dir "${file%/*}" || fail 'Unsafe file ancestor.'
    [[ $(stat -c '%h' -- "$file") == 1 ]] || fail 'Hard-linked file refused.'
}
root_owned() {
    [[ "$mode" == --dry-run ]] && return 0
    local owner perm
    read -r owner perm <<< "$(stat -c '%u %a' -- "$1")"
    [[ "$owner" == 0 && "$perm" =~ ^[0-7]{3,4}$ ]] || fail 'Root-owned path required.'
    (( (8#$perm & 022) == 0 )) || fail 'Untrusted writable path refused.'
}
installed_mode() {
    [[ "$mode" == --dry-run ]] && return 0
    [[ $(stat -c '%u:%g:%a' -- "$1") == "0:0:$2" ]] || fail 'Installed file or directory permissions differ from the reviewed layout.'
}
trusted_chain() {
    canonical_dir "$1" || fail 'Noncanonical or linked directory.'
    local path=$1
    while :; do
        root_owned "$path"
        [[ "$path" != / ]] || break
        path=${path%/*}
        [[ -n "$path" ]] || path=/
    done
}
private_dir() {
    local path=$1 uid=$2 gid=$3
    canonical_dir "$path" || fail 'Private directory is not a plain canonical directory.'
    if [[ "$mode" != --dry-run ]]; then
        [[ $(stat -c '%u:%g:%a' -- "$path") == "$uid:$gid:700" ]] ||
            fail 'Existing private directory owner or mode differs; no automatic chmod/chown.'
    fi
}
sha_file() {
    local out
    out=$(sha256sum -- "$1") || fail 'Cannot hash required file.'
    printf '%s' "${out%% *}"
}

set_paths() {
    canonical_dir "$root" || fail 'Root must be an existing canonical directory.'
    if [[ "$mode" == --dry-run ]]; then
        [[ "$root" != / ]] || fail 'Dry-run root cannot be the real root.'
        note 'DRY-RUN fixture only: native ownership, permissions, systemd and ELF are not tested.'
    fi
    opt_parent=$(under opt)
    unit_parent=$(under etc/systemd/system)
    data_parent=$(under var/lib)
    config_parent=$(under etc)
    app="$opt_parent/$ACCOUNT"
    service="$unit_parent/$UNIT"
    data="$data_parent/$ACCOUNT"
    config="$config_parent/$ACCOUNT"
    local path
    for path in "$opt_parent" "$unit_parent" "$data_parent" "$config_parent"; do trusted_chain "$path"; done
    for path in "$opt_parent"/.vod-automation-stage.* "$opt_parent"/.vod-automation-remove.* \
        "$unit_parent"/.vod-automation-unit.* "$unit_parent"/.vod-automation-remove.*; do
        exists "$path" && fail 'Incomplete setup/removal evidence exists; preserve it for review.'
    done
    return 0
}

require_tools() {
    local name
    for name in realpath stat sha256sum cmp od cat; do
        command -v "$name" >/dev/null 2>&1 || fail "Missing helper dependency: $name"
    done
    if [[ "$mode" == --dry-run ]]; then
        # Native dependency markers are inert fixture files. Never execute them.
        for name in usr/bin/systemctl usr/bin/systemd-analyze usr/bin/getent usr/bin/flock \
            usr/sbin/useradd usr/sbin/groupadd usr/sbin/nologin usr/bin/passwd; do
            confined_regular "$(under "$name")" || fail "Missing fixture dependency: $name"
        done
        if ! confined_regular "$(under usr/bin/ffmpeg)" || ! confined_regular "$(under usr/bin/ffprobe)"; then
            ((require_media == 0)) || fail 'FFmpeg and FFprobe are required but missing from fixture.'
            note 'NOTICE: fixture media tools missing; media readiness not established.'
        fi
    else
        for name in uname systemctl systemd-analyze getent id passwd useradd groupadd flock install \
            mkdir mktemp mv rm rmdir chmod chown df tail awk tr; do
            command -v "$name" >/dev/null 2>&1 || fail "Missing native dependency: $name"
        done
        [[ $(uname -s) == Linux && $(uname -m) == x86_64 ]] || fail 'Native Linux amd64 is required.'
        [[ -d /run/systemd/system && ! -L /run/systemd/system ]] || fail 'A running systemd host is required.'
        [[ -x /usr/sbin/nologin ]] || fail 'Missing non-login shell /usr/sbin/nologin.'
        if ! command -v ffmpeg >/dev/null 2>&1 || ! command -v ffprobe >/dev/null 2>&1; then
            ((require_media == 0)) || fail 'FFmpeg and FFprobe are required but missing.'
            note 'NOTICE: FFmpeg/FFprobe missing; media readiness not established.'
        fi
    fi
}

unit_contract() {
    # Exact reviewed shipped unit: any directive change or extra command
    # requires independent review, including a changed binding.
    cmp -s -- "$1" <(cat <<'EOF'
[Unit]
Description=VOD Automation Studio Core (loopback only)
After=network.target

[Service]
Type=simple
User=vod-automation
Group=vod-automation
StateDirectory=vod-automation vod-automation-admin-auth
StateDirectoryMode=0700
WorkingDirectory=/var/lib/vod-automation
ExecStart=/opt/vod-automation/vod-core --listen 127.0.0.1:18765 --mode server --data-dir /var/lib/vod-automation --web-dir /opt/vod-automation/web/dist --admin-auth-required --admin-auth-store /var/lib/vod-automation-admin-auth
Restart=on-failure
RestartSec=5s
KillSignal=SIGTERM
KillMode=mixed
TimeoutStopSec=45s
UMask=0077
NoNewPrivileges=yes
CapabilityBoundingSet=
AmbientCapabilities=
PrivateTmp=yes
ProtectSystem=strict
ProtectHome=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
LockPersonality=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
RestrictAddressFamilies=AF_UNIX AF_INET AF_INET6
SystemCallArchitectures=native

[Install]
WantedBy=multi-user.target
EOF
    ) || fail 'Shipped service differs from the reviewed loopback-only unit.'
}
marker_text() { printf 'vod-linux-setup-v1\nsums_sha256=%s\n' "$sums_pin"; }
plain_bundle_file() {
    local path=$1 size
    regular_file "$path"
    root_owned "$path"
    size=$(stat -c '%s' -- "$path")
    [[ "$size" =~ ^[0-9]+$ && $size -gt 0 && $size -le $MAX_BUNDLE ]] || fail 'Invalid bundle file size.'
    bundle_bytes=$((bundle_bytes + size))
    ((bundle_bytes <= MAX_BUNDLE)) || fail 'Bundle exceeds 2 GiB validation cap.'
}

validate_bundle() {
    local dir=$1 owned=$2 path name line digest count=0
    local -A expected=() listed=() folded=()
    local row_re='^([a-f0-9]{64})  (.+)$'
    local asset_re='^[A-Za-z0-9][A-Za-z0-9_.-]*-[A-Za-z0-9_-]{6,}\.(js|css|svg|png|jpg|jpeg|webp|ico|woff2?)$'
    trusted_chain "$dir"
    bundle_bytes=0
    bundle_paths=(vod-core vod-maintenance vod-automation.service README.md FFMPEG.txt THIRD-PARTY-NOTICES.txt SBOM.json MANIFEST.json web/dist/index.html)
    for path in "$dir/web" "$dir/web/dist" "$dir/web/dist/assets"; do trusted_chain "$path"; done
    for path in "$dir/web/dist/assets"/*; do
        name=${path##*/}
        [[ "$name" =~ $asset_re ]] || fail 'Unexpected web asset name.'
        [[ ! ${folded[${name,,}]+yes} ]] || fail 'Case-colliding web assets.'
        folded[${name,,}]=1
        bundle_paths+=("web/dist/assets/$name")
        ((++count <= 2048)) || fail 'Too many web assets.'
    done
    ((count > 0)) || fail 'Missing web assets.'
    for name in "${bundle_paths[@]}"; do expected[$name]=1; done
    for path in "$dir"/*; do
        name=${path##*/}
        if [[ "$name" == web || "$name" == SHA256SUMS.txt ]]; then continue; fi
        if [[ "$name" == .vod-install-owner && "$owned" == 1 ]]; then continue; fi
        [[ "$name" =~ ^[A-Za-z0-9_.-]+$ ]] || fail 'Unexpected bundle entry.'
        [[ ${expected[$name]+yes} ]] || fail 'Unexpected bundle entry.'
    done
    for path in "$dir/web"/*; do [[ "${path##*/}" == dist ]] || fail 'Unexpected web entry.'; done
    for path in "$dir/web/dist"/*; do
        [[ "${path##*/}" == assets || "${path##*/}" == index.html ]] || fail 'Unexpected dist entry.'
    done
    for name in "${bundle_paths[@]}"; do plain_bundle_file "$dir/$name"; done
    plain_bundle_file "$dir/SHA256SUMS.txt"
    (($(stat -c '%s' -- "$dir/SHA256SUMS.txt") <= 2 * 1024 * 1024)) || fail 'Checksum list too large.'
    [[ $(sha_file "$dir/SHA256SUMS.txt") == "$sums_pin" ]] || fail 'Independent checksum-list pin mismatch.'
    while IFS= read -r line || [[ -n "$line" ]]; do
        [[ "$line" =~ $row_re ]] || fail 'Invalid checksum row.'
        digest=${BASH_REMATCH[1]}; name=${BASH_REMATCH[2]}
        [[ "$name" =~ ^[A-Za-z0-9_./-]+$ ]] || fail 'Unsafe checksum path.'
        [[ ${expected[$name]+yes} && ! ${listed[$name]+yes} ]] || fail 'Missing, extra or duplicate checksum path.'
        listed[$name]=1
        [[ $(sha_file "$dir/$name") == "$digest" ]] || fail 'Bundle payload hash mismatch.'
    done < "$dir/SHA256SUMS.txt"
    ((${#listed[@]} == ${#expected[@]})) || fail 'Incomplete checksum inventory.'
    unit_contract "$dir/$UNIT"
    if [[ "$owned" == 1 ]]; then
        regular_file "$dir/.vod-install-owner"
        root_owned "$dir/.vod-install-owner"
        cmp -s -- "$dir/.vod-install-owner" <(marker_text) || fail 'Unknown installed ownership marker.'
        for path in "$dir" "$dir/web" "$dir/web/dist" "$dir/web/dist/assets"; do installed_mode "$path" 755; done
        for name in "${bundle_paths[@]}" SHA256SUMS.txt .vod-install-owner; do
            case "$name" in vod-core|vod-maintenance) installed_mode "$dir/$name" 755 ;;
                *) installed_mode "$dir/$name" 644 ;; esac
        done
    fi
    if [[ "$mode" != --dry-run ]]; then
        for name in vod-core vod-maintenance; do
            local -a header
            read -r -a header <<< "$(od -An -v -tx1 -N20 -- "$dir/$name" | tr '\n' ' ')"
            [[ ${#header[@]} -eq 20 && "${header[*]:0:7}" == '7f 45 4c 46 02 01 01' &&
                ( "${header[16]}" == 02 || "${header[16]}" == 03 ) && "${header[17]}" == 00 &&
                "${header[18]}" == 3e && "${header[19]}" == 00 ]] || fail 'Native Linux amd64 ELF expected.'
        done
    fi
    bundle_paths+=(SHA256SUMS.txt)
}

lookup_account() {
    local db=$1 row rc
    if [[ "$mode" == --dry-run ]]; then
        local file
        file=$(under "etc/$db")
        confined_regular "$file" || fail 'Missing fixture account database.'
        local -a matches=()
        while IFS= read -r row || [[ -n "$row" ]]; do
            [[ "$row" == "$ACCOUNT:"* ]] && matches+=("$row")
        done < "$file"
        ((${#matches[@]} <= 1)) || fail 'Duplicate fixture account.'
        ((${#matches[@]} == 0)) || printf '%s' "${matches[0]}"
    else
        if row=$(getent -s files "$db" "$ACCOUNT"); then
            [[ -n "$row" && "$row" != *$'\n'* ]] || fail 'Ambiguous account database result.'
            printf '%s' "$row"
        else
            rc=$?
            [[ "$rc" == 2 ]] || fail 'Account lookup failed.'
        fi
    fi
}
account_state() {
    local pw gr name unused home shell members status extra gid
    pw=$(lookup_account passwd) || fail 'Cannot inspect service account.'
    gr=$(lookup_account group) || fail 'Cannot inspect service group.'
    service_uid= service_gid=
    if [[ -n "$gr" ]]; then
        IFS=: read -r name unused service_gid members extra <<< "$gr"
        [[ "$name" == "$ACCOUNT" && "$service_gid" =~ ^[1-9][0-9]{0,2}$ &&
            ( -z "$members" || "$members" == "$ACCOUNT" ) && -z "$extra" ]] || fail 'Unsafe existing service group.'
    fi
    if [[ -n "$pw" ]]; then
        IFS=: read -r name unused service_uid gid unused home shell extra <<< "$pw"
        [[ "$name" == "$ACCOUNT" && "$service_uid" =~ ^[1-9][0-9]{0,2}$ &&
            -n "$service_gid" && "$gid" == "$service_gid" &&
            "$home" == /var/lib/vod-automation && "$shell" == /usr/sbin/nologin && -z "$extra" ]] ||
            fail 'Existing account is not the dedicated non-login system user.'
        if [[ "$mode" != --dry-run ]]; then
            [[ $(id -u "$ACCOUNT") == "$service_uid" && $(id -g "$ACCOUNT") == "$service_gid" &&
                $(id -G "$ACCOUNT") == "$service_gid" ]] || fail 'Service account NSS identity or groups differ.'
            status=$(passwd -S "$ACCOUNT") || fail 'Cannot verify locked service account.'
            read -r name status extra <<< "$status"
            [[ "$name" == "$ACCOUNT" && ( "$status" == L || "$status" == LK ) ]] || fail 'Service account must have a locked password.'
        fi
    fi
    check_account_aliases
}
check_account_aliases() {
    [[ -n "$service_uid" || -n "$service_gid" ]] || return 0
    local pw gr name ignored uid gid members account_rows=0 group_rows=0
    pw=$(under etc/passwd)
    gr=$(under etc/group)
    regular_file "$pw"
    regular_file "$gr"
    root_owned "$pw"
    root_owned "$gr"
    while IFS=: read -r name ignored uid gid ignored ignored ignored || [[ -n "$name" ]]; do
        if [[ "$name" == "$ACCOUNT" ]]; then
            ((++account_rows))
            [[ "$uid" == "$service_uid" && "$gid" == "$service_gid" ]] || fail 'Local account identity differs.'
            continue
        fi
        [[ -z "$service_uid" || "$uid" != "$service_uid" ]] || fail 'Service UID is shared by another local account.'
        [[ -z "$service_gid" || "$gid" != "$service_gid" ]] || fail 'Service primary GID is shared by another local account.'
    done < "$pw"
    while IFS=: read -r name ignored gid members || [[ -n "$name" ]]; do
        if [[ "$name" == "$ACCOUNT" ]]; then
            ((++group_rows))
            [[ "$gid" == "$service_gid" ]] || fail 'Local group identity differs.'
            continue
        fi
        [[ -z "$service_gid" || "$gid" != "$service_gid" ]] || fail 'Service GID has another local group alias.'
        [[ ",$members," != *",$ACCOUNT,"* ]] || fail 'Service account has another local supplementary group.'
    done < "$gr"
    if [[ -n "$service_uid" ]]; then
        ((account_rows == 1)) || fail 'Missing or duplicate local service account.'
    else
        ((account_rows == 0)) || fail 'Unexpected local service account.'
    fi
    if [[ -n "$service_gid" ]]; then
        ((group_rows == 1)) || fail 'Missing or duplicate local service group.'
    else
        ((group_rows == 0)) || fail 'Unexpected local service group.'
    fi
}
inspect_state_dirs() {
    data_present=0 config_present=0 backup_needed=0
    if exists "$config"; then
        config_present=1
        private_dir "$config" 0 0
    fi
    if exists "$data"; then
        data_present=1
        [[ -n "$service_uid" && -n "$service_gid" ]] || fail 'Existing data has no verified dedicated account; preserve it.'
        private_dir "$data" "$service_uid" "$service_gid"
        local -a entries=("$data"/*)
        if exists "$data/core.lock"; then
            regular_file "$data/core.lock"
            [[ $(stat -c '%s' -- "$data/core.lock") == 0 ]] || fail 'Unexpected Core lock contents.'
            if [[ "$mode" != --dry-run ]]; then
                [[ $(stat -c '%u:%g:%a' -- "$data/core.lock") == "$service_uid:$service_gid:600" ]] || fail 'Unsafe Core lock ownership/mode.'
            fi
        elif ((${#entries[@]} > 0)); then
            fail 'Nonempty existing data lacks the expected Core lock; offline recovery review required.'
        fi
    fi
    if ((data_present || config_present)); then
        backup_needed=1
        note 'NOTICE: existing state retained unchanged; verified independent backup and restore review required before apply.'
    fi
}
unit_conflicts() {
    local prefix path entry
    for prefix in etc/systemd/system run/systemd/system usr/lib/systemd/system usr/local/lib/systemd/system lib/systemd/system; do
        path=$(under "$prefix")
        if [[ "$prefix" != etc/systemd/system ]] && exists "$path/$UNIT"; then fail 'Conflicting alternate unit.'; fi
        if exists "$path/$UNIT.d"; then fail 'Unit drop-in requires independent review.'; fi
        for entry in "$path"/*.wants "$path"/*.requires; do
            exists "$entry/$UNIT" && fail 'Service must be disabled before setup/removal.'
        done
    done
    return 0
}
native_unit_state() {
    local expected=$1 output line key value
    [[ "$mode" != --dry-run ]] || return 0
    local -A properties=()
    output=$(systemctl --system show --no-pager --property=LoadState --property=ActiveState \
        --property=UnitFileState --property=FragmentPath --property=DropInPaths --property=NeedDaemonReload "$UNIT") ||
        fail 'Cannot establish systemd unit state.'
    while IFS= read -r line; do
        key=${line%%=*}; value=${line#*=}
        [[ "$key" =~ ^(LoadState|ActiveState|UnitFileState|FragmentPath|DropInPaths|NeedDaemonReload)$ &&
            ! ${properties[$key]+yes} ]] || fail 'Unexpected systemd state response.'
        properties[$key]=$value
    done <<< "$output"
    [[ ${properties[ActiveState]-} == inactive && -z ${properties[DropInPaths]-} &&
        ${properties[NeedDaemonReload]-} == no ]] || fail 'Unit must be inactive and its manager state current.'
    if [[ "$expected" == absent ]]; then
        [[ ${properties[LoadState]-} == not-found && -z ${properties[FragmentPath]-} &&
            -z ${properties[UnitFileState]-} ]] || fail 'Unexpected existing systemd unit.'
    else
        [[ ${properties[LoadState]-} == loaded && ${properties[UnitFileState]-} == disabled &&
            ${properties[FragmentPath]-} == /etc/systemd/system/vod-automation.service ]] ||
            fail 'Unit must be the exact installed disabled service.'
    fi
}
inspect_installation() {
    installed=0
    unit_conflicts
    if exists "$app" || exists "$service"; then
        [[ -d "$app" && ! -L "$app" ]] && exists "$service" || fail 'Partial install; preserve files for recovery review.'
        validate_bundle "$app" 1
        regular_file "$service"
        root_owned "$service"
        installed_mode "$service" 644
        cmp -s -- "$service" "$app/$UNIT" || fail 'Installed unit differs from owned bundle.'
        installed=1
        [[ -n "$service_uid" && $data_present == 1 && -d "$config" ]] || fail 'Partial installation account or state layout.'
        native_unit_state present
    else
        native_unit_state absent
    fi
}
check_target_filesystems() {
    [[ "$mode" != --dry-run ]] || return 0
    local path
    local -a targets=("$opt_parent" "$data_parent" "$unit_parent" "$config_parent")
    if ((data_present)); then targets+=("$data"); fi
    if ((config_present)); then targets+=("$config"); fi
    if ((installed)); then targets+=("$app"); fi
    for path in "${targets[@]}"; do
        case "$(stat -f -c '%T' -- "$path")" in
            ext2/ext3|xfs|btrfs|f2fs|zfs) ;;
            *) fail 'Unreviewed or nonlocal target filesystem.' ;;
        esac
    done
}
check_space() {
    [[ "$mode" != --dry-run ]] || return 0
    local path avail required
    local -a targets=("$opt_parent" "$data_parent" "$unit_parent")
    if ((data_present)); then targets+=("$data"); fi
    for path in "${targets[@]}"; do
        avail=$(df -Pk -- "$path" | tail -n 1 | awk '{print $4}')
        [[ "$avail" =~ ^[0-9]+$ ]] || fail 'Cannot establish free space.'
        required=$RESERVE_KIB
        if [[ "$path" == "$opt_parent" && "$installed" == 0 ]]; then required=$((required + (bundle_bytes + 1023) / 1024)); fi
        ((avail >= required)) || fail 'Insufficient setup free-space reserve.'
    done
}
run_preflight() {
    command -v realpath >/dev/null 2>&1 || fail 'Missing helper dependency: realpath'
    command -v stat >/dev/null 2>&1 || fail 'Missing helper dependency: stat'
    set_paths
    require_tools
    account_state
    inspect_state_dirs
    inspect_installation
    check_target_filesystems
    if [[ "$action" != uninstall ]]; then
        canonical_dir "$bundle" || fail 'Bundle must be a canonical existing directory.'
        if [[ "$root" != / && "$bundle/" == "$root/"* ]]; then fail 'Bundle overlaps fixture root.'; fi
        local path
        for path in "$app" "$data" "$config" "$unit_parent"; do
            [[ "$path/" != "$bundle/"* && "$bundle/" != "$path/"* ]] || fail 'Bundle overlaps a protected setup path.'
        done
        validate_bundle "$bundle" 0
        check_space
    fi
    note "PLAN: $action; installed=$installed; existing-data=$data_present; existing-config=$config_present."
    note 'PLAN: fixed loopback-only unit; no automatic start, enable, public bind or credential generation.'
    note 'PLAN: retain data, media, configuration and service account on removal or failed setup.'
}
confirm_phrase() {
    local flag=$1 phrase=$2 reply
    [[ "$mode" == --apply ]] || fail 'Confirmation requested outside apply.'
    ((flag == 1)) && return 0
    [[ -t 0 && -t 1 ]] || fail "Explicit confirmation required: $phrase"
    printf 'Type %s to continue: ' "$phrase"
    IFS= read -r reply || fail 'Confirmation cancelled.'
    [[ "$reply" == "$phrase" ]] || fail 'Confirmation cancelled.'
}
acquire_setup_lock() {
    [[ "$mode" == --apply ]] || fail 'Setup lock is apply-only.'
    # Cooperative lock on an existing root-owned directory.
    exec {setup_fd}<"$unit_parent"
    flock -n "$setup_fd" || fail 'Another setup operation is active.'
}
acquire_existing_data_lock() {
    if exists "$data/core.lock"; then
        regular_file "$data/core.lock"
        exec {data_fd}<"$data/core.lock"
        [[ $(stat -Lc '%d:%i' -- "/proc/$$/fd/$data_fd") == "$(stat -c '%d:%i' -- "$data/core.lock")" ]] ||
            fail 'Core lock identity changed.'
        flock -n "$data_fd" || fail 'Core or maintenance still owns the data lock.'
        regular_file "$data/core.lock"
        [[ $(stat -Lc '%d:%i' -- "/proc/$$/fd/$data_fd") == "$(identity "$data/core.lock")" &&
            $(stat -c '%u:%g:%a:%s' -- "$data/core.lock") == "$service_uid:$service_gid:600:0" ]] ||
            fail 'Core lock changed after acquisition.'
    fi
}
identity() { stat -c '%d:%i' -- "$1"; }
move_new() {
    ! exists "$2" || fail 'Destination appeared; refusing overwrite.'
    [[ $(stat -c '%d' -- "$1") == "$(stat -c '%d' -- "${2%/*}")" ]] || fail 'Cross-filesystem publication refused.'
    mv -T --no-clobber -- "$1" "$2"
    ! exists "$1" && exists "$2" || fail 'No-replace move did not complete.'
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
    parse_args preflight "$@"
    run_preflight
    note 'PASS read-only preflight; activation and native acceptance remain HOLD.'
fi
