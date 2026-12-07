BINARY := aqbot-cli
PKG := ./cmd/aqbot-cli
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/AstroQore/aqbot-cli/internal/app.Version=$(VERSION)
DIST_DIR := dist

PLATFORMS := \
	darwin/amd64 \
	darwin/arm64 \
	linux/amd64 \
	linux/arm64 \
	windows/amd64 \
	windows/arm64

.PHONY: test build dist clean

test:
	go vet ./...
	go test -v ./...

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) $(PKG)

dist:
	@rm -rf $(DIST_DIR)
	@mkdir -p $(DIST_DIR)
	@for plat in $(PLATFORMS); do \
		os=$${plat%/*}; \
		arch=$${plat#*/}; \
		ext=""; \
		if [ "$$os" = "windows" ]; then ext=".exe"; fi; \
		out="$(DIST_DIR)/$(BINARY)_$${os}_$${arch}$${ext}"; \
		echo "Building $$out (version=$(VERSION))"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o "$$out" $(PKG) || exit 1; \
	done
	@cd $(DIST_DIR) && ( \
		if command -v sha256sum >/dev/null 2>&1; then \
			sha256sum $(BINARY)_* > SHA256SUMS; \
		else \
			shasum -a 256 $(BINARY)_* > SHA256SUMS; \
		fi \
	)
	@cat $(DIST_DIR)/SHA256SUMS

clean:
	rm -rf $(BINARY) $(DIST_DIR)
