.PHONY: build build-linux-amd64 test smoke-main smoke-freedl smoke-all install uninstall clean legacy-install legacy-uninstall

GO ?= go
PREFIX ?= $(shell brew --prefix 2>/dev/null || echo /usr/local)
BINDIR := $(PREFIX)/bin
OS := $(shell uname -s)

NAME := udl
CMD := ./cmd/udl
OUT := $(CURDIR)/bin/$(NAME)
LEGACY_SCRIPT := $(abspath $(CURDIR)/bin/update-downloads)

VERSION ?= dev
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -X main.version=$(VERSION) -X main.commit=$(COMMIT) -X main.date=$(DATE)

build:
	@mkdir -p "$(CURDIR)/bin"
	@$(GO) build -ldflags "$(LDFLAGS)" -o "$(OUT)" $(CMD)
	@echo "Built -> $(OUT)"

build-linux-amd64:
	@mkdir -p "$(CURDIR)/dist/linux-amd64"
	@CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o "$(CURDIR)/dist/linux-amd64/$(NAME)" $(CMD)
	@echo "Built -> $(CURDIR)/dist/linux-amd64/$(NAME)"

test:
	@$(GO) test ./...

SMOKE_MAIN_ARGS ?=
smoke-main:
	@./bin/smoke-main-udl.sh $(SMOKE_MAIN_ARGS)

SMOKE_ARGS ?=
smoke-freedl:
	@./bin/smoke-freedl-hardening.sh $(SMOKE_ARGS)

smoke-all:
	@./bin/smoke-main-udl.sh $(SMOKE_MAIN_ARGS)
	@./bin/smoke-freedl-hardening.sh $(SMOKE_ARGS)

install: build
	@mkdir -p "$(BINDIR)"
	@cp "$(OUT)" "$(BINDIR)/$(NAME)"
	@chmod +x "$(BINDIR)/$(NAME)"
ifeq ($(OS),Darwin)
	@codesign --force --sign - "$(BINDIR)/$(NAME)" >/dev/null
endif
	@echo "Installed -> $(BINDIR)/$(NAME)"

uninstall:
	@rm -f "$(BINDIR)/$(NAME)"
	@echo "Removed $(BINDIR)/$(NAME)"

legacy-install:
	@mkdir -p "$(BINDIR)"
	@ln -sfn "$(LEGACY_SCRIPT)" "$(BINDIR)/update-downloads"
	@echo "Installed legacy script -> $(BINDIR)/update-downloads -> $(LEGACY_SCRIPT)"

legacy-uninstall:
	@rm -f "$(BINDIR)/update-downloads"
	@echo "Removed $(BINDIR)/update-downloads"

clean:
	@rm -f "$(OUT)"

.PHONY: analyser
analyser:
	cargo build --release --locked --manifest-path tools/rbl-analyse/Cargo.toml
