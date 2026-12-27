# Leave VERSION empty to use internal/appinfo.Version directly; pass
# VERSION=X.Y.Z to override at link time (e.g. for CI/release builds).
LDFLAGS := $(if $(VERSION),-ldflags "-X github.com/izzotopgit/lnn/internal/appinfo.Version=$(VERSION)")

XDG_DATA_HOME ?= $(HOME)/.local/share

.PHONY: build run test vet clean install install-desktop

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

install-desktop:
	install -Dm644 assets/lnn.desktop $(XDG_DATA_HOME)/applications/lnn.desktop
	install -Dm644 assets/icons/lnn.svg $(XDG_DATA_HOME)/icons/hicolor/scalable/apps/lnn.svg
	install -Dm644 assets/icons/lnn-32.png $(XDG_DATA_HOME)/icons/hicolor/32x32/apps/lnn.png
	install -Dm644 assets/icons/lnn-48.png $(XDG_DATA_HOME)/icons/hicolor/48x48/apps/lnn.png
	install -Dm644 assets/icons/lnn-128.png $(XDG_DATA_HOME)/icons/hicolor/128x128/apps/lnn.png
	install -Dm644 assets/icons/lnn-256.png $(XDG_DATA_HOME)/icons/hicolor/256x256/apps/lnn.png
	-gtk-update-icon-cache -f -t $(XDG_DATA_HOME)/icons/hicolor >/dev/null 2>&1 || true

clean:
	rm -rf bin