.PHONY: test build build-linux-amd64 build-linux-arm64 clean

test:
	go test -v -race ./...

build:
	go build -o bin/go-harness ./cmd/harness

# 交叉编译静态 Linux 二进制，可直接复制进 Harbor 的 Docker 沙箱容器运行
build-linux-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o bin/go-harness-linux-amd64 ./cmd/harness

build-linux-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o bin/go-harness-linux-arm64 ./cmd/harness

clean:
	rm -rf bin/
