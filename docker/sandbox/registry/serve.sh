#!/bin/sh
set -u

CONF=${1:-/etc/docker/registry/config.yml}
TICK=${REGISTRY_SERVE_TICK-1}

CLEANUP_HOURS=${REGISTRY_CLEANUP_HOURS-24}
KEEP=${REGISTRY_KEEP_BACKUPS-2}
FIRST_MINUTES=${REGISTRY_CLEANUP_FIRST_MINUTES-10}
CHECK_SECONDS=${REGISTRY_CLEANUP_CHECK_SECONDS-60}
QUIET_SECONDS=${REGISTRY_CLEANUP_UPLOAD_QUIET_SECONDS-60}
UPLOAD_POLL_SECONDS=${REGISTRY_CLEANUP_UPLOAD_POLL_SECONDS-10}
UPLOAD_WAIT_SECONDS=${REGISTRY_CLEANUP_UPLOAD_WAIT_SECONDS-1800}
TERM_WAIT_SECONDS=${REGISTRY_CLEANUP_TERM_WAIT_SECONDS-60}
START_WAIT_SECONDS=${REGISTRY_CLEANUP_START_WAIT_SECONDS-30}
GC_TIMEOUT_SECONDS=${REGISTRY_CLEANUP_GC_TIMEOUT_SECONDS-1800}
RETRY_SECONDS=${REGISTRY_CLEANUP_RETRY_SECONDS-3600}
ROOTDIR=${REGISTRY_STORAGE_FILESYSTEM_ROOTDIRECTORY-/var/lib/registry}
STATE_FILE=$ROOTDIR/.cleanup-last
REPOS_DIR=$ROOTDIR/docker/registry/v2/repositories
BLOBS_DIR=$ROOTDIR/docker/registry/v2/blobs/sha256
HEALTH_ADDR=${REGISTRY_HTTP_ADDR:-127.0.0.1:5000}
HEALTH_SCHEME=http
if [ -n "${REGISTRY_HTTP_TLS_CERTIFICATE:-}" ]; then
  HEALTH_SCHEME=https
fi
case "$HEALTH_ADDR" in
  :*) HEALTH_ADDR="127.0.0.1$HEALTH_ADDR" ;;
esac

SLEEP_PID=""
REG_PID=""
RO_PID=""
GC_PID=""
STOPPING=""
REG_EXIT=""
W=""
REMOVED_COUNT=0

log() {
  echo "serve.sh: $*"
}

die_setting() {
  echo "serve.sh: $1" >&2
  exit 2
}

is_uint() {
  case "$2" in
    '' | *[!0-9]*) return 1 ;;
    0?*) return 1 ;;
    ?????????*) return 1 ;;
  esac
  return 0
}

is_digits() {
  case "$1" in
    '' | *[!0-9]*) return 1 ;;
  esac
  return 0
}

require_uint() {
  is_uint "$@" || die_setting "$1"
}

require_uint_min1() {
  if ! is_uint "$1" "$2" || [ "$2" -lt 1 ]; then
    die_setting "$1"
  fi
}

require_uint "REGISTRY_CLEANUP_HOURS must be a whole number of hours, 0 to never clean (default 24)" "$CLEANUP_HOURS"
require_uint_min1 "REGISTRY_KEEP_BACKUPS must be 1 or more (default 2)" "$KEEP"
require_uint "REGISTRY_CLEANUP_FIRST_MINUTES must be a whole number of minutes (default 10)" "$FIRST_MINUTES"
require_uint_min1 "REGISTRY_CLEANUP_CHECK_SECONDS must be at least 1 (default 60)" "$CHECK_SECONDS"
require_uint "REGISTRY_CLEANUP_UPLOAD_QUIET_SECONDS must be a whole number of seconds (default 60)" "$QUIET_SECONDS"
require_uint_min1 "REGISTRY_CLEANUP_UPLOAD_POLL_SECONDS must be at least 1 (default 10)" "$UPLOAD_POLL_SECONDS"
require_uint "REGISTRY_CLEANUP_UPLOAD_WAIT_SECONDS must be a whole number of seconds (default 1800)" "$UPLOAD_WAIT_SECONDS"
require_uint_min1 "REGISTRY_CLEANUP_TERM_WAIT_SECONDS must be at least 1 (default 60)" "$TERM_WAIT_SECONDS"
require_uint_min1 "REGISTRY_CLEANUP_START_WAIT_SECONDS must be at least 1 (default 30)" "$START_WAIT_SECONDS"
require_uint_min1 "REGISTRY_CLEANUP_GC_TIMEOUT_SECONDS must be at least 1 (default 1800)" "$GC_TIMEOUT_SECONDS"
require_uint_min1 "REGISTRY_CLEANUP_RETRY_SECONDS must be at least 1 (default 3600)" "$RETRY_SECONDS"
require_uint_min1 "REGISTRY_SERVE_TICK must be at least 1 (default 1)" "$TICK"

unset REGISTRY_CLEANUP_HOURS REGISTRY_KEEP_BACKUPS REGISTRY_CLEANUP_FIRST_MINUTES REGISTRY_CLEANUP_CHECK_SECONDS REGISTRY_CLEANUP_UPLOAD_QUIET_SECONDS REGISTRY_CLEANUP_UPLOAD_POLL_SECONDS REGISTRY_CLEANUP_UPLOAD_WAIT_SECONDS REGISTRY_CLEANUP_TERM_WAIT_SECONDS REGISTRY_CLEANUP_START_WAIT_SECONDS REGISTRY_CLEANUP_GC_TIMEOUT_SECONDS REGISTRY_CLEANUP_RETRY_SECONDS REGISTRY_SERVE_TICK

STARTED=$(date +%s)
GRACE_END=$((STARTED + FIRST_MINUTES * 60))
LAST_CHECK=0
HOLD_UNTIL=0
TAG_OK='^20[0-9]{2}-[0-9]{2}-[0-9]{2}T[0-9]{2}-[0-9]{2}-[0-9]{2}-[0-9]{3}Z$'
UUID_OK='^backup-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'

proc_up() {
  [ -n "$1" ] || return 1
  case "$(cat "/proc/$1/stat" 2>/dev/null)" in
    *') Z '* | '') return 1 ;;
  esac
  return 0
}

sleep_s() {
  sleep "$1" &
  SLEEP_PID=$!
  wait "$SLEEP_PID" 2>/dev/null
  SLEEP_PID=""
}

on_term() {
  STOPPING=1
  if [ -n "$SLEEP_PID" ]; then
    kill "$SLEEP_PID" 2>/dev/null
  fi
}

trap 'on_term' TERM INT

start_registry() {
  registry serve "$CONF" &
  REG_PID=$!
}

still_up() {
  for p in "$REG_PID" "$RO_PID" "$GC_PID"; do
    if [ -n "$p" ] && proc_up "$p"; then
      return 0
    fi
  done
  return 1
}

stop_pid() {
  p=$1
  g=$2
  if [ -n "$p" ] && proc_up "$p"; then
    kill -TERM "$p" 2>/dev/null
    end=$(( $(date +%s) + g ))
    while proc_up "$p"; do
      if [ -n "$STOPPING" ]; then
        return 0
      fi
      if [ "$(date +%s)" -ge "$end" ]; then
        kill -KILL "$p" 2>/dev/null
        break
      fi
      sleep_s "$TICK"
    done
    wait "$p" 2>/dev/null
    return $?
  fi
  return 0
}

registry_answered() {
  if command -v wget >/dev/null 2>&1; then
    if [ "$HEALTH_SCHEME" = https ]; then
      wget -q --no-check-certificate -T 2 -O /dev/null "$HEALTH_SCHEME://$HEALTH_ADDR/v2/" 2>/dev/null
    else
      wget -q -T 2 -O /dev/null "$HEALTH_SCHEME://$HEALTH_ADDR/v2/" 2>/dev/null
    fi
    return $?
  fi
  if command -v curl >/dev/null 2>&1; then
    curl -s -f -m 2 -o /dev/null "$HEALTH_SCHEME://$HEALTH_ADDR/v2/" 2>/dev/null
    return $?
  fi
  return 1
}

shutdown() {
  for p in "$SLEEP_PID" "$RO_PID" "$GC_PID" "$REG_PID"; do
    if [ -n "$p" ]; then
      kill -TERM "$p" 2>/dev/null
    fi
  done
  n=0
  while [ "$n" -lt 3 ] && still_up; do
    sleep_s 1
    n=$((n + 1))
  done
  for p in "$RO_PID" "$GC_PID" "$REG_PID"; do
    if [ -n "$p" ] && proc_up "$p"; then
      kill -KILL "$p" 2>/dev/null
    fi
  done
  if [ -n "$SLEEP_PID" ]; then
    wait "$SLEEP_PID" 2>/dev/null
    SLEEP_PID=""
  fi
  if [ -n "$GC_PID" ]; then
    wait "$GC_PID" 2>/dev/null
    GC_PID=""
  fi
  if [ -n "$REG_PID" ]; then
    wait "$REG_PID" 2>/dev/null
    rc=$?
    if [ -z "$REG_EXIT" ]; then
      REG_EXIT=$rc
    fi
    REG_PID=""
  fi
  if [ -n "$RO_PID" ]; then
    wait "$RO_PID" 2>/dev/null
    rc=$?
    if [ -z "$REG_EXIT" ]; then
      REG_EXIT=$rc
    fi
    RO_PID=""
  fi
  [ -z "$W" ] || rm -rf "$W"
}

cleanup_due() {
  now=$(date +%s)
  if [ "$HOLD_UNTIL" -gt 0 ]; then
    if [ "$now" -ge "$HOLD_UNTIL" ]; then
      return 0
    fi
    return 1
  fi
  if [ -f "$STATE_FILE" ]; then
    last=$(cat "$STATE_FILE" 2>/dev/null)
    if is_digits "$last"; then
      if [ "$last" -le "$now" ] && [ $((now - last)) -lt $((CLEANUP_HOURS * 3600)) ]; then
        return 1
      fi
    fi
  fi
  return 0
}

uploads_quiet() {
  cutoff=$(( $(date +%s) - QUIET_SECONDS ))
  newest=$(find "$REPOS_DIR" \( -name _layers -o -name _manifests \) -prune -o -path '*/_uploads/*' -type f -exec stat -c %Y {} + 2>/dev/null | sort -rn | head -n 1)
  [ -n "$newest" ] || return 0
  [ "$newest" -lt "$cutoff" ]
}

wait_upload_quiet() {
  deadline=$(( $(date +%s) + UPLOAD_WAIT_SECONDS ))
  while :; do
    [ -z "$STOPPING" ] || return 1
    proc_up "$REG_PID" || return 1
    if uploads_quiet; then
      return 0
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      log "cleanup: uploads still active after ${UPLOAD_WAIT_SECONDS}s, proceeding"
      return 0
    fi
    sleep_s "$UPLOAD_POLL_SECONDS"
  done
}

finish_state() {
  mkdir -p "$ROOTDIR" 2>/dev/null
  if ( printf '%s\n' "$(date +%s)" >"$STATE_FILE" ) 2>/dev/null; then
    return 0
  fi
  return 1
}

start_readonly_and_wait() {
  REGISTRY_STORAGE_MAINTENANCE_READONLY='{"enabled":true}' registry serve "$CONF" &
  RO_PID=$!
  deadline=$(( $(date +%s) + START_WAIT_SECONDS ))
  while :; do
    [ -z "$STOPPING" ] || return 1
    if ! proc_up "$RO_PID"; then
      log "cleanup: the read-only registry ended while starting"
      return 1
    fi
    if registry_answered; then
      return 0
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      log "cleanup: the read-only registry never answered on $HEALTH_ADDR"
      return 1
    fi
    sleep_s "$TICK"
  done
}

start_normal_and_wait() {
  start_registry
  deadline=$(( $(date +%s) + START_WAIT_SECONDS ))
  while :; do
    [ -z "$STOPPING" ] || return 1
    if ! proc_up "$REG_PID"; then
      log "cleanup: the registry ended while starting"
      return 1
    fi
    if registry_answered; then
      return 0
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      log "cleanup: the registry does not answer on $HEALTH_ADDR yet, leaving it running"
      return 0
    fi
    sleep_s "$TICK"
  done
}

blob_path() {
  printf '%s/%s/%s/data' "$BLOBS_DIR" "$(printf '%s' "$1" | cut -c1-2)" "$1"
}

kept_ok() {
  td=$1
  t=$2
  link="$td/$t/current/link"
  [ -f "$link" ] || return 1
  tgd=$(cat "$link")
  case "$tgd" in
    sha256:[0-9a-f]*) ;;
    *) return 1 ;;
  esac
  dg=${tgd#sha256:}
  mf=$(blob_path "$dg")
  [ -s "$mf" ] || return 1
  printf '%s\n' "$dg" >>"$W/keepdig"
  refs=$(grep -oE 'sha256:[0-9a-f]{64}' "$mf" 2>/dev/null)
  for ref in $refs; do
    bd=${ref#sha256:}
    [ -e "$(blob_path "$bd")" ] || return 1
  done
  return 0
}

scan_one() {
  repo=$1
  base=${repo##*/}
  if ! printf '%s\n' "$base" | grep -qE "$UUID_OK"; then
    log "cleanup: skipping $base: not a backup-<uuid> repository"
    return 0
  fi
  tagsdir=$repo/_manifests/tags
  [ -d "$tagsdir" ] || return 0
  ls "$tagsdir" >"$W/tags"
  if grep -qvE "$TAG_OK" "$W/tags"; then
    log "cleanup: skipping $base: unexpected tag name"
    return 0
  fi
  : >"$W/keepdig"
  : >"$W/oldidx"
  : >"$W/revpaths"
  : >"$W/tagpaths"
  sort -r "$W/tags" | head -n "$KEEP" >"$W/keep"
  sort -r "$W/tags" | awk -v s=$((KEEP + 1)) 'NR >= s' >"$W/old"
  tagsn=$(wc -l <"$W/tags")
  keepn=$(wc -l <"$W/keep")
  oldn=$(wc -l <"$W/old")
  wantn=$KEEP
  [ "$wantn" -gt "$tagsn" ] && wantn=$tagsn
  if [ "$keepn" -ne "$wantn" ] || [ $((keepn + oldn)) -ne "$tagsn" ]; then
    log "cleanup: skipping $base: its lists could not be written"
    return 0
  fi
  while IFS= read -r t; do
    if ! kept_ok "$tagsdir" "$t"; then
      log "cleanup: skipping $base: a kept backup is incomplete"
      return 0
    fi
  done <"$W/keep"
  while IFS= read -r t; do
    for link in "$tagsdir/$t"/index/sha256/*; do
      [ -e "$link" ] || continue
      printf '%s\n' "${link##*/}" >>"$W/oldidx"
    done
  done <"$W/old"
  sort -u "$W/oldidx" >"$W/od"
  grep -Fxv -f "$W/keepdig" "$W/od" >"$W/revs" 2>/dev/null
  while IFS= read -r d; do
    [ -n "$d" ] || continue
    printf '%s\n' "$repo/_manifests/revisions/sha256/$d" >>"$W/revpaths"
  done <"$W/revs"
  while IFS= read -r t; do
    printf '%s\n' "$tagsdir/$t" >>"$W/tagpaths"
  done <"$W/old"
  while IFS= read -r p; do
    case "$p" in
      "$REPOS_DIR"/backup-*/_manifests/revisions/sha256/* | "$REPOS_DIR"/*/backup-*/_manifests/revisions/sha256/*) ;;
      *)
        log "cleanup: skipping $base: unexpected path $p"
        return 0
        ;;
    esac
  done <"$W/revpaths"
  while IFS= read -r p; do
    case "$p" in
      "$REPOS_DIR"/backup-*/_manifests/tags/20* | "$REPOS_DIR"/*/backup-*/_manifests/tags/20*) ;;
      *)
        log "cleanup: skipping $base: unexpected path $p"
        return 0
        ;;
    esac
  done <"$W/tagpaths"
  while IFS= read -r p; do
    rm -rf "$p"
  done <"$W/revpaths"
  while IFS= read -r p; do
    rm -rf "$p"
    REMOVED_COUNT=$((REMOVED_COUNT + 1))
  done <"$W/tagpaths"
  return 0
}

scan_and_delete() {
  REMOVED_COUNT=0
  [ -d "$REPOS_DIR" ] || return 0
  find "$REPOS_DIR" -type d -name 'backup-*' | sort >"$W/repos"
  while IFS= read -r repo; do
    scan_one "$repo" || return 1
  done <"$W/repos"
  return 0
}

gc_words() {
  if [ -s "$W/gc.log" ]; then
    tail -n 3 "$W/gc.log" 2>/dev/null | sed 's/^/serve.sh: cleanup: gc: /'
  fi
}

run_gc() {
  if ! [ -d "$ROOTDIR/docker/registry/v2" ]; then
    return 0
  fi
  deadline=$(( $(date +%s) + GC_TIMEOUT_SECONDS ))
  registry garbage-collect "$CONF" >"$W/gc.log" 2>&1 &
  GC_PID=$!
  while proc_up "$GC_PID"; do
    if [ -n "$STOPPING" ]; then
      stop_pid "$GC_PID" 1
      GC_PID=""
      return 1
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      log "cleanup: garbage-collect still running after ${GC_TIMEOUT_SECONDS}s, killing it"
      gc_words
      stop_pid "$GC_PID" 5
      GC_PID=""
      return 1
    fi
    sleep_s "$TICK"
  done
  wait "$GC_PID" 2>/dev/null
  rc=$?
  GC_PID=""
  if [ "$rc" -ne 0 ]; then
    log "cleanup: garbage-collect failed ($rc)"
    gc_words
    return 1
  fi
  return 0
}

disk_used_kb() {
  df -kP "$ROOTDIR" 2>/dev/null | awk 'NR==2 {print $3}'
}

run_cleanup() {
  if ! wait_upload_quiet; then
    return 1
  fi
  W=$(mktemp -d "${TMPDIR:-/tmp}/cleanup.XXXXXX")
  if [ -z "$W" ] || [ ! -d "$W" ]; then
    W=""
    HOLD_UNTIL=$(( $(date +%s) + RETRY_SECONDS ))
    log "cleanup: could not create a work directory, next attempt in ${RETRY_SECONDS}s"
    return 0
  fi
  writes_from=$(date +%s)
  log "cleanup: starting"
  used_before=$(disk_used_kb)
  : "${used_before:=0}"
  scan_secs=0
  fail=""
  stop_pid "$REG_PID" "$TERM_WAIT_SECONDS"
  REG_PID=""
  [ -z "$STOPPING" ] || {
    rm -rf "$W"
    W=""
    return 1
  }
  if start_readonly_and_wait; then
    scan_from=$(date +%s)
    if scan_and_delete; then
      scan_to=$(date +%s)
      scan_secs=$((scan_to - scan_from))
      run_gc || fail="garbage-collect failed or was killed"
    else
      scan_to=$(date +%s)
      scan_secs=$((scan_to - scan_from))
      fail="the old backup tags could not be removed safely"
    fi
  else
    fail="the read-only registry did not come up"
  fi
  stop_pid "$RO_PID" 3
  RO_PID=""
  [ -z "$STOPPING" ] || {
    rm -rf "$W"
    W=""
    return 1
  }
  if ! start_normal_and_wait; then
    rm -rf "$W"
    W=""
    return 1
  fi
  writes_offline=$(( $(date +%s) - writes_from ))
  if [ -n "$fail" ]; then
    HOLD_UNTIL=$(( $(date +%s) + RETRY_SECONDS ))
    log "cleanup: failed after ${writes_offline}s: $fail, next attempt in ${RETRY_SECONDS}s"
    rm -rf "$W"
    W=""
    return 0
  fi
  HOLD_UNTIL=$(( $(date +%s) + CLEANUP_HOURS * 3600 ))
  if ! finish_state; then
    log "cleanup: the cleanup time could not be written to $STATE_FILE"
  fi
  used_after=$(disk_used_kb)
  : "${used_after:=0}"
  freed=$(awk -v b="$used_before" -v a="$used_after" 'BEGIN { printf "%.1f", (b - a) / 1000000 }')
  vol=$(df -hP "$ROOTDIR" 2>/dev/null | awk 'NR==2 {print $5, $4}')
  vol_used=${vol%% *}
  vol_free=${vol#* }
  log "cleanup: done tags_removed=$REMOVED_COUNT gb_freed=$freed writes_offline=${writes_offline}s scan=${scan_secs}s volume_used=$vol_used volume_free=$vol_free next_in=${CLEANUP_HOURS}h"
  rm -rf "$W"
  W=""
  return 0
}

await_child_end() {
  while :; do
    if [ -n "$STOPPING" ]; then
      shutdown
      exit "${REG_EXIT:-0}"
    fi
    if ! proc_up "$REG_PID"; then
      wait "$REG_PID" 2>/dev/null
      rc=$?
      log "registry ended ($rc)"
      exit "$rc"
    fi
    now=$(date +%s)
    if [ "$CLEANUP_HOURS" -ne 0 ] && [ "$now" -ge "$GRACE_END" ] && [ $((now - LAST_CHECK)) -ge "$CHECK_SECONDS" ]; then
      LAST_CHECK=$now
      if cleanup_due; then
        run_cleanup || true
      fi
    fi
    sleep_s "$TICK"
  done
}

start_registry
await_child_end
