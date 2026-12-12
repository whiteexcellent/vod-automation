#!/usr/bin/env bash
# Install a reviewed, extracted Linux bundle, without enabling or starting it.
set -euo pipefail
source "${BASH_SOURCE[0]%/*}/preflight.sh"
parse_args install "$@"
run_preflight
if [[ "$mode" == --dry-run ]]; then
    if ((installed)); then note 'PLAN: identical owned installation; no-op.'
    else note 'PLAN: create dedicated account/private dirs, stage and verify files, publish disabled unit; roll back owned publications if validation fails.'
    fi
    note 'PASS dry-run; no files, accounts or services changed.'
    exit 0
fi

[[ "$mode" == --apply && $EUID -eq 0 && "$root" == / ]] || fail 'Native apply gate denied.'
confirm_phrase "$install_confirm" INSTALL-REVIEWED-BUNDLE
if ((backup_needed)); then
    confirm_phrase "$backup_confirm" VERIFIED-BACKUP-AND-RESTORE-REVIEW
    backup_confirm=1
fi
acquire_setup_lock
# Revalidate after the operator confirmation and cooperative setup lock.
run_preflight
if ((backup_needed)); then
    # If state appeared after confirmation, require explicit confirmation now.
    confirm_phrase "$backup_confirm" VERIFIED-BACKUP-AND-RESTORE-REVIEW
fi
acquire_existing_data_lock
if ((installed)); then
    note 'Identical owned installation; no changes made. Service remains disabled.'
    exit 0
fi

stage= unit_stage= app_id= unit_id=
committed=0
rollback_install() {
    local rc=$?
    trap - EXIT HUP INT TERM
    ((committed == 0)) || exit "$rc"
    set +e
    local uncertain=0 unit_moved=0
    # Reverse only our own no-replace publications. Preserve every staged
    # byte and any account/config/state that was created. Never erase data.
    if [[ -n "$unit_id" && -n "$unit_stage" ]] && exists "$service"; then
        if [[ ! -L "$service" && $(identity "$service") == "$unit_id" ]] &&
            ! exists "$unit_stage/$UNIT"; then
            mv -T --no-clobber -- "$service" "$unit_stage/$UNIT"
            if ! exists "$service" && exists "$unit_stage/$UNIT"; then unit_moved=1
            else uncertain=1; fi
        else uncertain=1; fi
    fi
    if [[ -n "$app_id" && -n "$stage" ]] && exists "$app"; then
        if [[ ! -L "$app" && $(identity "$app") == "$app_id" ]] && ! exists "$stage" && ! exists "$service"; then
            mv -T --no-clobber -- "$app" "$stage"
            if exists "$app" || ! exists "$stage"; then uncertain=1; fi
        else uncertain=1; fi
    fi
    if ((unit_moved)); then systemctl --system daemon-reload >/dev/null 2>&1 || uncertain=1; fi
    if ((uncertain)); then note 'ERROR: rollback incomplete; preserve all evidence and obtain local administrator review.'
    else note 'ERROR: install stopped; owned publications rolled back where applicable. Staged evidence retained.'
    fi
    note 'Account, configuration, data and media retained; no service activation attempted.'
    ((rc != 0)) || rc=1
    exit "$rc"
}
trap rollback_install EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

if [[ -z "$service_gid" ]]; then groupadd --system "$ACCOUNT"; fi
if [[ -z "$service_uid" ]]; then
    useradd --system --gid "$ACCOUNT" --home-dir /var/lib/vod-automation \
        --shell /usr/sbin/nologin --no-create-home --no-user-group "$ACCOUNT"
fi
account_state
[[ -n "$service_uid" && -n "$service_gid" ]] || fail 'Account creation not verified.'

if ! exists "$config"; then mkdir -m 0700 -- "$config"; fi
private_dir "$config" 0 0
if ! exists "$data"; then
    mkdir -m 0700 -- "$data"
    chown --no-dereference "$service_uid:$service_gid" -- "$data"
fi
private_dir "$data" "$service_uid" "$service_gid"

# Stage on the same filesystem as the respective final destination.
# Staging directories are unique, private until verified, and never reused.
stage=$(mktemp -d "$opt_parent/.vod-automation-stage.XXXXXXXX")
unit_stage=$(mktemp -d "$unit_parent/.vod-automation-unit.XXXXXXXX")
install -d -o 0 -g 0 -m 0755 -- "$stage/web" "$stage/web/dist" "$stage/web/dist/assets"
for name in "${bundle_paths[@]}"; do
    case "$name" in vod-core|vod-maintenance) perm=0755 ;; *) perm=0644 ;; esac
    install -o 0 -g 0 -m "$perm" -- "$bundle/$name" "$stage/$name"
done
validate_bundle "$stage" 0
( set -o noclobber; marker_text > "$stage/.vod-install-owner" )
chmod 0644 -- "$stage/.vod-install-owner"
chmod 0755 -- "$stage"
validate_bundle "$stage" 1
install -o 0 -g 0 -m 0644 -- "$stage/$UNIT" "$unit_stage/$UNIT"
unit_contract "$unit_stage/$UNIT"
app_id=$(identity "$stage")
unit_id=$(identity "$unit_stage/$UNIT")

# Do not replace unknown or pre-existing application files. systemd-analyze
# needs the real fixed ExecStart file, so validate after publishing the
# application directory, but before making the unit visible to systemd.
unit_conflicts
native_unit_state absent
move_new "$stage" "$app"
[[ $(identity "$app") == "$app_id" ]] || fail 'Published application identity differs.'
systemd-analyze --system verify "$unit_stage/$UNIT" || fail 'Native unit validation failed.'
move_new "$unit_stage/$UNIT" "$service"
[[ $(identity "$service") == "$unit_id" ]] || fail 'Published service identity differs.'
systemctl --system daemon-reload || fail 'systemd reload failed.'
native_unit_state present
validate_bundle "$app" 1
cmp -s -- "$service" "$app/$UNIT" || fail 'Installed service readback differs.'
committed=1
rmdir -- "$unit_stage" || fail 'Installed unit is disabled; staging cleanup failed. Preserve evidence for review.'
note 'Installed and verified inactive/disabled unit. Activation, credentials, backup restore and native acceptance require separate review.'
