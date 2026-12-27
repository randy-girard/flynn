GO_ENV=GOROOT=`readlink -f build/_go`

# `make` with no target still builds. `make help` lists every public target.
# Keep descriptions on the same line as the target (`target: ## text`) so help
# stays in sync with the recipes.

build: ## Build host binaries (script/build-flynn)
	script/build-flynn

release: ## Build with a git-derived version stamp
	script/build-flynn --git-version

clean: ## Remove build/ outputs
	script/clean-flynn

# On macOS/Windows, script/run-unit-tests boots a Docker container with the
# Linux test dependencies. On Linux it runs natively (same path as CI).
test: test-unit test-integration ## Run unit tests then integration tests

test-unit: ## Run Go unit tests (Docker on macOS/Windows)
	script/run-unit-tests

test-unit-root: ## Alias for test-unit
	script/run-unit-tests

# Native targets used inside the container / on Linux hosts. Do not call these
# directly from macOS unless you have installed PostgreSQL (and ZFS for volumes).
#
# -gcflags=all=-d=checkptr=0: the vendored boltdb of discoverd's raft log (the
# host uses bbolt, which needs no flag) does unsafe pointer arithmetic that Go's
# checkptr (enabled with -race) rejects as "converted pointer straddles multiple
# allocations". Pass it as a go test arg (not only via GOFLAGS) so sudo
# invocations cannot drop it.
GO_TEST_CHECKPTR=-gcflags=all=-d=checkptr=0
COVERAGE_DIR ?= coverage
COVERAGE_UNIT = $(COVERAGE_DIR)/unit.out
COVERAGE_VOLUME = $(COVERAGE_DIR)/volume.out

ifeq ($(FLYNN_SKIP_COVERAGE),1)
COVER_UNIT_FLAGS = -cover
COVER_VOLUME_FLAGS = -cover
else
COVER_UNIT_FLAGS = -covermode=atomic -coverprofile=$(COVERAGE_UNIT)
COVER_VOLUME_FLAGS = -covermode=atomic -coverprofile=$(COVERAGE_VOLUME)
endif

test-unit-native: build ## Linux: go test -race (no ZFS volume tests)
	# Exclude host/volume: those need root/ZFS and are run by test-unit-root-native.
	@mkdir -p $(COVERAGE_DIR)
	set +e; \
	env $(GO_ENV) GOFLAGS="-mod=vendor -buildvcs=false" PATH=${PWD}/build/bin:${PATH} \
		go test $(FLYNN_GO_TEST_FLAGS) $(GO_TEST_CHECKPTR) -race $(COVER_UNIT_FLAGS) \
		$$(go list ./... | grep -v '/host/volume'); \
	status=$$?; \
	if [ "$(FLYNN_SKIP_COVERAGE)" != "1" ]; then ./script/report-unit-coverage $(COVERAGE_UNIT); fi; \
	exit $$status

test-unit-root-native: test-unit-native ## Linux: unit tests plus sudo ZFS volume tests
	@echo "==> router/proxy tests of a host that is powered off (CAP_NET_ADMIN)"
	sudo -E env $(GO_ENV) GOFLAGS="-mod=vendor -buildvcs=false" PATH=${PWD}/build/bin:${PATH} \
		go test $(GO_TEST_CHECKPTR) -race -run Vanished ./router/proxy
	@echo "==> host/volume tests as root (ZFS)"
	@mkdir -p $(COVERAGE_DIR)
	set +e; \
	sudo -E env $(GO_ENV) GOFLAGS="-mod=vendor -buildvcs=false" PATH=${PWD}/build/bin:${PATH} \
		go test $(FLYNN_GO_TEST_FLAGS) $(GO_TEST_CHECKPTR) -race $(COVER_VOLUME_FLAGS) ./host/volume/...; \
	status=$$?; \
	if [ "$(FLYNN_SKIP_COVERAGE)" != "1" ]; then ./script/report-unit-coverage $(COVERAGE_UNIT) $(COVERAGE_VOLUME); fi; \
	exit $$status

# Requires Docker, ZFS/volumes, and a functional Flynn host (nested containers).
# Set SKIP_INTEGRATION_TESTS=1 (environment or make argument) to skip cluster bootstrap.
test-integration: build ## Boot a nested cluster and run test/ (SKIP_INTEGRATION_TESTS=1 to skip)
ifneq ($(SKIP_INTEGRATION_TESTS),1)
	script/run-integration-tests
else
	@echo >&2 "Skipping integration tests (SKIP_INTEGRATION_TESTS=1)."
endif

install-git-hooks: ## Install gofmt pre-commit/pre-push hooks
	script/install-git-hooks

# Vagrant: laptop loop is the default (script/vagrant.sh). Smoke is the
# -smoke suffix (script/vagrant-smoke.sh). Runtime state is isolated
# (.vagrant-dev vs .vagrant, 192.168.57 vs .56, ./build-dev vs ./build).
# Source tree and ubuntu_ports_cache are shared.
VAGRANT ?= script/vagrant.sh
VAGRANT_SMOKE ?= script/vagrant-smoke.sh
VM ?=
ITEM ?= quick
ARGS ?=
YES ?=
FORCE_BUILD ?=
NODES ?=
PLUGIN ?=
VAGRANT_YES := $(if $(filter 1,$(YES)),--yes,)
VAGRANT_FORCE := $(if $(filter 1,$(FORCE_BUILD)),--force-build,)
VAGRANT_NODES := $(if $(NODES),FLYNN_DEV_NODES=$(NODES),)

vagrant: ## Laptop Vagrant loop help (script/vagrant.sh)
	@$(VAGRANT) help

vagrant-setup: ## Boot VMs, build images if needed, bootstrap cluster nodes, connect (YES=1 NODES=N)
	$(VAGRANT_NODES) $(VAGRANT) setup $(VAGRANT_YES) $(ARGS)

vagrant-up: ## Boot laptop-loop VMs (dev-builder + cluster nodes)
	$(VAGRANT_NODES) $(VAGRANT) up $(VM) $(VAGRANT_YES) $(ARGS)

vagrant-status: ## Status of laptop-loop VMs
	$(VAGRANT) status $(ARGS)

vagrant-ssh: ## SSH into a laptop-loop VM (VM=dev-builder or VM=dev-node1)
	$(VAGRANT) ssh $(VM)

vagrant-build: ## Boot builder if needed; build images (works before setup)
	$(VAGRANT) build $(VAGRANT_YES) $(ARGS)

vagrant-cli: ## Build the laptop flynn CLI into /usr/local/bin
	$(VAGRANT) cli $(VAGRANT_YES) $(ARGS)

vagrant-bootstrap: ## Install tarball and bootstrap the live cluster on cluster nodes
	$(VAGRANT_NODES) $(VAGRANT) bootstrap $(VAGRANT_YES) $(ARGS)

vagrant-update: ## Build on the builder, then flynn-host update on running cluster nodes (FORCE_BUILD=1)
	$(VAGRANT) update $(VAGRANT_YES) $(VAGRANT_FORCE) $(ARGS)

vagrant-plugin: ## Build a sibling plugin checkout and install it, or update it if installed (PLUGIN=dashboard)
	$(VAGRANT) plugin $(PLUGIN) $(VAGRANT_YES) $(ARGS)

vagrant-probe: ## Check the live cluster from node1 (non-interactive)
	$(VAGRANT_NODES) $(VAGRANT) probe $(VAGRANT_YES) $(ARGS)

vagrant-monitor: ## Health sample every MONITOR_INTERVAL s: Flynn, dashboard, tenant apps, plugin resources
	$(VAGRANT_NODES) $(VAGRANT) monitor $(VAGRANT_YES) $(ARGS)

vagrant-chaos: ## Inject CHAOS_ROUNDS faults (jobs, flynn-host, node power-off); fail if one does not recover
	$(VAGRANT_NODES) $(VAGRANT) chaos $(VAGRANT_YES) $(ARGS)

vagrant-reload: ## Rolling reboot of laptop-loop VMs; wait for Flynn to settle after each cluster node
	$(VAGRANT) reload $(VM) $(VAGRANT_YES) $(ARGS)

vagrant-stop: ## Halt laptop-loop VMs (disks stay)
	$(VAGRANT) stop $(VM) $(VAGRANT_YES) $(ARGS)

vagrant-destroy: ## Delete laptop-loop VMs (./build-dev stays)
	$(VAGRANT) destroy $(VM) $(VAGRANT_YES) $(ARGS)

vagrant-smoke: ## Acceptance suite (--item ITEM, default quick)
	$(VAGRANT_SMOKE) --item $(ITEM) $(ARGS)

vagrant-smoke-list: ## List vagrant-smoke matrix items
	$(VAGRANT_SMOKE) --list $(ARGS)

vagrant-smoke-status: ## Status of smoke VMs
	$(VAGRANT_SMOKE) status $(ARGS)

vagrant-smoke-ssh: ## SSH into a smoke VM (VM=builder or node1)
	$(VAGRANT_SMOKE) ssh $(VM)

vagrant-smoke-up: ## Boot smoke VMs already in .vagrant
	$(VAGRANT_SMOKE) up $(VM) $(ARGS)

vagrant-smoke-reload: ## Reboot smoke VMs
	$(VAGRANT_SMOKE) reload $(VM) $(ARGS)

vagrant-smoke-stop: ## Halt smoke VMs
	$(VAGRANT_SMOKE) stop $(VM) $(ARGS)

vagrant-smoke-destroy: ## Delete smoke VMs (./build stays)
	$(VAGRANT_SMOKE) destroy $(VM) $(ARGS)

# Host-gate contract tests only (no VirtualBox). Runs every script and lists
# the ones that failed, so one broken contract does not hide the rest.
test-vagrant: ## Run script/vagrant/test/*.sh (no VMs)
	@failed=""; for s in script/vagrant/test/*.sh; do \
		bash "$$s" || failed="$$failed $$s"; \
	done; \
	if [ -n "$$failed" ]; then echo "FAILED:$$failed" >&2; exit 1; fi

# Shell contract tests CI runs: the Vagrant driver contracts plus the
# standalone script/test-*.sh checks (apt retry, release notes).
test-scripts: test-vagrant ## Run script/vagrant/test/*.sh and script/test-*.sh (no VMs)
	@failed=""; for s in script/test-*.sh; do \
		bash "$$s" || failed="$$failed $$s"; \
	done; \
	if [ -n "$$failed" ]; then echo "FAILED:$$failed" >&2; exit 1; fi

lint-scripts: ## Run shellcheck over script/**/*.sh
	@find script -name '*.sh' -print0 | xargs -0 shellcheck -x -S warning

help: ## Show this help
	@awk 'BEGIN { \
		FS = ":.*##"; \
		printf "Usage:\n  make <target>\n  make vagrant-smoke ITEM=datastores\n  make vagrant-ssh VM=dev-node1\n\nTargets:\n"; \
	} \
	/^[a-zA-Z0-9_.-]+:.*?##/ { \
		printf "  %-24s %s\n", $$1, $$2; \
	}' $(MAKEFILE_LIST)
	@printf "\nVariables:\n"
	@printf "  %-24s %s\n" "ITEM" "vagrant-smoke matrix item (default: quick)"
	@printf "  %-24s %s\n" "VM" "vagrant / vagrant-smoke machine name"
	@printf "  %-24s %s\n" "ARGS" "extra args forwarded to script/vagrant.sh or vagrant-smoke.sh"
	@printf "  %-24s %s\n" "YES" "set to 1 to pass --yes (non-interactive sudo -n)"
	@printf "  %-24s %s\n" "FORCE_BUILD" "set to 1 so vagrant-update rebuilds cluster images"
	@printf "  %-24s %s\n" "NODES" "FLYNN_DEV_NODES for setup/up/bootstrap/probe (e.g. NODES=3)"
	@printf "  %-24s %s\n" "PLUGIN" "vagrant-plugin checkout: dashboard, flynn-plugin-dashboard, or a path"
	@printf "  %-24s %s\n" "SKIP_INTEGRATION_TESTS" "set to 1 to skip test-integration"

.PHONY: help build release clean test test-unit test-unit-root test-unit-native test-unit-root-native test-integration install-git-hooks \
	vagrant vagrant-setup vagrant-up vagrant-status vagrant-ssh vagrant-build vagrant-cli vagrant-bootstrap vagrant-update vagrant-plugin \
	vagrant-probe vagrant-monitor vagrant-chaos vagrant-reload vagrant-stop vagrant-destroy vagrant-smoke vagrant-smoke-list vagrant-smoke-status vagrant-smoke-ssh \
	vagrant-smoke-up vagrant-smoke-reload vagrant-smoke-stop vagrant-smoke-destroy test-vagrant test-scripts lint-scripts
