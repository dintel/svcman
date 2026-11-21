VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

GOARCH ?= $(shell go env GOARCH)
PKG := svcman_linux_$(GOARCH)

.PHONY: build test lint package

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/svcman ./cmd/svcman

# release archive: build/svcman_linux_<arch>.tar.gz with the binary, unit and example config
package:
	rm -rf build/$(PKG) && mkdir -p build/$(PKG)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -trimpath -ldflags "$(LDFLAGS)" -o build/$(PKG)/svcman ./cmd/svcman
	cp dist/svcman.service dist/config.example.yaml README.md build/$(PKG)/
	tar -C build -czf build/$(PKG).tar.gz $(PKG)

test:
	go test ./...

lint:
	golangci-lint run ./...
