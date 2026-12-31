# epochd

[![CI](https://github.com/bkaznowski/epochd/actions/workflows/ci.yml/badge.svg)](https://github.com/bkaznowski/epochd/actions/workflows/ci.yml)
[![Coverage](https://raw.githubusercontent.com/bkaznowski/epochd/badges/coverage.svg)](https://github.com/bkaznowski/epochd/tree/badges)
[![Go 1.26](https://img.shields.io/badge/go-1.26-blue.svg)](https://go.dev/dl/)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

epochd changes the wall-clock time that a running Linux process sees. The process is not
restarted and its binary is not modified. Use it to test things like certificate expiry,
token refresh and scheduled jobs, without waiting for them.

A faked clock can either:

- **advance** from the time you set, at the normal rate, or
- stay **frozen** at that instant.

**[Read the documentation](https://bkaznowski.github.io/epochd/)**, or go straight to the
[GitHub Action](#github-action) that finds tests which will break at a future date.

It runs on **Linux, x86-64 and arm64**, and works on your own machine or on pods in a
Kubernetes cluster.

<picture>
  <source media="(max-width: 640px)" srcset="docs/demo/faketime-phone.gif">
  <img alt="A Go test starts a service and a 14-day trial, moves the clock 15 days, and the trial has expired" src="docs/demo/faketime.gif">
</picture>

There are also short videos of [pods in Kubernetes](https://bkaznowski.github.io/epochd/epochd.html),
[finding time bombs](https://bkaznowski.github.io/epochd/cli.html#scan) and
[changing a running program](https://bkaznowski.github.io/epochd/cli.html#inject).

## Try it

`epochd run` starts a command on a fake clock. It needs no root and no cluster.

```bash
curl -fsSL https://github.com/bkaznowski/epochd/releases/latest/download/epochd_linux_amd64.tar.gz | sudo tar -xz -C /usr/local/bin epochd

epochd run --time=2030-01-01T00:00:00Z -- date -u
epochd run --time=2030-01-01T00:00:00Z --freeze -- date -u
```

On an arm64 machine, use `epochd_linux_arm64.tar.gz`. With Go, you can instead run
`go install github.com/bkaznowski/epochd/cmd/epochd@latest`.

Find tests that will break on a leap day, at New Year or a year from now:

```bash
epochd scan -- go test ./...
```

The [GitHub Action](#github-action) does this every night.

If it does not work, `epochd doctor` checks what your machine or container allows.

## Ways to use it

| You want to | Use | Docs |
|-------------|-----|------|
| Run a command, or change the clock of a running process | `epochd` | [Local processes](docs/local-processes.md) |
| Find tests that will break at a future date | `epochd scan`, or the [GitHub Action](#github-action) | [CLI](https://bkaznowski.github.io/epochd/cli.html#scan) |
| Change the clock of a running Docker container | `epochd docker` | [CLI](https://bkaznowski.github.io/epochd/cli.html#docker) |
| Control the clock from Go tests on one machine | `pkg/faketime` | [Local processes](docs/local-processes.md#from-go) |
| Control the clock of pods in a cluster | the controller and agent | [Below](#kubernetes) |

Runnable examples are in [`examples/`](examples/README.md).

## GitHub Action

Some tests pass today and fail on 29 February, or once a test certificate expires. The action
runs your tests at dates like these, and reports which fail and from what day:

```yaml
# .github/workflows/time-bombs.yml
name: Time bombs
on:
  schedule:
    - cron: '17 3 * * *'
  workflow_dispatch:
permissions:
  contents: read
jobs:
  scan:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: actions/setup-go@v7
        with:
          go-version: stable
      - uses: bkaznowski/epochd@v0.30.0
        with:
          command: go test ./...
          within: 2y   # later failures are only warnings
```

The report is in the job's summary. This is part of one, and the
[example project](https://github.com/bkaznowski/epochd-action-example) has a real one:

| | Fails | Package | Test | Message |
|---|---|---|---|---|
| ❌ | **from 14 March 2028**, in 14 months | `./license` | `TestLicenseIsValid` | `license_test.go:11: the test license expired on 14 March 2028` |

It needs a Linux runner, and works with other languages too, such as `command: npm test`.
[All settings](https://bkaznowski.github.io/epochd/cli.html#action) ·
[Commands for other languages](https://bkaznowski.github.io/epochd/cli.html#languages)

## Kubernetes

A controller takes your requests over HTTP. An agent on each node applies them to the
processes in the matching pods. Install both by following
[deploy/README.md](deploy/README.md), which also covers tokens, TLS and the agent's
privileges. Then point the CLI at the controller:

```bash
export EPOCHD_URL=http://localhost:8080   # for example, through kubectl port-forward
export EPOCHD_TOKEN="$(kubectl -n epochd get secret epochd-auth -o jsonpath='{.data.api-token}' | base64 -d)"

epochd create --name=new-year --namespace=default --selector=app=web --time=2030-01-01T00:00:00Z
epochd advance new-year --by=24h
epochd delete new-year               # back to the real clock
```

| Command | What it does |
|---------|--------------|
| `create --namespace --selector --time [--name] [--ttl] [--freeze]` | Fake the clock of all matching pods. `--name` says what it is for, and works in place of the ID below. `--ttl` deletes the timeshift after that long. |
| `list`, `get <id>` | Show timeshifts and the time their processes currently see. |
| `update <id> --time [--freeze]` | Move the clock to a new time. A frozen clock runs again without `--freeze`. |
| `advance <id> --by` | Move it forwards or, with a negative duration, back. |
| `delete <id>` | Put the pods back on the real clock. |
| `status <id>` | Ask each node agent for the state in each process. |
| `resolve --namespace --selector` | Preview which pods would be affected. |

### From a Go test

```go
client := sdk.NewClient(url).WithToken(token)

sdk.WithTimeT(t, client, "default", "app=web", target, 10*time.Minute,
    func(t *testing.T, ts *sdk.Timeshift) {
        // The matching pods see the fake time here. It is removed when the test ends.
    })
```

The SDK is `github.com/bkaznowski/epochd/pkg/sdk`. See the
[end-to-end example](examples/kubernetes).

### Images

Images are published as `ghcr.io/bkaznowski/epochd-agent` and
`ghcr.io/bkaznowski/epochd-controller`. Each release is tagged with its version
(`vX.Y.Z`); `latest` follows `main`. The CLI is in `ghcr.io/bkaznowski/epochd-cli`,
where `latest` is the newest release.

## Known limitations

- **Linux on x86-64 and arm64 only.** 32-bit programs are not supported.
- **Wall clock only.** `CLOCK_MONOTONIC` and `CLOCK_BOOTTIME` are left alone, so most
  timeouts and latency measurements keep using real time.
- **Sleeps and timers are not faked.** Moving the clock does not wake a process that is
  already sleeping. See [the examples](examples/README.md#writing-your-own).
- **Absolute deadlines can misbehave.** A program that asks the kernel to wait until a
  time computed from the fake clock waits against the real one. Preload mode
  [translates most of these](docs/local-processes.md#absolute-deadlines).
- **New processes need tracking.** Without `WithTracking()` or `--track`, a program started
  after the clock was faked reads real time. A tracked program can't be paused with
  `SIGSTOP`, or have a debugger attached.
- **`sudo` can fail inside epochd.** Without `CAP_SYS_PTRACE`, a program that is traced gets no
  extra rights from setuid. [What to do](DEBUGGING.md#413-sudo-says-effective-uid-is-not-0).
- **Short-lived programs on Kubernetes can read real time.** The agent looks for new
  processes every second (`--sync-interval`), so a program that starts and finishes between
  two checks is missed.
- **One controller replica.** Its state lives in a ConfigMap (1 MiB limit) and there is no
  leader election.
- **AppArmor and SELinux nodes are untested.** See [deploy/README.md](deploy/README.md).
  Strict security modules can block epochd even with `CAP_SYS_PTRACE`.

## More

- [Debugging](DEBUGGING.md): what to do when a process does not see the fake time.
- [What breaks when time moves](https://bkaznowski.github.io/epochd/moving-time.html): certificates, tokens, databases, timers and cron.
- [What broke on 99 open source projects](https://bkaznowski.github.io/epochd/time-bombs.html): tests that will fail on a future date, found with `scan`.
- [Alternatives](https://bkaznowski.github.io/epochd/alternatives.html): when to use something else.
- [How it works](https://bkaznowski.github.io/epochd/how-it-works.html) ([contributor detail](docs/internals.md))
- [Contributing](CONTRIBUTING.md): building and testing.
- [Security](SECURITY.md): how to report a vulnerability privately.

## Supported Go versions

epochd officially supports the **two newest Go releases**, currently **1.26 and 1.27**,
in line with [Go's release policy](https://go.dev/doc/devel/release#policy). The `go` line
in both `go.mod` files is the older of the two, and CI tests on that version and on the
latest release.

The minimum moves up when a new Go release comes out: with 1.28, it becomes 1.27. A
dependency update that needs a newer Go than the minimum waits until then.

## License

[MIT](LICENSE)
