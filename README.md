# claoj-judge

Pull-based judge agent for CLAOJ v2. It pulls submissions from the asynq queue
`judge` (Redis), grades them on a private **tiervnoj** child (the v1
DMOJ/VNOJ engine: all languages, archives, file_io, checkers, batches), and
POSTs every judge packet to the backend's `/internal/judge/event`.

Nothing connects to the judge: there is no listen port to open. Scale by
adding replicas; each replica uses its own `judge_judge` row (`JUDGE_NAME`).

Which queues it reads comes from the backend (`GET /internal/judge/queues`,
polled every 30 s): the shared `judge` queue and/or `contest-<id>` queues, set
on the judge's admin form. A change waits for the current grading to finish.

Tasks are signed: the backend HMACs each submission request once with the
`auth_key` of every enabled judge, and the agent refuses any task with no
signature that verifies against its `JUDGE_KEY`.

| Env | Default | |
|---|---|---|
| `REDIS_ADDR` | — | required; same Redis as the backend |
| `REDIS_DB` | `0` | **must equal the backend's `REDIS_DB`** |
| `REDIS_PASSWORD` | | |
| `BACKEND_URL` | — | required, e.g. `http://v2_backend:8081` |
| `JUDGE_NAME` / `JUDGE_KEY` | — | required; a `judge_judge` row's name / auth_key |
| `JUDGE_YML` | `/problems/judge.yml` | tiervnoj config |
| `TIERVNOJ_ENTRY` | `/judge/.docker/entry` | tiervnoj launcher inside the image |
| `CHILD_PORT` | `9999` | loopback port tiervnoj dials |
| `EXCLUDE_EXECUTORS` | `OBJC` | tiervnoj executors not to load (comma-separated) |

`tiervnoj/GO.py` replaces the base image's GO executor: compiles share a Go
build cache with the standard library prebuilt at image build, instead of
rebuilding it on every submission (10 s → 0.5 s).

Needs `SYS_PTRACE`, the problems folder at `/problems` (read-only), and a stop
grace period > 25 s. tiervnoj self-tests every executor before connecting, so
the first `judge "<name>" ready` line can take minutes on a cold container.

```bash
docker build -t claoj/claoj-judge-agent .   # needs claoj/judge-tiervnoj locally
go build ./... && go test ./...
```