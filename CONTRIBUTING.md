# Contributing

## Prerequisites

| Tool | Purpose |
|------|---------|
| Go 1.26+ | Build and test |
| Linux x86-64 or arm64 | Runtime (vDSO hook is arch-specific) |
| Docker | Run tests in a Linux container when developing on macOS/Windows |

The compiled `trampoline_*.bin` (vDSO mode) and `libepochd_preload_*.so` (preload mode) are
committed to the repo, so `go build` needs no C toolchain. Docker is only needed to rebuild
them after editing their C sources (`internal/trampoline/src/build.sh`,
`internal/preload/lib/build.sh`). Commit the checksum files they write too.

## Tests

Before pushing, run `make check`. It lints, vets for other platforms and runs the tests
of both modules. It needs
[golangci-lint](https://golangci-lint.run/docs/welcome/install/).

To run only the tests, remember that there are two Go modules:

```bash
go test ./...
(cd pkg/faketime && go test ./...)
```

The tests use `ptrace`. Some attach to a running process, which needs `CAP_SYS_PTRACE` (or
`root`), or a `ptrace_scope` of 0:

```bash
echo 0 | sudo tee /proc/sys/kernel/yama/ptrace_scope
```

In Docker, which also works from macOS and Windows:

```bash
docker run --rm --cap-add SYS_PTRACE --security-opt seccomp=unconfined \
  -v "$(pwd):/workspace" -w /workspace golang:1.27-alpine \
  sh -c 'go test ./... && cd pkg/faketime && go test ./...'
```

`make test-integration` runs the end-to-end tests on a local kind cluster.

## Building

```bash
# Build everything (Linux target)
CGO_ENABLED=0 GOOS=linux go build ./...

# Build individual binaries
CGO_ENABLED=0 GOOS=linux go build -o agent      ./cmd/agent
CGO_ENABLED=0 GOOS=linux go build -o controller ./cmd/controller
CGO_ENABLED=0 GOOS=linux go build -o epochd ./cmd/epochd
```

Cross-compiling from macOS or Windows: set `GOARCH` to `amd64` or `arm64`, whichever the
target machine is.
The build is pure Go (`CGO_ENABLED=0`). The trampoline and the preload library are embedded,
already compiled.

### Docker images

```bash
# Agent (linux/amd64 or linux/arm64)
docker build -f Dockerfile.agent --platform linux/arm64 -t epochd-agent:dev .

# Controller
docker build -f Dockerfile.controller --platform linux/arm64 -t epochd-controller:dev .
```

The command line tool's image and downloads are only published by a release. To build them:

```bash
scripts/build-cli.sh /tmp/dist
docker build -f Dockerfile.cli -t epochd-cli:dev /tmp/dist/image
```

All images use `scratch` as the runtime base: no shell and no libc. They are about 5 to 16 MB
compressed.

## Package layout

```
epochd/
├── action.yml            # The GitHub Action for scan; runs scripts/scan-action.sh
├── cmd/
│   ├── agent/            # Node-level gRPC daemon (runs as DaemonSet)
│   ├── controller/       # Control-plane HTTP+JSON API
│   └── epochd/           # The CLI: run, scan, docker, inject, doctor and cluster commands
├── pkg/                  # What other projects can import
│   ├── faketime/         # The Go library for local processes (its own module)
│   │   └── experimental/ # For parallel tests: one shared session, or a pool of them
│   ├── diag/             # The checks behind epochd doctor
│   ├── sdk/              # Go client library for Kubernetes tests
│   └── api/              # HTTP request/response types, used by the SDK and the controller
├── internal/             # What they cannot; free to change in any release
│   ├── inject/           # Injection orchestration
│   ├── trampoline/       # The code put into a process, built from C, + state struct helpers
│   ├── vdso/             # vDSO discovery and ELF symbol resolution
│   ├── procmem/          # ptrace wrapper + process_vm_readv/writev
│   ├── preload/          # The LD_PRELOAD library and its loader
│   ├── agentpb/          # Generated gRPC types (agent.proto)
│   ├── agentclient/      # gRPC connection pool (controller → agents)
│   ├── auth/             # Tokens and TLS for the agent and controller
│   ├── k8sresolve/       # Container ID → PID resolution via /proc
│   ├── log/              # Logging set-up of the daemons
│   ├── elftest/          # Builds ELF files for tests
│   └── ptracetest/       # Tells tests whether ptrace is permitted
├── proto/                # Protobuf source for the agent gRPC API
├── deploy/               # Kubernetes manifests
├── e2e/                  # End-to-end tests, on a kind cluster
├── examples/             # Kubernetes example; local ones are in pkg/faketime/examples
├── scripts/              # make check, release builds, the GitHub Action, the demo clips
├── docs/                 # The public site (*.html) and longer guides (*.md)
├── test/                 # Test target and a ptrace diagnostic (see DEBUGGING.md)
└── Dockerfile.*          # One per image
```
