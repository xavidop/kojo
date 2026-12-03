# kōjō - one Go module, one binary (cmd/kojo).
# `make all` is what CI runs on every pull request; `make help` lists the rest.

GO ?= go

# The version the binary reports (internal/version), as GoReleaser sets it on a
# release build.
VERSION_PKG := github.com/xavidop/kojo/internal/version
COMMIT := $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -X $(VERSION_PKG).Version=dev -X $(VERSION_PKG).Commit=$(COMMIT) -X $(VERSION_PKG).Date=$(DATE)

CHART := charts/kojo

.PHONY: all build test race vet lint lint-integration fmt tidy vuln check-claims schema schema-check integration conformance e2e record dev-sbx dev-kind dev-down eval helm-lint helm-test docker toolchain site-dev site-build site-linkcheck notices clean help

help: ## Show this help
	@grep -E '^[a-zA-Z0-9_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | \
		awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'

all: fmt vet check-claims schema-check test lint ## What CI runs: fmt, vet, check-claims, schema-check, test and lint

build: ## go build ./... and write the binary to bin/kojo
	@$(GO) build ./...
	@mkdir -p bin
	@CGO_ENABLED=0 $(GO) build -ldflags "$(LDFLAGS)" -o bin/kojo ./cmd/kojo

test: ## go test ./... (unit tests, the surfaces against fakes, and driver conformance on the fake driver)
	@$(GO) test ./...

race: ## go test -race ./...
	@$(GO) test -race ./...

vet: ## go vet ./... (default, integration and e2e build tags)
	@$(GO) vet ./...
	@$(GO) vet -tags integration ./...
	@$(GO) vet -tags e2e ./test/e2e/...

lint: ## golangci-lint run (requires golangci-lint)
	@golangci-lint run

lint-integration: ## golangci-lint with the integration and e2e build tags, for the suites that need Docker, kind, sbx or a running stack
	@golangci-lint run --build-tags integration
	@golangci-lint run --build-tags e2e ./test/e2e/...

fmt: ## Check the tree is gofmt-clean (fails and lists files instead of rewriting them)
	@out=$$(gofmt -l $$(find . -name '*.go' -not -path './site/*' -not -path './.claude/*' -not -path '*/node_modules/*')); \
	if [ -n "$$out" ]; then \
		echo "not gofmt-clean:"; echo "$$out"; exit 1; \
	fi

tidy: ## go mod tidy
	@$(GO) mod tidy

vuln: ## govulncheck, skipping the IDs in .github/govulncheck-ignore (what CI runs)
	@bash .github/scripts/govulncheck.sh

check-claims: ## Fail if the README or the docs name a kojo command the CLI does not have, or leave one undocumented
	@bash .github/scripts/check_docs_claims.sh

CONFIG_PAGE := site/src/pages/docs/config-reference.md

schema: ## Regenerate schemas/*.json and the config reference page from the Go structs
	@$(GO) run ./schemas/gen schemas $(CONFIG_PAGE)

schema-check: ## Fail if the committed schemas or the config reference page differ from what `make schema` generates
	@tmp=$$(mktemp -d); trap 'rm -rf "$$tmp"' EXIT; \
	mkdir -p "$$tmp/schemas"; \
	$(GO) run ./schemas/gen "$$tmp/schemas" "$$tmp/config-reference.md" || exit 1; \
	stale=0; \
	for f in "$$tmp"/schemas/*.json; do \
		diff -u "schemas/$$(basename "$$f")" "$$f" || stale=1; \
	done; \
	for f in schemas/*.json; do \
		[ -f "$$tmp/schemas/$$(basename "$$f")" ] || { echo "$$f is committed but no longer generated"; stale=1; }; \
	done; \
	diff -u "$(CONFIG_PAGE)" "$$tmp/config-reference.md" || stale=1; \
	if [ "$$stale" -ne 0 ]; then echo "schemas are stale: run make schema and commit the result"; exit 1; fi; \
	echo "schema-check: schemas/ and $(CONFIG_PAGE) are up to date"

integration: ## go test -tags integration ./... against a throwaway Postgres with pgvector (scripts/integration.sh; needs Docker)
	@bash scripts/integration.sh

# DRIVER picks the sandbox driver the conformance suite runs against. Empty
# is the fake driver, which needs nothing. docker, k8s, sbx and e2b build
# with -tags integration and need the real thing: a Docker daemon, the
# dev-kind cluster, the sbx CLI on a host with hardware virtualization, or an
# E2B-compatible service (E2B_API_KEY).
DRIVER ?= fake

conformance: ## Driver conformance suite on the fake driver, or DRIVER=docker|k8s|sbx|e2b for a real one (scripts/conformance.sh)
	@bash scripts/conformance.sh $(DRIVER)

e2e: ## End-to-end scenarios of test/e2e against the running dev stack (make dev-sbx or make dev-kind first; scripts/e2e.sh)
	@bash scripts/e2e.sh

# The skill evals run in the kojo process itself (--local): every fixture of
# evals/fixtures, an in-memory store, no forge, and the mock model provider
# replaying testdata/recordings/evals. They need Docker for the sandboxes.
# SKILL limits the run to one skill. EVAL_ARGS is passed to `kojo eval`.
EVAL_CONFIG := evals/kojo.eval.yaml
RECORD_CONFIG := evals/kojo.record.yaml
SKILL ?=
EVAL_ARGS ?=

eval: build ## kojo eval --all --local with recorded models (evals/kojo.eval.yaml); SKILL=<name> for one skill; exits 1 below the pass rate
	@./bin/kojo eval $(if $(SKILL),$(SKILL),--all) --local -f $(EVAL_CONFIG) $(EVAL_ARGS)

record: build ## Run the evals against the LIVE model (needs ANTHROPIC_API_KEY, costs money) and write its answers to out/recordings/evals/recorded/: review them, then move them into testdata/recordings/evals/
	@[ -n "$$ANTHROPIC_API_KEY" ] || { echo "record: ANTHROPIC_API_KEY is not set: recording calls the real model"; exit 1; }
	@mkdir -p out/recordings/evals
	@KOJO_LIVE_MODELS=1 KOJO_RECORD=1 ./bin/kojo eval $(if $(SKILL),$(SKILL),--all) --local -f $(RECORD_CONFIG) --min-pass-rate 0 $(EVAL_ARGS)
	@echo "record: the answers are under out/recordings/evals/recorded/. Read them (no key or token may be in one), then move what you keep into testdata/recordings/evals/."

dev-sbx: ## Local stack with Forgejo, the Slack mock and mock models: kōjō on the host with sbx sandboxes, or all in compose on the docker driver (scripts/dev-sbx.sh)
	@bash scripts/dev-sbx.sh

dev-kind: ## Local stack on kind: test/kind/up.sh, then the local chart with Forgejo, the Slack mock and mock models (scripts/dev-kind.sh)
	@bash scripts/dev-kind.sh

dev-down: ## Stop both local stacks and delete their data (compose volumes, the kind cluster)
	@bash scripts/dev-sbx.sh --down
	@bash scripts/dev-kind.sh --down

# ci/*-values.yaml are the releases chart-testing installs; ci/render/ holds
# the ones a plain kind cluster cannot run, which are linted and rendered only.
helm-lint: ## helm lint the chart with every values file under ci/, check the vendored Agent Sandbox release, validate the kojo.yaml it renders with the binary, and run the rendering tests (test/chart)
	@command -v helm >/dev/null || { echo "helm is not installed"; exit 1; }
	@bash scripts/vendor-agent-sandbox.sh --check
	@helm lint --strict $(CHART)
	@for f in $(CHART)/ci/*-values.yaml $(CHART)/ci/render/*-values.yaml; do \
		echo "==> helm lint -f $$f"; \
		helm lint --strict $(CHART) -f $$f || exit 1; \
		helm template kojo $(CHART) --namespace kojo -f $$f >/dev/null || exit 1; \
	done
	@bash scripts/helm-config-check.sh
	@$(GO) test -count=1 ./test/chart/

helm-test: ## Install the chart on a kind cluster with chart-testing (scripts/helm-test.sh: kind, docker, ct in a container)
	@bash scripts/helm-test.sh

docker: ## Build the container image locally (ghcr.io/xavidop/kojo:dev) from a linux build of the binary
	@bash scripts/docker-build.sh

toolchain: ## Build the sandbox toolchain image locally (ghcr.io/xavidop/kojo-toolchain:dev) and smoke-test it (scripts/toolchain-build.sh)
	@bash scripts/toolchain-build.sh

site-dev: ## Run the docs site dev server (Node 26 via nvm)
	@bash -lc 'source "$$HOME/.nvm/nvm.sh" && nvm use 26 && cd site && npm install && npm run dev'

site-build: ## Build the docs site (Node 26 via nvm)
	@bash -lc 'source "$$HOME/.nvm/nvm.sh" && nvm use 26 && cd site && npm install && npm run build'

site-linkcheck: ## Build the docs site and check for broken internal links (Node 26 via nvm)
	@bash -lc 'source "$$HOME/.nvm/nvm.sh" && nvm use 26 && cd site && npm install && npm run build && npm run linkcheck'

notices: ## Regenerate THIRD_PARTY_LICENSES.csv and THIRD_PARTY_NOTICES.md (go-licenses on cmd/kojo)
	@bash scripts/notices.sh

clean: ## Remove build artifacts
	@rm -rf dist bin completions cmd/kojo/kojo site/dist site/.astro .kojo out
