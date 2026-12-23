PROJECT_NAME := $(shell sed -n 's/^project_name:[[:space:]]*//p' IDEA.md 2>/dev/null | head -n1 | tr -d '[:space:]')
ifeq ($(PROJECT_NAME),)
PROJECT_NAME := $(shell git remote get-url origin 2>/dev/null | sed -E 's|.*/([^/]+)$$|\1|; s|\.git$$||' || basename "$(CURDIR)")
endif
PROJECT_ORG := $(shell sed -n 's/^project_org:[[:space:]]*//p' IDEA.md 2>/dev/null | head -n1 | tr -d '[:space:]')
ifeq ($(PROJECT_ORG),)
PROJECT_ORG := $(shell git remote get-url origin 2>/dev/null | sed -E 's|.*/([^/]+)/[^/]+(\.git)?$$|\1|' || basename "$(dir $(CURDIR))")
endif
INTERNAL_NAME := $(shell sed -n 's/^internal_name:[[:space:]]*//p' IDEA.md 2>/dev/null | head -n1 | tr -d '[:space:]')
ifeq ($(INTERNAL_NAME),)
INTERNAL_NAME := $(PROJECT_NAME)
endif
VERSION ?= $(shell value=; [ -r release.txt ] && value=$$(tr -d '[:space:]' < release.txt); if [ -n "$$value" ]; then echo "$$value"; else git rev-parse --short=7 HEAD 2>/dev/null || echo devel; fi)
BUILD_EPOCH := $(shell date -u +%s)
BUILD_DATE := $(shell date -u -d @$(BUILD_EPOCH) +"%Y-%m-%dT%H:%M:%SZ")
COMMIT_ID := $(shell git rev-parse --short=7 HEAD 2>/dev/null || echo N/A)
OFFICIAL_SITE := $(shell [ -f site.txt ] && cat site.txt || echo "$${OFFICIAL_SITE:-}")
LDFLAGS := -s -w -X 'main.Version=$(VERSION)' -X 'main.CommitID=$(COMMIT_ID)' -X 'main.BuildEpoch=$(BUILD_EPOCH)' -X 'main.OfficialSite=$(OFFICIAL_SITE)'
DEBUG_LDFLAGS := -X 'main.Version=$(VERSION)' -X 'main.CommitID=$(COMMIT_ID)' -X 'main.BuildEpoch=$(BUILD_EPOCH)' -X 'main.OfficialSite=$(OFFICIAL_SITE)'
DEBUG_GCFLAGS := all=-N -l
TMP_ROOT ?= $(if $(TMPDIR),$(TMPDIR),$(HOME)/.local/tmp)
PROJECT_TMP_DIR := $(TMP_ROOT)/$(PROJECT_ORG)/$(INTERNAL_NAME)
BINDIR ?= $(PROJECT_TMP_DIR)/go/bin
RELDIR ?= $(PROJECT_TMP_DIR)/go/release
PLATFORMS ?= linux/amd64,linux/arm64,darwin/amd64,darwin/arm64,windows/amd64,windows/arm64,freebsd/amd64,freebsd/arm64
REGISTRY ?= ghcr.io/$(PROJECT_ORG)/$(PROJECT_NAME)
DOCKER_PLATFORM ?= linux/$(shell uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
GO_CACHE ?= $(PROJECT_TMP_DIR)/go/mod
GO_BUILD ?= $(PROJECT_TMP_DIR)/go/build
DOCKER_MEM ?= 8g
DOCKER_CPUS ?= 2
DOCKER_CPU_SHARES ?= 256
DOCKER_TIMEOUT ?= 3600
GO_DOCKER_RUN := timeout -k 30 $(DOCKER_TIMEOUT) docker run --rm --no-healthcheck --name $(PROJECT_NAME)-$$(head -c6 /dev/urandom | od -An -tx1 | tr -d ' \n' | cut -c1-8) --memory=$(DOCKER_MEM) --cpus=$(DOCKER_CPUS) --cpu-shares=$(DOCKER_CPU_SHARES) -v "$(PWD):/app" -v "$(PROJECT_TMP_DIR):$(PROJECT_TMP_DIR)" -v "$(PROJECT_TMP_DIR):/tmp/$(PROJECT_ORG)/$(INTERNAL_NAME)" -v "$(GO_CACHE):/usr/local/share/go/pkg/mod" -v "$(GO_BUILD):/usr/local/share/go/cache" -w /app -e CGO_ENABLED=0 -e GOFLAGS=-buildvcs=false -e GOMODCACHE=/usr/local/share/go/pkg/mod -e GOCACHE=/usr/local/share/go/cache -e TMPDIR="/tmp/$(PROJECT_ORG)/$(INTERNAL_NAME)/runs" -e XDG_CACHE_HOME=/usr/local/share/go/cache/xdg -e GOTMPDIR=/usr/local/share/go/cache/tmp
GO_DOCKER := $(GO_DOCKER_RUN) casjaysdev/go:latest

.DEFAULT_GOAL := help
.PHONY: build test release docker clean help

build: clean
	@mkdir -p "$(PROJECT_TMP_DIR)/runs" "$(BINDIR)" "$(RELDIR)" "$(GO_CACHE)" "$(GO_BUILD)/xdg" "$(GO_BUILD)/tmp"
	@$(GO_DOCKER_RUN) -e BUILD_LDFLAGS="$(DEBUG_LDFLAGS)" -e BUILD_GCFLAGS="$(DEBUG_GCFLAGS)" casjaysdev/go:latest sh -c 'set -e; go mod tidy; go mod download; GOOS=$$(go env GOOS) GOARCH=$$(go env GOARCH) go build -buildvcs=false -gcflags "$$BUILD_GCFLAGS" -ldflags "$$BUILD_LDFLAGS" -o $(BINDIR)/$(PROJECT_NAME) ./src; if [ -d src/client ]; then GOOS=$$(go env GOOS) GOARCH=$$(go env GOARCH) go build -buildvcs=false -gcflags "$$BUILD_GCFLAGS" -ldflags "$$BUILD_LDFLAGS" -o $(BINDIR)/$(PROJECT_NAME)-cli ./src/client; fi; for platform in $$(echo "$(PLATFORMS)" | tr "," " "); do OS=$${platform%/*}; ARCH=$${platform#*/}; EXT=""; if [ "$$OS" = windows ]; then EXT=.exe; fi; GOOS=$$OS GOARCH=$$ARCH go build -buildvcs=false -gcflags "$$BUILD_GCFLAGS" -ldflags "$$BUILD_LDFLAGS" -o $(BINDIR)/$(PROJECT_NAME)-$$OS-$$ARCH$$EXT ./src; if [ -d src/client ]; then GOOS=$$OS GOARCH=$$ARCH go build -buildvcs=false -gcflags "$$BUILD_GCFLAGS" -ldflags "$$BUILD_LDFLAGS" -o $(BINDIR)/$(PROJECT_NAME)-cli-$$OS-$$ARCH$$EXT ./src/client; fi; done'

test:
	@mkdir -p "$(GO_CACHE)" "$(GO_BUILD)/xdg" "$(GO_BUILD)/tmp" "$(PROJECT_TMP_DIR)/runs"
	@$(GO_DOCKER) sh -c 'set -e; go mod download; covdir=$$(mktemp -d "$${TMPDIR}/$(INTERNAL_NAME)-XXXXXX"); trap "rm -r -- $$covdir" EXIT; covdata=$$covdir/data; mkdir -p "$$covdata"; chmod 0711 "$$covdir"; go vet ./...; staticcheck ./...; GOMEMLIMIT=4GiB govulncheck ./...; if ls tests/*.sh >/dev/null 2>&1; then shellcheck tests/*.sh; shfmt -d -i 2 -ci tests/*.sh; fi; TMPDIR="$$covdir" go test -cover ./... -args -test.gocoverdir="$$covdata"; go test -tags gui ./src/client; go tool covdata textfmt -i="$$covdata" -o="$$covdir/coverage.out"; coverage=$$(go tool cover -func="$$covdir/coverage.out" | grep "^total:" | grep -oE "[0-9]+([.][0-9]+)?%" | tr -d "%"); echo "Coverage: $$coverage%"; awk -v coverage="$$coverage" "BEGIN { if (coverage+0 < 60) exit 1 }"'
	@./tests/run_tests.sh

release:
	@mkdir -p "$(PROJECT_TMP_DIR)/runs" "$(RELDIR)" "$(GO_CACHE)" "$(GO_BUILD)/xdg" "$(GO_BUILD)/tmp"
	@$(GO_DOCKER_RUN) -e BUILD_LDFLAGS="$(LDFLAGS)" casjaysdev/go:latest sh -c 'set -e; find "$(RELDIR)" -mindepth 1 -maxdepth 1 -exec rm -r -- {} +; go mod tidy; go mod download; for platform in $$(echo "$(PLATFORMS)" | tr "," " "); do OS=$${platform%/*}; ARCH=$${platform#*/}; EXT=""; if [ "$$OS" = windows ]; then EXT=.exe; fi; GOOS=$$OS GOARCH=$$ARCH go build -buildvcs=false -trimpath -ldflags "$$BUILD_LDFLAGS" -o $(RELDIR)/$(PROJECT_NAME)-$$OS-$$ARCH$$EXT ./src; if [ -d src/client ]; then GOOS=$$OS GOARCH=$$ARCH go build -buildvcs=false -trimpath -ldflags "$$BUILD_LDFLAGS" -o $(RELDIR)/$(PROJECT_NAME)-cli-$$OS-$$ARCH$$EXT ./src/client; fi; done; printf "%s\\n" "$(VERSION)" > $(RELDIR)/version.txt; tar --exclude=".git" --exclude=".github" --exclude=".gitea" --exclude=".forgejo" --exclude="$(BINDIR)" --exclude="$(RELDIR)" -czf $(RELDIR)/$(PROJECT_NAME)-$(VERSION)-source.tar.gz .; cd $(RELDIR); files="$$(ls)"; sha256sum $$files > sha256.txt; sha512sum $$files > sha512.txt'

docker:
	@docker buildx create --name multiarch-builder --use 2>/dev/null || docker buildx use multiarch-builder
	@docker buildx build -f docker/Dockerfile --platform $(DOCKER_PLATFORM) --build-arg VERSION="$(VERSION)" --build-arg BUILD_DATE="$(BUILD_DATE)" --build-arg BUILD_EPOCH="$(BUILD_EPOCH)" --build-arg COMMIT_ID="$(COMMIT_ID)" --build-arg OFFICIAL_SITE="$(OFFICIAL_SITE)" -t $(REGISTRY):$(VERSION) -t $(REGISTRY):latest --load .

clean:
	@mkdir -p "$(PROJECT_TMP_DIR)/go"
	@if [ -d "$(BINDIR)" ]; then rm -r -- "$(BINDIR)"; fi
	@if [ -d "$(RELDIR)" ]; then rm -r -- "$(RELDIR)"; fi

help:
	@echo "Targets:"
	@echo "  build    Debug binaries for all 8 platforms to $(BINDIR)/"
	@echo "  test     Lint, vulnerability scan, unit tests, coverage and binary checks"
	@echo "  release  Production binaries, source archive and checksums to $(RELDIR)/"
	@echo "  docker   Build the host-platform image locally (no push)"
	@echo "  clean    Remove $(BINDIR)/ and $(RELDIR)/"
	@echo "  help     List targets (default)"
