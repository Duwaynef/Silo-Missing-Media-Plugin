VERSION ?= $(shell sed -n 's/^[[:space:]]*"version": "\([^"]*\)",$$/\1/p' manifest.json)
BINARY := plugin
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build-linux-amd64 build-linux-arm64 build-all test vet checksums clean

build-linux-amd64:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-linux-amd64 .

build-linux-arm64:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-linux-arm64 .

build-all: build-linux-amd64 build-linux-arm64

test:
	go test -race -count=1 ./...

vet:
	go vet ./...

checksums: build-all
	cd dist && sha256sum $(BINARY)-linux-amd64 $(BINARY)-linux-arm64 > checksums.txt

clean:
	rm -rf dist
