# make            build ./claude-accounts-manager for this machine
# make release    build every platform into dist/ (VERSION=2.0.0 make release)
# make test       run the tests

VERSION ?= dev
LDFLAGS := -s -w -X main.version=$(VERSION)
PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64

.PHONY: build release test clean

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o claude-accounts-manager .

release:
	rm -rf dist && mkdir -p dist
	for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; ext=; [ $$os = windows ] && ext=.exe; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" \
			-o dist/claude-accounts-manager-$$os-$$arch$$ext . || exit 1; \
	done
	cd dist && sha256sum * > SHA256SUMS

test:
	go vet ./...
	go test ./...

clean:
	rm -rf dist claude-accounts-manager
