.DEFAULT_GOAL := help
.PHONY: help setup build lint fmt test fuzz bench vuln

help: ## List the targets
	@awk -F ':.*## ' '/^[a-z]+:.*## / { printf "%-6s %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

setup: ## Download Go modules and install the git hooks
	go mod download
	pre-commit install

build: ## Build bin/kubebrake
	go build -trimpath -o bin/kubebrake .

lint: ## Check formatting, vet and lint
	golangci-lint fmt --diff
	go vet ./...
	golangci-lint run

fmt: ## Format the code
	golangci-lint fmt

test: ## Run every test with the race detector
	go test -race -count=1 ./...

fuzz: ## Look for input that crashes the check, for 20 seconds
	go test -run='^$$' -fuzz=FuzzCheck -fuzztime=20s ./internal/guard

bench: ## Measure how long one check takes
	go test -run='^$$' -bench=. ./internal/guard

vuln: ## Look for known vulnerabilities in the code and the Go release
	go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
