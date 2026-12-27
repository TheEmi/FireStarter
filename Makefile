BIN := bin/firestarter
AGENT := bin/firestarter-agent
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT := $(shell git rev-parse --verify -q HEAD 2>/dev/null)
GOBUILD := CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags "-s -w"

.PHONY: build test install clean
# The guest agent (shell into microVMs) is copied into microVM root
# filesystems, so it is static and built for the host architecture.
build:
	CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=$(VERSION) -X main.commit=$(COMMIT)" -o $(BIN) ./cmd/firestarter
	$(GOBUILD) -o $(AGENT) ./cmd/firestarter-agent

test:
	go vet ./... && go test ./...

# Full host setup (packages, Firecracker, kraft, kernel, Docker, service): see deploy/install.sh.
install: build
	./deploy/install.sh --binary $(BIN)

clean:
	rm -rf bin
