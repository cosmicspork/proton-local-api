VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
BIN := bin/proton-local-api

.PHONY: all build test test-race lint vuln fmt tidy third-party check clean

all: check build

build:
	go build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/proton-local-api

test:
	go test ./...

test-race:
	go test -race ./...

lint:
	golangci-lint run

vuln:
	govulncheck ./...

fmt:
	golangci-lint fmt

tidy:
	go mod tidy

# The go-proton-api copy is upstream code: vet and race tests only.
third-party:
	cd third_party/go-proton-api && go vet ./... && go test -race ./...

# What CI should run.
check: lint test-race vuln third-party

clean:
	rm -rf bin
