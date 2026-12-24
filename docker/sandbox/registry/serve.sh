#!/bin/sh
set -u

CONF=${1:-/etc/docker/registry/config.yml}
TICK=${REGISTRY_SERVE_TICK-1}

CLEANUP_HOURS=${REGISTRY_CLEANUP_HOURS-24}
KEEP=${REGISTRY_KEEP_BACKUPS-2}
FIRST_MINUTES=${REGISTRY_CLEANUP_FIRST_MINUTES-10}
CHECK_SECONDS=${REGISTRY_CLEANUP_CHECK_SECONDS-60}
QUIET_SECONDS=${REGISTRY_CLEANUP_UPLOAD_QUIET_SECONDS-60}
UPLOAD_WAIT_SECONDS=${REGISTRY_CLEANUP_UPLOAD_WAIT_SECONDS-1800}
TERM_WAIT_SECONDS=${REGISTRY_CLEANUP_TERM_WAIT_SECONDS-60}
START_WAIT_SECONDS=${REGISTRY_CLEANUP_START_WAIT_SECONDS-30}
GC_TIMEOUT_SECONDS=${REGISTRY_CLEANUP_GC_TIMEOUT_SECONDS-1800}
RETRY_SECONDS=${REGISTRY_CLEANUP_RETRY_SECONDS-3600}
ROOTDIR=${REGISTRY_STORAGE_FILESYSTEM_ROOTDIRECTORY:-/var/lib/registry}
STATE_FILE=$ROOTDIR/.cleanup-last
REPOS_DIR=$ROOTDIR/docker/registry/v2/repositories

SLEEP_PID=""
REG_PID=""
RO_PID=""
GC_PID=""
STOPPING=""
REG_EXIT=""

log() {
  echo "serve.sh: $*"
}

die_setting() {
  echo "serve.sh: $1" >&2
  exit 2
}

is_uint() {
  case "$1" in
    '' | *[!0-9]*) return 1 ;;
  esac
  return 0
}

require_uint() {
  if ! is_uint "$2"; then
    die_setting "$1"
  fi
}

require_uint_min1() {
  if ! is_uint "$2" || [ "$2" -lt 1 ]; then
    die_setting "$1"
  fi
}

require_uint "REGISTRY_CLEANUP_HOURS must be a whole number of hours, 0 to never clean (default 24)" "$CLEANUP_HOURS"
require_uint_min1 "REGISTRY_KEEP_BACKUPS must be 1 or more (default 2)" "$KEEP"
require_uint "REGISTRY_CLEANUP_FIRST_MINUTES must be a whole number of minutes (default 10)" "$FIRST_MINUTES"
require_uint_min1 "REGISTRY_CLEANUP_CHECK_SECONDS must be at least 1 (default 60)" "$CHECK_SECONDS"
require_uint "REGISTRY_CLEANUP_UPLOAD_QUIET_SECONDS must be a whole number of seconds (default 60)" "$QUIET_SECONDS"
require_uint "REGISTRY_CLEANUP_UPLOAD_WAIT_SECONDS must be a whole number of seconds (default 1800)" "$UPLOAD_WAIT_SECONDS"
require_uint_min1 "REGISTRY_CLEANUP_TERM_WAIT_SECONDS must be at least 1 (default 60)" "$TERM_WAIT_SECONDS"
require_uint_min1 "REGISTRY_CLEANUP_START_WAIT_SECONDS must be at least 1 (default 30)" "$START_WAIT_SECONDS"
require_uint_min1 "REGISTRY_CLEANUP_GC_TIMEOUT_SECONDS must be at least 1 (default 1800)" "$GC_TIMEOUT_SECONDS"
require_uint_min1 "REGISTRY_CLEANUP_RETRY_SECONDS must be at least 1 (default 3600)" "$RETRY_SECONDS"
require_uint_min1 "REGISTRY_SERVE_TICK must be at least 1 (default 1)" "$TICK"

STARTED=$(date +%s)
GRACE_END=$((STARTED + FIRST_MINUTES * 60))
LAST_CHECK=0
RETRY_AFTER=0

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
}

cleanup_due() {
  now=$(date +%s)
  [ "$now" -ge "$RETRY_AFTER" ] || return 1
  if [ -f "$STATE_FILE" ]; then
    last=$(cat "$STATE_FILE" 2>/dev/null)
    if is_uint "$last"; then
      [ $((now - last)) -ge $((CLEANUP_HOURS * 3600)) ] || return 1
    fi
  fi
  return 0
}

uploads_quiet() {
  cutoff=$(( $(date +%s) - QUIET_SECONDS ))
  newest=$(find "$REPOS_DIR" -path '*/_uploads/*' -type f -exec stat -c %Y {} + 2>/dev/null | sort -rn | head -n 1)
  [ -n "$newest" ] || return 0
  [ "$newest" -lt "$cutoff" ]
}

wait_upload_quiet() {
  deadline=$(( $(date +%s) + UPLOAD_WAIT_SECONDS ))
  while :; do
    [ -z "$STOPPING" ] || return 1
    if uploads_quiet; then
      return 0
    fi
    if [ "$(date +%s)" -ge "$deadline" ]; then
      log "cleanup: uploads still active after ${UPLOAD_WAIT_SECONDS}s, proceeding"
      return 0
    fi
    sleep_s "$TICK"
  done
}

finish_state() {
  printf '%s\n' "$(date +%s)" >"$STATE_FILE"
}

run_cleanup() {
  wait_upload_quiet || return 0
  log "cleanup: starting"
  finish_state
  log "cleanup: done"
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
        run_cleanup
      fi
    fi
    sleep_s "$TICK"
  done
}

start_registry
await_child_end
