# Follow-ups

Known and harmless today, from the code reviews of the agent:

- `dmoj.go:39,137` — no read deadline on the loopback read path; a peer stalling
  mid-frame leaks the handle goroutine (the deleted TCP bridge set 60 s). Plan-mandated code,
  loopback + co-container.
- `dmoj.go:177` — `KeepAlive` uses an unstoppable `time.Tick`; moot today because
  `main.go` ends in `os.Exit(0)`, but wire a `NewTicker` if the agent ever restarts in-process.
- `*_test.go` — test output not pristine (package `log.Printf` lines interleave).
- `grade_test.go` — `require`/`FailNow` called from spawned goroutines.
- `forward.go:36,52` — `Backoff: 0` in the zero value hot-spins a retry loop.
- `grade.go` — after a post-failure mid-grade abandon no `terminate-submission` is
  sent (needs a >5 min outage to bite); asynq's task-timeout race is inherent to the design.
- `grade.go`, `forward.go` — untested arms: 403 branch, network-error
  retry, `ProcessTask` itself.
