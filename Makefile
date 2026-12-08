OSES := darwin linux windows

.PHONY: generate vet test bench cover fuzz vuln licenses lint tidy release

# Nothing is generated yet; the organization's CI runs it and checks the tree
# is unchanged.
generate:
	go generate ./...

# vet each platform the module is used on, as its callers' builds will.
vet:
	@for os in $(OSES); do GOOS=$$os go vet ./... || exit 1; done

test:
	go test -race ./...

bench:
	go test -run '^$$' -bench . -benchmem ./...

cover:
	go test -cover ./...

# Every fuzz target, each for FUZZTIME (a minute by default).
FUZZTIME ?= 1m
fuzz:
	@for f in $$(go test -list '^Fuzz' . | grep '^Fuzz'); do \
		go test -run '^$$' -fuzz "^$$f\$$" -fuzztime $(FUZZTIME) . || exit 1; \
	done

# Needs the network, for the vulnerability database.
vuln:
	govulncheck ./...

LICENSES_ALLOWED := Apache-2.0,BSD-2-Clause,BSD-3-Clause,ISC,MIT

# The organization's own modules are not third parties: their license is
# LICENSE.
OWN := github.com/smartcard-go

# Every dependency's license must be one this project may ship under.
licenses:
	@tool=$$(go tool -modfile=tools/go.mod -n go-licenses); \
	for os in $(OSES); do \
		GOOS=$$os GOARCH=amd64 $$tool check ./... --ignore $(OWN) --allowed_licenses=$(LICENSES_ALLOWED) || exit 1; \
	done

lint:
	golangci-lint run ./...

tidy:
	go mod tidy
	cd tools && go mod tidy

# Tag the next version on main and push it, which starts the release workflow.
# BUMP is next (the default: what svu works out from the commits, at least a
# patch), or patch, minor or major. The tag is lightweight, so it carries no
# tagger name or address.
BUMP ?= next

release:
	@test "$$(git branch --show-current)" = main || { echo "release from main" >&2; exit 1; }
	@test -z "$$(git status --porcelain)" || { echo "the working tree has changes" >&2; exit 1; }
	@git fetch --quiet --tags origin main
	@test "$$(git rev-parse HEAD)" = "$$(git rev-parse origin/main)" || { echo "main differs from origin/main: pull or push first" >&2; exit 1; }
	@tag=$$(go tool -modfile=tools/go.mod svu $(BUMP)) && \
	echo "tagging $$tag at $$(git rev-parse --short HEAD)" && \
	git tag "$$tag" && git push origin "$$tag"
