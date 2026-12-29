# ScreenLog 使用与验证手册

本文档提供 **一键启动**、**端到端验证**、**MCP 接入**、**停止与清理** 及 **需用户亲自授权清单**。  
架构与基准数据见 [ARCHITECTURE.md](ARCHITECTURE.md)，产品需求与红线见 [REQUIREMENTS.md](../REQUIREMENTS.md)。

---

## 1. 一键启动

所有脚本默认仅绑定本机回环地址 `127.0.0.1`，不对外暴露端口，不内置任何个人或云端凭证。

### 1.1 客户端单独模式（推荐默认）

客户端独立完成采集、去重、本地 OCR、分段视频压缩、SQLite FTS5 检索、回溯网页、菜单栏托盘与本地 MCP：

```sh
cd /path/to/screenlog
./scripts/start.sh
```

常用参数：
- `--no-record`：只启动回溯网页和 MCP，不录制屏幕。
- `--headless`：不显示 macOS 菜单栏图标（适合脚本/调试）。
- `--data-dir /path/to/dir`：使用自定义数据目录（默认 `~/.screenlog`）。
- `--max-disk-mb 500`：初始化配置时限制本地最大磁盘占用（例如测试阶段限制 `500` MiB）。
- `--encrypt`：启用本地 `SLG1`（AES-256-GCM）分块加密（自动在 `.run/master.key` 生成 `0600` 密钥文件，或复用 `SCREENLOG_MASTER_KEY`）。

启动后访问：
- 回溯网页：`http://127.0.0.1:47891/`
- 客户端 MCP HTTP：`http://127.0.0.1:47891/mcp`

### 1.2 客户端 + 本地服务端联调模式

`screenlog-server` 为可选扩展，用于多设备汇聚、密文中转、可选云端 OCR 与服务端 MCP：

```sh
cd /path/to/screenlog
# 默认隐私模式：仅中转 SLG1 密文分段，不同步 OCR 明文到服务端
./scripts/start.sh --mode server --max-disk-mb 500

# 如需在服务端网页/MCP 中搜索与查看时间线，显式开启明文索引同步
./scripts/start.sh --mode server --sync-index --max-disk-mb 500
```

启动后访问：
- 客户端回溯网页：`http://127.0.0.1:47891/`
- 服务端网页：`http://127.0.0.1:48080/`（浏览器输入 `.run/server.token` 中的令牌）
- 服务端 MCP HTTP：`http://127.0.0.1:48080/mcp`（必须带 `Authorization: Bearer <token>`）

> **隐私边界提示**：`server_sync_index` 默认为 `false`。此时客户端不调用 `POST /v1/index/frames`，即使启用 `cloud_relay` OCR 也会附带 `skip_index: true`（服务端仅返回识别文本并立即删除临时图片）。只有在你显式开启 `--sync-index` 后，OCR 文本、应用名与窗口标题才会以明文同步至你自己的服务端。

### 1.3 一键停止

```sh
# 停止客户端与服务端（保留 ~/.screenlog 中的录像）
./scripts/stop.sh

# 停止并清理 .run/ 临时运行目录（日志、PID、临时服务端数据）
./scripts/stop.sh --clean-run
```

---

## 2. 一键验证步骤

```sh
cd /path/to/screenlog

# 运行构建 + 权限检查 + 两端 -race 单元测试 + 全链路 E2E 集成测试
./scripts/verify.sh

# 附加 60 秒稳定性压测（采样 Go 堆、RSS、CPU、goroutines、服务端状态）
./scripts/verify.sh --soak-sec 60

# 若提供渲染好的 1080p 多语种样张目录，可额外校验真实中文/英文 OCR 检索命中
./scripts/verify.sh --frames-dir /path/to/frames
```

`scripts/verify.sh` 覆盖内容：
1. 磁盘余量检查（`df -h`）与编译 stripped 二进制（`-ldflags="-s -w"`）。
2. macOS 屏幕录制 TCC 权限检测（`check-permission`，不会弹窗阻塞）。
3. `screenlog-server` 与 `screenlog-client` 全部 `go test -race ./...`。
4. **客户端单独模式全链路**：录制流水线 → VideoToolbox HEVC 硬编 → 常驻 Vision OCR → 静帧去重 → 锁屏/排除应用暂停与恢复 → SQLite FTS5 搜索 → Web UI 精确帧 JPEG 提取（含 ETag `304` 与 CSRF `403`）→ `SLG1` 本地加密回放（无密钥 `423` / 有密钥 `200`）→ 真实 `mcp-stdio` 与 `mcp-http` 二进制调用。
5. **服务端联调模式全链路**：`skip_index: true` 隐私边界校验（0 条服务端帧）→ `401` 鉴权暂停 `auth_paused` 与恢复 → 真实 `screenlog-server` 停机断网模拟与重启补传 → 中转 `SLG1` 密文解密并校验 MP4 结构有效 → 服务端 REST 与 MCP Streamable HTTP。
6. **磁盘上限清理**：验证 WAL checkpoint 后按最旧优先淘汰、保留最新段、级联清理 `frames_fts`、以及清理孤立短 `.json` 文件。
7. **长时间稳定性压测（可选 `--soak-sec`）**：连续录制/去重/OCR/切段/清理/上传/同步并采样内存、CPU、goroutines。

---

## 3. MCP 接入示例

### 3.1 客户端 MCP（推荐日常使用）

**桌面 MCP 客户端**（`stdio` 配置示例）：

```json
{
  "mcpServers": {
    "screenlog": {
      "command": "/path/to/screenlog/screenlog-client/bin/screenlog-client",
      "args": ["mcp-stdio"]
    }
  }
}
```

**Cursor / 其他支持 HTTP 的 MCP 客户端**（独立 HTTP 仅监听 `127.0.0.1`）：

```sh
./screenlog-client/bin/screenlog-client mcp-http --addr 127.0.0.1:47890
```

```json
{
  "mcpServers": {
    "screenlog": {
      "url": "http://127.0.0.1:47890/mcp"
    }
  }
}
```

### 3.2 服务端 MCP（需 Bearer 令牌）

```sh
TOKEN="$(cat .run/server.token)"
curl -s -X POST http://127.0.0.1:48080/mcp \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}'
```

---

## 4. 必须用户亲自完成的授权与配置

以下事项涉及系统隐私或真实云账号，自动化流程不会且不能代为完成：

1. **macOS 屏幕录制权限（TCC）**：  
   打开 `系统设置 → 隐私与安全性 → 屏幕录制`，勾选运行 `screenlog-client` / `screenlog-darwin-helper` 的终端或应用，授权后重启客户端。  
   检查命令：`./screenlog-client/bin/screenlog-client check-permission`（确认 `"screen_recording_granted": true`）。
2. **Google Drive OAuth 授权**：  
   自行在 Google Cloud Console 创建 OAuth 2.0 Desktop App `client_id`，写入 `config.json` 的 `gdrive.client_id`，执行 `./screenlog-client/bin/screenlog-client gdrive-auth` 在浏览器完成授权。
3. **S3 / R2 / MinIO 真实凭证**：  
   通过环境变量 `AWS_ACCESS_KEY_ID`、`AWS_SECRET_ACCESS_KEY`（及可选 `AWS_SESSION_TOKEN`）注入；不要写入仓库或配置文件。
4. **服务端可选 `PP-OCRv5` ONNX 模型**：  
   本机未下载 ONNX 模型权重；如需云端 OCR，可部署外部推理微服务并通过 `SCREENLOG_OCR_ENGINE=external` + `SCREENLOG_OCR_EXTERNAL_URL` 接入。
5. **Windows 平台验证**：  
   当前仅在 macOS arm64 实测；Windows 采集（WGC）、`Windows.Media.Ocr`、托盘与开机自启均待 Windows 环境实测。

---

## 5. 停掉录制与清理测试录像

```sh
# 1. 停止所有客户端/服务端进程
./scripts/stop.sh --clean-run

# 2. 确认无残留进程
pgrep -af 'screenlog-(client|server|darwin-helper)' || echo "no screenlog processes running"

# 3. 清理指定测试数据目录（切勿误删个人正式录像）
rm -rf /path/to/test-data-dir
```

---

## 6. 联调实测发现并已修复的问题

| 问题 | 根因 | 修复 |
| --- | --- | --- |
| **macOS 27.2.1 上 `Vision` 默认 OCR 冷启动卡死 >90s** | `VNRecognizeTextRequest.automaticallyDetectsLanguage = true` 在当前系统环境下触发超长模型初始化/卡顿，导致队列超时丢弃文本 | 将 `config.DefaultConfig().OCRAutoDetectLang` 默认改为 `false`，使用显式多语种列表 `["zh-Hans","zh-Hant","en-US","ja-JP","ko-KR"]`（实测冷启 `<0.3s`，单帧 `102–222ms`）；仍可在设置中手动开启自动语种检测 |
| **磁盘上限清理误删最新分段** | `retention.Prune` 在测量 `DirSize` 前未执行 `WAL checkpoint`，未落盘的 `index.db-wal` 虚增 500+ KiB 导致连同最新分段一起被淘汰 | 在磁盘上限循环前先调用 `index.CheckpointWAL(ctx, db)`；并修复 `removeOrphanSegments` 中按 `.manifest.json` 长度切片的安全隐患 |
| **FFmpeg 9.1 帧提取回退失败** | `extractWithFFmpeg` 使用了已在 FFmpeg 9.1 中移除的 `-vsync 0` 参数 | 替换为 `-fps_mode passthrough` |
| **客户端退出时共享 SQLite 句柄竞态** | `runApp` 中 `defer db.Close()` 早于后台 `recorder`/`uploader`/`syncer` goroutine 退出 | 增加 `sync.WaitGroup`（LIFO `defer bgWG.Wait()`）确保后台工作协程退出后再关闭数据库 |
| **离线重启后补传探测延迟至 5 分钟** | `Uploader.probeAndRecover` 仅在 `u.online == false` 时探测，重启后默认 `u.online = true` 导致跳过探测 | 同时检查 `upload_queue` 中是否存在处于退避期的 `pending` 记录，重启后 ≤30s 即可探测恢复 |
| **文字界面切窗口时误判为重复帧丢弃** | `DHash64` 原本仅在 `9×8` 网格内单点采样 72 个像素（1080p 覆盖率 `<0.004%`），大片纯色背景导致不同文字页面哈希碰撞为 `0` | 将 `DHash64` 升级为每格 `8×8` 多点均值采样（4,608 像素），且前台应用或窗口标题变化时重置去重并强制保留一帧 |
