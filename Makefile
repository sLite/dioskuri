# All Go and RPM build state stays in build/ so nothing outside this
# directory is touched.
NAME := dioskuri
VERSION := $(shell sed -n 's/^Version: *//p' packaging/dioskuri.spec)
BUILD := $(CURDIR)/build
SRC := $(BUILD)/dioskuri-$(VERSION)

export GOCACHE := $(BUILD)/go-cache
export GOMODCACHE := $(BUILD)/go-mod
export GOTOOLCHAIN := local
export GOFLAGS := -modcacherw

# `make publish` uploads the RPM to the Gitea RPM registry of the infra
# organization. GITEA_PACKAGES_TOKEN (a Gitea token with package: write) comes
# from the environment, for example a CI secret, or else from the git-ignored
# .env file (see .env.example).
ifndef GITEA_PACKAGES_TOKEN
-include .env
endif
export GITEA_PACKAGES_TOKEN
GITEA_PACKAGES_URL ?= https://git.apps.local.slite.org/api/packages/infra/rpm/upload

.PHONY: check test vet binary tarball rpm publish clean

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
	tar -C $(CURDIR) --exclude=./build --exclude=./.env -cf - . | tar -C $(SRC) -xf -
	cd $(SRC) && go mod vendor
	mkdir -p $(BUILD)/rpmbuild/SOURCES
	tar -C $(BUILD) -czf $(BUILD)/rpmbuild/SOURCES/dioskuri-$(VERSION).tar.gz dioskuri-$(VERSION)

rpm: tarball
	rpmbuild --define "_topdir $(BUILD)/rpmbuild" -ba packaging/dioskuri.spec
	@ls $(BUILD)/rpmbuild/RPMS/*/dioskuri-*.rpm

# The token is passed to curl on stdin, never on its command line.
publish: rpm
	@test -n "$$GITEA_PACKAGES_TOKEN" || { echo "GITEA_PACKAGES_TOKEN is not set; see .env.example" >&2; exit 1; }
	@set -e; rpms=$$(ls $(BUILD)/rpmbuild/RPMS/*/$(NAME)-$(VERSION)-*.rpm); \
	if [ $$(printf '%s\n' "$$rpms" | wc -l) -ne 1 ]; then echo "Expected one $(NAME)-$(VERSION) RPM, found: $$rpms" >&2; exit 1; fi; \
	echo "Uploading $$(basename "$$rpms") to $(GITEA_PACKAGES_URL)"; \
	printf 'Authorization: token %s\n' "$$GITEA_PACKAGES_TOKEN" \
		| curl --fail-with-body --silent --show-error --header @- --upload-file "$$rpms" "$(GITEA_PACKAGES_URL)"; \
	echo "Published $$(basename "$$rpms")"

clean:
	chmod -R u+w $(BUILD) 2>/dev/null || true
	rm -rf $(BUILD)
