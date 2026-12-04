.PHONY: build test test-js test-v clean install snapshot docs tidy dashboard fmt vet

# Without the tag's leading v, as goreleaser sets it: output adds its own.
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//' | grep . || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
LDFLAGS  = -X main.version=$(VERSION) -X main.commit=$(COMMIT)

# SQLite is the C library (mattn/go-sqlite3), so builds need cgo and a C
# compiler, and the sqlite_fts5 tag compiles in the full-text search keyword
# recall uses. internal/sqlitedrv refuses to start without it.
export CGO_ENABLED = 1
TAGS = sqlite_fts5

# Generate docs site (required for go:embed in docs/embed.go)
docs:
	go run docs/generate.go

# Build both binaries (generates docs first if dist/ missing)
build: docs
	go build -tags $(TAGS) -ldflags "$(LDFLAGS)" -o bin/shmem ./cmd/shmem
	go build -tags $(TAGS) -ldflags "$(LDFLAGS)" -o bin/shmem-mcp ./cmd/shmem-mcp

# Run all tests (docs first: cli, cmd/shmem and docs go:embed docs/dist,
# which is generated and gitignored, so a fresh clone has nothing to embed)
test: docs
	go test -tags $(TAGS) ./...

# The dashboard's Markdown renderer (needs Node)
test-js:
	node --test 'internal/dashboard/jstest/*.test.js'

# Run tests with verbose output
test-v: docs
	go test -tags $(TAGS) -v ./...

# Clean build artifacts
clean:
	rm -rf bin/ dist/ docs/dist/

# Install binaries to $GOPATH/bin
install: docs
	go install -tags $(TAGS) ./cmd/shmem
	go install -tags $(TAGS) ./cmd/shmem-mcp

# GoReleaser snapshot (local build, no publish). Run it on a Mac: the darwin
# targets need Apple's SDK, and zig (installed into .zig) cross-compiles the
# Linux and Windows ones.
snapshot: docs
	ZIG="$$(bash scripts/install-zig.sh .zig)/zig" goreleaser build --snapshot --clean

# Format all Go code (CI gates on gofmt — run before committing)
fmt:
	gofmt -w .

# Static checks CI runs (vet needs docs/dist for the go:embed packages)
vet: docs
	go vet -tags $(TAGS) ./...

# Tidy dependencies
tidy:
	go mod tidy

# Regenerate the usage dashboard from BigQuery and serve it locally.
# Requires `gcloud auth application-default login` (one-time, see dashboard/README.md).
# --force is required because Evidence 40.x has a peer-dep gap; see dashboard/README.md.
dashboard:
	cd dashboard && [ -d node_modules ] || npm install --force
	cd dashboard && npm run sources && npm run dev
