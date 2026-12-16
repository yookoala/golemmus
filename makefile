EXACT_TAG := $(shell git tag --points-at HEAD 2>/dev/null | head -n 1)
BASE_TAG := $(shell git describe --tags --abbrev=0 2>/dev/null)
VERSION_TAG := $(if $(EXACT_TAG),$(EXACT_TAG),$(if $(BASE_TAG),$(BASE_TAG)+,))
COMMIT_HASH := $(shell git rev-parse --short HEAD 2>/dev/null)

all: bin/golemmus bin/golemmus-hub

bin/golemmus: bin
	go build -ldflags "-X main.versionTag=$(VERSION_TAG) -X main.commitHash=$(COMMIT_HASH)" -o $@ -v ./cmd/golemmus

bin/golemmus-hub: bin
	go build -ldflags "-X main.versionTag=$(VERSION_TAG) -X main.commitHash=$(COMMIT_HASH)" -o $@ -v ./cmd/golemmus-hub

bin: 
	mkdir bin

clean:
	rm -f bin/golemmus bin/golemmus-hub

test-specs:
	@echo
	@echo "Model-check TLA+ specifications"
	@echo "-------------"
	bash scripts/test-specs.sh

.PHONY: clean all bin/golemmus bin/golemmus-hub test-specs
