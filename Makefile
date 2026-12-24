INSTALL_DIR ?= $(HOME)/.local/bin
BINARY ?= gtrain
TARGET := $(INSTALL_DIR)/$(BINARY)
MODELS_DIR ?= $(if $(XDG_CONFIG_HOME),$(XDG_CONFIG_HOME),$(HOME)/.config)/gtrain
MODELS := $(MODELS_DIR)/models.yaml

.PHONY: test build install update

test:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi
	go vet ./...
	go test -race -count=1 -timeout 20m ./...

build:
	go build -o ./bin/$(BINARY) ./cmd/train

# Atomic hot-update: build to a temp file in INSTALL_DIR (same filesystem)
# and rename over the target so running gtrain processes keep their old inode
# while subsequent invocations pick up the new binary immediately.
install:
	@mkdir -p "$(INSTALL_DIR)"
	@tmp="$(INSTALL_DIR)/.$(BINARY).tmp.$$$$"; \
	trap 'rm -f "$$tmp"' EXIT; \
	go build -o "$$tmp" ./cmd/train && \
	chmod 0755 "$$tmp" && \
	mv -f "$$tmp" "$(TARGET)" && \
	trap - EXIT && \
	echo "Installed $(TARGET)" && \
	go version -m "$(TARGET)" | grep -E '^	(path|mod|build	vcs)' || true
	@# The model configuration: shipped once, never overwritten.
	@if [ -e "$(MODELS)" ]; then \
		echo "Kept $(MODELS)"; \
		cmp -s config/models.yaml "$(MODELS)" || echo "  (differs from config/models.yaml; diff them to pick up shipped changes)"; \
	else \
		mkdir -p "$(MODELS_DIR)" && cp config/models.yaml "$(MODELS)" && echo "Installed $(MODELS)"; \
	fi

update: test install
