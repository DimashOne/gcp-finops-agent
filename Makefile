BINARY := bin/gcp-finops

.PHONY: build test vet run mcp clean

build:
	go build -o $(BINARY) ./cmd/gcp-finops

test:
	go test -race -count=1 ./...

vet:
	go vet ./...

run: build
	./$(BINARY) serve --addr 127.0.0.1:8080

mcp: build
	./$(BINARY) mcp --transport stdio

clean:
	rm -rf bin
