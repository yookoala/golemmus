VERSION_TAG := $(shell git tag --points-at HEAD 2>/dev/null | head -n 1)
COMMIT_HASH := $(shell git rev-parse --short HEAD 2>/dev/null)

bin/golemmus: bin
	go build -ldflags "-X main.versionTag=$(VERSION_TAG) -X main.commitHash=$(COMMIT_HASH)" -o $@ -v ./cmd/golemmus

bin: 
	mkdir bin

clean:
	rm -Rf bin

.PHONY: clean bin/golemmus
