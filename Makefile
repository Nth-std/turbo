VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo dev)
BIN := turbo
LDFLAGS := -s -w -X main.version=$(VERSION)
PLATFORMS := darwin-arm64 darwin-amd64 linux-amd64 linux-arm64 windows-amd64 windows-arm64

.PHONY: build test dist dist-% clean

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) .

test:
	go vet ./...
	go build ./...

# dist builds release archives: dist/turbo-<os>-<arch>.tar.gz (.zip for windows)
dist: $(PLATFORMS:%=dist-%)

dist-%:
	@mkdir -p dist
	@os=$(word 1,$(subst -, ,$*)); arch=$(word 2,$(subst -, ,$*)); \
	if [ "$$os" = "windows" ]; then out=turbo.exe; else out=turbo; fi; \
	GOOS=$$os GOARCH=$$arch go build -trimpath -ldflags "$(LDFLAGS)" -o dist/turbo-$*/$$out . ; \
	if [ -f dist/turbo-$*/turbo.exe ]; then \
		zip -qj dist/turbo-$*.zip dist/turbo-$*/turbo.exe; \
	else \
		tar -czf dist/turbo-$*.tar.gz -C dist/turbo-$* turbo; \
	fi; \
	rm -rf dist/turbo-$*; \
	echo "built dist/turbo-$*"

clean:
	rm -rf dist $(BIN)
