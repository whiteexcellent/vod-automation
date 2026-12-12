#!/usr/bin/env bash
# Remove only the exact owned application bundle and disabled systemd unit.
set -euo pipefail
source "${BASH_SOURCE[0]%/*}/preflight.sh"
parse_args uninstall "$@"
run_preflight
if [[ "$mode" == --dry-run ]]; then
    if ((installed)); then note 'PLAN: quarantine exact owned application/unit, reload systemd, then remove only verified application files.'
    else note 'PLAN: no installed application or unit; no-op.'
    fi
    note 'PASS dry-run; data, media, configuration and account preserved; no files changed.'
    exit 0
fi

[[ "$mode" == --apply && $EUID -eq 0 && "$root" == / ]] || fail 'Native apply gate denied.'
confirm_phrase "$retain_confirm" REMOVE-APP-RETAIN-ALL-DATA
if ((backup_needed)); then
    confirm_phrase "$backup_confirm" VERIFIED-BACKUP-AND-RESTORE-REVIEW
    backup_confirm=1
fi
acquire_setup_lock
run_preflight
if ((backup_needed)); then confirm_phrase "$backup_confirm" VERIFIED-BACKUP-AND-RESTORE-REVIEW; fi
acquire_existing_data_lock
if ((installed == 0)); then
    note 'No installed application or unit. Data, configuration and service account retained.'
    exit 0
fi

app_quarantine= unit_quarantine= app_id= unit_id=
committed=0
rollback_removal() {
    local rc=$?
    trap - EXIT HUP INT TERM
    ((committed == 0)) || exit "$rc"
    set +e
    local uncertain=0 unit_moved=0
    # Until the manager acknowledges removal, restore only exact moved
    # objects and only into absent original destinations.
    if [[ -n "$app_id" && -n "$app_quarantine" ]] && exists "$app_quarantine/app"; then
        if [[ ! -L "$app_quarantine/app" && $(identity "$app_quarantine/app") == "$app_id" ]] &&
            ! exists "$app"; then
            mv -T --no-clobber -- "$app_quarantine/app" "$app"
            if ! exists "$app" || exists "$app_quarantine/app"; then uncertain=1; fi
        else uncertain=1; fi
    fi
    if [[ -n "$unit_id" && -n "$unit_quarantine" ]] && exists "$unit_quarantine/$UNIT"; then
        if [[ ! -L "$unit_quarantine/$UNIT" && $(identity "$unit_quarantine/$UNIT") == "$unit_id" ]] &&
            ! exists "$service" && exists "$app"; then
            mv -T --no-clobber -- "$unit_quarantine/$UNIT" "$service"
            if exists "$service" && ! exists "$unit_quarantine/$UNIT"; then unit_moved=1
            else uncertain=1; fi
        else uncertain=1; fi
    fi
    if ((unit_moved)); then systemctl --system daemon-reload >/dev/null 2>&1 || uncertain=1; fi
    if ((uncertain)); then note 'ERROR: removal rollback incomplete; preserve all evidence for administrator review.'
    else note 'ERROR: removal stopped; owned objects restored where applicable. Quarantine retained for review.'
    fi
    note 'Data, media, configuration and service account retained.'
    ((rc != 0)) || rc=1
    exit "$rc"
}
trap rollback_removal EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

app_quarantine=$(mktemp -d "$opt_parent/.vod-automation-remove.XXXXXXXX")
unit_quarantine=$(mktemp -d "$unit_parent/.vod-automation-remove.XXXXXXXX")
app_id=$(identity "$app")
unit_id=$(identity "$service")
native_unit_state present
move_new "$service" "$unit_quarantine/$UNIT"
move_new "$app" "$app_quarantine/app"
[[ $(identity "$app_quarantine/app") == "$app_id" && $(identity "$unit_quarantine/$UNIT") == "$unit_id" ]] ||
    fail 'Quarantined object identity differs.'
systemctl --system daemon-reload || fail 'systemd reload failed.'
native_unit_state absent
validate_bundle "$app_quarantine/app" 1
regular_file "$unit_quarantine/$UNIT"
installed_mode "$unit_quarantine/$UNIT" 644
cmp -s -- "$unit_quarantine/$UNIT" "$app_quarantine/app/$UNIT" || fail 'Quarantined unit differs.'

# The application and unit have been removed from active paths. A cleanup
# failure after this point retains remaining quarantine; never restore a
# partially deleted bundle or delete arbitrary directory contents.
committed=1
for name in "${bundle_paths[@]}" .vod-install-owner; do
    rm -- "$app_quarantine/app/$name"
done
rm -- "$unit_quarantine/$UNIT"
rmdir -- "$app_quarantine/app/web/dist/assets" "$app_quarantine/app/web/dist" \
    "$app_quarantine/app/web" "$app_quarantine/app" "$app_quarantine" "$unit_quarantine"
note 'Application and unit removed. Data, media, configuration and service account retained. No recursive deletion or account removal.'
