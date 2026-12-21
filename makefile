EXACT_TAG := $(shell git tag --points-at HEAD 2>/dev/null | head -n 1)
BASE_TAG := $(shell git describe --tags --abbrev=0 2>/dev/null)
VERSION_TAG := $(if $(EXACT_TAG),$(EXACT_TAG),$(if $(BASE_TAG),$(BASE_TAG)+,))
COMMIT_HASH := $(shell git rev-parse --short HEAD 2>/dev/null)
GO_TEST_FLAGS ?=

all: bin/golemmus bin/golemmus-hub bin/golemmus-executor

bin/golemmus: bin
	CGO_ENABLED=0 go build -ldflags "-X main.versionTag=$(VERSION_TAG) -X main.commitHash=$(COMMIT_HASH)" -o $@ -v ./cmd/golemmus

bin/golemmus-hub: bin
	CGO_ENABLED=0 go build -ldflags "-X main.versionTag=$(VERSION_TAG) -X main.commitHash=$(COMMIT_HASH)" -o $@ -v ./cmd/golemmus-hub

bin/golemmus-executor: bin
	CGO_ENABLED=0 go build -ldflags "-X main.versionTag=$(VERSION_TAG) -X main.commitHash=$(COMMIT_HASH)" -o $@ -v ./cmd/golemmus-executor

bin: 
	mkdir bin

clean:
	rm -f bin/golemmus bin/golemmus-hub bin/golemmus-executor

test: test-go test-web

test-go:
	@echo
	@echo "Run Go tests"
	@echo "-------------"
	go test $(GO_TEST_FLAGS) ./...

web/node_modules: web/package-lock.json
	npm --prefix web ci
	touch $@

test-web: web/node_modules
	@echo
	@echo "Run Web tests"
	@echo "-------------"
	npm --prefix web test

test-specs:
	@echo
	@echo "Model-check TLA+ specifications"
	@echo "-------------"
	bash scripts/test-specs.sh

.PHONY: clean all bin/golemmus bin/golemmus-hub bin/golemmus-executor test test-go test-web test-specs
