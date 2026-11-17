.PHONY: build test gate install

# install puts the binary at $(DESTDIR)$(BINDIR)/git-slot.
PREFIX ?= $(HOME)/.local
BINDIR ?= $(PREFIX)/bin

build:
	go build -o bin/git-slot ./cmd/git-slot

test:
	go test -race ./...

# gate is the full pre-merge check: format, vet, the race suite, and the
# black-box contract gate against a fresh build.
gate: build
	test -z "$$(gofmt -l .)"
	go vet ./...
	go test -race -count=1 ./...
	bash scripts/check-families.sh
	bash $(HOME)/.agents/skills/agent-cli-design/scripts/verify-cli-contract.sh --profile tests/git-slot.env bin/git-slot

install:
	mkdir -p $(DESTDIR)$(BINDIR)
	go build -o $(DESTDIR)$(BINDIR)/git-slot ./cmd/git-slot
