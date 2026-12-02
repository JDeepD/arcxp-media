BINARY := arcxp-media
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS := -s -w -X github.com/jdeepd/arcxp-media/cmd.Version=$(VERSION)

.PHONY: build linux test vet tidy clean

build:
	go build -ldflags "$(LDFLAGS)" -o bin/$(BINARY) .

linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o bin/$(BINARY)-linux-amd64 .

test:
	go test -race -count=1 ./...

vet:
	go vet ./...

tidy:
	go mod tidy

clean:
	rm -rf bin/
