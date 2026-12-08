GO      ?= go
ARCH    ?= loong64
OUT     ?= sai
LDFLAGS := -s -w

.PHONY: all build local vet clean

all: build

# 交叉编译到 loongarch64（纯 Go，无 cgo）
build:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(OUT) .

# 本机架构，便于开发调试
local:
	CGO_ENABLED=0 $(GO) build -o $(OUT)-$(shell uname -m) .

vet:
	$(GO) vet ./...

clean:
	rm -f $(OUT) $(OUT)-*
