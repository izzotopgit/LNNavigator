# Leave VERSION empty to use internal/appinfo.Version directly; pass
# VERSION=X.Y.Z to override at link time (e.g. for CI/release builds).
LDFLAGS := $(if $(VERSION),-ldflags "-X github.com/izzotopgit/lnn/internal/appinfo.Version=$(VERSION)")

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