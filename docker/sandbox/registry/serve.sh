#!/bin/sh
set -u

CONF=${1:-/etc/docker/registry/config.yml}
TICK=${REGISTRY_SERVE_TICK:-1}

SLEEP_PID=""
REG_PID=""
RO_PID=""
GC_PID=""
STOPPING=""
REG_EXIT=""

log() {
  echo "serve.sh: $*"
}

proc_up() {
  [ -n "$1" ] || return 1
  case "$(cat "/proc/$1/stat" 2>/dev/null)" in
    *') Z '*|'') return 1 ;;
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

reap() {
  if [ -n "$1" ]; then
    wait "$1" 2>/dev/null
    return $?
  fi
  return 0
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
    sleep_s "$TICK"
  done
}

start_registry
await_child_end
