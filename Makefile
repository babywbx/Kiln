.PHONY: build build-debug build-release build-lite test test-lite test-extended test-admin-ui test-docker-targets test-install test-lite-contract test-local-tools test-complete coverage run tidy hash keys fmt vet vet-cross lint vuln ci clean audit-admin-ui \
		docker docker-full docker-core docker-lite docker-images docker-multiarch docker-core-multiarch docker-lite-multiarch \
		docker-verify docker-verify-images docker-verify-lite docker-smoke docker-smoke-lite docker-reap fixtures \
        media-oracle test-safety test-resource-docker-basic test-resource-docker-extended test-resource-docker-core-media test-resource-docker-full benchmark-performance performance-live soak

VERSION  ?= $(shell git describe --tags --always --dirty 2>/dev/null | sed 's/^v//' || echo dev)
COMMIT   ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILT_AT ?= $(shell date -u +%FT%TZ)
IMAGE    ?= kiln:local
CORE_IMAGE ?= kiln:core-local
LITE_IMAGE ?= kiln:lite-local
LITE_BINARY ?= dist/kiln-lite
BUSYBOX_IMAGE ?= busybox:1.38.0@sha256:850f8d5ddea5167d5818f023fbbf809d9dcffc9d3c844e597e26b27b401ab7d5
PLATFORM ?= linux/amd64,linux/arm64
CORE_PLATFORM ?= linux/amd64,linux/arm64,linux/arm/v7,linux/arm/v6
LITE_PLATFORM ?= linux/amd64,linux/arm64

BUILD_ARGS = --build-arg VERSION=$(VERSION) \
             --build-arg COMMIT=$(COMMIT) \
             --build-arg BUILT_AT=$(BUILT_AT)

LDFLAGS = -X github.com/babywbx/kiln/modules/version.Version=$(VERSION) \
          -X github.com/babywbx/kiln/modules/version.Commit=$(COMMIT) \
          -X github.com/babywbx/kiln/modules/version.BuiltAt=$(BUILT_AT)

build: build-debug

build-debug:
	@mkdir -p dist
	go build -o dist/kiln -ldflags="$(LDFLAGS)" ./apps/server

build-release:
	@mkdir -p dist
	go build -trimpath -o dist/kiln -ldflags="-s -w $(LDFLAGS)" ./apps/server

build-lite:
	@mkdir -p "$(dir $(LITE_BINARY))"
	CGO_ENABLED=0 go build -tags=lite -trimpath -o "$(LITE_BINARY)" \
	  -gcflags=all=-l -gcflags=github.com/babywbx/kiln/...= \
	  -ldflags="-s -w -buildid= -funcalign=4 $(LDFLAGS)" ./apps/server

test:
	go test -race ./...

test-extended:
	go test -race -tags=extended ./...

test-admin-ui:
	node --test --test-isolation=none scripts/*.test.js

test-docker-targets:
	@sh scripts/run-parallel.sh \
		"go-target-env::sh deploy/docker/go-target-env.test.sh" \
		"resource-profile-smoke::sh deploy/docker/resource-profile-smoke.test.sh basic"

test-install:
	@command -v shellcheck >/dev/null 2>&1 || { echo "shellcheck not found: brew install shellcheck"; exit 1; }
	@sh scripts/run-parallel.sh \
		"shellcheck::shellcheck -s sh install.sh scripts/install.test.sh" \
		"install.test.sh::scripts/install.test.sh"

test-lite-contract: build-lite
	scripts/lite-contract.test.sh "$(LITE_BINARY)"

test-lite:
	@sh scripts/run-parallel.sh \
		"lite-contract::$(MAKE) test-lite-contract" \
		"go test (lite)::go test -race -tags=lite \$$(sh scripts/lite-packages.sh)"

test-local-tools:
	@sh scripts/run-parallel.sh \
		"resource-profile-smoke (extended)::sh deploy/docker/resource-profile-smoke.test.sh extended" \
		"live-performance::sh scripts/live-performance.test.sh" \
		"test-tiering::sh scripts/test-tiering.test.sh"

test-resource-docker-basic:
	sh deploy/docker/resource-profile-smoke.sh basic "$(CORE_IMAGE)"

test-resource-docker-extended:
	sh deploy/docker/resource-profile-smoke.sh extended "$(CORE_IMAGE)"

test-resource-docker-core-media:
	sh deploy/docker/core-media-smoke.sh "$(CORE_IMAGE)" "$(BUSYBOX_IMAGE)"

test-resource-docker-full:
	sh deploy/docker/full-resource-smoke.sh "$(IMAGE)"

media-oracle:
	KILN_REQUIRE_MEDIA_ORACLE=1 go test ./modules/packager/... -run 'FFmpeg|NativeOutput'

test-safety:
	@sh scripts/run-parallel.sh \
		"fuzz mpd::go test -tags=extended ./modules/packager/mpd -run '^FuzzAvailableSegments\$$' && go test -tags=extended ./modules/packager/mpd -run '^\$$' -fuzz '^FuzzAvailableSegments\$$' -fuzztime=30s" \
		"fuzz cmaf::go test -tags=extended ./modules/packager/cmaf -run '^FuzzCMAF\$$' && go test -tags=extended ./modules/packager/cmaf -run '^\$$' -fuzz '^FuzzCMAF\$$' -fuzztime=30s"

benchmark-performance:
	go test -tags=extended ./modules/security ./modules/resolver ./modules/egress ./modules/playback ./modules/session ./modules/packager/... ./modules/epg ./modules/httpserver -run '^$$' -bench . -benchmem

performance-live:
	sh scripts/live-performance.sh

soak:
	go run ./apps/soak -server "$(or $(SOAK_SERVER),http://127.0.0.1:8080)" \
		-duration "$(or $(SOAK_DURATION),24h)" $(SOAK_ARGS)

coverage:
	go test -race -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

tidy:
	go mod tidy

run:
	go run ./apps/server -config configs/examples/kiln.toml

hash:
	@go run scripts/hash-password.go $(PASSWORD)

keys:
	@go run scripts/gen-jwt-keys.go $(or $(DIR),./secrets)

fmt:
	@test -z "$$(gofmt -l .)" || { echo "not gofmt'd:"; gofmt -l .; exit 1; }

vet:
	go vet ./...

vet-cross:
	@sh scripts/run-parallel.sh \
		"vet windows/amd64::GOOS=windows GOARCH=amd64 go vet ./..." \
		"vet windows/amd64 lite::GOOS=windows GOARCH=amd64 go vet -tags lite ./..." \
		"vet darwin/arm64::GOOS=darwin GOARCH=arm64 go vet ./..." \
		"vet darwin/arm64 lite::GOOS=darwin GOARCH=arm64 go vet -tags lite ./..."

lint:
	@command -v golangci-lint >/dev/null 2>&1 || { echo "golangci-lint not found: go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest"; exit 1; }
	golangci-lint run ./...

vuln:
	@command -v govulncheck >/dev/null 2>&1 || { echo "govulncheck not found: go install golang.org/x/vuln/cmd/govulncheck@latest"; exit 1; }
	@sh scripts/run-parallel.sh \
		"govulncheck::govulncheck ./..." \
		"govulncheck lite::govulncheck -tags=lite ./..."

ci:
	@sh scripts/run-parallel.sh \
		"fmt::$(MAKE) fmt" \
		"vet-cross::$(MAKE) vet-cross" \
		"lint::$(MAKE) lint" \
		"vuln::$(MAKE) vuln" \
		"build::$(MAKE) build" \
		"test::KILN_REQUIRE_MEDIA_ORACLE=1 $(MAKE) test" \
		"test-lite::$(MAKE) test-lite" \
		"test-admin-ui::$(MAKE) test-admin-ui" \
		"test-docker-targets::$(MAKE) test-docker-targets" \
		"test-install::$(MAKE) test-install"

test-complete:
	@sh scripts/run-parallel.sh \
		"ci::$(MAKE) ci" \
		"test-extended::$(MAKE) test-extended" \
		"test-local-tools::$(MAKE) test-local-tools" \
		"test-safety::$(MAKE) test-safety"
	$(MAKE) benchmark-performance
	$(MAKE) docker-images
	@sh scripts/run-parallel.sh \
		"docker-verify-images::$(MAKE) docker-verify-images" \
		"docker-smoke-lite::$(MAKE) docker-smoke-lite" \
		"test-resource-docker-extended::$(MAKE) test-resource-docker-extended" \
		"test-resource-docker-core-media::$(MAKE) test-resource-docker-core-media" \
		"test-resource-docker-full::$(MAKE) test-resource-docker-full" \
		"docker-lite-multiarch::$(MAKE) docker-lite-multiarch" \
		"docker-core-multiarch::$(MAKE) docker-core-multiarch"

clean:
	rm -rf dist coverage.out

audit-admin-ui:
	./scripts/audit-admin-ui.sh $(or $(URL),http://127.0.0.1:8080/admin)

docker: docker-full

docker-full:
	docker buildx build --target full -f deploy/docker/Dockerfile $(BUILD_ARGS) -t $(IMAGE) --load .

docker-core:
	docker buildx build --target core -f deploy/docker/Dockerfile $(BUILD_ARGS) -t $(CORE_IMAGE) --load .

docker-lite:
	docker buildx build --target lite -f deploy/docker/Dockerfile $(BUILD_ARGS) -t $(LITE_IMAGE) \
	  --output type=docker,compression=zstd,compression-level=22,force-compression=true,oci-mediatypes=true .

docker-images:
	VERSION="$(VERSION)" COMMIT="$(COMMIT)" BUILT_AT="$(BUILT_AT)" \
	  IMAGE="$(IMAGE)" CORE_IMAGE="$(CORE_IMAGE)" LITE_IMAGE="$(LITE_IMAGE)" \
	  docker buildx bake -f deploy/docker/docker-bake.hcl default

docker-multiarch:
	docker buildx build --target full -f deploy/docker/Dockerfile $(BUILD_ARGS) \
	  --platform $(PLATFORM) -t $(IMAGE) --output type=cacheonly .

docker-core-multiarch:
	docker buildx build --target core -f deploy/docker/Dockerfile $(BUILD_ARGS) \
	  --platform $(CORE_PLATFORM) -t $(CORE_IMAGE) --output type=cacheonly .

docker-lite-multiarch:
	docker buildx build --target lite -f deploy/docker/Dockerfile $(BUILD_ARGS) \
	  --platform $(LITE_PLATFORM) -t $(LITE_IMAGE) --output type=cacheonly .

docker-verify-images:
	@sh scripts/run-parallel.sh \
		"verify-images::deploy/docker/verify-images.sh $(CORE_IMAGE) $(IMAGE)" \
		"verify-lite::deploy/docker/verify-lite.sh $(LITE_IMAGE)"

docker-verify-lite:
	deploy/docker/verify-lite.sh $(LITE_IMAGE)

docker-verify:
	docker run --rm --entrypoint /bin/sh -v "$(PWD)/deploy/docker:/d:ro" $(IMAGE) \
	  /d/verify-ffmpeg.sh /usr/local/bin/ffmpeg

docker-smoke:
	@set -eu; \
	  cleanup() { \
	    docker rm -f kiln-origin >/dev/null 2>&1 || true; \
	    docker network rm kilnsmoke >/dev/null 2>&1 || true; \
	  }; \
	  trap cleanup EXIT INT TERM; \
	  cleanup; \
	  docker network create kilnsmoke >/dev/null; \
	  docker run -d --name kiln-origin --network kilnsmoke \
	    -v "$(PWD)/testdata/cenc:/www:ro" $(BUSYBOX_IMAGE) httpd -f -p 8000 -h /www >/dev/null; \
	  docker run --rm --network kilnsmoke -e ORIGIN_URL=http://kiln-origin:8000 \
	    -v "$(PWD):/src:ro" -w /src --entrypoint /bin/sh $(IMAGE) \
	    deploy/docker/smoke.sh /usr/local/bin/ffmpeg testdata/cenc

docker-smoke-lite:
	deploy/docker/native-media-runtime-smoke.sh $(LITE_IMAGE) $(BUSYBOX_IMAGE)

docker-reap:
	@docker ps -aq --filter label=kiln.ffmpeg=1 | xargs -r docker rm -f

fixtures:
	./deploy/docker/make-fixtures.sh testdata/cenc
