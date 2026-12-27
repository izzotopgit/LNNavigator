VERSION ?= 0.1.0-dev
LDFLAGS := -ldflags "-X main.version=$(VERSION)"

.PHONY: build run test vet clean install

build:
	go build $(LDFLAGS) -o bin/lnn ./cmd/lnn

run: build
	./bin/lnn

test:
	go test ./...

vet:
	go vet ./...

install: build
	install -Dm755 bin/lnn $(DESTDIR)/usr/local/bin/lnn

clean:
	rm -rf bin