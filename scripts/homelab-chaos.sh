#!/usr/bin/env bash
# homelab-chaos.sh: chaos smoke test for the Docker home lab (deploy/homelab).
#
# It builds and starts a fresh lab (orchestrator + toxiproxy + 3 PCs), feeds it
# transcoding jobs, and for CHAOS_SECONDS breaks things the way a real house
# does: congested or stalling Wi-Fi, lost answers, reset connections, a
# partitioned network, PCs losing power, falling asleep or rebooting, the NAS
# (orchestrator) restarting, a flaky orchestrator API. Then it heals everything
# and checks that the system converged:
#
#   * every job completed (none failed, none dead) within RECOVERY_TIMEOUT
#   * the orchestrator recorded no protocol violations
#   * no partial publishes (*.staging-* / *.old-*) are left on the NAS
#   * every job's HLS output on the NAS is complete (master, renditions, segments)
#   * all three workers are running and none crashed on its own (RestartCount 0)
#   * graceful stops finished within the stop grace period
#
# The fault schedule comes from SEED (always printed). Re-run with the same SEED
# to replay the same sequence of faults; timing inside the system still varies.
#
# Knobs (environment variables):
#   JOBS=8                 jobs to transcode (half at the start, the rest trickle in)
#   DURATION=3m            how long to inject faults: 90, 90s, 3m, 3m30s (0 = plain
#                          end-to-end smoke). CHAOS_SECONDS=180 is an alias in
#                          seconds; DURATION wins when both are set.
#   RECOVERY_TIMEOUT=300   seconds allowed after healing for every job to finish
#   SEED=<random>          fault schedule seed (integer)
#   KEEP_UP=1              leave the lab running afterwards (default: down -v)
#   NO_BUILD=1             do not rebuild images (use what is already there)
#   ARTIFACTS_DIR=dir      always save compose logs, /admin/state, /admin/summary
#                          and the fault timeline there (pass or fail)
#   COMPOSE_FILE           default deploy/homelab/docker-compose.yml (repo root)
#   ORCH_URL               default http://127.0.0.1:8080 (HOMELAB_ORCH_PORT)
#   TOXI_URL               default http://127.0.0.1:8474 (HOMELAB_TOXI_PORT)
#   DOCKER=docker          container CLI (podman works with `podman compose`)
#
# Exit status: 0 all invariants held, 1 an invariant failed, 2 setup problem.
# jq is used when installed, but not required.
#
# NOTE: the script always starts from a FRESH lab: it runs `down -v` on the
# homelab project first, which deletes the lab's NAS and state volumes.

# Fault actions are called through the ACTIONS table and cleanup through trap,
# which shellcheck cannot follow.
# shellcheck disable=SC2329
set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
REPO_ROOT=$(cd "$SCRIPT_DIR/.." && pwd)

JOBS=${JOBS:-8}
CHAOS_SECONDS=${CHAOS_SECONDS:-}
RECOVERY_TIMEOUT=${RECOVERY_TIMEOUT:-300}
SEED=${SEED:-$(( (RANDOM * 32768 + RANDOM) % 1000000 ))}
KEEP_UP=${KEEP_UP:-0}
NO_BUILD=${NO_BUILD:-0}
ARTIFACTS_DIR=${ARTIFACTS_DIR:-}
COMPOSE_FILE=${COMPOSE_FILE:-deploy/homelab/docker-compose.yml}
ORCH_URL=${ORCH_URL:-http://127.0.0.1:${HOMELAB_ORCH_PORT:-8080}}
TOXI_URL=${TOXI_URL:-http://127.0.0.1:${HOMELAB_TOXI_PORT:-8474}}
DOCKER=${DOCKER:-docker}

PROJECT=homelab
TOXI_PROXY=orchestrator
WORKERS=(gaming-pc moms-laptop raspberry-pi)
# Must match stop_grace_period in the compose file.
STOP_GRACE=20
RENDITIONS=("720p:2800k" "480p:1400k" "360p:800k")

# ---------------------------------------------------------------------------
# Small helpers
# ---------------------------------------------------------------------------
START=$SECONDS
TMP=$(mktemp -d "${TMPDIR:-/tmp}/homelab-chaos.XXXXXX")
TIMELINE=$TMP/timeline.log
LAB_STARTED=0
HEALED=1

log() {
  local line
  line=$(printf '[%s +%4ss] %s' "$(date +%H:%M:%S)" "$((SECONDS - START))" "$*")
  printf '%s\n' "$line"
  printf '%s\n' "$line" >>"$TIMELINE"
}

die() {
  local code=$1
  shift
  log "ERROR: $*"
  exit "$code"
}

FAILURES=()
WARNINGS=()
fail() { FAILURES+=("$*"); log "FAIL: $*"; }
warn() { WARNINGS+=("$*"); log "warn: $*"; }

# rand MIN MAX: sets R to an integer in [MIN, MAX] from the seeded $RANDOM.
# Always call it in the main shell, never inside $(...), or the sequence (and
# therefore the replayable schedule) would not advance.
R=0
rand() { R=$(( $1 + RANDOM % ($2 - $1 + 1) )); }

need_int() {
  local name=$1
  [[ ${!name} =~ ^[0-9]+$ ]] || die 2 "$name must be a non-negative integer (got '${!name}')"
}

json_escape() {
  local s=$1
  s=${s//\\/\\\\}
  s=${s//\"/\\\"}
  printf '%s' "$s"
}

# http METHOD URL [BODY]: sets HTTP_CODE (000 on connection errors) and HTTP_BODY.
# Never fails the script.
HTTP_CODE=000
HTTP_BODY=
http() {
  local method=$1 url=$2 body=${3-}
  local args=(-sS -o "$TMP/body" -w '%{http_code}' --max-time 10 -X "$method")
  if [[ -n $body ]]; then
    args+=(-H 'Content-Type: application/json' --data-binary "$body")
  fi
  : >"$TMP/body"
  HTTP_CODE=$(curl "${args[@]}" "$url" 2>/dev/null) || HTTP_CODE=000
  HTTP_BODY=$(cat "$TMP/body")
}

HAVE_JQ=0
if command -v jq >/dev/null 2>&1; then HAVE_JQ=1; fi

# jfield JSON KEY: prints a top-level scalar (number/bool) of a JSON object, or
# the length of an array. Falls back to a regex on the compact summary JSON.
jfield() {
  local json=$1 key=$2
  if [[ $HAVE_JQ == 1 ]]; then
    jq -r --arg k "$key" 'if has($k) then .[$k] | (if type == "array" then length else tostring end) else empty end' <<<"$json" 2>/dev/null || true
    return 0
  fi
  json=${json//[[:space:]]/}
  local re_scalar="\"${key}\":(true|false|-?[0-9]+)"
  local re_array="\"${key}\":\\[([^]]*)\\]"
  if [[ $json =~ $re_scalar ]]; then
    printf '%s' "${BASH_REMATCH[1]}"
  elif [[ $json =~ $re_array ]]; then
    local items=${BASH_REMATCH[1]}
    if [[ -z $items ]]; then printf '0'; else
      local commas=${items//[^,]/}
      printf '%s' "$(( ${#commas} + 1 ))"
    fi
  elif [[ $json == *"\"${key}\":null"* ]]; then
    printf '0'
  fi
}

SUMMARY=
fetch_summary() {
  http GET "$ORCH_URL/admin/summary"
  if [[ $HTTP_CODE == 200 ]]; then
    SUMMARY=$HTTP_BODY
    return 0
  fi
  return 1
}

# ---------------------------------------------------------------------------
# Setup
# ---------------------------------------------------------------------------
# to_seconds VALUE: 90 | 90s | 3m | 1m30s | 1h -> seconds on stdout ("" if invalid).
to_seconds() {
  local v=$1 total=0 re='^([0-9]+)([hms])(.*)$'
  if [[ $v =~ ^[0-9]+$ ]]; then printf '%s' "$v"; return 0; fi
  [[ -n $v ]] || return 0
  while [[ -n $v ]]; do
    [[ $v =~ $re ]] || return 0
    case ${BASH_REMATCH[2]} in
      h) total=$((total + BASH_REMATCH[1] * 3600)) ;;
      m) total=$((total + BASH_REMATCH[1] * 60)) ;;
      s) total=$((total + BASH_REMATCH[1])) ;;
    esac
    v=${BASH_REMATCH[3]}
  done
  printf '%s' "$total"
}
# DURATION (what `make homelab-chaos DURATION=...` passes) wins over CHAOS_SECONDS.
if [[ -n ${DURATION:-} ]]; then
  CHAOS_SECONDS=$(to_seconds "$DURATION")
  [[ -n $CHAOS_SECONDS ]] || die 2 "DURATION must look like 90, 90s, 3m or 3m30s (got '$DURATION')"
elif [[ -z $CHAOS_SECONDS ]]; then
  CHAOS_SECONDS=180
fi

need_int JOBS
need_int CHAOS_SECONDS
need_int RECOVERY_TIMEOUT
need_int SEED
(( JOBS >= 1 )) || die 2 "JOBS must be at least 1"
RANDOM=$SEED

if [[ $COMPOSE_FILE != /* && ! -f $COMPOSE_FILE ]]; then
  COMPOSE_FILE=$REPO_ROOT/$COMPOSE_FILE
fi
[[ -f $COMPOSE_FILE ]] || die 2 "compose file not found: $COMPOSE_FILE"
command -v "$DOCKER" >/dev/null 2>&1 || die 2 "'$DOCKER' not found (set DOCKER=podman to use Podman)"
command -v curl >/dev/null 2>&1 || die 2 "curl is required"

if "$DOCKER" compose version >/dev/null 2>&1; then
  COMPOSE=("$DOCKER" compose -p "$PROJECT" -f "$COMPOSE_FILE")
elif command -v docker-compose >/dev/null 2>&1; then
  COMPOSE=(docker-compose -p "$PROJECT" -f "$COMPOSE_FILE")
else
  die 2 "neither '$DOCKER compose' nor docker-compose is available"
fi

if [[ -n $ARTIFACTS_DIR ]]; then
  mkdir -p "$ARTIFACTS_DIR"
fi

# Container IDs, parallel to WORKERS (bash 3.2 compatible: no associative arrays).
CIDS=()
DOWN=(0 0 0)    # 1 while this script has the worker killed/stopped
PAUSED=(0 0 0)  # 1 while this script has the worker paused
CRASHED=(0 0 0) # 1 once the worker was seen exiting/restarting on its own

save_artifacts() {
  [[ -n $ARTIFACTS_DIR ]] || return 0
  log "saving artifacts to $ARTIFACTS_DIR"
  "${COMPOSE[@]}" logs --no-color --timestamps >"$ARTIFACTS_DIR/homelab-logs.txt" 2>&1 || true
  http GET "$ORCH_URL/admin/state"
  if [[ $HTTP_CODE == 200 ]]; then printf '%s\n' "$HTTP_BODY" >"$ARTIFACTS_DIR/orchestrator-state.json"; fi
  if fetch_summary; then printf '%s\n' "$SUMMARY" >"$ARTIFACTS_DIR/orchestrator-summary.json"; fi
  cp "$TIMELINE" "$ARTIFACTS_DIR/chaos-timeline.log" 2>/dev/null || true
}

cleanup() {
  local rc=$?
  set +e
  trap - EXIT INT TERM
  if [[ $LAB_STARTED == 1 ]]; then
    if [[ $HEALED != 1 ]]; then heal; fi
    save_artifacts
    if [[ $KEEP_UP == 1 ]]; then
      log "KEEP_UP=1: lab left running. Dashboard: $ORCH_URL  Stop: ${COMPOSE[*]} down -v"
    else
      log "tearing the lab down"
      "${COMPOSE[@]}" down -v --remove-orphans >/dev/null 2>&1
    fi
  fi
  rm -rf "$TMP"
  exit "$rc"
}
trap cleanup EXIT
trap 'log "interrupted"; exit 130' INT TERM

dump_logs() {
  log "last log lines (workers + orchestrator):"
  "${COMPOSE[@]}" logs --no-color --tail 50 orchestrator "${WORKERS[@]}" 2>&1 || true
}

# ---------------------------------------------------------------------------
# Worker containers
# ---------------------------------------------------------------------------
cstate() { "$DOCKER" inspect -f '{{.State.Status}} {{.RestartCount}} {{.State.ExitCode}} {{.State.OOMKilled}}' "$1" 2>/dev/null || echo "missing 0 0 false"; }

# check_crashes: a worker this script did not take down must be running (or
# paused by us) and must never have been restarted by Docker's restart policy.
check_crashes() {
  local i st rc code oom
  for i in "${!WORKERS[@]}"; do
    [[ ${CRASHED[i]} == 0 && ${DOWN[i]} == 0 ]] || continue
    read -r st rc code oom <<<"$(cstate "${CIDS[i]}")"
    if [[ $rc != 0 || ( $st != running && $st != paused ) ]]; then
      CRASHED[i]=1
      fail "${WORKERS[i]} crashed on its own (state=$st restarts=$rc exit=$code oom_killed=$oom)"
    fi
  done
}

pick_worker() { # sets W (index) from the seeded RNG
  rand 0 $(( ${#WORKERS[@]} - 1 ))
  W=$R
}

w_kill()    { "$DOCKER" kill "${CIDS[$1]}" >/dev/null 2>&1 || warn "docker kill ${WORKERS[$1]} failed"; DOWN[$1]=1; }
w_start()   { "$DOCKER" start "${CIDS[$1]}" >/dev/null 2>&1 || warn "docker start ${WORKERS[$1]} failed"; DOWN[$1]=0; }
w_pause()   { "$DOCKER" pause "${CIDS[$1]}" >/dev/null 2>&1 || warn "docker pause ${WORKERS[$1]} failed"; PAUSED[$1]=1; }
w_unpause() { "$DOCKER" unpause "${CIDS[$1]}" >/dev/null 2>&1 || warn "docker unpause ${WORKERS[$1]} failed"; PAUSED[$1]=0; }

# Graceful stop (SIGTERM). The worker promises to exit within 15 s; Docker
# SIGKILLs it after STOP_GRACE seconds, which would show up as exit code 137.
w_stop() {
  local i=$1 t0=$SECONDS st rc code oom
  DOWN[i]=1
  "$DOCKER" stop -t "$STOP_GRACE" "${CIDS[i]}" >/dev/null 2>&1 || warn "docker stop ${WORKERS[i]} failed"
  read -r st rc code oom <<<"$(cstate "${CIDS[i]}")"
  if [[ $code == 137 ]]; then
    fail "${WORKERS[i]} ignored SIGTERM: killed after the ${STOP_GRACE}s grace period"
  else
    log "  ${WORKERS[i]} shut down gracefully in $((SECONDS - t0))s (exit $code)"
  fi
}

# ---------------------------------------------------------------------------
# Network (toxiproxy) and orchestrator fault primitives
# ---------------------------------------------------------------------------
toxic_add() { # name type stream attributes-json
  http POST "$TOXI_URL/proxies/$TOXI_PROXY/toxics" \
    "{\"name\":\"$1\",\"type\":\"$2\",\"stream\":\"$3\",\"toxicity\":1.0,\"attributes\":$4}"
  [[ $HTTP_CODE == 200 ]] || warn "toxiproxy: adding $1 returned HTTP $HTTP_CODE $HTTP_BODY"
}
toxic_del() { http DELETE "$TOXI_URL/proxies/$TOXI_PROXY/toxics/$1"; }
proxy_enabled() {
  http POST "$TOXI_URL/proxies/$TOXI_PROXY" "{\"enabled\":$1}"
  [[ $HTTP_CODE == 200 ]] || warn "toxiproxy: enabled=$1 returned HTTP $HTTP_CODE"
}
orch_faults() {
  http PUT "$ORCH_URL/admin/faults" "$1"
  [[ $HTTP_CODE == 200 ]] || warn "orchestrator: PUT /admin/faults returned HTTP $HTTP_CODE $HTTP_BODY"
}
orch_clear_faults() { http DELETE "$ORCH_URL/admin/faults"; }
pct() { printf '0.%02d' "$1"; } # 25 -> 0.25

heal() {
  local i
  log "healing: removing toxics, re-enabling the network, clearing API faults, waking every PC"
  http POST "$TOXI_URL/reset"
  [[ $HTTP_CODE == 204 || $HTTP_CODE == 200 ]] || warn "toxiproxy reset returned HTTP $HTTP_CODE"
  orch_clear_faults
  for i in "${!WORKERS[@]}"; do
    [[ -n ${CIDS[i]-} ]] || continue
    if [[ ${PAUSED[i]} == 1 ]]; then w_unpause "$i"; fi
    if [[ ${DOWN[i]} == 1 ]]; then w_start "$i"; fi
  done
  HEALED=1
}

# ---------------------------------------------------------------------------
# Fault actions. Each one breaks something, holds it, and repairs it, so the
# schedule is a pure function of SEED.
# ---------------------------------------------------------------------------
act_latency() {
  local lat jit hold
  rand 300 2500; lat=$R
  rand 0 800; jit=$R
  rand 4 15; hold=$R
  log "Wi-Fi congested: +${lat}ms (jitter ${jit}ms) each way for ${hold}s"
  toxic_add chaos_latency_down latency downstream "{\"latency\":$lat,\"jitter\":$jit}"
  toxic_add chaos_latency_up latency upstream "{\"latency\":$lat,\"jitter\":$jit}"
  sleep "$hold"
  toxic_del chaos_latency_down
  toxic_del chaos_latency_up
}

act_blackhole() {
  local hold
  rand 4 15; hold=$R
  log "Wi-Fi stalls: requests vanish, connections hang, for ${hold}s"
  toxic_add chaos_blackhole timeout upstream '{"timeout":0}'
  sleep "$hold"
  toxic_del chaos_blackhole
}

act_lost_replies() {
  local hold
  rand 4 15; hold=$R
  log "lost replies: the orchestrator gets every request but its answers vanish, for ${hold}s"
  toxic_add chaos_lost_replies timeout downstream '{"timeout":0}'
  sleep "$hold"
  toxic_del chaos_lost_replies
}

act_reset_peer() {
  local hold after
  rand 3 10; hold=$R
  rand 0 500; after=$R
  log "flaky router: connections reset after ${after}ms, for ${hold}s"
  toxic_add chaos_reset reset_peer upstream "{\"timeout\":$after}"
  sleep "$hold"
  toxic_del chaos_reset
}

act_slow_link() {
  local hold rate
  rand 5 15; hold=$R
  rand 1 8; rate=$R
  log "slow link: ${rate} KB/s in tiny delayed packets, for ${hold}s"
  toxic_add chaos_bandwidth bandwidth downstream "{\"rate\":$rate}"
  toxic_add chaos_slicer slicer downstream '{"average_size":24,"size_variation":16,"delay":20000}'
  sleep "$hold"
  toxic_del chaos_bandwidth
  toxic_del chaos_slicer
}

act_truncate() {
  local hold bytes
  rand 4 12; hold=$R
  rand 40 600; bytes=$R
  log "truncated replies: connections cut after ${bytes} bytes, for ${hold}s"
  toxic_add chaos_truncate limit_data downstream "{\"bytes\":$bytes}"
  sleep "$hold"
  toxic_del chaos_truncate
}

act_partition() {
  local hold
  rand 5 20; hold=$R
  log "network partition: orchestrator unreachable (connection refused) for ${hold}s"
  proxy_enabled false
  sleep "$hold"
  proxy_enabled true
}

act_power_cut() {
  local hold
  pick_worker
  rand 3 12; hold=$R
  log "power cut: ${WORKERS[W]} loses power (SIGKILL), back on in ${hold}s"
  w_kill "$W"
  sleep "$hold"
  w_start "$W"
}

act_sleep() {
  local hold
  pick_worker
  rand 5 20; hold=$R
  log "sleep: ${WORKERS[W]} is suspended (frozen) for ${hold}s"
  w_pause "$W"
  sleep "$hold"
  w_unpause "$W"
}

act_reboot() {
  local hold
  pick_worker
  rand 2 8; hold=$R
  log "reboot: ${WORKERS[W]} shuts down gracefully (SIGTERM), back in ${hold}s"
  w_stop "$W"
  sleep "$hold"
  w_start "$W"
}

act_orch_restart() {
  log "NAS reboot: the orchestrator forgets every worker registration"
  http POST "$ORCH_URL/admin/restart"
  [[ $HTTP_CODE == 200 ]] || warn "POST /admin/restart returned HTTP $HTTP_CODE"
}

act_orch_amnesia() {
  log "NAS crash: the orchestrator forgets workers AND who holds which job"
  http POST "$ORCH_URL/admin/restart?lose_assignments=true"
  [[ $HTTP_CODE == 200 ]] || warn "POST /admin/restart?lose_assignments=true returned HTTP $HTTP_CODE"
}

act_api_faults() {
  local hold sync_drop fin_drop prog_err reg_err sync_err fin_err
  rand 8 25; hold=$R
  rand 10 40; sync_drop=$R
  rand 20 60; fin_drop=$R
  rand 10 30; sync_err=$R
  rand 10 30; fin_err=$R
  rand 20 50; prog_err=$R
  rand 20 50; reg_err=$R
  log "flaky orchestrator for ${hold}s: sync ${sync_drop}% replies lost/${sync_err}% errors, finalize ${fin_drop}% lost/${fin_err}% errors, progress ${prog_err}% errors, register ${reg_err}% errors"
  orch_faults "{\"sync\":{\"drop_response_rate\":$(pct "$sync_drop"),\"error_rate\":$(pct "$sync_err"),\"latency\":\"50ms\",\"latency_jitter\":\"250ms\"},\"finalize\":{\"drop_response_rate\":$(pct "$fin_drop"),\"error_rate\":$(pct "$fin_err")},\"progress\":{\"error_rate\":$(pct "$prog_err")},\"register\":{\"error_rate\":$(pct "$reg_err")}}"
  sleep "$hold"
  orch_clear_faults
}

# Power cuts and a flaky API are the most interesting, so they appear twice.
ACTIONS=(act_latency act_blackhole act_lost_replies act_reset_peer act_slow_link
  act_truncate act_partition act_power_cut act_power_cut act_sleep act_reboot
  act_orch_restart act_orch_amnesia act_api_faults act_api_faults)

# ---------------------------------------------------------------------------
# Jobs
# ---------------------------------------------------------------------------
CLIPS=()
JOB_IDS=()
ENQUEUED=0

enqueue_next() {
  local n=$((ENQUEUED + 1))
  local clip=${CLIPS[$(( (n - 1) % ${#CLIPS[@]} ))]}
  local id="chaos-$SEED-$n" outputs="" r res br
  for r in "${RENDITIONS[@]}"; do
    res=${r%%:*}
    br=${r#*:}
    outputs+="${outputs:+,}{\"resolution\":\"$res\",\"bitrate\":\"$br\",\"codec\":\"h264\",\"dest_path\":\"processed/$id/$res\"}"
  done
  local body
  body="{\"job_id\":\"$id\",\"movie_id\":\"$(json_escape "${clip%.*}")\",\"input\":{\"source_url\":\"movies/$(json_escape "$clip")\"},\"output_base\":\"processed/$id\",\"outputs\":[$outputs],\"hls_settings\":{\"segment_time\":4}}"
  http POST "$ORCH_URL/admin/jobs" "$body"
  if [[ $HTTP_CODE != 201 ]]; then
    die 2 "could not enqueue $id: HTTP $HTTP_CODE $HTTP_BODY"
  fi
  JOB_IDS+=("$id")
  ENQUEUED=$n
  log "enqueued $id <- movies/$clip"
}

# Half the jobs at the start (at least one per PC), the rest spread over the
# first 70% of the chaos window, like a family uploading videos over time.
INITIAL_JOBS=$(( (JOBS + 1) / 2 ))
if (( INITIAL_JOBS < ${#WORKERS[@]} )); then INITIAL_JOBS=${#WORKERS[@]}; fi
if (( INITIAL_JOBS > JOBS )); then INITIAL_JOBS=$JOBS; fi

enqueue_due() { # enqueue the jobs whose time has come during the chaos window
  local elapsed=$1 rest=$((JOBS - INITIAL_JOBS)) k due
  while (( ENQUEUED < JOBS )); do
    k=$((ENQUEUED - INITIAL_JOBS + 1))
    due=$(( CHAOS_SECONDS * 7 * k / (10 * (rest + 1)) ))
    (( elapsed >= due )) || break
    enqueue_next
  done
}

# Checks the published HLS on the NAS from a throwaway container: master
# playlist, every rendition playlist complete (#EXT-X-ENDLIST), every segment
# present and non-empty, no staging/old leftovers anywhere on the share.
# shellcheck disable=SC2016 # expanded by the container's shell, not here
NAS_CHECK='rc=0
for j in "$@"; do
  d=/nas/processed/$j
  if [ ! -s "$d/master.m3u8" ]; then echo "missing $j/master.m3u8"; rc=1; continue; fi
  n=0
  for pl in $(grep -v "^#" "$d/master.m3u8" | tr -d "\r"); do
    n=$((n + 1))
    if ! grep -q "#EXT-X-ENDLIST" "$d/$pl" 2>/dev/null; then echo "incomplete playlist $j/$pl"; rc=1; continue; fi
    pdir=$(dirname "$d/$pl")
    for seg in $(grep -v "^#" "$d/$pl" | tr -d "\r"); do
      [ -s "$pdir/$seg" ] || { echo "missing segment $j/${pl%/*}/$seg"; rc=1; }
    done
  done
  [ "$n" -gt 0 ] || { echo "no renditions listed in $j/master.m3u8"; rc=1; }
done
left=$(find /nas \( -name "*.staging-*" -o -name "*.old-*" \) -print | head -n 20)
[ -z "$left" ] || { echo "leftovers on the NAS: $left"; rc=1; }
exit $rc'

# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------
# Everything runs inside main() so bash parses it completely before starting:
# editing this file while a long run is in progress cannot break that run.
main() {
  log "homelab chaos: SEED=$SEED JOBS=$JOBS DURATION=${CHAOS_SECONDS}s RECOVERY_TIMEOUT=$RECOVERY_TIMEOUT (bash $BASH_VERSION, jq: $([[ $HAVE_JQ == 1 ]] && echo yes || echo no))"
  log "replay with: SEED=$SEED JOBS=$JOBS DURATION=${CHAOS_SECONDS}s $0"

  log "starting from a fresh lab (down -v)"
  "${COMPOSE[@]}" down -v --remove-orphans >/dev/null 2>&1 || true
  LAB_STARTED=1
  UP_ARGS=(up -d)
  if [[ $NO_BUILD != 1 ]]; then UP_ARGS+=(--build); fi
  log "bringing the lab up: ${COMPOSE[*]} ${UP_ARGS[*]}"
  if ! "${COMPOSE[@]}" "${UP_ARGS[@]}"; then
    dump_logs
    die 2 "the home lab failed to start"
  fi

  log "waiting for the orchestrator at $ORCH_URL"
  deadline=$((SECONDS + 120))
  until fetch_summary; do
    (( SECONDS < deadline )) || { dump_logs; die 2 "orchestrator did not answer $ORCH_URL/admin/summary within 120s"; }
    sleep 1
  done

  log "waiting for the 3 PCs to register"
  deadline=$((SECONDS + 120))
  while :; do
    if fetch_summary && [[ $(jfield "$SUMMARY" workers) == "${#WORKERS[@]}" ]]; then break; fi
    (( SECONDS < deadline )) || { dump_logs; die 2 "workers did not all register within 120s: $SUMMARY"; }
    sleep 1
  done
  log "all PCs registered: $SUMMARY"

  for w in "${WORKERS[@]}"; do
    cid=$("${COMPOSE[@]}" ps -a -q "$w")
    [[ -n $cid ]] || die 2 "no container for $w"
    CIDS+=("$cid")
  done

  while IFS= read -r line; do
    case $line in
      *.mkv | *.mp4 | *.mov | *.webm | *.avi | *.ts) CLIPS+=("$line") ;;
    esac
  done < <("${COMPOSE[@]}" exec -T "${WORKERS[0]}" ls -1 /nas/movies | tr -d '\r' | sort)
  (( ${#CLIPS[@]} > 0 )) || die 2 "no sample clips found in /nas/movies"
  log "sample clips: ${CLIPS[*]}"
  log "watch live: $ORCH_URL"

  while (( ENQUEUED < INITIAL_JOBS )); do enqueue_next; done

  ACTIONS_TAKEN=()
  CHAOS_START=$SECONDS
  if (( CHAOS_SECONDS > 0 )); then
    log "chaos for ${CHAOS_SECONDS}s"
    HEALED=0
    while (( SECONDS - CHAOS_START < CHAOS_SECONDS )); do
      enqueue_due $((SECONDS - CHAOS_START))
      rand 0 $(( ${#ACTIONS[@]} - 1 ))
      action=${ACTIONS[R]}
      "$action"
      label=${action#act_}
      ACTIONS_TAKEN+=("${label//_/-}")
      check_crashes
      rand 2 8
      sleep "$R"
    done
  fi
  while (( ENQUEUED < JOBS )); do enqueue_next; done
  check_crashes
  heal
  HEAL_AT=$SECONDS

  log "waiting up to ${RECOVERY_TIMEOUT}s for every job to finish"
  deadline=$((SECONDS + RECOVERY_TIMEOUT))
  next_report=0
  RECOVERED=0
  while :; do
    if fetch_summary; then
      if [[ $(jfield "$SUMMARY" all_terminal) == true && $(jfield "$SUMMARY" jobs_total) -ge $JOBS ]]; then
        RECOVERED=1
        break
      fi
      if (( SECONDS >= next_report )); then
        log "  queued=$(jfield "$SUMMARY" queued) assigned=$(jfield "$SUMMARY" assigned) completed=$(jfield "$SUMMARY" completed) failed=$(jfield "$SUMMARY" failed) dead=$(jfield "$SUMMARY" dead) workers=$(jfield "$SUMMARY" workers)"
        next_report=$((SECONDS + 10))
      fi
    fi
    (( SECONDS < deadline )) || break
    check_crashes
    sleep 2
  done
  RECOVERY_TIME=$((SECONDS - HEAL_AT))

  # ---------------------------------------------------------------------------
  # Invariants
  # ---------------------------------------------------------------------------
  log "checking invariants"
  if [[ $RECOVERED != 1 ]]; then
    fail "jobs did not all reach a terminal state within ${RECOVERY_TIMEOUT}s of healing"
  fi
  check_crashes

  # Workers re-register after an orchestrator restart; give them a moment.
  deadline=$((SECONDS + 30))
  until fetch_summary && [[ $(jfield "$SUMMARY" workers) == "${#WORKERS[@]}" ]]; do
    (( SECONDS < deadline )) || break
    sleep 1
  done
  fetch_summary || fail "orchestrator stopped answering"

  completed=$(jfield "$SUMMARY" completed)
  failed=$(jfield "$SUMMARY" failed)
  dead=$(jfield "$SUMMARY" dead)
  total=$(jfield "$SUMMARY" jobs_total)
  violations=$(jfield "$SUMMARY" violations)
  leftovers=$(jfield "$SUMMARY" nas_leftovers)
  workers=$(jfield "$SUMMARY" workers)

  [[ $total == "$JOBS" ]] || fail "orchestrator knows $total jobs, expected $JOBS"
  [[ $completed == "$JOBS" ]] || fail "$completed/$JOBS jobs completed"
  [[ $failed == 0 ]] || fail "$failed jobs failed permanently"
  [[ $dead == 0 ]] || fail "$dead jobs are dead (too many failed attempts)"
  [[ $violations == 0 ]] || fail "orchestrator recorded $violations protocol violations"
  [[ $leftovers == 0 ]] || fail "orchestrator found $leftovers partial publishes on the NAS"
  [[ $workers == "${#WORKERS[@]}" ]] || fail "only $workers/${#WORKERS[@]} workers registered at the end"

  for i in "${!WORKERS[@]}"; do
    read -r st rc code oom <<<"$(cstate "${CIDS[i]}")"
    [[ $st == running ]] || fail "${WORKERS[i]} is $st at the end (exit $code)"
    if [[ $oom == true ]]; then warn "${WORKERS[i]} hit its memory limit at some point (OOM kill inside the container)"; fi
    scratch=$("$DOCKER" exec "${CIDS[i]}" sh -c 'ls -A "${WORKER_TEMP_DIR:-/tmp/transcode-worker}" 2>/dev/null | head -n 5' 2>/dev/null || true)
    if [[ -n $scratch ]]; then warn "${WORKERS[i]} still has scratch files: $(printf '%s' "$scratch" | tr '\n' ' ')"; fi
  done

  if nas_out=$("${COMPOSE[@]}" run --rm --no-deps -T --entrypoint sh nas-init -c "$NAS_CHECK" sh "${JOB_IDS[@]}" 2>/dev/null); then
    log "NAS output verified for ${#JOB_IDS[@]} jobs (playlists complete, segments present, no leftovers)"
  else
    while IFS= read -r line; do
      [[ -n $line ]] && fail "NAS: $line"
    done <<<"${nas_out:-could not run the NAS check container}"
  fi

  # ---------------------------------------------------------------------------
  # Report
  # ---------------------------------------------------------------------------
  echo
  echo "==================== homelab chaos summary ===================="
  printf '%-16s %s\n' "seed" "$SEED   (replay: SEED=$SEED JOBS=$JOBS DURATION=${CHAOS_SECONDS}s $0)"
  printf '%-16s %s\n' "faults" "${#ACTIONS_TAKEN[@]} injected over $((HEAL_AT - CHAOS_START))s"
  if (( ${#ACTIONS_TAKEN[@]} > 0 )); then
    printf '%s\n' "${ACTIONS_TAKEN[@]}" | sort | uniq -c | sort -rn | sed 's/^/                 /'
  fi
  if [[ $RECOVERED == 1 ]]; then
    printf '%-16s %s\n' "recovery" "all jobs terminal ${RECOVERY_TIME}s after healing"
  else
    printf '%-16s %s\n' "recovery" "NOT recovered after ${RECOVERY_TIME}s"
  fi
  printf '%-16s %s\n' "jobs" "${completed:-?}/$JOBS completed, ${failed:-?} failed, ${dead:-?} dead"
  printf '%-16s %s\n' "violations" "${violations:-?}"
  printf '%-16s %s\n' "nas leftovers" "${leftovers:-?}"
  if [[ $HAVE_JQ == 1 ]]; then
    http GET "$ORCH_URL/admin/state"
    if [[ $HTTP_CODE == 200 ]]; then
      echo "per job:"
      jq -r '.jobs[] | "  \(.job_id)  \(.state)  by=\(.worker_id // "-")  assignments=\(.assignments) attempts=\(.attempts) failures=\(.failures)"' <<<"$HTTP_BODY" 2>/dev/null || true
      echo "orchestrator counters:"
      jq -r '.counters | "  registrations=\(.registrations) assignments=\(.assignments) requeues=\(.requeues // {} | tostring) duplicate_finalizes=\(.duplicate_finalizes) stale_finalizes=\(.stale_finalizes) stale_progress=\(.stale_progress) restarts=\(.restarts) injected_api_faults=\(.faults // {} | tostring)"' <<<"$HTTP_BODY" 2>/dev/null || true
    fi
  fi
  if (( ${#WARNINGS[@]} > 0 )); then
    echo "warnings:"
    printf '  - %s\n' "${WARNINGS[@]}"
  fi
  if (( ${#FAILURES[@]} > 0 )); then
    echo "FAILED invariants:"
    printf '  - %s\n' "${FAILURES[@]}"
    echo "result           FAIL (SEED=$SEED)"
    echo "================================================================"
    dump_logs
    exit 1
  fi
  echo "result           PASS"
  echo "================================================================"
}

main "$@"; exit "$?"
