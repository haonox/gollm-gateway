.PHONY: build test vet

build:
	go build -o bin/gateway ./cmd/gateway

test:
	go test ./...

vet:
	go vet ./...
