# Solti Scheduler monorepo — local check runner.
# Local runnable checks matter more than CI (see README); the GitHub
# Actions workflow (.github/workflows/ci.yml) runs these same targets.

SHELL := /bin/bash

.PHONY: help check vet build test test-integration dashboard dashboard-test strip-audit fmt clean

help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-18s %s\n", $$1, $$2}'

check: fmt vet build test strip-audit dashboard dashboard-test ## All local checks (no docker needed)

fmt: ## Verify gofmt cleanliness
	@out=$$(gofmt -l api cli internal migrations scheduler session-gateway 2>/dev/null); \
	if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	@echo "fmt: clean"

vet: ## go vet across the module graph
	go vet ./...

build: ## go build all components
	go build ./...
	cd sdks/go && go build ./...

test: ## go unit tests (no docker required)
	go test ./...
	cd sdks/go && go test ./...

test-integration: ## Bootstrap + server integration tests against a disposable postgres:18 (docker)
	@bash tools/run-integration.sh

dashboard: ## Build the dashboard (pnpm)
	cd dashboard && pnpm install --frozen-lockfile && pnpm build

dashboard-test: ## Dashboard unit tests (vitest)
	cd dashboard && pnpm install --frozen-lockfile && pnpm test

strip-audit: ## SaaS surface audit (spec §1.1, gate G-STRIP)
	@bash tools/strip-audit.sh

clean: ## Remove build/test artifacts
	go clean -testcache
	rm -rf dashboard/dist dashboard/node_modules/.vite
