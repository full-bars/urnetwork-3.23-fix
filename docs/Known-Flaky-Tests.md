# Known Flaky Tests

Some checks fail once and pass on a re-run. This page lists them.

A cause marked VERIFIED was reproduced on a test host. A cause marked UNVERIFIED is the best current idea and may be wrong.

## Re-run one test

```sh
go test . -run '^TestFramerXlStorageDoesNotAllocate$' -count=100
```

`-count=100` repeats the test 100 times, because a flake shows in the repeat and not in one run. Add `-race` to check for shared state between goroutines, and `-cpu=1,2,8` to change the scheduler. `taskset -c 0 go test ...` limits the run to one core, which models a small busy runner.

## The list

| Test | What you see | Cause | Status |
| --- | --- | --- | --- |
| `TestFramerXlStorageDoesNotAllocate` in the root package | `3145732 framed bytes: allocations=1 want=0` once on CI, usually on a run that does not touch the framer | VERIFIED, shared process state. `testing.AllocsPerRun` counts every allocation in the process, not only the ones the measured function makes, so a goroutine that another test left running lands in the count. A full local run of the package reproduced it once in 400 measurements, and the same run in a process with only this test had none in 400. | Fixed in `34bc20ee8d`. The measurement now runs as the only test in a fresh process, so the count is the framer's own. A real allocation in the framer still fails the check. Re-run: `go test . -run '^TestFramerXlStorageDoesNotAllocate$' -count=100` |
| `TestApplyPprofModeOnOffAndMove` in `provider` | Reported to fail on a WSL host and pass on CI | UNVERIFIED. The test opens real loopback listeners, including the default `127.0.0.1:6060`, so another process on the host can affect it. Run alone 20 times on a WSL host, it passed every time. | Open. Re-run: `go test ./provider -run '^TestApplyPprofModeOnOffAndMove$' -count=20` |
