# Test coverage: 82.5%

Of `main` at 11da51273b08de76298396d16118b63c700c27dc. Made by CI after each merge.

| Package | Statements | Covered |
|---|---:|---:|
| cmd/agent | 317 | 89.6% |
| cmd/controller | 821 | 89.2% |
| cmd/faketimectl | 1255 | 75.5% |
| pkg/agentclient | 82 | 87.8% |
| pkg/auth | 73 | 94.5% |
| pkg/diag | 242 | 66.1% |
| pkg/faketime | 1096 | 89.0% |
| pkg/inject | 425 | 77.2% |
| pkg/k8sresolve | 55 | 89.1% |
| pkg/log | 8 | 100.0% |
| pkg/preload | 181 | 90.6% |
| pkg/procmem | 521 | 75.0% |
| pkg/sdk | 149 | 85.9% |
| pkg/trampoline | 24 | 100.0% |
| pkg/vdso | 81 | 79.0% |
| **total** | **5330** | **82.5%** |

Least covered files (20 statements or more):

| File | Statements | Covered |
|---|---:|---:|
| cmd/faketimectl/cmds_docker.go | 169 | 26.6% |
| pkg/diag/build.go | 27 | 37.0% |
| pkg/diag/probes_linux.go | 187 | 65.8% |
| cmd/faketimectl/main.go | 26 | 69.2% |
| pkg/faketime/strays.go | 98 | 71.4% |
| cmd/controller/watcher.go | 152 | 72.4% |
| cmd/faketimectl/scansearch.go | 253 | 74.7% |
| pkg/procmem/procmem.go | 519 | 75.0% |
| pkg/inject/inject.go | 398 | 76.4% |
| cmd/agent/config.go | 22 | 77.3% |
| pkg/faketime/testing.go | 78 | 78.2% |
| pkg/vdso/vdso.go | 81 | 79.0% |
