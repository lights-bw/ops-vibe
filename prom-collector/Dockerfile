# 契约: 构建 Linux 静态镜像（amd64/arm64 多架构），与开发机 OS 无关
# 输入: go.mod + *.go 源码；构建期 ARG TARGETOS=linux / TARGETARCH（BuildKit 自动注入）
# 输出: 单层 scratch 镜像，仅含 /prom-collector 静态二进制，EXPOSE 9100
# 退出码路径: 构建失败由 docker/buildx 非零返回；容器内进程退出码见 main.go（0/1/2/3/4）
# 注: 版本号来自源码 const version，与镜像 tag 一致即可（不注入 ldflags，避免改源码）

FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
WORKDIR /src
# 只拷生产文件：_test.go 与 test-only 依赖（expfmt）不进入构建阶段
COPY go.mod go.sum ./
COPY kubelet.go main.go render.go ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /prom-collector .

FROM scratch
COPY --from=build /prom-collector /prom-collector
EXPOSE 9100
ENTRYPOINT ["/prom-collector"]
