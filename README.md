# Test coverage: 90.7%

Of `main` at eef1cb176e16bd2acfaae77af6d048e8c93fb534. Made by CI after each merge.

| Package | Statements | Covered |
|---|---:|---:|
| cmd/agent | 411 | 91.2% |
| cmd/controller | 1133 | 95.1% |
| cmd/epochd | 2048 | 88.5% |
| internal/agentclient | 82 | 87.8% |
| internal/auth | 73 | 95.9% |
| internal/inject | 490 | 85.5% |
| internal/k8sresolve | 82 | 91.5% |
| internal/log | 8 | 100.0% |
| internal/preload | 194 | 89.7% |
| internal/procmem | 782 | 90.7% |
| internal/trampoline | 24 | 100.0% |
| internal/vdso | 83 | 84.3% |
| pkg/diag | 258 | 81.4% |
| pkg/faketime | 1244 | 94.1% |
| pkg/sdk | 185 | 90.3% |
| **total** | **7097** | **90.7%** |

Least covered files (20 statements or more):

| File | Statements | Covered |
|---|---:|---:|
| pkg/diag/build.go | 27 | 37.0% |
| cmd/agent/hooks.go | 24 | 50.0% |
| cmd/epochd/main.go | 32 | 59.4% |
| cmd/agent/config.go | 22 | 77.3% |
| internal/inject/remote.go | 69 | 78.3% |
| cmd/epochd/cmds_run.go | 263 | 81.7% |
| internal/vdso/vdso.go | 83 | 84.3% |
| cmd/epochd/dockerapi.go | 47 | 85.1% |
| pkg/diag/probes_linux.go | 203 | 85.2% |
| internal/inject/inject.go | 339 | 85.3% |
| pkg/sdk/testing.go | 28 | 85.7% |
| cmd/epochd/scansearch.go | 401 | 86.0% |
