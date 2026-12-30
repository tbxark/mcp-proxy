BUILD_DIR=./build
MODULE := github.com/tbxark/mcp-proxy
# Go skips testdata when expanding package wildcards.
PACKAGES := ./... ./testdata/stdio-server ./testdata/oauth-server
BUILD=$(shell git rev-parse --short HEAD)@$(shell date +%s)
LD_FLAGS=-ldflags "-X main.BuildVersion=$(BUILD)"
GO_BUILD=CGO_ENABLED=0 go build $(LD_FLAGS)

.PHONY: build
build:
	$(GO_BUILD) -o $(BUILD_DIR)/ .

.PHONY: buildLinuxX86
buildLinuxX86:
	GOOS=linux GOARCH=amd64 $(GO_BUILD) -o $(BUILD_DIR)/ .

.PHONY: buildImage
buildImage:
	docker buildx build --build-arg BUILD_VERSION=$(BUILD) --platform=linux/amd64,linux/arm64 -t ghcr.io/tbxark/mcp-proxy:latest . --push --provenance=false

.PHONY: vet
vet:
	go vet $(PACKAGES)

.PHONY: test
test:
	go test -count=1 $(PACKAGES)

.PHONY: format
format:
	go fix $(PACKAGES)
	go fmt $(PACKAGES)
	go mod tidy
	golangci-lint fmt --no-config --enable gofmt,goimports $(PACKAGES)
	golangci-lint run --no-config --fix $(PACKAGES)
	nilaway -include-pkgs="$(MODULE)" $(PACKAGES)
	$(MAKE) vet
	$(MAKE) test
