.PHONY: build test vet fmt install release clean verify verify-full verify-ci lint doctor hooks

VERSION ?= $(shell node -p "require('./package.json').version" 2>/dev/null || echo 0.1.0)
LDFLAGS := -s -w -X github.com/lifan-builds/quotaswitch/internal/cli.Version=$(VERSION)
PREFIX ?= $(shell [ -d /opt/homebrew/bin ] && echo /opt/homebrew || echo $(HOME)/.local)
BINARY := bin/quotaswitch
HARNESS := go run ./cmd/harness

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/quotaswitch

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

verify:
	$(HARNESS) verify --profile fast

verify-full:
	$(HARNESS) verify --profile full

verify-ci:
	$(HARNESS) verify --profile ci

lint:
	$(HARNESS) lint

doctor:
	$(HARNESS) doctor

hooks:
	$(HARNESS) install-hooks

install:
	mkdir -p $(PREFIX)/bin
	@tmp="$$(mktemp "$(PREFIX)/bin/.quotaswitch.install.XXXXXX")" && \
		tmp_link="$$(mktemp -u "$(PREFIX)/bin/.agy-auth.install.XXXXXX")" && \
		trap 'rm -f "$$tmp" "$$tmp_link"' EXIT && \
		go build -trimpath -ldflags "$(LDFLAGS)" -o "$$tmp" ./cmd/quotaswitch && \
		chmod 0755 "$$tmp" && \
		mv -f "$$tmp" "$(PREFIX)/bin/quotaswitch" && \
		ln -s quotaswitch "$$tmp_link" && \
		mv -f "$$tmp_link" "$(PREFIX)/bin/agy-auth"
	@QUOTASWITCH_NO_UPDATE_CHECK=1 "$(PREFIX)/bin/quotaswitch" service restart --if-loaded --binary "$(PREFIX)/bin/quotaswitch"

release:
	@echo "git tag v$(VERSION) && git push origin v$(VERSION)"

clean:
	rm -rf bin dist *.tgz
