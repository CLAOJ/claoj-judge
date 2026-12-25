#!/usr/bin/env bash
# Checks judge-updater.sh without Docker. Run: bash deploy/judge-updater.test.sh
set -euo pipefail
# shellcheck source=judge-updater.sh
source "$(dirname "$0")/judge-updater.sh"

# queue_busy: pending/active are lists, scheduled/retry are sorted sets in
# asynq; any task in any of them means busy, and an unreadable queue counts
# as busy too.
docker() {  # fake: docker exec <c> redis-cli -n <db> <CMD> <key>
    local cmd=$6 key=$7
    case "$cmd:$key" in
        "SMEMBERS:asynq:queues") printf '%s\n' judge contest-3 default ;;
        LLEN:asynq:\{judge\}:pending|LLEN:asynq:\{judge\}:active|ZCARD:asynq:\{judge\}:scheduled|ZCARD:asynq:\{judge\}:retry|\
        LLEN:asynq:\{contest-3\}:pending|LLEN:asynq:\{contest-3\}:active|ZCARD:asynq:\{contest-3\}:scheduled|ZCARD:asynq:\{contest-3\}:retry)
            printf '%s
' "${COUNTS[$key]:-0}" ;;
        *) echo "WRONGTYPE Operation against a key holding the wrong kind of value"; return 1 ;;
    esac
}
declare -A COUNTS=()
queue_busy && { echo "FAIL: empty queue reported busy"; exit 1; }
COUNTS=(["asynq:{judge}:retry"]=2)
queue_busy || { echo "FAIL: task in retry set not seen"; exit 1; }
COUNTS=(["asynq:{judge}:scheduled"]=1)
queue_busy || { echo "FAIL: task in scheduled set not seen"; exit 1; }
COUNTS=(["asynq:{contest-3}:active"]=1)
queue_busy || { echo "FAIL: task being graded on a contest queue not seen"; exit 1; }
COUNTS=()
docker() { return 1; }
queue_busy || { echo "FAIL: unreadable queue treated as empty"; exit 1; }
echo "ok judge-updater queue gate"

# judge_services: every v2_judge* service in the compose file, so adding a
# replica needs no updater change.
docker() { printf 'v2_backend
v2_judge
v2_judge2
v2_judge3
v2_web
v2_watchtower
'; }
[ "$(judge_services)" = "v2_judge v2_judge2 v2_judge3" ] || { echo "FAIL: judge_services = '$(judge_services)'"; exit 1; }
echo "ok judge-updater services"

# wait_ready: returns once each service's agent logged `judge "<name>" ready`,
# and gives up (status 1) after READY_TIMEOUT instead of hanging the update.
docker() {  # fake: compose ps -q <svc> -> cid; logs <cid> -> its log
    case "$1" in
        compose) echo "cid-${*: -1}" ;;
        # The agent keeps logging after it is ready: a reader that stops at the
        # match breaks the pipe, which pipefail turns into "not ready".
        logs) [ "${*: -1}" = cid-v2_judge ] && { echo '2026/12/02 00:00:00 judge "Vit" ready'; seq 100000; } ;;
    esac
}
sleep() { :; }
READY_TIMEOUT=2 wait_ready now v2_judge 2>/dev/null || { echo "FAIL: ready judge not seen"; exit 1; }
SECONDS=0
if READY_TIMEOUT=0 wait_ready now v2_judge2 2>/dev/null; then echo "FAIL: never-ready judge reported ready"; exit 1; fi
echo "ok judge-updater wait_ready"

# The whole script: a batch that never comes up stops the rollout, and an image
# that cannot be pulled changes nothing.
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
cat > "$dir/docker" <<'X'
#!/bin/bash
echo "$*" >> "$DIR/calls"
case "$*" in
    pull*) [ -z "${PULL_FAILS:-}" ] ;;
    "image inspect"*) echo new ;;
    *"config --services") printf 'v2_judge\nv2_judge2\n' ;;
    *"ps -q "*) echo "cid-${*: -1}" ;;
    inspect*) echo old ;;
    *SMEMBERS*) echo judge ;;
    exec*) echo 0 ;;
    logs*) [ -n "${NEVER_READY:-}" ] || echo 'judge "Vit" ready' ;;
esac
X
chmod +x "$dir/docker"
run() { : > "$dir/calls"; env DIR="$dir" PATH="$dir:$PATH" BATCH=1 READY_TIMEOUT=0 "$@" bash "$(dirname "$0")/judge-updater.sh" >/dev/null; }
run || { echo "FAIL: normal update failed"; exit 1; }
[ "$(grep -c ' up -d ' "$dir/calls")" = 2 ] || { echo "FAIL: not every judge was updated"; exit 1; }
grep -q '^rmi old' "$dir/calls" || { echo "FAIL: old image kept"; exit 1; }
if run NEVER_READY=1; then echo "FAIL: broken image reported as success"; exit 1; fi
[ "$(grep -c ' up -d ' "$dir/calls")" = 1 ] || { echo "FAIL: broken image rolled out further"; exit 1; }
run PULL_FAILS=1 || { echo "FAIL: failed pull is an error"; exit 1; }
if grep -q ' up -d ' "$dir/calls"; then echo "FAIL: recreated without a new image"; exit 1; fi
echo "ok judge-updater rollout"
