# claoj-judge

The judge of [CLAOJ](https://github.com/CLAOJ/OJ-v2): one image with the
compilers, the grading engine and an agent. The agent pulls submissions from the
asynq queue `judge` (Redis), grades them on a private engine process and POSTs
every judge packet to the backend's `/internal/judge/event`.

| Folder | What | Image |
|---|---|---|
| `runtimes/` | Compilers and interpreters, every version pinned | `ghcr.io/claoj/claoj-judge-runtimes` |
| `Dockerfile`, `engine/` | [VNOI-Admin/judge-server](https://github.com/VNOI-Admin/judge-server) (a DMOJ fork, AGPL-3.0) at a fixed commit, plus our changes | `ghcr.io/claoj/claoj-judge` |
| `*.go` | The agent | |
| `deploy/` | The script that moves the server to a new image between submissions | |

CI (`.github/workflows/ci.yml`) builds the image, compiles and runs a program in
every language with it, runs the engine's test suite, and only then moves the
`:latest` tag. The runtimes image is rebuilt only when `runtimes/` changes.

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
| `JUDGE_YML` | `/problems/judge.yml` | engine config |
| `TIERVNOJ_ENTRY` | `/judge/.docker/entry` | engine launcher inside the image |
| `CHILD_PORT` | `9999` | loopback port the engine dials |
| `EXCLUDE_EXECUTORS` | `OBJC` | languages not to load (comma-separated) |

Needs `SYS_PTRACE`, the problems folder at `/problems` (read-only), and a stop
grace period > 25 s. The engine self-tests every language before connecting, so
the first `judge "<name>" ready` line can take minutes on a cold container.

## Change something

- **Engine:** change `ENGINE_COMMIT` in `Dockerfile`. `engine/patch` holds our
  one-line edits and fails the build if upstream moved the line; `engine/GO.py`
  replaces the Go executor (shared build cache: 10 s -> 0.5 s per submission).
- **Compiler versions:** change the dates and versions in `runtimes/Dockerfile`.
- **CPU:** C and C++ compile with `-march=$JUDGE_MARCH`, fixed when the runtimes
  image is built (`broadwell`) because the precompiled headers must match it. The
  judge machine must support it. For another CPU, build both images with
  `--build-arg JUDGE_MARCH=...` on the first.

```bash
go test ./... && bash deploy/judge-updater.test.sh
docker build -t claoj-judge-runtimes runtimes
docker build --build-arg RUNTIMES=claoj-judge-runtimes -t claoj-judge .
docker run --rm --cap-add SYS_PTRACE --entrypoint smoke-test claoj-judge
```

## License

AGPL-3.0, like the engine it contains. testlib (`runtimes/testlib*.h`) is by Mike
Mirzayanov, in the [VNOI-Admin](https://github.com/VNOI-Admin/testlib) version.
