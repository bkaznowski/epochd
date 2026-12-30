# Examples

## Local processes

These start a small program on a fake clock and assert on what it does. They need
Linux on x86-64 or arm64, but no root and no cluster.

| Use case | Code | What it shows |
|----------|------|---------------|
| Certificate renewal and expiry | [`certexpiry`](../pkg/faketime/examples/certexpiry) | Moving a running service to 10 days before expiry, then past it |
| Daily scheduled job | [`dailyjob`](../pkg/faketime/examples/dailyjob) | Crossing midnight, and skipping a day without waiting for it |
| Clocks that disagree | [`clockskew`](../pkg/faketime/examples/clockskew) | Two services 30 seconds apart: a new token is "not valid yet", unless the checker allows for it |
| Tests in parallel | [`parallel`](../pkg/faketime/examples/parallel) | Running tests that move the clock at the same time, on one shared session or with a pool of them (experimental) |
| A service and its database | [`postgres`](../pkg/faketime/examples/postgres) | Keeping a service and PostgreSQL on one fake clock: start with `preload_test.go`, or `vdso_test.go` to do it without `LD_PRELOAD`. Needs PostgreSQL installed |
| Database tests in parallel | [`postgres/parallel`](../pkg/faketime/examples/postgres/parallel) | The same, with tests that need different dates running at the same time (experimental) |
| Free trial | [`trial`](../pkg/faketime/examples/trial) | The shortest one: a 14-day trial of a small HTTP service, moved 15 days. It is the test in the README's demo |
| Token expiry | [`tokenexpiry`](../pkg/faketime/examples/tokenexpiry) | Expiring a token, and why a monotonic deadline does not expire |

```bash
cd pkg/faketime
go test ./examples/... -v
```

`postgres` is a module of its own, so run it from its directory:

```bash
cd pkg/faketime/examples/postgres
go test ./... -v
```

## Command line

`epochd run` starts any command on a fake clock:

```bash
go build -o epochd ./cmd/epochd

# What does this script do at the turn of the year?
./epochd run --time=2030-12-31T23:59:55Z --track -- \
  sh -c 'date -u; sleep 10; date -u'

# The same instant every time, for reproducible output.
./epochd run --time=2030-01-01T00:00:00Z --freeze -- date -u
```

## Kubernetes

[`kubernetes`](kubernetes) is an end-to-end test that moves the clock of a running pod
past the end of a month, to adapt to your own service. Deploy epochd first
([deploy/README.md](../deploy/README.md)), then:

```bash
kubectl apply -f examples/kubernetes/my-service.yaml   # a small service to try it on
EPOCHD_URL=http://localhost:8080 EPOCHD_TOKEN=... go test ./examples/kubernetes/ -v
```

Without `EPOCHD_URL` the test is skipped.

## Writing your own

epochd fakes the wall clock only. Sleeps, timers and Go's monotonic clock keep
running in real time, so:

- a program sleeping until a future time does not wake early when you move the
  clock; it has to look at the wall clock again, as `dailyjob` does;
- in Go, a deadline from `time.Now().Add(d)` is compared on the monotonic clock.
  `Round(0)` turns it into a wall-clock deadline, as `tokenexpiry` shows.
