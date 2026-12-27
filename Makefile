GO ?= go
GOLANGCI_LINT ?= golangci-lint
NILAWAY ?= nilaway

# Build against the versions in go.mod, not a surrounding go.work.
export GOWORK := off

.DEFAULT_GOAL := check

.PHONY: deps-update tidy tidy-check fmt testdata update-golden build test lint check install

TESTDATA := generate/binding/testdata
TOOLS_BIN := $(CURDIR)/.tools

# Pin the fixture generator to the same protobuf module version as go.mod
# (and the committed golden headers). A newer protoc-gen-go on PATH would only
# change the version comment, but that still fails byte-for-byte golden tests.
PROTOC_GEN_GO_VERSION = $(shell $(GO) list -m -f '{{.Version}}' google.golang.org/protobuf)

# GOPRIVATE skips the module proxy, which lags behind freshly pushed tags.
deps-update: export GOPRIVATE := github.com/go-sphere/*
deps-update:
	$(GO) mod tidy
	$(GO) list -m -f '{{if not (or .Main .Indirect .Replace)}}{{.Path}}{{end}}' all | xargs -r $(GO) get -u
	$(GO) mod tidy

tidy:
	$(GO) mod tidy

# Changes nothing: fails if go.mod or go.sum is not tidy.
tidy-check:
	$(GO) mod tidy -diff

fmt:
	$(GOLANGCI_LINT) fmt --no-config --enable gofmt --enable goimports

# pb/ and gen/ are gitignored and rebuilt here. buf generate must use the pinned
# protoc-gen-go, not whatever happens to be first on PATH.
testdata:
	@mkdir -p $(TESTDATA)/pb $(TOOLS_BIN)
	GOBIN=$(TOOLS_BIN) $(GO) install google.golang.org/protobuf/cmd/protoc-gen-go@$(PROTOC_GEN_GO_VERSION)
	@for p in $(TESTDATA)/proto/*.proto; do \
		name=$$(basename $$p .proto); \
		echo "building $$p -> $(TESTDATA)/pb/$$name.pb"; \
		buf build $(TESTDATA) --path $$p --as-file-descriptor-set \
			-o $(TESTDATA)/pb/$$name.pb || exit 1; \
	done
	PATH="$(TOOLS_BIN):$$PATH" buf generate $(TESTDATA) --template $(TESTDATA)/buf.gen.yaml -o $(TESTDATA)

# Scoped to the binding package: it is the only one that defines -update-golden,
# so passing the flag to ./generate/... would fail the testutil test binary.
update-golden: testdata
	$(GO) test ./generate/binding/ -run TestGolden -update-golden

build:
	$(GO) build ./...

test: testdata
	$(GO) test ./...

lint:
	$(GOLANGCI_LINT) fmt --no-config --enable gofmt --enable goimports --diff
	$(GO) vet ./...
	$(GOLANGCI_LINT) run --no-config
	$(NILAWAY) -include-pkgs="$$($(GO) list -m)" ./...

check: tidy-check lint test

install:
	$(GO) install .
