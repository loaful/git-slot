.PHONY: build test

build:
	go build -o bin/git-slot ./cmd/git-slot

test:
	go test -race ./...
