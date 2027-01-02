# AGENTS.md

Guidance for AI coding agents working on epochd. People should start with `CONTRIBUTING.md`.

epochd changes the wall-clock time that a running Linux process sees, without changing the
program. It is a Go library, a command line tool and a Kubernetes service. The code that it
puts into other processes is written in C.

## Where to read more

| File | For |
|------|-----|
| `README.md` | What it does, for users |
| `docs/internals.md` | How it works: read it before changing `internal/` or process tracking |
| `CONTRIBUTING.md` | Prerequisites, builds, and what each directory holds |
| `SECURITY.md`, `deploy/README.md` | What the agent may do on a node, and what counts as a vulnerability |

## Map

| Part | Code | Notes |
|------|------|-------|
| Go library | `pkg/faketime` | Its own module, and the main focus of the project |
| Command line tool | `cmd/epochd` | `run`, `scan`, `inject`, `docker`, `doctor`, and commands for a cluster. The checks of `doctor` are in `pkg/diag` |
| Kubernetes | `cmd/controller`, `cmd/agent`, `pkg/sdk`, `pkg/api` | The controller calls one agent on each node over gRPC. `pkg/api` has the HTTP types |
| Shared machinery | `internal/` | `inject`, `procmem` (ptrace), `vdso`, `trampoline`, `preload` |

The clock of a process is changed in one of two ways:

- **vDSO mode** (the default) patches the kernel's clock functions in the process's memory,
  through ptrace. It works on programs that are already running, and on Go programs.
- **Preload mode** uses `LD_PRELOAD` and needs no ptrace. It works only for programs that epochd
  starts, that are dynamically linked and that are not written in Go: Go programs read the vDSO
  directly, even when dynamically linked.

A change to how the clock behaves usually has to be made in both. `pkg/faketime` and
`epochd run --track` each have their own loop that follows processes, in
`pkg/faketime/tracker.go` and `cmd/epochd/cmds_run.go`. What a ptrace event means is decided for
both by `Tracer.Interpret` in `internal/procmem/event.go`. A fix to the rest of one loop is often
needed in the other.

## Commands

Run these from the root of the repository. `CONTRIBUTING.md` has the prerequisites, and how to run
the tests in Docker.

| Task | Command |
|------|---------|
| Everything to run before pushing | `make check` |
| Tests of the root module | `go test ./...` |
| Tests of the library | `(cd pkg/faketime && go test ./...)` |
| Repeat the tests that depend on timing | `scripts/stress.sh [seconds]` |
| Tests on a Kubernetes cluster (needs kind, kubectl and Docker) | `make test-integration` |
| Coverage, as CI reports it | `make coverage` |

`make check` requires `golangci-lint`. It lints all three modules, runs cross-platform vet
checks, and tests the root and library. The PostgreSQL example tests run only when the
server is installed. It takes from two to four minutes, and much longer on a cold build.

The full suite needs Linux on amd64 or arm64, and ptrace: root, or `CAP_SYS_PTRACE`. Tracing your
own child often works without either; attaching to other processes depends on the machine. Where
tests fail or are skipped, `go run ./cmd/epochd doctor` shows which of the two modes works there.

Tests that are refused permission to trace are **skipped, not failed**, unless
`EPOCHD_REQUIRE_PTRACE=1` is set, as in `make check` and CI. Do not report skipped tests as passed.

`make check` does not cover what CI adds: the race detector, arm64 hardware, Alpine and Debian,
the oldest supported Go, and a cluster. After changing process tracking, signals, or the code in
`internal/`, run `scripts/stress.sh` too.

## Go modules

There are three, and `go test ./...` in one does not test the others:

- the root
- `pkg/faketime`, which uses the root through `replace => ../..`
- `pkg/faketime/examples/postgres`, separate so that `faketime` needs no database driver

After changing the root's dependencies, run `go mod tidy` in all three. There is no `go.work`; if
you make one for yourself, do not commit it.

The two newest Go releases are supported. The `go` line in each `go.mod` names the older one, and
the CI job `Test (minimum Go)` builds with exactly that. Do not raise it, or add a dependency that
needs a newer Go, unless you are asked to. That is why `.github/dependabot.yml` holds the
Kubernetes libraries below 0.38.

## Generated and paired files

Generated files are committed, in the same pull request as their source.

| If you change | Also |
|---------------|------|
| `internal/trampoline/src/*` | run `build.sh` beside it, and commit everything that it changes |
| `internal/preload/lib/epochd_preload.c` | the same, with the `build.sh` there |
| `proto/` | run `proto/generate.sh`; never edit `internal/agentpb` by hand |
| The exported API of `pkg/faketime` | change `pkg/faketime/faketime_stub.go` to match, for the platforms it does not support |
| What a user sees | the page in `docs/`, in the same pull request |

The scripts need Docker, and `build.sh` builds for both architectures. If you cannot run one, say
so. Tests fail if the C does not match its binaries, or `faketime_stub.go` does not match the API.
**Nothing checks the protobuf code**, so take care to regenerate it. Never edit a checksum file by
hand to make a test pass.

## Traps

- **All ptrace calls for a process must come from one OS thread.** `procmem.Tracer` takes care of
  that. Do not call ptrace around it.
- **Only a traced thread reports the processes it starts**, and Go starts them from any thread.
  Following the main thread alone misses most of them.
- **Only the wall clock is faked.** Sleeps, timers and `CLOCK_MONOTONIC` stay real, so a program
  that is asleep does not notice a jump. Do not write tests that wait for it to.
- **Never run the `go` tool on a fake clock.** It deletes build cache entries that look old, and
  answers from its test cache. `epochd scan` fakes only the test binaries.
- **epochd stops and changes other people's programs.** Whatever goes wrong, a program must never
  be left stopped, or on a wrong time that nobody is told about. Return an error or a warning.

## Tests

- **An intermittent failure is usually a real bug.** Repeat the test, several copies at once,
  before calling it flaky. Never skip or loosen a test to get CI green.
- A few tests measure speed, and those can fail on a busy machine. Run them alone, with
  `scripts/timed-tests.sh`.
- For a regression, run the new test before the fix and confirm it fails for the expected
  reason. Then verify it passes with the fix. If you undo the fix to check, keep every other edit
  in the checkout, including those that are not yours.
- After changing how `pkg/faketime` starts, waits for, stops or lets go of a program, run
  `TestStopAfterEverything`. It tries those calls in every order, up to four at a time. If you
  add a way to do one of them, add it there too.
- Wait for a condition, with a generous limit, rather than sleeping for a fixed time.
- In a test that attaches to a process, pass the error to `ptracetest.Check`. It tells a missing
  permission from a bug.
- Clean up every process and temporary directory that a test makes, also when it fails.

## Style

- Go is formatted with `gofmt`. Comments say why, not what.
- Write for users in plain words, in the documentation and in error messages. An error should say
  what to do about it.
- Keep the README short, and put detail in `docs/`.
- `pkg/` is public: do not break its exported API without being asked to. `internal/` and
  `pkg/faketime/experimental` can change freely.

## When you finish

Say, in your reply and in the pull request:

- what changed for users, if anything
- which checks you ran, and whether they passed
- what was skipped or not tested, such as ptrace, arm64 or a real cluster
- any generated file that you could not rebuild

## Commits, pull requests and releases

- The repository is public. Never commit or paste tokens, kubeconfigs or TLS keys, not even those
  of a test cluster.
- Push, open a pull request, merge or release **only when asked to**.
- `main` is protected. Changes go through a pull request, which is squash-merged once every check
  has passed.
- The release notes are made from the titles and labels of pull requests. Write the title for
  users, in plain words: what was wrong, or what is new. For example, "Fix `scan --at` running an
  hour off when the clocks change".
- A bug fix must say how a user would run into the bug, in ordinary use of the public API. If you
  cannot say that, report the problem instead of fixing it: a fix for a case that nobody
  hits can break one that people do. A wrong time that nobody is told about, a program left
  stopped, and a security problem are always worth fixing.
- Give every pull request one label: `bug`, `enhancement`, `documentation`, `ci` or
  `dependencies`. Use `ignore-for-release` if users would not notice the change, such as one to
  tests only.
- Releases are made only by the `Release` workflow, and approved by the maintainer. It needs CI and
  E2E to have passed on the head of `main`, and `main` must not move until it finishes. Never
  create a tag by hand: published versions cannot be changed.
- Merging does not publish the docs site. A release does, or the `Docs site` workflow.
