# ScreenLog

跨平台本机屏幕回溯、文字识别（OCR）与检索工具，包含桌面客户端（`screenlog-client`）和可选的集中式服务端（`screenlog-server`）。

- 客户端支持本地存储、S3 兼容对象存储、Google Drive 与服务端密文中转；默认仅绑定 `127.0.0.1`。
- 服务端提供鉴权 API、可恢复上传、云端 OCR 接口、FTS5 检索、Web 控制台与 MCP 端点，可通过 Docker 部署。
- 桌面端安装包内置基于 Ed25519 签名清单的自动更新（`update.json` + `update.json.sig`），拒绝未签名、篡改、非匹配公钥与降级版本。

> [!WARNING]
> **Windows 版目前还不能录屏。** 当前屏幕采集后端（`ScreenCaptureKit`）与本地 Vision OCR 仅在 macOS 实现；Windows 客户端在非 macOS 平台上会返回不支持错误（见 `screenlog-client/internal/capture/stub_other.go`、`screenlog-client/internal/ocr/vision_other.go`）。Windows 安装包目前仅用于验证托盘、本地界面、自动更新与连接服务端/MCP 等非录屏能力。

## 下载与安装

前往 [GitHub Releases](https://github.com/sxhoio/screenlog/releases/latest) 下载对应平台的安装包（均附带 `SHA256SUMS.txt` 可用于校验）：

- **macOS（通用架构 arm64 + x86_64，macOS 14.0+）**：`ScreenLog-<version>.dmg`
  - 打开 dmg，将 `ScreenLog.app` 拖入「应用程序」文件夹。
- **Windows（x64，每用户安装，无需管理员权限）**：`ScreenLog-Setup-<version>.exe`
  - 双击按向导完成安装；默认安装到 `%LocalAppData%\Programs\ScreenLog\`，方便自动更新免提权覆盖。

### 未公证 macOS 应用首次打开

当前 macOS 发布包使用自签名代码证书签名（以保证自动更新时的代码身份校验），**未经 Apple Developer 公证（notarized）**。首次打开若弹出「无法验证开发者」或「已损坏，无法打开」提示：

1. 先尝试**右键点击** `ScreenLog.app` → 选择「打开」→ 在弹窗中点击「打开」。
2. 若系统仍拦截（macOS 15+ 常见于「隐私与安全性」），打开「系统设置」→「隐私与安全性」→ 向下滚动找到 ScreenLog 的拦截提示，点击「仍要打开」并输入开机密码确认。
3. 如提示已损坏或来自互联网无法打开，可在终端移除隔离属性后再启动：
   ```bash
   xattr -dr com.apple.quarantine /Applications/ScreenLog.app
   ```
4. 首次启动录屏前，在「系统设置」→「隐私与安全性」→「屏幕与系统音频录制」中勾选 `ScreenLog`。

### 未签名 Windows 安装包首次打开

当前 Windows 安装包与 `ScreenLog.exe` **未使用 Authenticode 代码签名证书**（自动更新依赖内置公钥校验签名清单 `update.json.sig` 与包哈希）。首次运行若触发 Microsoft Defender SmartScreen「Windows 已保护你的电脑」：

1. 点击弹窗中的「**更多信息**」。
2. 核对文件来自本项目 GitHub Releases（建议先核对 `SHA256SUMS.txt`），然后点击「**仍要运行**」。
3. 安装后从开始菜单或桌面快捷方式启动即可；如需卸载，在「设置 → 应用 → 已安装的应用」中卸载 ScreenLog。

### 校验下载文件

```bash
# macOS
shasum -a 256 -c SHA256SUMS.txt --ignore-missing

# Linux
sha256sum -c SHA256SUMS.txt --ignore-missing
```

```powershell
# Windows PowerShell
Get-FileHash .\ScreenLog-Setup-<version>.exe -Algorithm SHA256
```

## 自动更新

安装包启动后会在后台按计划检查 `https://github.com/sxhoio/screenlog/releases/latest/download/update.json`（及 `.sig`）：

- 使用构建时内置的 Ed25519 公钥验证签名，再校验下载包的精确字节数与 SHA-256。
- macOS 额外验证新版本应用包的签名身份匹配当前应用；更新失败时由 watchdog 自动回滚。
- Windows 采用每用户目录就地替换，无需提权。

也可在客户端托盘或本地网页中手动触发检查更新。

## 服务端镜像（Docker）

发布 tag（`v*`）时会自动构建并推送多架构（`linux/amd64`、`linux/arm64`）镜像到 GitHub Container Registry：

```bash
docker pull ghcr.io/sxhoio/screenlog-server:latest
```

部署配置见 [`screenlog-server/docker-compose.yml`](screenlog-server/docker-compose.yml) 与 [`screenlog-server/.env.example`](screenlog-server/.env.example)。默认绑定 `127.0.0.1:48080`，公网部署请放在 TLS 反向代理之后。

## 仓库结构

- `screenlog-client/` — 桌面客户端（Go + macOS Swift helper）、MCP 服务、本地 Web UI、自动更新与 `screenlog-release` 清单签名工具。
- `screenlog-server/` — 服务端（Go + SQLite FTS5 + Docker）。
- `packaging/` — macOS（`.app` / `.zip` / `.dmg` 与临时钥匙串签名脚本）和 Windows（Inno Setup）打包脚本。
- `scripts/` — 本地启动/停止、验证与自动更新端到端测试脚本（`update-e2e.sh`）。
- `docs/` — [`ARCHITECTURE.md`](docs/ARCHITECTURE.md) 与 [`USAGE.md`](docs/USAGE.md)。
- `.github/workflows/` — Push/PR CI 与 `v*` tag 自动发布流水线。

## 本地构建与测试

```bash
# 客户端
cd screenlog-client && go test ./... && go build ./cmd/screenlog-client

# 服务端
cd screenlog-server && go test ./... && go build ./cmd/screenlog-server

# 自动更新端到端测试（临时密钥与 --no-record，不会真实录屏）
bash scripts/update-e2e.sh
```

更多说明见 [`docs/USAGE.md`](docs/USAGE.md)、[`screenlog-client/README.md`](screenlog-client/README.md) 与 [`screenlog-server/README.md`](screenlog-server/README.md)。

## 发布流程（维护者）

推送 `vMAJOR.MINOR.PATCH` tag 会触发 [`.github/workflows/release.yml`](.github/workflows/release.yml)：

1. `preflight` 校验 tag 格式并检查以下 GitHub Secrets 是否齐全（缺失则明确失败）：
   - `SCREENLOG_UPDATE_PRIVATE_KEY`（base64 Ed25519 seed，须与 `screenlog-client/internal/update/key.go` 中公钥配对）
   - `MACOS_SIGNING_P12_BASE64`（macOS 代码签名 `.p12` 的 base64，须匹配 `packaging/macos/signing-cert.sha1`）
   - `MACOS_SIGNING_P12_PASSWORD`（`.p12` 密码）
2. 分别在 `macos-latest` 与 `windows-latest` 构建安装包与更新包（PR CI 无法访问上述密钥）。
3. 生成并签名 `update.json` / `update.json.sig` 与 `SHA256SUMS.txt`，创建 GitHub Release。
4. 构建并推送 `ghcr.io/sxhoio/screenlog-server:<version>` 与 `:latest`。
