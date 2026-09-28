.PHONY: build test test-v clean install snapshot docs tidy dashboard fmt vet

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS  = -X main.version=$(VERSION) -X main.commit=$(COMMIT)

# Generate docs site (required for go:embed in docs/embed.go)
docs:
	go run docs/generate.go

# Build both binaries (generates docs first if dist/ missing)
build: docs
	go build -ldflags "$(LDFLAGS)" -o bin/shmem ./cmd/shmem
	go build -ldflags "$(LDFLAGS)" -o bin/shmem-mcp ./cmd/shmem-mcp

# Run all tests (docs first: cli, cmd/shmem and docs go:embed docs/dist,
# which is generated and gitignored, so a fresh clone has nothing to embed)
test: docs
	go test ./...

# Run tests with verbose output
test-v: docs
	go test -v ./...

# Clean build artifacts
clean:
	rm -rf bin/ dist/ docs/dist/

# Install binaries to $GOPATH/bin
install: docs
	go install ./cmd/shmem
	go install ./cmd/shmem-mcp

# GoReleaser snapshot (local build, no publish)
snapshot: docs
	goreleaser build --snapshot --clean

# Format all Go code (CI gates on gofmt — run before committing)
fmt:
	gofmt -w .

# Static checks CI runs (vet needs docs/dist for the go:embed packages)
vet: docs
	go vet ./...

# Tidy dependencies
tidy:
	go mod tidy

# Regenerate the usage dashboard from BigQuery and serve it locally.
# Requires `gcloud auth application-default login` (one-time, see dashboard/README.md).
# --force is required because Evidence 40.x has a peer-dep gap; see dashboard/README.md.
dashboard:
	cd dashboard && [ -d node_modules ] || npm install --force
	cd dashboard && npm run sources && npm run dev
