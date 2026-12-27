# Working on epochd

epochd changes the wall-clock time a running Linux process sees. `README.md` says what it
does, `docs/internals.md` how, and `CONTRIBUTING.md` has the prerequisites and the package
layout.

## Before pushing

Run `make check`: lint, vet for other platforms, and the tests of both modules. It takes about
a minute and a half (four with cold caches) and needs ptrace: root, or `CAP_SYS_PTRACE`.

It does not cover what CI adds: the race detector, arm64 hardware, Alpine and Debian, the
oldest supported Go, and a Kubernetes cluster. For changes to process tracking, also run
`scripts/stress.sh`, which repeats the tests that depend on timing, several at once. The
`Nightly` workflow does so for longer, and looks for known vulnerabilities.

## Go modules

The root and `pkg/faketime` are separate modules, and `go test ./...` in one does not test
the other. `pkg/faketime` uses the root through `replace => ../..`, so after changing the
root's dependencies, run `go mod tidy` in both.

`pkg/faketime/examples/postgres` is a small third one, so that `faketime` does not depend on
a database driver. It needs `go mod tidy` then too.

- The two newest Go releases are supported. Do not raise the `go` line past the older one.
  This is why the Kubernetes libraries are held below 0.38 in `.github/dependabot.yml`.
- `pkg/faketime/faketime_stub.go` must have the same exported API as the Linux code. A
  test checks this.
- The trampoline `.bin` and preload `.so` files are built from C and committed. After
  changing the C, rebuild them for both architectures with the `build.sh` beside it.

## Traps

- **An intermittent failure in a ptrace test is usually a real bug.** Reproduce it by
  repeating the test, several copies at once, before calling it flaky. Never skip or
  loosen a test to get CI green. `TestReliabilityTrackedForkExecIsFast` is the exception:
  it can fail on a busy machine, so run it alone.
- **All ptrace calls for a process must come from one OS thread.** `procmem.Tracer` takes
  care of that; do not call ptrace around it.
- **Only a traced thread reports the processes it starts**, and Go starts them from any
  thread.
- **Never run the `go` tool on a fake clock.** It deletes build cache entries that look
  old, and answers from its test cache. `faketimectl scan` fakes only the test binaries.
- **Only the wall clock is faked.** Sleeps, timers and `CLOCK_MONOTONIC` stay real, so
  tests should not wait for a sleeping program to notice a jump.
- A new test should fail without the change it is for. Check that it does.

## Documentation

`docs/*.html` is the public site. A release publishes it; a merge does not, so document a
feature in the pull request that adds it. To publish a correction sooner, run the `Docs site`
workflow, which publishes all of `docs/` from the ref it is given. The README's coverage
badge is separate: CI updates it on the `badges` branch after each merge.

Keep the README short and put detail in `docs/`. Write for users, in plain words.

## Pull requests and releases

- `main` is protected: open a pull request, and squash-merge it once every check passes.
  Push, merge or release only when asked to.
- Releases are made by the `Release` workflow, never by hand. It needs CI and E2E to have
  passed on the head of `main`, and `main` must not move until it finishes. The maintainer
  approves each run on GitHub, and afterwards lists the version on the GitHub Marketplace
  by hand: the run's summary has the link.
- The workflow tags both modules (`vX.Y.Z` and `pkg/faketime/vX.Y.Z`). Published versions
  cannot be changed.
