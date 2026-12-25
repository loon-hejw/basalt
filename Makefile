GOARCH ?= $(shell go env GOARCH)
LINUX_BIN ?= bin/linux-$(GOARCH)
NATIVE_BIN ?= bin/native
GOOS ?= $(shell go env GOOS)
NATIVE_COMMANDS := ./cmd/basalt ./cmd/basalt-sandbox ./cmd/basalt-ci $(if $(filter linux,$(GOOS)),./cmd/basalt-proxy)
GO_LINUX := CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) go build -mod=readonly -trimpath

.PHONY: build suite sandbox ci slb build-native build-linux workload test vet linux-release linux-e2e macos-release macos-e2e vz-helper vz-notarize k8s-controller containerd-shim net-bridge
build: build-native
suite: sandbox ci slb build-native
sandbox:
	mkdir -p "$(NATIVE_BIN)"
	CGO_ENABLED=0 go build -mod=readonly -trimpath -o "$(NATIVE_BIN)/basalt-sandbox" ./cmd/basalt-sandbox
ci:
	mkdir -p "$(NATIVE_BIN)"
	CGO_ENABLED=0 go build -mod=readonly -trimpath -o "$(NATIVE_BIN)/basalt-ci" ./cmd/basalt-ci
slb: net-bridge
	ln -sf basalt-slb "$(LINUX_BIN)/basalt-net-bridge"
build-native:
	mkdir -p "$(NATIVE_BIN)"
	CGO_ENABLED=0 go build -mod=readonly -trimpath -o "$(NATIVE_BIN)/" $(NATIVE_COMMANDS)
build-linux:
	mkdir -p "$(LINUX_BIN)"
	$(GO_LINUX) -o "$(LINUX_BIN)/" ./cmd/...
	ln -sf basalt "$(LINUX_BIN)/basalt-oci"
workload:
	mkdir -p "$(LINUX_BIN)"
	$(GO_LINUX) -o "$(LINUX_BIN)/lksb-workload" ./sandbox/tests/workload
test:
	go test ./...
vet:
	go vet ./...

# The macOS release is built from pinned sources on an Apple Silicon build machine.
BUILD_PYTHON ?= python3
MAC_BUILD := sandbox/bin/macos-build
MAC_STAMPS := $(MAC_BUILD)/built
MAC_TOOLS := openssl python bash coreutils curl git node
MAC_RELEASE := sandbox/bin/basalt-sandbox-darwin-arm64.tar.gz
MAC_SOURCES := $(shell find cmd/basalt internal -name '*.go') internal/sandbox/session/task.sb
MAC_S3_TEST_SERVER := $(MAC_BUILD)/test-s3/node_modules/.bin/s3rver

macos-release: $(MAC_RELEASE).sha256
$(MAC_RELEASE): $(addprefix $(MAC_STAMPS)/,$(MAC_TOOLS)) $(MAC_SOURCES) go.mod go.sum LICENSE sandbox/README.md sandbox/scripts/macos-release.py sandbox/scripts/go_notices.py
	PYTHONDONTWRITEBYTECODE=1 $(BUILD_PYTHON) sandbox/scripts/macos-release.py package
$(MAC_RELEASE).sha256: $(MAC_RELEASE)
	cd $(dir $@) && /usr/bin/shasum -a 256 $(notdir $(MAC_RELEASE)) > $(notdir $@)
$(MAC_BUILD)/downloaded: sandbox/scripts/macos-sources.lock sandbox/scripts/macos-release.py
	$(BUILD_PYTHON) sandbox/scripts/macos-release.py fetch
	touch $@
$(MAC_STAMPS)/%: sandbox/scripts/macos-release.py $(MAC_BUILD)/downloaded
	$(BUILD_PYTHON) sandbox/scripts/macos-release.py build $*
	mkdir -p $(MAC_STAMPS)
	touch $@
$(MAC_STAMPS)/python $(MAC_STAMPS)/curl: $(MAC_STAMPS)/openssl
$(MAC_STAMPS)/git: $(MAC_STAMPS)/curl
$(MAC_S3_TEST_SERVER): | $(MAC_STAMPS)/node
	PATH="$(abspath $(MAC_BUILD)/stage/node/bin):$$PATH" $(MAC_BUILD)/stage/node/bin/npm install --ignore-scripts --no-audit --no-fund --prefix $(MAC_BUILD)/test-s3 s3rver@3.7.1
macos-e2e: macos-release $(MAC_S3_TEST_SERVER)
	PATH="$(abspath $(MAC_BUILD)/stage/node/bin):$$PATH" $(BUILD_PYTHON) sandbox/tests/native-e2e.py $(MAC_RELEASE) $(MAC_S3_TEST_SERVER)

linux-release:
	PYTHONDONTWRITEBYTECODE=1 $(BUILD_PYTHON) sandbox/scripts/package-linux.py $(GOARCH)
S3RVER ?= $(shell command -v s3rver)
linux-e2e:
	@test -x "$(S3RVER)" || { echo "set S3RVER to the test s3rver executable" >&2; exit 1; }
	$(BUILD_PYTHON) sandbox/tests/native-e2e.py sandbox/bin/basalt-sandbox-linux-$(GOARCH).tar.gz "$(S3RVER)"

vz-helper:
	mkdir -p "$(NATIVE_BIN)"
	cd cmd/basalt-vz-helper && CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 go build -mod=readonly -trimpath -o "$(abspath $(NATIVE_BIN))/basalt-vz-helper" .
vz-notarize: vz-helper
	sandbox/scripts/sign-vz-helper.sh "$(NATIVE_BIN)/basalt-vz-helper"
# Frozen K8s Runtime
k8s-controller:
	mkdir -p "$(LINUX_BIN)"
	cd cmd/basalt-k8s-controller && $(GO_LINUX) -o "$(abspath $(LINUX_BIN))/basalt-k8s-controller" .
containerd-shim:
	mkdir -p "$(LINUX_BIN)"
	$(GO_LINUX) -o "$(LINUX_BIN)/basalt-microvm-oci" ./cmd/basalt-microvm-oci
	cd cmd/containerd-shim-basalt-v2 && $(GO_LINUX) -o "$(abspath $(LINUX_BIN))/containerd-shim-basalt-v2" .

# Basalt SLB (Virtual K8s Network Node / External LB)
net-bridge:
	mkdir -p "$(LINUX_BIN)"
	cd cmd/basalt-net-bridge && $(GO_LINUX) -o "$(abspath $(LINUX_BIN))/basalt-slb" .
