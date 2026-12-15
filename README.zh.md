# regpanel

[English](README.md) · [Русский](README.ru.md) · **中文**

面向 Docker Registry 的 Web 面板与 CLI（Distribution API v2 / OCI Distribution Spec）。
单一静态二进制文件，无外部依赖：既可作为终端工具使用，也可作为服务运行——独立部署
或作为边车（sidecar）与 registry 一起运行。

- **查看**：仓库目录、标签、清单（镜像、多平台索引、OCI artifact）、镜像配置、
  分层、构建历史。
- **导出**：整个镜像（`.tar`，兼容 `docker load` 与 OCI Image Layout）、清单、
  单个分层或配置。多架构镜像可选择目标平台。
- **导入**：将 `docker save` / OCI layout 归档（`.tar` 或 `.tar.gz`）导入到指定的
  `repo:tag`，并自动跳过已存在的 blob 去重上传。
- **从外部 registry 拉取**：导入配置中未定义之 registry（Docker Hub、ghcr.io、
  quay.io、私有 registry）的镜像，凭据一次性使用且绝不保存；对来源地址施加 SSRF 防护。
- **删除**：删除标签，或按 digest 删除清单（Web 界面、CLI 与 HTTP API）；当
  `registry:2` 未开启 `storage.delete.enabled` 而返回 `405` 时给出提示。磁盘空间由
  registry 垃圾回收释放：
  `docker exec registry registry garbage-collect /etc/docker/registry/config.yml`。
- **registry 间复制**：服务端将一个已连接 registry 中的镜像复制到另一个 registry，
  保留 digest；可整体复制多架构索引，或仅复制单一平台。
- **进度与取消**：耗时的复制/拉取操作会以 NDJSON 事件流的形式向 Web 面板实时上报
  进度（动态计数、可取消）。
- **多 registry**：同一面板管理多个 registry；对 registry 支持 Basic 与 Bearer（token）
  认证，以及只读模式。
- **配置仅用 YAML**（单文件、多文件或 `conf.d/` 目录），修改热生效；无效配置不会破坏
  正在运行的服务。
- **面板访问**：默认仅监听 localhost 且无需认证；HTTP Basic（明文密码、文件或
  PBKDF2 哈希）；支持 HTTP 或 HTTPS，可使用自有证书或自动生成的自签名证书。
- **界面**：浅色/深色主题、英文/中文/俄文界面切换（默认语言由 `ui.language`
  指定，选择保存在浏览器）、列表面板 + 详情面板、右键菜单操作、键盘导航。

![面板](docs/img/ui-dark-zh.png)

## 快速开始

```bash
# 用于实验的 registry（distribution）；REGISTRY_STORAGE_DELETE_ENABLED=true
# 开启通过面板删除标签/清单（否则 registry 返回 405）
docker run -d -p 5001:5000 --name registry \
  -e REGISTRY_STORAGE_DELETE_ENABLED=true registry:2

# 或使用轻量 OCI registry zot（arm64 镜像；amd64 请用 zot-linux-amd64）
docker run -d --name my-zot -p 5002:5000 ghcr.io/project-zot/zot-linux-arm64:latest

# 构建（Go ≥ 1.24）——或从 Releases 页面下载二进制文件
make build                      # → bin/regpanel

# 单 registry、无配置文件，面板位于 http://127.0.0.1:8080
bin/regpanel --url http://localhost:5001 serve      # 用于 distribution
bin/regpanel --url http://localhost:5002 serve      # 用于 zot

# 或使用配置
bin/regpanel -c examples/regpanel.yaml serve
```

> **macOS：** 从发布压缩包下载的二进制文件会被 Gatekeeper 隔离。若 macOS 拒绝运行，
> 请执行一次：`xattr -d com.apple.quarantine <regpanel 的路径>`。

删除标签/清单会立即移除 registry 中的记录，但磁盘空间只有垃圾回收才会释放。
对于 `registry:2`，删除后请执行：

```bash
docker exec registry registry garbage-collect /etc/docker/registry/config.yml
```

容器：

```bash
docker run --rm -p 127.0.0.1:8080:8080 \
  -v "$PWD/examples/regpanel.yaml:/etc/regpanel/config.yaml:ro" \
  ghcr.io/alekseybb197/regpanel:latest
```

> 在容器中 `server.listen` 必须设为 `0.0.0.0:8080`，否则端口无法从外部访问。
> 若要从 localhost 之外访问面板，请启用 `server.auth.basic`（并启用 TLS）。

## CLI

全局参数（`-c`、`-r`、`--url`、`--json`、`--insecure`）既可放在命令名之前，
也可放在其后。

```text
regpanel [-c 配置]... [-r registry] [--url URL] <命令>

serve                         Web 面板
registries [--ping]           配置中的 registry 列表
repos                         目录
tags <repo>                   标签
manifest <ref> [--platform]   清单（JSON）
config <ref> [--platform]     镜像配置（JSON）
export <ref> -o img.tar       导出镜像（docker load / OCI layout）
layer <repo@digest> -o file   导出分层
import <img.tar> <repo:tag>   导入镜像
pull <来源> <repo:tag> --to <registry>  从外部 registry 导入
delete <repo:tag|repo@digest> 删除标签或清单 [-y]
copy <src-ref> <dst-repo:tag> --to <registry>  复制镜像 [--platform]
mcp                           AI 代理的 MCP 服务器（stdio，JSON-RPC）
cleanup <repo> <ref>... [-y]  批量删除标签/digest（Container API）
gc [--untagged] [-y]          触发 registry 垃圾回收（Container API）
check-config                  校验配置
hash-password                 为 server.auth 生成 PBKDF2 密码哈希
healthcheck                   服务存活检查（Docker HEALTHCHECK）
```

示例：

```bash
regpanel -r prod tags team/api
regpanel export team/api:1.4.2 --platform linux/arm64 -o api.tar && docker load -i api.tar
docker save myapp:dev | gzip > myapp.tar.gz && regpanel import myapp.tar.gz team/myapp:dev
regpanel pull nginx:1.25 team/nginx:1.25 --to prod
regpanel delete team/api:1.4.1           # 删除标签（会请求确认）
regpanel delete team/api@sha256:… -y     # 按 digest 删除清单，无需确认
regpanel -r staging copy team/api:1.4.2 team/api:1.4.2 --to prod   # 在 registry 间迁移镜像
regpanel --json repos | jq -r '.repositories[]'
printf '%s' 'S3cret!' | regpanel hash-password
```

## 文档

| 文档 | 内容 |
|---|---|
| [docs/architecture.md](docs/architecture.md) | 架构、图示、数据流 |
| [docs/configuration.md](docs/configuration.md) | 全部 YAML 参数、文件合并、热重载 |
| [docs/deployment.md](docs/deployment.md) | 二进制 + systemd、Docker、Compose 与 Kubernetes 边车、TLS、认证 |
| [docs/usage.md](docs/usage.md) | 界面、快捷键、HTTP API |
| [docs/mcp.md](docs/mcp.md) | AI 代理的 MCP 服务器：接入、工具、安全、[skill](skills/regpanel/SKILL.md) |
| [docs/security.md](docs/security.md) | 威胁模型与防护措施 |
| [docs/testing.md](docs/testing.md) | 单元测试、测试台、CI |

## 开发

```bash
make test     # 带 -race 的单元测试
make lint     # gofmt、go vet、staticcheck
make e2e      # docker compose 中的 registry:2 + 边车测试台及端到端测试
make docker   # 构建容器镜像
```

参与贡献——流程、分支、代码规范与 PR 要求：见
[CONTRIBUTING.md](CONTRIBUTING.md)。Issue 模板位于 `.github/ISSUE_TEMPLATE/`。

变更记录见 [CHANGELOG.md](CHANGELOG.md)。
