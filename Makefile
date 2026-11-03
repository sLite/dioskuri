# All Go and RPM build state stays in build/ so nothing outside this
# directory is touched.
VERSION := $(shell sed -n 's/^Version: *//p' packaging/dioskuri.spec)
BUILD := $(CURDIR)/build
SRC := $(BUILD)/dioskuri-$(VERSION)

export GOCACHE := $(BUILD)/go-cache
export GOMODCACHE := $(BUILD)/go-mod
export GOTOOLCHAIN := local
export GOFLAGS := -modcacherw

.PHONY: check test vet binary tarball rpm clean

check: vet test

vet:
	go vet ./...

test:
	go test -race ./...

binary:
	CGO_ENABLED=0 go build -trimpath -ldflags "-X main.version=$(VERSION)-dev" -o $(BUILD)/dioskuri ./cmd/dioskuri

# Source tarball with vendored modules, so rpmbuild needs no network.
tarball:
	rm -rf $(SRC) && mkdir -p $(SRC)
	tar -C $(CURDIR) --exclude=./build -cf - . | tar -C $(SRC) -xf -
	cd $(SRC) && go mod vendor
	mkdir -p $(BUILD)/rpmbuild/SOURCES
	tar -C $(BUILD) -czf $(BUILD)/rpmbuild/SOURCES/dioskuri-$(VERSION).tar.gz dioskuri-$(VERSION)

rpm: tarball
	rpmbuild --define "_topdir $(BUILD)/rpmbuild" -ba packaging/dioskuri.spec
	@ls $(BUILD)/rpmbuild/RPMS/*/dioskuri-*.rpm

clean:
	chmod -R u+w $(BUILD) 2>/dev/null || true
	rm -rf $(BUILD)
