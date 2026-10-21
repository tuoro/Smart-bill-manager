# ADR-0043：2026-10 构建工具链与依赖的安全升级

状态：已接受
日期：2026-10-22

## 背景

2026-10 上旬至今，Go（10-08 的 go1.26.9、10-19 的 go1.26.10）和 Node.js（10-21 的 24.22.1）先后发布安全版本。已发布的 v0.6.0 由 [ADR-0019](0019-local-release-candidate-and-runtime-quality.md) 固定的 Go 1.26.7 与 Node 24.19.0 构建，Go 依赖也停在更早的版本。

用 `govulncheck`（v1.9.0，数据库 vuln.go.dev）按 go1.26.7 扫描当前源码，**代码实际调用得到**的漏洞 17 条：

- **Go 标准库 12 条**，由 go1.26.9/1.26.10 修复：调用 AI 接口的 HTTP 客户端经过的 `net/http`（HTTP/2 帧、CONNECT、流控等）、`crypto/tls`（ECH）、钉钉长连接握手经过的 `net/textproto`、HTTP 服务端的 Range 头，以及 `crypto/x509` 吊销被盗中间证书。
- **`golang.org/x/image` 3 条**：上传图片时 `image.DecodeConfig` 走到 WebP/VP8L 解码，恶意图片可致 panic 或过量分配内存。
- **`golang.org/x/text` 1 条（两处调用路径）**：连接 PostgreSQL 的 SCRAM 认证经过 `precis`，另有 `cases` 路径的死循环。
- **`github.com/gorilla/websocket` 1 条**：钉钉长连接作为 websocket 客户端，掩码随机数来源过弱。

Node.js 24.22.1 修复的 8 个 CVE（TLS 主机名校验绕过、Brotli 解码越界写等）只影响构建与开发环境：发布镜像不含 Node，只含构建好的静态文件。前端 `npm audit` 报的 6 条（vite 开发服务器的 launch-editor、source-map-js、js-yaml、brace-expansion、postcss-selector-parser 等）同样只在构建与开发时出现。PHP 不在本项目任何环节。

## 决策

- 发布构建固定为 **Go 1.26.10**（`golang:1.26.10-alpine3.23`，image ID `sha256:a07f231c…c70a0`）；glibc 来源固定为 `golang:1.26.10`（`sha256:672c944c…b82`），其 glibc 仍为 2.41，Debian 修订从 `2.41-12+deb13u3` 升到 `deb13u4`，运行契约 `alpine-3.23-glibc-2.41-poppler-26.05-tzdata/1` 不变。
- `apps/api/go.mod` 增加 `toolchain go1.26.10`：本地、CI（`setup-go` 读取该行）与发布构建都不会再用更旧的工具链编译。语言版本 `go 1.26.0` 不变。
- Go 依赖升级：`golang.org/x/image` v0.34.0→v0.47.0、`golang.org/x/text` v0.32.0→v0.43.0、`golang.org/x/crypto` v0.45.0→v0.58.0、`github.com/gorilla/websocket` v1.5.0→v1.5.3，连带 `x/sys`、`x/term`、`x/sync`。
- 发布与验收用 Node 固定为 **24.22.1**（宿主与 `node:24.22.1-alpine3.23`，image ID `sha256:4b00b6d1…0ef9`）。
- 前端构建工具：`vite` 8.2.2→8.3.5，其余由 `npm audit fix` 在锁文件内升级间接依赖。

[ADR-0019](0019-local-release-candidate-and-runtime-quality.md) 的其余约束（禁网构建、只读缓存、固定 image ID、产物清单）不变，只替换版本与 ID。历史验收记录与已发布版本说明保留原值。

## 验证

- 升级后按 go1.26.10 扫描源码：可达漏洞 0；剩下 1 条模块级提示 GO-2026-5932（`x/crypto/openpgp` 停止维护，无修复版），`go list -deps` 确认七个发布二进制都未链接该包。对去符号的发布二进制做 `-mode=binary` 扫描会把它报成命中，属于符号表缺失导致的误报。
- `npm audit`：0。
- Go 全量测试（含 PostgreSQL 集成）、Web 完整检查、发布工具 80 项单元测试通过。
- `tools/prepare-local-release-artifacts.mjs` 在新 image ID 下离线构建通过，产物身份为 `node_version=v24.22.1`、`go_version=go1.26.10`，server 二进制 `go version` 为 go1.26.10。

## 影响

已发布的 v0.6.0 镜像仍含上述漏洞；修复随按新锁定值构建的 `v0.7.0` 发布，见 [发布记录](../releases/v0.7.0.md)。
