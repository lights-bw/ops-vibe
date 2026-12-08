# syntax=docker/dockerfile:1
# 契约: 多阶段构建——golang:1.27 交叉编译静态 ELF（CGO_ENABLED=0，linux/amd64），
# 运行镜像 gcr.io/distroless/static-debian12:nonroot（无 shell、非 root），
# 与 02 §11.2 部署约束一致（探针不能用 exec、兼容 readOnlyRootFilesystem）。
# 镜像 tag 规则（05 §6）：v<语义版本>-<commit SHA 前 7 位>，禁 latest。
FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY testdata/ testdata/
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/mcp-kubernetes .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/mcp-kubernetes /mcp-kubernetes
EXPOSE 8080
ENTRYPOINT ["/mcp-kubernetes"]
