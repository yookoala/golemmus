bin/golemmings: bin
	go build -o $@ -v ./cmd/golemmings

bin: 
	mkdir bin

clean:
	rm -Rf bin

.PHONY: clean bin/golemmings