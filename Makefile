# zcloud 构建入口（详见 docs/design.md §5）
#
#   make build        编译 Go + 组装 dist/zcloud-<ver>/（自动收集外部媒体产物）
#                     交叉编译：make build GOOS=linux GOARCH=arm64
#   make build-media  单独收集 zeroo-media-fusion 产物到 dist/zcloud-<ver>/media
#   make package      打 dist/zcloud-<ver>.tar.gz（不含真实配置）
#   make deploy       上传并远端切换（HOST=root@<server> make deploy）
#   make test / vet / clean

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
DIST_DIR := dist/zcloud-$(VERSION)
PKG := dist/zcloud-$(VERSION).tar.gz
GO ?= go

.PHONY: all build build-media package test vet clean deploy fmt

all: build

build:
	GOOS=$(GOOS) GOARCH=$(GOARCH) VERSION=$(VERSION) scripts/build.sh

build-media:
	scripts/build-media.sh $(abspath $(DIST_DIR))/media

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	$(GO) fmt ./...

package: build
	tar -czf $(PKG) -C dist zcloud-$(VERSION)
	@echo "发布包: $(PKG)"

deploy: package
	VERSION=$(VERSION) scripts/deploy.sh

clean:
	rm -rf dist
