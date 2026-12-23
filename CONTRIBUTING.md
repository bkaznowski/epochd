# Contributing

## Prerequisites

| Tool | Purpose |
|------|---------|
| Go 1.26+ | Build and test |
| Linux x86-64 or arm64 | Runtime (vDSO hook is arch-specific) |
| Docker | Run tests in a Linux container when developing on macOS/Windows |

The compiled `trampoline_*.bin` (vDSO mode) and `libepochd_preload_*.so` (preload mode) are
committed to the repo, so `go build` needs no C toolchain. Docker is only needed to rebuild
them after editing their C sources (`pkg/trampoline/src/build.sh`,
`pkg/preload/lib/build.sh`).

## Tests

Before pushing, run `make check`. It lints, vets for other platforms and runs the tests
of both modules. It needs
[golangci-lint](https://golangci-lint.run/docs/welcome/install/).

To run only the tests, remember that there are two Go modules:

```bash
go test ./...
(cd pkg/faketime && go test ./...)
```

The tests use `ptrace`, which needs `root` or `CAP_SYS_PTRACE` and `ptrace_scope` ≤ 1:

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
CGO_ENABLED=0 GOOS=linux go build -o faketimectl ./cmd/faketimectl
```

Cross-compiling from macOS or Windows: set `GOARCH` to `amd64` or `arm64`, whichever the
target machine is.
The build is pure Go (`CGO_ENABLED=0`); no CGo. The trampoline is pre-assembled bytes in a `[]byte`.

### Docker images

```bash
# Agent (linux/amd64 or linux/arm64)
docker build -f Dockerfile.agent --platform linux/arm64 -t epochd-agent:dev .

# Controller
docker build -f Dockerfile.controller --platform linux/arm64 -t epochd-controller:dev .
```

The `faketimectl` image and downloads are only published by a release. To build them:

```bash
scripts/build-faketimectl.sh /tmp/dist
docker build -f Dockerfile.faketimectl -t faketimectl:dev /tmp/dist/image
```

All images use `scratch` as the runtime base — no shell, no libc, ~10–50 MB each.

## Package layout

```
epochd/
├── cmd/
│   ├── agent/            # Node-level gRPC daemon (runs as DaemonSet)
│   ├── controller/       # Control-plane HTTP+JSON API
│   └── faketimectl/      # Manual CLI for local testing
│
├── pkg/
│   ├── vdso/             # vDSO discovery and ELF symbol resolution
│   ├── procmem/          # ptrace wrapper + process_vm_readv/writev
│   ├── trampoline/       # Assembled payload bytes + state struct helpers
│   ├── inject/           # Injection orchestration; public API
│   ├── faketime/         # Non-Kubernetes injection (standalone module: github.com/bkaznowski/epochd/pkg/faketime)
│   ├── agentpb/          # Generated gRPC types (agent.proto)
│   ├── agentclient/      # gRPC connection pool (controller → agents)
│   ├── k8sresolve/       # Container ID → PID resolution via /proc
│   ├── api/              # Shared HTTP request/response types
│   └── sdk/              # Go client library for e2e tests
│
├── proto/
│   └── agent/v1/         # Protobuf source for the agent gRPC API
│
├── test/
│   ├── ptrace-probe/     # Standalone ptrace diagnostic (see DEBUGGING.md)
│   └── targets/
│       └── clockprinter/ # Sample target: prints time.Now() every second
│
├── deploy/               # Kubernetes manifests
│   ├── rbac.yaml
│   ├── daemonset.yaml
│   └── controller-deployment.yaml
│
├── Dockerfile.agent
└── Dockerfile.controller
```
