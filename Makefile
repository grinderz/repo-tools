MAKEFLAGS += --warn-undefined-variables

.ONESHELL:
.SHELLFLAGS := -o errtrace -o pipefail -o noclobber -o errexit -o nounset -c
SHELL := bash

# pinned; `go run` fetches the exact version on demand
GO_GOLANGCI_LINT_VERSION ?= 2.16.0
GO_GOLANGCI_LINT_TIMEOUT ?= 10m
PRE_COMMIT_VERSION ?= 4.7

GO_GOLANGCI_LINT_CMD ?= go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v$(GO_GOLANGCI_LINT_VERSION)
PRE_COMMIT ?= uvx pre-commit@$(PRE_COMMIT_VERSION)
SHELLCHECK_EXCLUDE := -path ./.git -o -path ./artifacts
GO_MOD_ID := github.com/grinderz/repo-tools
GO_LINE_LENGTH ?= 120

# test
GO_GOTESTSUM_VERSION ?= 1.13.0
GO_GOTESTSUM_ARGS ?= --format testname
GO_GOTESTSUM_CMD ?= go run gotest.tools/gotestsum@v$(GO_GOTESTSUM_VERSION) $(GO_GOTESTSUM_ARGS) --
GO_TEST_CMD ?= $(GO_GOTESTSUM_CMD)
GO_TEST_COVERAGE_EXCLUDE ?= (_mock\.go|\/testmocks\/|\.pb\.go)
GO_TEST_COVERAGE_THRESHOLD ?= 0
GO_TEST_REPEAT_COUNT ?= 2
# on: a random order per pass, the seed is printed on failure and can be
# passed back here to reproduce it
GO_TEST_SHUFFLE ?= on
# build tags for the tests, space or comma separated. A repeated -tags flag
# replaces the earlier one, so all tags are joined into a single flag here and
# test.coverage adds its own tag to the list instead of passing a second flag
GO_TEST_TAGS ?=
go-empty :=
go-space := $(go-empty) $(go-empty)
go-comma := ,
GO_TEST_TAGS_FLAG = $(if $(strip $(GO_TEST_TAGS)),-tags=$(subst $(go-space),$(go-comma),$(strip $(subst $(go-comma),$(go-space),$(GO_TEST_TAGS)))))

# the golang image test.docker runs in; the tests need nothing but go and git
GO_DOCKER_GO_VERSION ?= 1.27
GO_DOCKER_DEBIAN_VERSION ?= trixie
GO_DOCKER_IMAGE ?= golang:$(GO_DOCKER_GO_VERSION)-$(GO_DOCKER_DEBIAN_VERSION)
# runs before make inside the container
GO_DOCKER_SETUP_CMD ?= :
# named volumes: without them every run downloads the modules and rebuilds all
GO_DOCKER_MOD_CACHE_VOLUME ?= repo-tools-go-mod-cache
GO_DOCKER_BUILD_CACHE_VOLUME ?= repo-tools-go-build-cache

ARTIFACTS_DIR ?= artifacts
BIN ?= $(ARTIFACTS_DIR)/rt

ARGS ?=


.DEFAULT_GOAL := help


##@ General


.PHONY: help
help: ## Display this help screen
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} \
		/^[a-zA-Z_0-9\-\\.%]+:.*?##/ { printf "  \033[36m%-29s\033[0m %s\n", $$1, $$2 } \
		/^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)


##@ Build


$(ARTIFACTS_DIR):
	mkdir -p $(ARTIFACTS_DIR)

.PHONY: build
build: $(ARTIFACTS_DIR) ## Build the rt binary into artifacts/
	go build -o $(BIN) ./cmd/rt

.PHONY: install
install: ## Install rt into GOBIN
	go install ./cmd/rt

.PHONY: clean
clean: ## Remove build artifacts
	rm -rf $(ARTIFACTS_DIR)


##@ Development


.PHONY: go.format
go.format: ## Format the source code
	go run github.com/segmentio/golines@latest --max-len=$(GO_LINE_LENGTH) --no-reformat-tags --ignore-generated --write-output .
	go run mvdan.cc/gofumpt@latest -l -w -modpath . .
	go run golang.org/x/tools/cmd/goimports@latest -l -w .
	go run github.com/daixiang0/gci@latest write --skip-generated -s standard -s default -s prefix\($(GO_MOD_ID)\) .

.PHONY: deps.update.all.patch
deps.update.all.patch: ## Update all deps to the latest patch
	GOPROXY=direct go get -u=patch ./...
	go mod tidy

.PHONY: deps.update.all.latest
deps.update.all.latest: ## Update all deps to the latest version
	GOPROXY=direct go get -u ./...
	go mod tidy


##@ Lint


.PHONY: lint
lint: lint.vet lint.golangci lint.shellcheck lint.gitattributes lint.pre-commit ## Run all linters

.PHONY: lint.vet
lint.vet: ## Run go vet
	go vet ./...

.PHONY: lint.golangci
lint.golangci: ## Run golangci-lint (ARGS=... for extra flags)
	$(GO_GOLANGCI_LINT_CMD) run --timeout=$(GO_GOLANGCI_LINT_TIMEOUT) --show-stats $(ARGS)

.PHONY: lint.golangci.bin
lint.golangci.bin: ## Run golangci-lint from PATH
	golangci-lint run --timeout=$(GO_GOLANGCI_LINT_TIMEOUT) --show-stats $(ARGS)

.PHONY: lint.docker.golangci
lint.docker.golangci: ## Run golangci-lint in docker
	docker run -t --rm \
		-v $$(pwd):/app \
		-v ~/.cache/golangci-lint/v$(GO_GOLANGCI_LINT_VERSION):/root/.cache \
		-w /app \
		golangci/golangci-lint:v$(GO_GOLANGCI_LINT_VERSION) \
		make lint.golangci.bin

.PHONY: lint.fmt
lint.fmt: ## Check formatting without writing
	$(GO_GOLANGCI_LINT_CMD) fmt --diff

.PHONY: lint.fix
lint.fix: ## Run golangci-lint with --fix
	$(GO_GOLANGCI_LINT_CMD) run --timeout=$(GO_GOLANGCI_LINT_TIMEOUT) --fix --show-stats $(ARGS)

.PHONY: lint.shellcheck
lint.shellcheck: ## Run shellcheck on the repo's shell scripts
	find . -type d \( $(SHELLCHECK_EXCLUDE) \) -prune -o -type f -name '*.sh' \
		-exec shellcheck --format=gcc {} +

.PHONY: lint.pre-commit
lint.pre-commit: ## Run the pre-commit hooks on every file
	$(PRE_COMMIT) run --all-files

.PHONY: lint.gitattributes
lint.gitattributes: ## Check every tracked file has a .gitattributes rule
	scripts/gitattributes-check.sh


##@ Test


.PHONY: test.checks
test.checks: ## Test the Git attribute and coverage checks
	scripts/test-checks.sh "$(MAKE_COMMAND)"

.PHONY: test
test: test.checks ## Run tests
	$(GO_TEST_CMD) -v -race $(GO_TEST_TAGS_FLAG) $(ARGS) $(GO_MOD_ID)/...

# runs every test N times in one process and in a shuffled order: state that
# leaks between runs only shows up on the second pass, and order dependence
# only in a different order, both stay invisible to a plain make test
.PHONY: test.repeat
# Each suite has its own recipe so a combined invocation runs both.
test.repeat: test.checks ## Run tests GO_TEST_REPEAT_COUNT times in one process, shuffled
	$(GO_TEST_CMD) -v -race -count=$(GO_TEST_REPEAT_COUNT) -shuffle=$(GO_TEST_SHUFFLE) $(GO_TEST_TAGS_FLAG) $(ARGS) $(GO_MOD_ID)/...

.PHONY: test.coverage
# Keep the coverage tag when callers supply GO_TEST_TAGS on the command line.
test.coverage: override GO_TEST_TAGS := coverage $(GO_TEST_TAGS)
test.coverage: test.checks | $(ARTIFACTS_DIR) ## Run tests with coverage and check GO_TEST_COVERAGE_THRESHOLD
	# ARGS can redirect -coverprofile. Never check a previous run.
	rm -f -- "$(ARTIFACTS_DIR)/coverage.out.tmp"
	$(GO_TEST_CMD) -v -race $(GO_TEST_TAGS_FLAG) -coverpkg=$(GO_MOD_ID)/... \
		-covermode=atomic -coverprofile=$(ARTIFACTS_DIR)/coverage.out.tmp $(ARGS) $(GO_MOD_ID)/...
	if [[ ! -s "$(ARTIFACTS_DIR)/coverage.out.tmp" ]]; then
		echo "Missing coverage profile $(ARTIFACTS_DIR)/coverage.out.tmp (check ARGS)" >&2
		exit 1
	fi
	grep -vE "$(GO_TEST_COVERAGE_EXCLUDE)" $(ARTIFACTS_DIR)/coverage.out.tmp >| $(ARTIFACTS_DIR)/coverage.out
	go tool cover -html=$(ARTIFACTS_DIR)/coverage.out -o $(ARTIFACTS_DIR)/coverage.html
	go tool cover -func=$(ARTIFACTS_DIR)/coverage.out
	./scripts/check-coverage.sh $(ARTIFACTS_DIR)/coverage.out "$(GO_TEST_COVERAGE_THRESHOLD)"

# $(1): make target to run inside the container. ARGS and GO_TEST_TAGS go in
# as env vars, not command line overrides: an override would replace the
# target-specific values of test.coverage.
# Signals: sh defers a trap while a foreground command runs, so make runs in
# the background and wait picks the ctrl-c or job cancel up at once, the trap
# then forwards it to every process of the container. --init keeps a real
# pid 1 in front of sh, which reaps the orphans that leaves behind.
define go-docker-run
	docker run -t --rm --init \
		-e GOPROXY -e GONOSUMDB -e GOPRIVATE \
		-e ARGS -e GO_TEST_TAGS \
		-e GO_TEST_REPEAT_COUNT -e GO_TEST_SHUFFLE \
		-e GO_TEST_COVERAGE_THRESHOLD -e GO_TEST_COVERAGE_EXCLUDE \
		-v "$$(pwd)":/app \
		-v $(GO_DOCKER_MOD_CACHE_VOLUME):/go/pkg/mod \
		-v $(GO_DOCKER_BUILD_CACHE_VOLUME):/root/.cache/go-build \
		-w /app \
		$(GO_DOCKER_IMAGE) \
		sh -c '$(GO_DOCKER_SETUP_CMD) || exit; \
			trap "chown -R $(shell id -u):$(shell id -g) $(ARTIFACTS_DIR) 2>/dev/null || :" EXIT; \
			trap "kill -s INT -- -1" INT; trap "kill -s TERM -- -1" TERM; \
			make $(1) & wait $$!; st=$$?; wait; exit $$st'
endef

.PHONY: test.docker
test.docker: ## Run tests in the golang image, ARGS= passes go test args
	$(call go-docker-run,test)

test.docker.%: ## Run make test.$* in the golang image, e.g. test.docker.coverage
	$(call go-docker-run,test.$*)
