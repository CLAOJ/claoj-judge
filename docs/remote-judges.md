# Judges that enroll themselves, anywhere

Goal: add a judge by starting a container, on the main host or on another server, without creating a
key by hand and without copying the whole test data (16 GB, of which about 4 GB is used in a month).

## Decisions

| Question | Choice | Why not the others |
|---|---|---|
| Transport | Tailscale | Giving out work over public HTTPS means a second task protocol to maintain and a new public endpoint |
| Identity | `key = HMAC-SHA256(enroll key, name)`, computed by the agent; the backend creates the judge row if the key checks out | A key returned by the backend would let one enrolled host read the others' keys. No schema change |
| Test data | Fetched per problem on first use, checked with an ETag before every grade | A shared network disk puts the network inside the timing of a run; a full copy is what we want to avoid |

## How it works

1. **Start.** With `JUDGE_ENROLL_KEY` set, the agent derives its key and calls
   `POST /internal/judge/register` (Basic name:key). Unknown name: the row is created and the judge
   takes normal work; change that on the admin judge page. Name taken with another key: 409 and the
   agent stops. `{n}` in `JUDGE_NAME` becomes the lowest number no other replica holds (a
   file lock in the shared `/problems`), so `docker compose up -d --scale judge=4` gives four judges
   whose names survive a recreate.
2. **Tasks.** The backend signs each task with every enabled judge's key and with the enroll key. The
   second one lets a judge that joined after a submission was queued grade it.
3. **Problem data.** With `PROBLEM_CACHE_GB` set, the agent asks
   `GET /internal/judge/problem/<code>` with `If-None-Match` before each grade: 304 means the copy is
   current, 200 is a tar of the problem directory. It is unpacked next to the old copy and swapped in.
   Replicas on one host share the directory; a file lock keeps them from downloading twice. When the
   cache is over its size, the problems unused for longest go first, never one used in the last hour.
   Without `PROBLEM_CACHE_GB` the agent reads `/problems` from a mount, as on the main host.
4. **Network.** A gateway container on the main host listens on its Tailscale address only: Redis, and
   `/internal/judge/` of the backend. Remote agents use the Redis user `judge`, which can touch
   `asynq:*` keys only.

## Limits

- **Put the enroll key only on servers you control.** Whoever has it can derive every enrolled judge's
  key, sign tasks and enroll again after being deleted. For a judge on someone else's machine, create it
  on the admin page and give that machine only its `JUDGE_KEY`: that can be revoked by itself.
- Any judge can download the data of any problem, as it could before from the mounted folder.
- Removing a judge: stop it, then delete it on the admin page. If its server was broken into, rotate the
  enroll key and the Redis password, and delete the judges that server had. Rotating changes every
  derived key: set the new `auth_key` of the other judges (or delete their rows) and restart them.
- The image needs an x86-64 CPU with AVX2 (Intel from 2014, AMD from 2017).
- Another CPU gives other running times. Use machines of similar speed for one contest.
- The first submission to a large problem waits for its download (largest today: 730 MB).
