VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo 0.0.0-dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
LDFLAGS := -s -w \
	-X github.com/swapos-dev/swapos/internal/version.Version=$(VERSION) \
	-X github.com/swapos-dev/swapos/internal/version.Commit=$(COMMIT)

.PHONY: build test vet fmt scan clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/ ./cmd/...

test:
	go test -race ./...

vet:
	go vet ./...

fmt:
	@test -z "$$(gofmt -l .)" || (gofmt -l . && false)

scan:
	gitleaks detect --source . --no-banner --redact

clean:
	rm -rf bin
