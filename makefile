bin/golemmus: bin
	go build -o $@ -v ./cmd/golemmus

bin: 
	mkdir bin

clean:
	rm -Rf bin

.PHONY: clean bin/golemmus
