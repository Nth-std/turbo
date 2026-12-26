VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo dev)
BIN := turbo
LDFLAGS := -s -w -X main.version=$(VERSION)
PLATFORMS := darwin-arm64 darwin-amd64 linux-amd64 linux-arm64

.PHONY: build test dist dist-% clean

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) .

test:
	go vet ./...
	go build ./...

# dist builds release tarballs: dist/turbo-<os>-<arch>.tar.gz
dist: $(PLATFORMS:%=dist-%)

dist-%:
	@mkdir -p dist
	@GOOS=$(word 1,$(subst -, ,$*)) GOARCH=$(word 2,$(subst -, ,$*)) \
		go build -trimpath -ldflags "$(LDFLAGS)" -o dist/turbo-$*/turbo .
	@tar -czf dist/turbo-$*.tar.gz -C dist/turbo-$* turbo
	@rm -rf dist/turbo-$*
	@echo "built dist/turbo-$*.tar.gz"

clean:
	rm -rf dist $(BIN)
