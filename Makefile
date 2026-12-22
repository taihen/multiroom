.PHONY: help build test test-race integration vet fmt-check check lint build-all clean

help: ## List all Makefile targets
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "%-14s %s\n", $$1, $$2}'

build: ## Build ./multiroom
	go build -o multiroom ./cmd/multiroom

test: ## Run all tests
	go test ./...

test-race: ## Run tests with race detection
	go test -race ./...

integration: ## Run loopback-multicast integration tests (Linux only)
	go test -race -tags=integration -run TestLoopback ./internal/stream/...

vet: ## Run go vet
	go vet ./...

fmt-check: ## Check formatting with gofmt
	@files=$$(gofmt -l .); \
	if [ -n "$$files" ]; then echo "gofmt needed:"; echo "$$files"; exit 1; fi

lint: ## Run golangci-lint
	golangci-lint run

check: fmt-check vet test ## Format check, vet, and test

build-all: ## Cross-compile the arm64 release target
	GOOS=linux GOARCH=arm64 go build -o multiroom ./cmd/multiroom

clean: ## Remove build artefacts
	rm -f multiroom coverage.out
