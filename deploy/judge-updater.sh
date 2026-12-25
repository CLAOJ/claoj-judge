#!/usr/bin/env bash
#
# Pull the judge image CI published and move the judges onto it, but only when
# the judge queues are empty, so an update never interrupts a grade. Run from
# claoj-judge-updater.timer; installed at /root/claoj-v2/judge-updater.sh.
#
# CI moves the :latest tag only after the smoke test passed, so whatever is
# there may be deployed. Watchtower is deliberately NOT used for the judge: its
# lifecycle hooks cannot veto an update (a failing pre-check only logs).
set -euo pipefail

COMPOSE="${COMPOSE:-/root/claoj-v2/docker-compose.yml}"
IMAGE="${IMAGE:-ghcr.io/claoj/claoj-judge:latest}"
REDIS_CONTAINER="${REDIS_CONTAINER:-claoj_redis}"
REDIS_DB="${REDIS_DB:-2}"

log() { printf '%s judge-updater: %s\n' "$(date -Is)" "$*"; }

# queue_busy: true if any judge task is pending, active, scheduled or retrying,
# in the shared "judge" queue or any contest-<id> queue (asynq:queues lists
# them). In asynq pending/active are lists and scheduled/retry are sorted sets.
# An unreadable queue counts as busy — never guess.
queue_busy() {
    local queues queue q cmd n busy=0
    queues=$(docker exec "$REDIS_CONTAINER" redis-cli -n "$REDIS_DB" SMEMBERS asynq:queues) || {
        log "cannot list asynq queues"
        return 0
    }
    for queue in judge $(grep -E '^contest-[0-9]+$' <<<"$queues" || true); do
        for q in pending:LLEN active:LLEN scheduled:ZCARD retry:ZCARD; do
            cmd=${q#*:} q=${q%%:*}
            n=$(docker exec "$REDIS_CONTAINER" redis-cli -n "$REDIS_DB" "$cmd" "asynq:{$queue}:$q") && [[ $n =~ ^[0-9]+$ ]] || {
                log "cannot read asynq:{$queue}:$q ($n)"
                return 0
            }
            busy=$((busy + n))
        done
    done
    [ "$busy" -gt 0 ] && log "judge queues not empty ($busy tasks)"
    [ "$busy" -gt 0 ]
}

# judge_services: every agent built from this image (the v2_judge* services in
# the compose file). They are recreated together so no replica keeps running
# old code against a backend on a new task format.
judge_services() {
    docker compose -f "$COMPOSE" config --services | grep -E '^v2_judge[0-9]*$' | tr '\n' ' ' | sed 's/ $//'
}

# wait_ready SINCE SERVICE...: wait (up to READY_TIMEOUT s) until each service's
# agent logs `judge "<name>" ready` after SINCE, i.e. finished its self-test.
wait_ready() {
    local since=$1 svc cid end=$((SECONDS + ${READY_TIMEOUT:-600}))
    shift
    for svc in "$@"; do
        cid=$(docker compose -f "$COMPOSE" ps -q "$svc")
        until docker logs --since "$since" "$cid" 2>&1 | grep '" ready$' >/dev/null; do
            if [ "$SECONDS" -ge "$end" ]; then
                log "$svc not ready after ${READY_TIMEOUT:-600}s"
                return 1
            fi
            sleep 5
        done
    done
}

# Sourced (by judge-updater.test.sh): only define the functions.
[ "${BASH_SOURCE[0]}" = "$0" ] || return 0

# 1. Get the image. This never touches the running containers.
docker pull -q "$IMAGE" >/dev/null || { log "cannot pull $IMAGE; keeping what runs"; exit 0; }
image_id=$(docker image inspect -f '{{.Id}}' "$IMAGE")

# 2. Which judges run something else?
services=() old=()
for svc in ${JUDGE_SERVICES:-$(judge_services)}; do
    cid=$(docker compose -f "$COMPOSE" ps -q "$svc")
    cur=$([ -z "$cid" ] || docker inspect -f '{{.Image}}' "$cid")
    [ "$cur" = "$image_id" ] && continue
    services+=("$svc")
    [ -z "$cur" ] || old+=("$cur")
done
[ ${#services[@]} -gt 0 ] || exit 0

# 3. Recreate BATCH at a time, each batch once the previous finished its
# self-test: every agent self-tests all executors on start, and 12 at once
# overloaded the box (compiles timed out and languages dropped out). The queue
# gate is re-checked per batch; if busy, stop here and let the next timer run
# finish (`up -d` leaves already-updated services alone).
BATCH="${BATCH:-3}"
for ((i = 0; i < ${#services[@]}; i += BATCH)); do
    batch=("${services[@]:i:BATCH}")
    if queue_busy; then
        log "deferring ${services[*]:i}"
        exit 0
    fi
    log "recreating ${batch[*]}"
    since=$(date -Is)
    docker compose -f "$COMPOSE" up -d --no-deps "${batch[@]}"
    # Stop at a batch that does not come up: the rest keep grading on the old image.
    wait_ready "$since" "${batch[@]}" || exit 1
done
log "${services[*]} updated to $image_id"

# 4. Each image is about 4 GB: drop the ones no judge uses any more.
for id in $(printf '%s\n' "${old[@]}" | sort -u); do docker rmi "$id" >/dev/null 2>&1 || true; done
