# The architecture to build and test: this machine's, unless set.
ARCH                 ?= $(shell go env GOARCH)
CLUSTER              := epochd-dev
TEST_CLUSTER         := epochd-test
IMAGE_TAG            := dev
AGENT_IMAGE          := epochd-agent:$(IMAGE_TAG)
CONTROLLER_IMAGE     := epochd-controller:$(IMAGE_TAG)
CLOCKPRINTER_IMAGE   := epochd-clockprinter:$(IMAGE_TAG)

.PHONY: check coverage check-deps cluster delete-cluster images load deploy secret e2e \
        test-integration _integration-inner kind-up-test kind-down-test prebuilt images-test

# kubectl context flags for the secret target; empty means the current context.
KCTX ?=

# Lint, vet and test both modules. Run it before pushing.
check:
	@bash scripts/check.sh

check-deps:
	@command -v kind    >/dev/null || (echo "ERROR: kind not found.    Install: https://kind.sigs.k8s.io"; exit 1)
	@command -v kubectl >/dev/null || (echo "ERROR: kubectl not found. Install: https://kubernetes.io/docs/tasks/tools/"; exit 1)
	@command -v docker  >/dev/null || (echo "ERROR: docker not found.  Install: https://docs.docker.com/get-docker/"; exit 1)

# Create a local kind cluster. Safe to run multiple times — kind will error if
# the cluster already exists, which is fine.
cluster: check-deps
	kind create cluster --name $(CLUSTER)

delete-cluster:
	kind delete cluster --name $(CLUSTER)

# Build both images for linux/$(ARCH).
images:
	docker build -f Dockerfile.agent      --platform linux/$(ARCH) -t $(AGENT_IMAGE) .
	docker build -f Dockerfile.controller --platform linux/$(ARCH) -t $(CONTROLLER_IMAGE) .

# The images the integration tests run are made from binaries compiled here, with the
# same flags as the Dockerfiles, rather than by `docker build` compiling everything in
# a cold container (the controller alone took about 85 s). A compile on the host reuses
# the Go build cache, which CI keeps between runs. `--build-context build=DIR` stands in
# for each Dockerfile's `build` stage, so the same `FROM scratch` stage and entrypoint
# are what is tested; CI's "Build images" job still builds the Dockerfiles in full on
# every pull request. Keep these flags in step with the Dockerfiles.
GO_BUILD_LINUX := CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) go build -trimpath -ldflags="-s -w"

prebuilt:
	$(GO_BUILD_LINUX) -o bin/agent/agent ./cmd/agent
	$(GO_BUILD_LINUX) -o bin/controller/controller ./cmd/controller
	$(GO_BUILD_LINUX) -o bin/clockprinter/clockprinter ./test/targets/clockprinter

images-test: prebuilt
	docker build -f Dockerfile.agent        --platform linux/$(ARCH) --build-context build=bin/agent        -t $(AGENT_IMAGE) .
	docker build -f Dockerfile.controller   --platform linux/$(ARCH) --build-context build=bin/controller   -t $(CONTROLLER_IMAGE) .
	docker build -f Dockerfile.clockprinter --platform linux/$(ARCH) --build-context build=bin/clockprinter -t $(CLOCKPRINTER_IMAGE) .

# Load the locally built images into the kind cluster so pods can use them
# without a registry push.
load: images
	kind load docker-image $(AGENT_IMAGE)      --name $(CLUSTER)
	kind load docker-image $(CONTROLLER_IMAGE) --name $(CLUSTER)

# Create the Secret holding the two bearer tokens: the one API clients present to
# the controller, and the one the controller presents to the agents. The agent and
# the controller refuse to start without them. It is created once and left alone
# afterwards, so re-running deploy keeps working tokens. It needs the epochd
# namespace (deploy/rbac.yaml creates it). Pods applied before it wait for it.
secret:
	@kubectl $(KCTX) -n epochd get secret epochd-auth >/dev/null 2>&1 || \
	  kubectl $(KCTX) -n epochd create secret generic epochd-auth \
	    --from-literal=api-token=$$(openssl rand -hex 32) \
	    --from-literal=agent-token=$$(openssl rand -hex 32)

# Apply manifests and patch the images to the locally built tags.
# `kubectl set image` is used so the production manifests (which reference
# ghcr.io) stay unchanged.
deploy: load
	kubectl apply -f deploy/rbac.yaml
	$(MAKE) secret
	kubectl apply -f deploy/daemonset.yaml
	kubectl set image daemonset/epochd-agent agent=$(AGENT_IMAGE) -n epochd
	kubectl rollout status daemonset/epochd-agent -n epochd --timeout=60s
	kubectl apply -f deploy/controller-deployment.yaml
	kubectl set image deployment/epochd-controller controller=$(CONTROLLER_IMAGE) -n epochd
	kubectl rollout status deployment/epochd-controller -n epochd --timeout=60s

# Run the e2e suite. Opens a port-forward to the controller, runs the tests,
# then kills the port-forward regardless of test outcome.
e2e: deploy
	@echo "Starting port-forward to epochd-controller..."
	kubectl port-forward svc/epochd-controller 18080:80 -n epochd & \
	PF_PID=$$!; \
	bash scripts/wait-for-url.sh http://localhost:18080/healthz $$PF_PID || { kill $$PF_PID 2>/dev/null; exit 1; }; \
	EPOCHD_URL=http://localhost:18080 \
	EPOCHD_TOKEN=$$(kubectl -n epochd get secret epochd-auth -o jsonpath='{.data.api-token}' | base64 -d) \
	go test ./e2e/... -v -tags=e2e -timeout=5m; \
	TEST_EXIT=$$?; \
	kill $$PF_PID 2>/dev/null || true; \
	exit $$TEST_EXIT

# ---------------------------------------------------------------------------
# Self-contained integration test harness (Phase 33)
#
# Spins up a dedicated kind cluster, builds and loads images, deploys epochd,
# runs the e2e suite, and tears the cluster down — even on failure.
#
# Usage:
#   make test-integration
# ---------------------------------------------------------------------------

# Create the integration-test cluster using the checked-in kind config.
kind-up-test: check-deps
	kind create cluster --name $(TEST_CLUSTER) --config deploy/kind-config.yaml

# Tear down the integration-test cluster.
kind-down-test:
	kind delete cluster --name $(TEST_CLUSTER)

# Build, load, deploy, and test inside the ephemeral cluster.
# Separated so that test-integration can always run kind-down-test after it.
#
# It installs epochd as the docs tell users to: the install.yaml that a release
# builds, and only then the Secret, which the pods have to wait for. The images have
# the names install.yaml pins, but come from this checkout; that version is not in
# the registry, so a wrong name fails instead of being pulled.
TEST_VERSION          := v0.0.0-test
TEST_AGENT_IMAGE      := ghcr.io/bkaznowski/epochd-agent:$(TEST_VERSION)
TEST_CONTROLLER_IMAGE := ghcr.io/bkaznowski/epochd-controller:$(TEST_VERSION)
TEST_KUBECTL          := kubectl --context kind-$(TEST_CLUSTER)

_integration-inner: images-test
	docker tag $(AGENT_IMAGE)      $(TEST_AGENT_IMAGE)
	docker tag $(CONTROLLER_IMAGE) $(TEST_CONTROLLER_IMAGE)
	kind load docker-image $(TEST_AGENT_IMAGE)      --name $(TEST_CLUSTER)
	kind load docker-image $(TEST_CONTROLLER_IMAGE) --name $(TEST_CLUSTER)
	kind load docker-image $(CLOCKPRINTER_IMAGE)    --name $(TEST_CLUSTER)
	bash scripts/install-manifest.sh $(TEST_VERSION) > bin/install.yaml
	$(TEST_KUBECTL) apply -f bin/install.yaml
	$(MAKE) secret KCTX="--context kind-$(TEST_CLUSTER)"
	$(TEST_KUBECTL) -n epochd rollout status daemonset/epochd-agent --timeout=180s || \
	  { $(TEST_KUBECTL) -n epochd describe pods; exit 1; }
	$(TEST_KUBECTL) -n epochd rollout status deployment/epochd-controller --timeout=180s || \
	  { $(TEST_KUBECTL) -n epochd describe pods; exit 1; }
	$(TEST_KUBECTL) apply -f examples/kubernetes/my-service.yaml
	$(TEST_KUBECTL) rollout status deployment/my-service --timeout=120s
	@echo "Starting port-forward to epochd-controller in kind-$(TEST_CLUSTER)..."
	$(TEST_KUBECTL) port-forward svc/epochd-controller 18080:80 -n epochd & \
	PF_PID=$$!; \
	bash scripts/wait-for-url.sh http://localhost:18080/healthz $$PF_PID || { kill $$PF_PID 2>/dev/null; exit 1; }; \
	export EPOCHD_URL=http://localhost:18080 CLOCKPRINTER_IMAGE=$(CLOCKPRINTER_IMAGE); \
	export EPOCHD_TOKEN=$$($(TEST_KUBECTL) -n epochd get secret epochd-auth -o jsonpath='{.data.api-token}' | base64 -d); \
	TEST_EXIT=0; \
	go test ./examples/kubernetes -v -count=1 -timeout=3m || TEST_EXIT=1; \
	go test ./e2e/... -v -tags=e2e -timeout=5m || TEST_EXIT=1; \
	kill $$PF_PID 2>/dev/null || true; \
	exit $$TEST_EXIT

# Fully self-contained: create cluster, run tests, delete cluster.
# The cluster is deleted even when tests fail.
test-integration: check-deps
	$(MAKE) kind-up-test
	$(MAKE) _integration-inner || ($(MAKE) kind-down-test; exit 1)
	$(MAKE) kind-down-test

# Test coverage of both modules, merged and filtered the way CI reports it (see
# scripts/coverage.sh). pkg/faketime's tests need Linux on amd64 or arm64, and ptrace. The result
# is in coverage-out/: coverage-summary.md, and coverage-root.out / coverage-faketime.out
# for `go tool cover -html=...`.
coverage:
	go test ./... -count=1 -coverprofile=coverage-root.out -covermode=atomic \
		-coverpkg="$$(PRINT_COVERPKG=root bash scripts/coverage.sh x y z)"
	cd pkg/faketime && go test ./... -count=1 -coverprofile=coverage-faketime.out -covermode=atomic \
		-coverpkg="$$(PRINT_COVERPKG=faketime bash ../../scripts/coverage.sh x y z)"
	bash scripts/coverage.sh coverage-root.out pkg/faketime/coverage-faketime.out coverage-out
	cat coverage-out/coverage-summary.md
