# ScreenLog 架构设计、接口契约与实测基准（v1）

> 更新日期：2026-12-29  
> 状态：架构定稿 & 骨架可编译通过  
> 约束基线：遵守 [REQUIREMENTS.md](../REQUIREMENTS.md) 全部产品要求与红线（只本地提交、不推送、不部署、不内置任何凭证、控制磁盘占用）。

---

## 1. 架构总览与技术栈决策

### 1.1 核心设计原则

1. **客户端完全独立可用**：`screenlog-client` 独立完成屏幕采集、暂停/应用排除、帧去重、原图 OCR、视频分段压缩、SQLite FTS5 全文索引、本地保留清理、托盘/菜单栏与本地回溯界面，以及本地 MCP 服务。`screenlog-server` 严格作为可选扩展（多设备汇聚、可选云端 OCR、密文中转）。
2. **先 OCR 后压缩**：OCR 一律在压缩前的原始位图上运行，避免低码率色度抽样（4:2:0）和量化振铃破坏小字号文字与 CJK 笔画。
3. **预索引，不把原始视频喂给 AI**：MCP 工具直接返回按时刻检索、关键词搜索或按应用/窗口聚合的活动时间线文本，token 消耗可控。
4. **默认端到端加密（E2EE）**：任何离开本机的分段视频在上传前均在客户端完成 `SLG1`（AES-256-GCM 分块 + HKDF-SHA256 派生 DEK）加密。
5. **最小化重依赖**：不引入 Electron / Tauri；客户端采用系统托盘 + `127.0.0.1` 轻量本地网页界面。

### 1.2 实现语言调整说明（Rust → Go）

`REQUIREMENTS.md` 允许在 Go / Rust / C++ 中选择，并允许在有实测依据时调整默认值。本机实测环境如下：

| 检查项 | 实测结果 | 对选型的影响 |
| --- | --- | --- |
| 磁盘余量 (`df -h`) | 启动时仅剩 **7.4 GiB**（硬停线 2.0 GiB） | 不可引入 GB 级新工具链和编译缓存 |
| `rustc` / `cargo` | **未安装** | 安装 rustup 工具链 + crates 缓存 + `target/` 预计消耗 2–4 GB，极易触发 2 GB 停机红线 |
| `go` | **已安装 `go 1.26.4 darwin/arm64`** | 零额外工具链安装成本 |
| 本机已缓存 Go 依赖 | `github.com/modelcontextprotocol/go-sdk@v1.8.0`、`modernc.org/sqlite@v1.64.0`、`golang.org/x/crypto@v0.62.0`、`golang.org/x/oauth2@v0.35.0`、`github.com/google/uuid@v1.6.0` | 完全离线可编译；官方 MCP Go SDK 原生支持 `stdio` 与 `Streamable HTTP`；纯 Go SQLite 免 CGo 交叉编译 |
| 编译产物实测体积 | `screenlog-client` **7.9 MB**、`screenlog-server` **7.8 MB**（`-ldflags="-s -w"`） | 分发体积小，冷启动极快 |

**结论**：两端均采用 **Go 1.26**。macOS 原生能力（`ScreenCaptureKit`、`VideoToolbox`、`Vision`、`NSStatusItem`、锁屏/休眠事件）通过小型 Swift 原生辅助进程（`screenlog-darwin-helper`，通过行分隔 JSON IPC 与 Go 通信）接入，兼顾原生性能、低功耗与纯 Go 业务层可测试性。Windows 原生能力同理通过平台适配层接入。

---

## 2. 端到端数据流

```mermaid
flowchart LR
    subgraph Client["screenlog-client (本地独立运行)"]
        direction TB
        CAP["采集引擎 (1 fps)<br/>macOS: ScreenCaptureKit<br/>Win: WGC"]
        GATE{"状态门控<br/>息屏/锁屏/休眠/暂停/<br/>排除应用(密码管理器)"}
        DEDUP{"dHash64 去重<br/>Hamming ≤ 4 跳过"}
        OCR["原图 OCR 队列<br/>默认: Vision .accurate<br/>可选: ONNX / Cloud Relay"]
        ENC["分段视频编码 (300s)<br/>macOS: hevc_videotoolbox<br/>备选: libsvtav1"]
        IDX["本地 SQLite (WAL)<br/>FTS5 + CJK 二元分词"]
        CRYPTO["客户端加密 (SLG1)<br/>AES-256-GCM + HKDF-DEK"]
        RET["保留/配额清理<br/>30 天 / 20 GiB 上限"]
        Q["断网补传队列<br/>指数退避 2s→5m"]
        UI["127.0.0.1 Web UI<br/>+ 系统托盘"]
        CMCP["客户端 MCP<br/>stdio / 127.0.0.1 HTTP"]
    end

    subgraph Cloud["可选云存储 (直连或中转)"]
        S3["S3 / R2 / MinIO"]
        GD["Google Drive v3<br/>(OAuth PKCE)"]
    end

    subgraph Server["screenlog-server (可选扩展)"]
        API["HTTP API /v1/*<br/>(Bearer 鉴权)"]
        SOCR["云端 OCR Worker<br/>(PP-OCRv5 ONNX)"]
        RELAY["密文中转 Forwarder"]
        SMCP["服务端 MCP<br/>Streamable HTTP + Token"]
    end

    CAP --> GATE
    GATE -- 放行 --> DEDUP
    DEDUP -- 变化帧 --> OCR
    DEDUP -- 变化帧 --> ENC
    OCR --> IDX
    ENC --> IDX
    ENC --> CRYPTO
    CRYPTO --> RET
    CRYPTO --> Q
    IDX --> UI
    IDX --> CMCP
    Q -- 直连 S3 --> S3
    Q -- 直连 Drive --> GD
    Q -- 中转/云OCR --> API
    API --> SOCR
    SOCR -. 返回 OCR JSON .-> IDX
    API --> RELAY
    RELAY -- 仅密文透传 --> S3
    RELAY -- 仅密文透传 --> GD
    API --> SMCP
```

### 2.1 采集与暂停状态机

- 默认采样率：**1 fps**（按显示器独立配置，可调 0.2–2 fps）。
- **暂停条件**（任一命中即停采并写入 `pause_events`）：
  1. 用户通过托盘一键暂停（`reason = "user"`）。
  2. 锁屏（macOS `com.apple.screenIsLocked` / Windows `WTS_SESSION_LOCK`，`reason = "lock"`）。
  3. 息屏（macOS `screensDidSleepNotification` / Windows `GUID_MONITOR_POWER_ON=0`，`reason = "display_off"`）。
  4. 系统休眠（macOS `willSleepNotification`，`reason = "sleep"`）。
  5. 前台焦点窗口属于排除名单（默认：`1Password`、`Bitwarden`、`KeePassXC`、`Keychain Access`、`Passwords`、`LastPass`、`Dashlane`，`reason = "excluded_app"`）。
- **静帧去重**：对缩略到 9×8 灰度的像素计算 64-bit `dHash`，与上一保留帧计算汉明距离；距离 `≤ min_hamming_dist`（默认 `4`）即跳过，不进 OCR 队列、不写入视频段。

---

## 3. OCR 选型：官方文档调研与本机实测

### 3.1 候选方案（基于官方文档）

| 方案 | 官方文档核心结论 | 平台与分发成本 | 多语种覆盖 |
| --- | --- | --- | --- |
| **Apple Vision (`VNRecognizeTextRequest`)** | 官方建议运行时通过 `supportedRecognitionLanguages()` 获取支持列表；`.accurate` + `automaticallyDetectsLanguage = true` 支持自动语种检测；显式设置 `recognitionLanguages` 时以列表顺序为优先级 | macOS 内置，**零额外模型下载** | 本机 macOS 27.2.1 实测支持 **33 种语言**（含 `zh-Hans`, `zh-Hant`, `yue-Hans/Hant`, `en-US`, `ja-JP`, `ko-KR`, `fr-FR`, `de-DE`, `es-ES`, `ru-RU`, `ar-SA`, `hi-IN`, `th-TH`, `vi-VT` 等） |
| **PaddleOCR PP-OCRv5 (ONNX)** | PaddleOCR 3.x 官方文档（`PP-OCRv5_multi_languages`）说明覆盖 **106+ 种语言**，平均多语种识别准确率较 PP-OCRv3 提升 **>30%**；支持 `paddle2onnx` 导出为 ONNX 在 CPU/GPU 运行 | 需下载 ONNX 模型与字典（约数十至百余 MB） | 最强跨平台/Linux 服务端多语种方案 |
| **`Windows.Media.Ocr.OcrEngine`** | 微软官方文档指出能力取决于设备已安装的 OCR 语言包（`AvailableRecognizerLanguages`），默认仅含系统显示语言 | Windows 内置，零模型体积 | 按用户安装的语言包动态扩展 |
| **Tesseract 5** | 本机已安装，当前 `tessdata` 仅含 `eng` 和 `osd`；缺少 CJK 语言包 | 需额外安装各语种 `.traineddata` | 传统方案，混排与 UI 字体表现逊于 Vision / PP-OCRv5 |

### 3.2 本机 M4 实测数据（synthetic 1920×1080 屏幕样张）

为避免申请个人屏幕录制权限并获得精确字符级真值（ground truth），使用 CoreText/AppKit 渲染了 3 张贴近真实桌面的 1920×1080 样张：
- `scene1_ide.png`：深色 VS Code 代码编辑器（Go 代码 + 中文注释 + 侧边栏 + 状态栏，20 行 GT）
- `scene2_multilingual.png`：浅色浏览器文章（**简中 + 繁中 + EN + 日 + 韩 + 法 + 德 + 西** 8 语种混排，12 行 GT）
- `scene3_terminal.png`：深色终端输出（命令 + JSON/表格/路径，12 行 GT）

> 指标说明：`recall` = 去空白小写化后 `SequenceMatcher` 字符召回率；`exact_lines` = 整行完全命中数（注：`scene1` 侧边栏文字未计入 GT 列表，因此对比相对值与 `scene2` 混排表现最具参考价值）。

| 样张 | 引擎 / 参数 | 字符召回率 | 整行精确命中 | 单帧耗时（热态） | 关键观察 |
| --- | --- | ---: | ---: | ---: | --- |
| `scene1_ide` | Vision `.accurate` **auto** | **94.2%** | 12/20 | 49,652.7 ms *(首调冷启)* | 准确保留中英代码与标点 |
| `scene1_ide` | Vision `.accurate` `zh+en` / `8-lang` | 79.3% | 5/20 | 326.3 / 341.5 ms | 显式 `zh-Hans` 居首导致半角标点被转为全角、`API` 误为 `APl` |
| `scene1_ide` | Vision `.fast` | 64.3% | 4/20 | 199.8 ms | 中文乱码，不适合索引 |
| `scene1_ide` | Tesseract `eng` | 90.6% | 15/20 | 362.3 ms | 英文代码强，但完全无法识别中文 |
| `scene2_multi` | Vision `.accurate` **auto** | **98.3%** | **8/12** | **362.6 ms** | **简/繁/英/日/韩/法/德/西全部准确识别**，保留 `é/ü/ú/ó` 与半角标点；仅 1 处大字号标题（`多语种网页阅读器`）误判为西里尔字符 |
| `scene2_multi` | Vision `.accurate` `zh+en` | 87.9% | 1/12 | 223.6 ms | 丢整行韩语；法/德/西变音符号丢失 |
| `scene2_multi` | Vision `.accurate` `8-lang` 显式 | 87.9% | 1/12 | 225.5 ms | 与 `zh+en` 输出完全一致，同样丢整行韩语，说明显式列表下 Vision rev 3 仍受首语言偏置影响 |
| `scene2_multi` | Vision `.fast` | 56.6% | 1/12 | 88.0 ms | CJK 全乱码 |
| `scene2_multi` | Tesseract `eng` | 74.6% | 3/12 | 203.9 ms | CJK/韩文全乱码 |
| `scene3_term` | Vision `.accurate` **auto** | **93.5%** | **10/12** | **93.1 ms** | 准确且极快（热态 <100 ms） |
| `scene3_term` | Vision `.accurate` `zh+en` / `8-lang` | 64.7% | 3/12 | 207.5 / 206.0 ms | 终端符号与缩略全角误转 |
| `scene3_term` | Vision `.fast` | 92.0% | 4/12 | 84.3 ms | 纯英文尚可，符号精度偏低 |
| `scene3_term` | Tesseract `eng` | 99.0% | 6/12 | 331.7 ms | 纯英文终端优秀 |

> 冷启动实测：Vision `.accurate` `zh+en` 首次冷启动 **23,633.7 ms**；切换 `automaticallyDetectsLanguage = true` 首次冷启动 **49,652.7 ms**；预热后同一进程内稳定在 **93–363 ms/帧**，完全满足 1 fps（且去重后通常 0.1–0.4 fps）的实时要求。

### 3.3 OCR 最终选型

- **macOS 客户端默认**：`Vision` `VNRecognizeTextRequest` (revision 3, `.accurate`, `usesLanguageCorrection = true`, **`automaticallyDetectsLanguage = true`**)。必须运行在**常驻 Swift helper 进程**内，避免每次冷启动 24–50s 开销；对大字号标题低置信度结果支持可选主语言列表复核或用户手动切换语言模式。
- **Windows 客户端默认**：`Windows.Media.Ocr`（零额外下载，依赖系统语言包），提供可选 `PP-OCRv5` ONNX 模型包覆盖缺语言包用户。
- **服务端（可选云端 OCR）默认**：`PP-OCRv5` ONNX Worker（CPU/GPU 可部署在 Linux 服务器，106+ 语种）。**本机未下载 ONNX 模型、未实测 PP-OCRv5 精度/耗时**（受磁盘 7 GB 红线限制），列入未验证项。

---

## 4. 视频压缩与分段方案：官方文档调研与本机实测

### 4.1 官方硬件能力确认（Apple M4）

根据 Apple VideoToolbox 官方文档与实测：
- Apple Silicon M4 媒体引擎**支持 H.264 / HEVC（8-bit 与 10-bit `p010le`）/ ProRes 硬件编解码**，以及 **AV1 硬件解码**；
- Apple Silicon M4（含 M4 全系）**没有 AV1 硬件编码器**，AV1 编码须走软件（如 `libsvtav1`）。
- 已知本机环境异常：`/opt/homebrew/bin/ffmpeg` 当前因 `libx265.217.dylib` 动态库缺失不可用；本次实测使用 `/opt/homebrew/opt/ffmpeg-full/bin/ffmpeg`。生产版 macOS 客户端直接调用系统 `VideoToolbox` API，不依赖 Homebrew `ffmpeg`。

### 4.2 本机 M4 实测数据（30 帧 1920×1080 去重变化序列）

测试序列模拟 30 个变化帧（10 帧 IDE 敲代码 + 光标闪烁、10 帧多语种网页滚动、10 帧终端输出），`-framerate 1 -g 30`：
- 原始 30 张 PNG 合计：**5,879,281 bytes（191.4 KiB/帧）**。
- 单张静态图压缩参考（对比帧间压缩优势）：
  - `WebP (q75)`：**48.1–68.6 KiB/帧**（30 帧约 1.8 MB）
  - `JPEG (q5)`：**103.2–146.6 KiB/帧**（30 帧约 3.8 MB）

| 编码配置 | 输出体积 | 每帧体积 | 压缩比 (vs PNG) | 编码总耗时 | 每帧耗时 | SSIM | PSNR (dB) |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| `hevc_vt_8bit_q50` (`hvc1`) | **147,284 B** | **4.8 KiB/f** | **39.9×** | 330 ms | 11.0 ms | 0.9958 | 41.30 |
| `hevc_vt_8bit_q65` (`hvc1`) | **223,674 B** | **7.3 KiB/f** | **26.3×** | 335 ms | 11.2 ms | **0.9985** | **47.86** |
| `hevc_vt_10bit_q50` (`p010le`) | 190,396 B | 6.2 KiB/f | 30.9× | 311 ms | 10.4 ms | 0.9947 | 44.42 |
| `hevc_vt_10bit_q65` (`p010le`) | 293,819 B | 9.6 KiB/f | 20.0× | 312 ms | 10.4 ms | 0.9968 | 50.25 |
| `hevc_vt_10bit_q75` (`p010le`) | 374,881 B | 12.2 KiB/f | 15.7× | 312 ms | 10.4 ms | 0.9971 | 52.24 |
| `h264_vt_q65` (`avc1`) | 254,660 B | 8.3 KiB/f | 23.1× | 328 ms | 10.9 ms | 0.9985 | 48.17 |
| **`svtav1_p6_crf40`** | **220,891 B** | **7.2 KiB/f** | **26.6×** | 398 ms | 13.3 ms | **0.9993** | **52.56** |
| **`svtav1_p8_crf38`** | 265,420 B | 8.6 KiB/f | 22.2× | **281 ms** | **9.4 ms** | **0.9992** | **52.54** |
| **`svtav1_p8_crf45`** | 217,273 B | 7.1 KiB/f | 27.1× | **268 ms** | **8.9 ms** | 0.9987 | 49.14 |
| `x265_fast_crf30` | 1,073,307 B | 34.9 KiB/f | 5.5× | 576 ms | 19.2 ms | 0.9990 | 51.61 |
| `x265_med_crf28` | 1,067,113 B | 34.7 KiB/f | 5.5× | 615 ms | 20.5 ms | 0.9995 | 53.97 |
| `x265_med_crf32` | 885,325 B | 28.8 KiB/f | 6.6× | 620 ms | 20.7 ms | 0.9992 | 50.85 |

*(注：VideoToolbox 耗时含 ffmpeg 进程启动与 PNG 解码；`libx265` 在默认 `-framerate 1` 时基下码率分配明显偏高，未做自定义 `-x265-params` 调优；真实含复杂照片/视频播放的桌面场景体积会高于纯文字 UI 样张，详见第 10 节估算。)*

### 4.3 压缩与分段最终选型

- **分段时长**：默认 **300 秒（5 分钟）** 一个独立分段，或每满 300 个变化帧切分；采用 fragmented MP4 / `faststart`（退出或崩溃时最多损失当前未封口段）。
- **默认编码器（macOS）**：**`hevc_videotoolbox`（H.265 `hvc1`，8-bit `-q:v 65`，GOP=60）**。理由：走 Apple Silicon 硬件媒体引擎，7×24 录制 CPU 与能耗最低；实测 **7.3 KiB/帧、SSIM 0.9985、PSNR 47.86 dB**；浏览器/QuickTime/iOS 原生硬解回放。用户追求极致文字锐度可切换 `p010le` 10-bit（+2.4 dB PSNR，体积增约 31%）。
- **归档 / 跨平台软编备选**：**AV1（`libsvtav1` preset 8 CRF 40–45）**。实测同体积下（7.1–7.2 KiB/帧）**PSNR 比 HEVC VT 8-bit 高出 +1.3 至 +4.7 dB、SSIM 高达 0.9993**，且仅 **8.9 ms/帧**；M3/M4 与现代桌面浏览器均支持 AV1 解码。适合无硬件 HEVC 的平台或客户端/服务端空闲重压归档。

---

## 5. 客户端与服务端接口契约（v1）

- 所有保护端点（`/v1/*` 与 `/mcp`）**必须**携带 `Authorization: Bearer <SCREENLOG_SERVER_TOKEN>`；令牌采用常量时间比对（`subtle.ConstantTimeCompare`）。服务端未配置令牌时返回 `503 Service Unavailable`。
- 服务端默认监听 `127.0.0.1:48080`；公网部署必须置于 TLS 反向代理之后。
- JSON 字段以 `screenlog-client/internal/contracts` 与 `screenlog-server/internal/contracts` 为单一事实来源。

### 5.1 端点列表

| 方法与路径 | 鉴权 | 用途 | 关键请求/响应 |
| --- | --- | --- | --- |
| `GET /healthz` | 公开 | 存活探针 | `200 {"service":"screenlog-server","api":"v1","status":"..."}` |
| `POST /v1/devices/register` | Bearer | 注册/续期设备元数据 | Req: `{device_id, display_name, platform}` → `200 {device_id, registered_at}` |
| `POST /v1/segments/init` | Bearer | 初始化分段分片上传（幂等） | Req: `SegmentUploadInitRequest {manifest, chunk_size, total_parts}` → `200 {upload_id, already_saved, received_parts, expires_at}` |
| `PUT /v1/segments/{uploadID}/parts/{part}` | Bearer | 上传单个密文分片（0-indexed） | Header: `Content-Type: application/octet-stream`, `X-Part-SHA256` → `200 {part, etag}` |
| `POST /v1/segments/{uploadID}/commit` | Bearer | 校验全部分片 SHA-256 并提交/入中转队列 | Req: `{sha256_cipher, total_parts}` → `200 {segment_id, storage_state, remote_key}` |
| `POST /v1/ocr/jobs` | Bearer | 提交单帧云端 OCR（可选） | Req: `OCRJobRequest {frame_id, image_mime, image_base64, languages, retention_hours}` → `202/200 OCRJobResponse` |
| `GET /v1/ocr/jobs/{jobID}` | Bearer | 轮询 OCR 结果 | `200 OCRJobResponse {status, engine, full_text, blocks, latency_ms}` |
| `GET /v1/search` | Bearer | 多设备全文检索（仅当客户端同步索引） | Query: `device_id, q, start_time, end_time, app_name, limit` → `200 {items: []FrameRecord}` |
| `GET /v1/timeline` | Bearer | 按天聚合活动时间线 | Query: `device_id, date, tz, min_block_sec` → `200 {blocks: []TimelineBlock}` |
| `POST/GET /mcp` | Bearer | MCP Streamable HTTP 端点 | 遵循 MCP 规范（go-sdk v1.8.0 支持至 `2026-07-28` 及 `2025-11-25`） |

### 5.2 核心 `SegmentManifest` 契约

```json
{
  "schema_version": 1,
  "segment_id": "0194b1e0-8f2a-7c10-9a1b-2c3d4e5f6a7b",
  "device_id": "dev-macbook-m4",
  "display_id": 1,
  "start_time": "2026-12-29T09:00:00Z",
  "end_time": "2026-12-29T09:05:00Z",
  "codec": "hevc_hvc1",
  "frame_count": 120,
  "width": 1920,
  "height": 1080,
  "plaintext_bytes": 894696,
  "cipher_bytes": 894737,
  "sha256_plain": "<hex>",
  "sha256_cipher": "<hex>",
  "encryption_mode": "e2ee",
  "key_id": "mk-2026-01",
  "wrapped_dek": "<optional base64url>"
}
```

### 5.3 断网补传与错误处理

- 客户端 `upload_queue` 持久化状态：`pending` → `uploading` → `uploaded` / `failed`。
- `init` 返回 `already_saved=true` 时直接标为 `uploaded`（幂等防重）；若返回 `received_parts`，仅补传缺失分片。
- 重试策略：指数退避 `2s → 4s → 8s → ... → 5m` 封顶，并加 ±20% 抖动；网络恢复事件立即唤醒队列。
- `401/403`：暂停上传并在托盘提示检查令牌或授权，不空转刷请求。

---

## 6. 存储布局与保留清理策略

### 6.1 客户端本地布局（默认 `~/.screenlog/`）

```text
~/.screenlog/
├── config.json                  # 非敏感配置（GDrive client_id、保留策略、排除应用）
├── index.db                     # SQLite WAL 主索引 + FTS5
├── index.db-wal / index.db-shm
├── segments/
│   └── YYYY/MM/DD/
│       └── <segment_id>.mp4.slg # 或纯本地模式下 <segment_id>.mp4（可选本地加密）
├── staging/                     # 录制中临时分段 & 待 OCR 帧缓冲（封口即删）
└── logs/
    └── client.log               # 轮转日志（上限 20 MB）
```

### 6.2 云存储对象路径（S3 / R2 / MinIO & Google Drive）

```text
screenlog/v1/<device_id>/YYYY/MM/DD/
├── <segment_id>.mp4.slg         # SLG1 AES-256-GCM 密文分段
└── <segment_id>.manifest.json   # 段元数据（不含 OCR 明文，除非用户显式开启索引同步）
```

- **Google Drive v3**：遵循官方文档 OAuth 2.0 **Desktop App + PKCE（S256）** 流程，本地回环 `127.0.0.1:<ephemeral_port>` 接收回调；上传采用 `uploadType=resumable`（先 `POST` 取 `Location` 会话 URI，持久化进 `upload_queue.session_uri`，断网后 `PUT` + `Content-Range` 续传）。**`client_id` 由用户自行配置，仓库不包含任何凭证**；因无授权账号，真实 Drive 上传标为**未验证**。
- **S3 兼容存储**：支持自定义 `endpoint`、`region`、`bucket`、`prefix` 与 `path_style`（兼容 Amazon S3、Cloudflare R2、MinIO）；大分段走 Multipart Upload。

### 6.3 过期与磁盘上限清理

- 默认保留 **30 天**，且本地数据目录总上限 **20 GiB**（实测阶段红线限定 **500 MB**）。
- 每 5 分钟及每次新分段封口后执行清理循环：
  1. 先删除 `end_ts_ms < now - retention_days` 的最旧分段及对应文件。
  2. 若总占用仍 `> max_disk_bytes`，按 `start_ts_ms ASC` 持续淘汰最旧分段（即使尚未完成上传也优先保住磁盘不爆，并在托盘与日志告警）。
  3. 同步级联删除 `frames` 与 `frames_fts` 对应记录，定期增量 `PRAGMA incremental_vacuum` 回收空洞。

---

## 7. SQLite 索引结构与 CJK 检索设计

主表已在 `screenlog-client/internal/index/index.go` 中落地并通过单元测试：

- `segments`：分段元数据、时间范围、编码、明/密文体积、SHA-256、上传状态。
- `frames`：每个保留变化帧的 `segment_id`、`frame_index`、`ts_ms`、`app_name`、`app_bundle_id`、`window_title`、`dhash`、`ocr_engine`、`ocr_text`、`ocr_tokens`。
- `frames_fts`（FTS5 虚表，`tokenize = 'unicode61 remove_diacritics 2'`）：索引 `app_name`、`window_title`、`ocr_tokens`。
- `pause_events`：暂停/恢复审计记录（用于在时间轴 UI 中明确标注空白时段原因）。
- `upload_queue`：离线补传队列、重试次数、`next_retry_ms`、`session_uri`。

### 7.1 CJK 二元分词（`TokenizeForFTS`）

SQLite 内置 `unicode61` 分词器默认按空白切分，无法直接对无空格中文/日文/韩文子串做准确召回。客户端在入库与查询两端共用 `TokenizeForFTS`：
- 拉丁/数字/下划线词保留完整小写词元（如 `aes`、`256`、`screenlog`）。
- CJK 连续字符（汉字、假名、谚文）切分为重叠二元词元（如 `"屏幕录制"` → `"屏幕 幕录 录制"`），单字保留原字。
- 优势：零外部 ICU/结巴依赖，纯 Go 实现，索引膨胀可控，中文 2+ 字关键词召回稳定。

### 7.2 活动时间线聚合算法（供 `screenlog_daily_timeline` 与 UI）

1. 按 `date` + `timezone` 读取当日 `frames`（按 `ts_ms ASC`）与 `pause_events`。
2. 连续帧若 `(app_name, window_title)` 相同且间隔 `≤ 120s` 且中间无暂停事件，合并为一个 `TimelineBlock`。
3. 短于 `min_block_sec`（默认 `30s`）的闪切窗口并入相邻主块（保留计数）。
4. 对每个块抽取去重后的高频关键词/首尾代表性 OCR 句生成 `summary_text`，避免把全量帧文本倾倒给 AI。

---

## 8. MCP 工具定义

依据 MCP 官方规范（`github.com/modelcontextprotocol/go-sdk@v1.8.0` 支持 `stdio` 与 `Streamable HTTP`，兼容规范 `2025-11-25` 及 `2026-07-28`）：
- **客户端**：支持 `stdio`（供桌面 AI 直接拉起子进程）和 **仅监听 `127.0.0.1:47890/mcp`** 的 Streamable HTTP（校验 `Origin` 防止 DNS Rebinding）。
- **服务端**：`Streamable HTTP`（`/mcp`），**强制要求 Bearer Token**。

| 工具名 | 端 | 参数 (JSON Schema 核心字段) | 返回内容 |
| --- | --- | --- | --- |
| `screenlog_get_moment` | 客户端 / 服务端 | `timestamp` (RFC3339, 必填), `window_sec` (默认 60), `device_id` (仅服务端可选) | 最接近时刻的 `FrameRecord`（应用名、窗口标题、预提取 OCR 文本、分段定位） |
| `screenlog_search` | 客户端 / 服务端 | `query` (必填), `start_time`, `end_time`, `app_name`, `limit` (默认 20, 上限 100), `device_id` (仅服务端) | 按相关性与时间排序的 `[]FrameRecord`（含片段摘要） |
| `screenlog_daily_timeline` | 客户端 / 服务端 | `date` (`YYYY-MM-DD`, 必填), `timezone`, `min_block_sec` (默认 30), `device_id` (仅服务端) | 去重合并后的 `[]TimelineBlock`（起止时间、时长、应用、窗口、摘要、分段 ID） |
| `screenlog_status` | 客户端 | 无 | 录制状态、暂停原因、磁盘已用/上限、保留天数、待上传队列深度、OCR 引擎 |

---

## 9. 加密、密钥与中转信任模型

### 9.1 `SLG1` 分块文件格式（已在 `internal/crypto` 实现并单测）

```text
Header (21 bytes):
  [4B magic = "SLG1"][1B version = 1][4B chunk_size = 1048576][12B base_nonce]
Chunks (repeated until EOF):
  [4B cipher_len][AES-256-GCM(plaintext_chunk, nonce = base_nonce ^ idx, aad = "SLG1"|ver|idx|segment_id)]
```

- **密钥派生**：每个分段使用独立 256-bit DEK：
  `DEK = HKDF-SHA256(ikm = master_key, salt = "screenlog-dek-v1", info = segment_id)`
- **防篡改/防重放/防替换**：AAD 绑定协议头、版本、块序号和 `segment_id`，任何分块调换、截断或跨分段复制均在 GCM 验签阶段失败（已通过单元测试验证）。
- **主密钥保存**：macOS Keychain / Windows Credential Manager，或由用户口令经 Argon2id 派生；提供加密导出恢复码供跨设备解密。**绝不硬编码或提交至仓库**。

### 9.2 两种运行模式的密钥归属边界

| 维度 | `e2ee` 模式（默认，强隐私） | `relay_ocr_envelope` 模式（仅用户显式启用云端 OCR / 服务端搜索时） |
| --- | --- | --- |
| **视频分段主密钥** | **仅客户端持有**（OS Keychain / 用户口令） | **仅客户端持有**（视频分段仍然全程 E2EE） |
| **服务端可见内容** | 仅见 `segment_id`、时间范围、字节数、密文 | 仅见用户主动提交的**单帧 OCR 临时图像**（识别完即删 `retention_hours=0`）及可选同步的文本索引 |
| **云存储（S3 / Drive）可见内容** | 仅 `SLG1` 密文对象 + 无敏感原文的 manifest | 同左，云存储仍只见密文 |
| **服务端 MCP 能力** | 若未同步索引则仅可查段元数据；搜索/时间线在客户端 MCP 完成 | 可跨设备执行 `screenlog_search` 与 `screenlog_daily_timeline` |
| **信任假设** | 零信任中转服务端与云存储 | 信任用户自己部署的服务端处理提交帧的 OCR 与文本索引 |

---

## 10. 带宽与磁盘占用估算

基于本机 M4 实测 `hevc_vt_8bit_q65` = **7.3 KiB/帧**（纯文字/代码/网页 UI），同时考虑真实桌面含图片、视频、动画时平均码率会上升约 **2×–4×**，给出三档推演（假设每天亮屏活跃 10 小时，静帧去重后平均保留率）：

| 使用强度 | 去重后平均帧率 | 每日保留帧数 | 实测下限 (7.3 KiB/f) | 真实桌面估算 (15–30 KiB/f) | 30 天估算 (不含索引) | 30 天 SQLite+FTS5 | 24h 上传平均带宽 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| **轻度**（阅读/文档/长静止） | 0.10 fps | 3,600 | ~26 MiB/天 | ~53–105 MiB/天 | **1.6–3.2 GiB** | ~80–150 MiB | ~5–10 kbps |
| **中度**（写代码/浏览/切窗口） | 0.25 fps | 9,000 | ~64 MiB/天 | ~132–264 MiB/天 | **3.9–7.7 GiB** | ~200–400 MiB | ~12–25 kbps |
| **重度**（高频切换/动画/2K+） | 0.50 fps | 18,000 | ~128 MiB/天 | ~264–527 MiB/天 | **7.7–15.4 GiB** | ~400–800 MiB | ~25–50 kbps |

*（若启用 24 小时连续高动态录制不暂停、不休眠，按 0.5 fps × 86,400s = 43,200 帧/天估算约 **0.6–1.3 GiB/天**，30 天 **18–38 GiB**，此时默认 **20 GiB 磁盘上限**会触发先删最旧分段保护磁盘。）*

---

## 11. 仓库骨架与验证状态矩阵

本仓库包含两个子项目：
- `screenlog-client/`：CLI、配置、契约、dHash 去重、`SLG1` 加解密、SQLite WAL+FTS5（含 CJK 分词）、存储接口、MCP（`stdio` + `127.0.0.1` HTTP）、托盘与 Web UI 骨架。
- `screenlog-server/`：CLI、配置、契约、强制 Bearer 鉴权 HTTP 路由（`/healthz`、`/v1/*`、`/mcp`）、云端 OCR Worker 接口、密文中转接口、SQLite 服务端表结构。

### 验证状态

| 模块 / 能力 | 状态 | 说明 |
| --- | --- | --- |
| macOS Vision OCR 语言与准确率/耗时基准 | **已实测** | macOS 27.2.1 M4，3 张 1920×1080 多语种样张，覆盖 rev 3 `auto`/`explicit`/`fast` 与 Tesseract `eng` |
| macOS VideoToolbox H.264/HEVC 与 SVT-AV1 / x265 压缩基准 | **已实测** | 30 帧 1920×1080 序列，实测体积、编码耗时、SSIM、PSNR |
| `screenlog-client` 与 `screenlog-server` 编译 + 单元测试 | **已实测** | `go test ./...` 全部通过，stripped 二进制各约 7.9 MB |
| `SLG1` AES-256-GCM 加解密与 AAD 防篡改 | **已实测** | 单元测试往返与错误 `segment_id` 拒验通过 |
| CJK 二元分词与 SQLite FTS5 建表 | **已实测** | 单元测试通过 |
| 服务端 Bearer Token 鉴权中间件 | **已实测** | `/healthz` 200、缺/错 Token 401、有效 Token 放行 |
| 真实屏幕录制（`ScreenCaptureKit`）与 TCC 授权 | **未验证** | 需用户亲自授权“屏幕录制”，后续卡片 2 实现 |
| `PP-OCRv5` ONNX 模型推理精度与性能 | **未验证** | 本机磁盘仅剩 ~6–7 GB，未下载模型 |
| Windows 平台（WGC / `Windows.Media.Ocr` / `NotifyIcon`） | **未验证** | 无 Windows 环境 |
| Google Drive / S3 真实云端上传与 OAuth 授权 | **未验证** | 需用户自备 `client_id` / bucket 凭证并亲自授权 |
| 长期 7×24 稳定性与断网补传联调 | **未验证** | 留待后续卡片 6–8 |
