(() => {
  "use strict";

  const PALETTE = [
    "#3b82f6", "#10b981", "#8b5cf6", "#f59e0b",
    "#ec4899", "#06b6d4", "#6366f1", "#14b8a6",
  ];

  const state = {
    view: "timeline",
    status: null,
    dates: [],
    currentDate: "",
    day: null, // {frames, blocks, pause_events}
    frameIndex: -1,
    currentFrameDetail: null,
    highlightQuery: "",
    playTimer: null,
    ocrOpen: false,
    frameReqSeq: 0,
    searchDebounce: null,
    appColors: new Map(),
  };

  const $ = (id) => document.getElementById(id);

  function appColor(name) {
    const key = name || "未知应用";
    if (!state.appColors.has(key)) {
      state.appColors.set(key, PALETTE[state.appColors.size % PALETTE.length]);
    }
    return state.appColors.get(key);
  }

  function escapeHTML(str) {
    return String(str ?? "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function highlightText(text, query) {
    const raw = String(text ?? "");
    const q = String(query ?? "").trim();
    if (!q) return escapeHTML(raw);
    const terms = q.split(/\s+/).filter(Boolean).sort((a, b) => b.length - a.length);
    if (!terms.length) return escapeHTML(raw);
    const pattern = new RegExp(terms.map((t) => t.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")).join("|"), "gi");
    let out = "";
    let last = 0;
    raw.replace(pattern, (m, idx) => {
      out += escapeHTML(raw.slice(last, idx));
      out += "<mark>" + escapeHTML(m) + "</mark>";
      last = idx + m.length;
      return m;
    });
    out += escapeHTML(raw.slice(last));
    return out;
  }

  function fmtTime(ms) {
    const d = new Date(ms);
    return d.toTimeString().slice(0, 8);
  }

  function fmtShortTime(ms) {
    const d = new Date(ms);
    return d.toTimeString().slice(0, 5);
  }

  function fmtDateTime(ms) {
    const d = new Date(ms);
    const p = (n) => String(n).padStart(2, "0");
    return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
  }

  function fmtBytes(n) {
    if (!n || n <= 0) return "0 B";
    const units = ["B", "KB", "MB", "GB", "TB"];
    let i = 0;
    let v = n;
    while (v >= 1024 && i < units.length - 1) {
      v /= 1024;
      i++;
    }
    return `${v.toFixed(v >= 10 || i === 0 ? 0 : 1)} ${units[i]}`;
  }

  function reasonLabel(reason) {
    switch (reason) {
      case "user": return "手动";
      case "lock": return "锁屏";
      case "display_off": return "息屏";
      case "sleep": return "休眠";
      case "excluded_app": return "隐私应用";
      case "disk_full": return "磁盘保护";
      default: return reason || "";
    }
  }

  function localDateToday() {
    const d = new Date();
    const p = (n) => String(n).padStart(2, "0");
    return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`;
  }

  let toastTimer = null;
  function toast(msg, ms = 2200) {
    const el = $("toast");
    el.textContent = msg;
    el.classList.remove("hidden");
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => el.classList.add("hidden"), ms);
  }

  async function api(url, opts) {
    const res = await fetch(url, opts);
    const data = await res.json().catch(() => ({}));
    if (!res.ok) {
      const err = new Error(data.error || `HTTP ${res.status}`);
      err.status = res.status;
      throw err;
    }
    return data;
  }

  // ---- View Switching ----
  function syncViewFromHash() {
    const v = location.hash === "#settings" ? "settings" : "timeline";
    state.view = v;
    $("viewTimeline").classList.toggle("hidden", v !== "timeline");
    $("viewSettings").classList.toggle("hidden", v !== "settings");
    $("navTimeline").classList.toggle("active", v === "timeline");
    $("navSettings").classList.toggle("active", v === "settings");
    if (v === "settings") {
      stopPlayback();
      loadSettings();
    }
  }

  // ---- Status ----
  async function loadStatus() {
    try {
      const st = await api("/api/status");
      state.status = st;
      const dot = $("statusDot");
      const label = $("statusLabel");
      dot.className = "status-dot";
      if (!st.running) {
        label.textContent = "浏览模式";
      } else if (st.paused) {
        dot.classList.add("paused");
        const r = reasonLabel(st.pause_reason);
        label.textContent = r ? `已暂停 · ${r}` : "已暂停";
      } else {
        dot.classList.add("recording");
        label.textContent = "录制中";
      }
    } catch {
      $("statusLabel").textContent = "离线";
    }
  }

  async function togglePause() {
    if (!state.status || !state.status.running) {
      toast("当前未运行录制进程（可通过 screenlog-client run 启动）");
      return;
    }
    const wantPaused = !state.status.paused;
    try {
      await api("/api/pause", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ paused: wantPaused }),
      });
      await loadStatus();
      toast(wantPaused ? "已暂停录制" : "已恢复录制");
    } catch (err) {
      toast(err.message);
    }
  }

  // ---- Dates & Timeline ----
  async function loadDates() {
    try {
      const data = await api("/api/dates");
      state.dates = Array.isArray(data.dates) ? data.dates : [];
    } catch {
      state.dates = [];
    }
    renderDateChips();
  }

  function renderDateChips() {
    const wrap = $("dateChips");
    wrap.innerHTML = "";
    const recent = state.dates.slice(0, 5);
    for (const d of recent) {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "date-chip" + (d.date === state.currentDate ? " active" : "");
      btn.textContent = d.date.slice(5);
      btn.title = `${d.date} · ${d.frame_count} 帧`;
      btn.addEventListener("click", () => loadDay(d.date));
      wrap.appendChild(btn);
    }
  }

  async function loadDay(date, targetFrameID = null) {
    stopPlayback();
    state.currentDate = date || localDateToday();
    $("datePicker").value = state.currentDate;
    renderDateChips();

    try {
      const data = await api(`/api/day?date=${encodeURIComponent(state.currentDate)}`);
      state.day = data;
    } catch (err) {
      toast(`加载日期失败: ${err.message}`);
      state.day = { date: state.currentDate, frames: [], blocks: [], pause_events: [] };
    }

    renderTimelineTrack();

    const frames = state.day.frames || [];
    const range = $("timelineRange");
    if (frames.length === 0) {
      range.disabled = true;
      range.min = "0";
      range.max = "0";
      range.value = "0";
      $("frameCounter").textContent = "0 / 0";
      $("scrubberHead").classList.add("hidden");
      showPlaceholder("该日期暂无记录", "请选择顶部或下方有记录的日期，或点击关键词搜索。");
      clearMeta();
      return;
    }

    range.disabled = false;
    range.min = "0";
    range.max = String(frames.length - 1);

    let idx = frames.length - 1;
    if (targetFrameID) {
      const found = frames.findIndex((f) => f.frame_id === targetFrameID);
      if (found >= 0) idx = found;
    }
    selectFrame(idx, Boolean(targetFrameID));
  }

  function shiftDate(deltaDays) {
    const base = state.currentDate || localDateToday();
    const [y, m, d] = base.split("-").map(Number);
    const dt = new Date(y, m - 1, d + deltaDays);
    const p = (n) => String(n).padStart(2, "0");
    loadDay(`${dt.getFullYear()}-${p(dt.getMonth() + 1)}-${p(dt.getDate())}`);
  }

  function timelineBounds() {
    const frames = (state.day && state.day.frames) || [];
    if (!frames.length) return { start: 0, end: 1 };
    const start = frames[0].ts_ms;
    const end = frames[frames.length - 1].ts_ms;
    if (end <= start) return { start, end: start + 1000 };
    return { start, end };
  }

  function renderTimelineTrack() {
    const blocksEl = $("timelineBlocks");
    const pausesEl = $("timelinePauses");
    const ticksEl = $("timelineTicks");
    const legendEl = $("legendApps");
    blocksEl.innerHTML = "";
    pausesEl.innerHTML = "";
    ticksEl.innerHTML = "";
    legendEl.innerHTML = "";

    const frames = (state.day && state.day.frames) || [];
    if (!frames.length) {
      $("rangeStartLabel").textContent = "--:--";
      $("rangeEndLabel").textContent = "--:--";
      return;
    }

    const { start, end } = timelineBounds();
    const span = end - start;
    const pct = (ms) => Math.max(0, Math.min(100, ((ms - start) / span) * 100));

    $("rangeStartLabel").textContent = fmtShortTime(start);
    $("rangeEndLabel").textContent = fmtShortTime(end);

    const blocks = (state.day && state.day.blocks) || [];
    const seenApps = [];
    const seenSet = new Set();
    for (const b of blocks) {
      const bStart = new Date(b.start_time).getTime();
      const bEnd = new Date(b.end_time).getTime();
      const left = Math.min(99.1, pct(bStart));
      const right = Math.min(100, Math.max(left + 0.9, pct(bEnd)));
      const div = document.createElement("div");
      div.className = "tl-block";
      div.style.left = `${left}%`;
      div.style.width = `${right - left}%`;
      div.style.background = appColor(b.app_name);
      blocksEl.appendChild(div);
      if (b.app_name && !seenSet.has(b.app_name) && seenApps.length < 6) {
        seenSet.add(b.app_name);
        seenApps.push(b.app_name);
      }
    }

    // Pause intervals
    const pauses = (state.day && state.day.pause_events) || [];
    let pauseOpen = null;
    for (const p of pauses) {
      if (p.state === "paused" && pauseOpen === null) {
        pauseOpen = p;
      } else if (p.state === "resumed" && pauseOpen !== null) {
        appendPauseBand(pausesEl, pauseOpen.ts_ms, p.ts_ms, start, span);
        pauseOpen = null;
      }
    }
    if (pauseOpen !== null) {
      appendPauseBand(pausesEl, pauseOpen.ts_ms, end, start, span);
    }

    // Frame tick marks (cap DOM nodes when there are many frames)
    const stride = Math.max(1, Math.ceil(frames.length / 80));
    for (let i = 0; i < frames.length; i += stride) {
      const tick = document.createElement("div");
      tick.className = "tl-tick";
      tick.style.left = `${pct(frames[i].ts_ms)}%`;
      ticksEl.appendChild(tick);
    }

    for (const name of seenApps) {
      const item = document.createElement("span");
      item.className = "legend-item";
      const sw = document.createElement("span");
      sw.className = "legend-swatch";
      sw.style.background = appColor(name);
      item.appendChild(sw);
      item.appendChild(document.createTextNode(name));
      legendEl.appendChild(item);
    }
  }

  function appendPauseBand(container, fromMs, toMs, start, span) {
    if (toMs < start || fromMs > start + span) return;
    const left = Math.max(0, ((fromMs - start) / span) * 100);
    const right = Math.min(100, ((toMs - start) / span) * 100);
    if (right <= left) return;
    const div = document.createElement("div");
    div.className = "tl-pause";
    div.style.left = `${left}%`;
    div.style.width = `${right - left}%`;
    container.appendChild(div);
  }

  function showPlaceholder(title, sub) {
    $("frameImg").classList.add("hidden");
    $("stageLoading").classList.add("hidden");
    $("placeholderTitle").textContent = title;
    $("placeholderSub").textContent = sub;
    $("stagePlaceholder").classList.remove("hidden");
  }

  function clearMeta() {
    $("metaTime").textContent = "--:--:--";
    $("metaApp").classList.add("hidden");
    $("metaWindow").textContent = "";
    $("metaRepeat").classList.add("hidden");
    $("toggleOcrBtn").disabled = true;
    $("copyOcrBtn").disabled = true;
    $("ocrText").textContent = "";
    state.currentFrameDetail = null;
  }

  async function selectFrame(idx, flashMeta = false) {
    const frames = (state.day && state.day.frames) || [];
    if (!frames.length) return;
    const clamped = Math.max(0, Math.min(frames.length - 1, idx));
    state.frameIndex = clamped;
    const frame = frames[clamped];

    $("timelineRange").value = String(clamped);
    $("frameCounter").textContent = `${clamped + 1} / ${frames.length}`;

    const { start, end } = timelineBounds();
    const pct = end > start ? ((frame.ts_ms - start) / (end - start)) * 100 : 50;
    const head = $("scrubberHead");
    head.style.left = `${Math.max(0.4, Math.min(99.6, pct))}%`;
    head.classList.remove("hidden");

    // Optimistic metadata update so scrubbing feels instant
    $("metaTime").textContent = fmtTime(frame.ts_ms);
    if (frame.app_name) {
      $("metaApp").textContent = frame.app_name;
      $("metaApp").classList.remove("hidden");
    } else {
      $("metaApp").classList.add("hidden");
    }
    $("metaWindow").textContent = frame.window_title || "";
    if (frame.repeat_count > 1) {
      $("metaRepeat").textContent = `×${frame.repeat_count}`;
      $("metaRepeat").classList.remove("hidden");
    } else {
      $("metaRepeat").classList.add("hidden");
    }

    if (flashMeta) {
      const bar = $("metaBar");
      bar.classList.remove("flash");
      void bar.offsetWidth;
      bar.classList.add("flash");
      setTimeout(() => bar.classList.remove("flash"), 1200);
    }

    const seq = ++state.frameReqSeq;

    // Fetch frame image
    if (frame.deleted_local) {
      showPlaceholder("视频分段已清理", "该时刻的 OCR 文本索引仍保留，可点击“OCR 原文”查看。");
    } else if (frame.encrypted) {
      $("stageLoading").classList.remove("hidden");
      tryLoadImage(frame.frame_id, seq, "加密分段", "请通过环境变量 SCREENLOG_MASTER_KEY 解密后再预览画面。");
    } else {
      $("stageLoading").classList.remove("hidden");
      tryLoadImage(frame.frame_id, seq, "无法加载画面", "视频分段文件可能不存在或正在写入中。");
    }

    // Fetch frame detail + OCR text
    try {
      const detail = await api(`/api/frame/${encodeURIComponent(frame.frame_id)}`);
      if (seq !== state.frameReqSeq) return;
      state.currentFrameDetail = detail;
      const hasText = Boolean(detail.ocr_text && detail.ocr_text.trim());
      $("toggleOcrBtn").disabled = !hasText;
      $("copyOcrBtn").disabled = !hasText;
      const metaParts = [];
      if (detail.ocr_engine) metaParts.push(detail.ocr_engine);
      if (detail.ocr_lang) metaParts.push(detail.ocr_lang);
      if (detail.width && detail.height) metaParts.push(`${detail.width}×${detail.height}`);
      $("ocrMeta").textContent = metaParts.length ? `OCR 原文 · ${metaParts.join(" · ")}` : "OCR 原文";
      $("ocrText").innerHTML = hasText
        ? highlightText(detail.ocr_text, state.highlightQuery)
        : "该帧暂无 OCR 文字";
    } catch {
      if (seq !== state.frameReqSeq) return;
      $("toggleOcrBtn").disabled = true;
      $("copyOcrBtn").disabled = true;
    }
  }

  function tryLoadImage(frameID, seq, fallbackTitle, fallbackSub) {
    const img = $("frameImg");
    const url = `/api/frame/${encodeURIComponent(frameID)}/image`;
    const loader = new Image();
    loader.onload = () => {
      if (seq !== state.frameReqSeq) return;
      img.src = url;
      img.classList.remove("hidden");
      $("stagePlaceholder").classList.add("hidden");
      $("stageLoading").classList.add("hidden");
    };
    loader.onerror = () => {
      if (seq !== state.frameReqSeq) return;
      showPlaceholder(fallbackTitle, fallbackSub);
    };
    loader.src = url;
  }

  function stopPlayback() {
    if (state.playTimer) {
      clearInterval(state.playTimer);
      state.playTimer = null;
      $("playBtn").textContent = "播放";
    }
  }

  function togglePlayback() {
    if (state.playTimer) {
      stopPlayback();
      return;
    }
    const frames = (state.day && state.day.frames) || [];
    if (frames.length <= 1) return;
    if (state.frameIndex >= frames.length - 1) {
      selectFrame(0);
    }
    $("playBtn").textContent = "停止";
    state.playTimer = setInterval(() => {
      const list = (state.day && state.day.frames) || [];
      if (state.frameIndex >= list.length - 1) {
        stopPlayback();
        return;
      }
      selectFrame(state.frameIndex + 1);
    }, 900);
  }

  // ---- Search ----
  async function runSearch(query) {
    const q = String(query ?? "").trim();
    const box = $("searchResults");
    if (!q) {
      box.classList.add("hidden");
      state.highlightQuery = "";
      return;
    }
    box.classList.remove("hidden");
    box.innerHTML = `<div class="search-empty">搜索中…</div>`;
    try {
      const data = await api(`/api/search?q=${encodeURIComponent(q)}&limit=30`);
      const items = Array.isArray(data.items) ? data.items : [];
      if (!items.length) {
        box.innerHTML = `<div class="search-empty">未找到与“${escapeHTML(q)}”匹配的时刻</div>`;
        return;
      }
      box.innerHTML = `<div class="search-meta">找到 ${items.length} 个匹配时刻 · 点击跳转</div>`;
      for (const item of items) {
        const btn = document.createElement("button");
        btn.type = "button";
        btn.className = "search-item";
        const repeat = item.repeat_count > 1 ? ` ×${item.repeat_count}` : "";
        btn.innerHTML = `
          <div class="search-item-top">
            <span class="search-item-app">${escapeHTML(item.app_name || "未知应用")}</span>
            <span class="search-item-window">${escapeHTML(item.window_title || "")}</span>
            <span class="search-item-time">${escapeHTML(fmtDateTime(item.ts_ms))}${repeat}</span>
          </div>
          <div class="search-item-snippet">${highlightText(item.snippet || item.window_title || "", q)}</div>
        `;
        btn.addEventListener("click", () => jumpToSearchHit(item, q));
        box.appendChild(btn);
      }
    } catch (err) {
      box.innerHTML = `<div class="search-empty">搜索失败: ${escapeHTML(err.message)}</div>`;
    }
  }

  async function jumpToSearchHit(item, q) {
    $("searchResults").classList.add("hidden");
    state.highlightQuery = q;
    if (location.hash === "#settings") {
      location.hash = "#timeline";
    }
    state.ocrOpen = true;
    $("ocrPanel").classList.remove("hidden");

    if (state.currentDate !== item.date || !state.day) {
      await loadDay(item.date, item.frame_id);
    } else {
      const idx = (state.day.frames || []).findIndex((f) => f.frame_id === item.frame_id);
      if (idx >= 0) {
        selectFrame(idx, true);
      } else {
        await loadDay(item.date, item.frame_id);
      }
    }
  }

  // ---- Settings ----
  async function loadSettings() {
    $("saveStatus").textContent = "";
    $("saveStatus").className = "save-status";
    try {
      const data = await api("/api/settings");
      const cfg = data.config || {};
      $("settingsPathHint").textContent = data.config_path || "";
      $("dataDirText").textContent = cfg.data_dir || "";

      const used = data.disk_used_bytes || 0;
      const cap = cfg.max_disk_bytes || 1;
      $("diskUsedText").textContent = `${fmtBytes(used)} / ${fmtBytes(cap)}`;
      $("diskBarFill").style.width = `${Math.min(100, (used / cap) * 100).toFixed(1)}%`;

      const autoEl = $("setAutostart");
      autoEl.checked = Boolean(data.autostart);
      autoEl.disabled = !data.autostart_supported;
      $("autostartHelp").textContent = data.autostart_supported
        ? (data.autostart_path ? `LaunchAgent: ${data.autostart_path}` : "登录系统后自动启动 ScreenLog 菜单栏")
        : "当前平台暂不支持开机自启（Windows 未验证）";

      $("setAutoUpdate").checked = cfg.auto_update !== false;
      loadUpdateState();

      $("setCaptureFPS").value = cfg.capture_fps ?? 1;
      $("setSegmentSeconds").value = cfg.segment_seconds ?? 300;
      $("setCodec").value = cfg.codec || "auto";
      $("setQuality").value = cfg.quality ?? 65;
      $("setMinHamming").value = cfg.min_hamming_dist ?? 4;

      $("setRetentionDays").value = cfg.retention_days ?? 30;
      $("setMaxDiskGiB").value = Number(((cfg.max_disk_bytes || 0) / (1024 * 1024 * 1024)).toFixed(2));
      $("setStorageMode").value = cfg.storage_mode || "local";
      $("setEncryptLocal").checked = Boolean(cfg.encrypt_local);

      $("setOCREnabled").checked = Boolean(cfg.ocr_enabled);
      $("setOCRAutoDetect").checked = Boolean(cfg.ocr_auto_detect_lang);
      $("setOCRMode").value = cfg.ocr_mode || "local_vision";
      $("setOCRLanguages").value = (cfg.ocr_languages || []).join(", ");
      $("setExcludedApps").value = (cfg.excluded_apps || []).join("\n");
      $("setExcludedBundles").value = (cfg.excluded_bundle_ids || []).join("\n");

      const s3 = cfg.s3 || {};
      $("setS3Endpoint").value = s3.endpoint || "";
      $("setS3Region").value = s3.region || "";
      $("setS3Bucket").value = s3.bucket || "";
      $("setS3Prefix").value = s3.prefix || "";

      const gd = cfg.gdrive || {};
      $("setGDriveClientID").value = gd.client_id || "";
      $("setGDriveFolderID").value = gd.folder_id || "";
      $("setServerURL").value = cfg.server_url || "";
      $("setServerTokenEnv").value = cfg.server_token_env || "";
      $("setServerSyncIndex").checked = !!cfg.server_sync_index;
      $("setMCPAddr").value = cfg.mcp_http_addr || "127.0.0.1:47890";
    } catch (err) {
      $("saveStatus").textContent = `加载设置失败: ${err.message}`;
      $("saveStatus").className = "save-status err";
    }
  }

  async function loadUpdateState() {
    try {
      const data = await api("/api/update");
      $("versionLabel").textContent = `版本 ${data.version}`;
      $("updateStatus").textContent = data.status || "";
    } catch {
      $("updateStatus").textContent = "当前模式不支持更新";
    }
  }

  async function checkUpdate() {
    try {
      await api("/api/update/check", { method: "POST" });
      $("updateStatus").textContent = "正在检查更新…";
      [2000, 8000, 30000].forEach((ms) => setTimeout(loadUpdateState, ms));
    } catch (err) {
      toast(`检查更新失败: ${err.message}`);
    }
  }

  async function quitApp() {
    if (!window.confirm("退出后将停止录制，确定退出 ScreenLog？")) return;
    try {
      await api("/api/quit", { method: "POST" });
      toast("ScreenLog 已退出");
    } catch (err) {
      toast(`退出失败: ${err.message}`);
    }
  }

  async function saveSettings(e) {
    e.preventDefault();
    const status = $("saveStatus");
    status.textContent = "保存中…";
    status.className = "save-status";

    const lines = (id) => $(id).value.split("\n").map((s) => s.trim()).filter(Boolean);
    const langs = $("setOCRLanguages").value.split(",").map((s) => s.trim()).filter(Boolean);
    const maxDiskGiB = Number($("setMaxDiskGiB").value) || 20;

    const payload = {
      capture_fps: Number($("setCaptureFPS").value),
      segment_seconds: Number($("setSegmentSeconds").value),
      codec: $("setCodec").value,
      quality: Number($("setQuality").value),
      min_hamming_dist: Number($("setMinHamming").value),
      retention_days: Number($("setRetentionDays").value),
      max_disk_bytes: Math.round(maxDiskGiB * 1024 * 1024 * 1024),
      storage_mode: $("setStorageMode").value,
      encrypt_local: $("setEncryptLocal").checked,
      ocr_enabled: $("setOCREnabled").checked,
      ocr_auto_detect_lang: $("setOCRAutoDetect").checked,
      ocr_mode: $("setOCRMode").value,
      ocr_languages: langs,
      excluded_apps: lines("setExcludedApps"),
      excluded_bundle_ids: lines("setExcludedBundles"),
      s3: {
        endpoint: $("setS3Endpoint").value.trim(),
        region: $("setS3Region").value.trim(),
        bucket: $("setS3Bucket").value.trim(),
        prefix: $("setS3Prefix").value.trim(),
      },
      gdrive: {
        client_id: $("setGDriveClientID").value.trim(),
        folder_id: $("setGDriveFolderID").value.trim(),
      },
      server_url: $("setServerURL").value.trim(),
      server_token_env: $("setServerTokenEnv").value.trim(),
      server_sync_index: $("setServerSyncIndex").checked,
      auto_update: $("setAutoUpdate").checked,
      mcp_http_addr: $("setMCPAddr").value.trim(),
    };
    if (!$("setAutostart").disabled) {
      payload.autostart = $("setAutostart").checked;
    }

    try {
      await api("/api/settings", {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(payload),
      });
      status.textContent = "已保存";
      toast("设置已保存");
      loadStatus();
    } catch (err) {
      status.textContent = `保存失败: ${err.message}`;
      status.className = "save-status err";
    }
  }

  // ---- Wire Events ----
  function bindEvents() {
    window.addEventListener("hashchange", syncViewFromHash);
    $("pauseToggleBtn").addEventListener("click", togglePause);
    $("checkUpdateBtn").addEventListener("click", checkUpdate);
    $("quitBtn").addEventListener("click", quitApp);

    $("searchForm").addEventListener("submit", (e) => {
      e.preventDefault();
      clearTimeout(state.searchDebounce);
      runSearch($("searchInput").value);
    });
    $("searchInput").addEventListener("input", (e) => {
      clearTimeout(state.searchDebounce);
      const val = e.target.value;
      if (!val.trim()) {
        $("searchResults").classList.add("hidden");
        state.highlightQuery = "";
        return;
      }
      state.searchDebounce = setTimeout(() => runSearch(val), 220);
    });
    $("searchInput").addEventListener("focus", () => {
      if ($("searchInput").value.trim() && $("searchResults").innerHTML) {
        $("searchResults").classList.remove("hidden");
      }
    });
    document.addEventListener("click", (e) => {
      if (!$("searchWrap").contains(e.target)) {
        $("searchResults").classList.add("hidden");
      }
    });

    $("datePicker").addEventListener("change", (e) => {
      if (e.target.value) loadDay(e.target.value);
    });
    $("prevDayBtn").addEventListener("click", () => shiftDate(-1));
    $("nextDayBtn").addEventListener("click", () => shiftDate(1));
    $("prevFrameBtn").addEventListener("click", () => {
      stopPlayback();
      selectFrame(state.frameIndex - 1);
    });
    $("nextFrameBtn").addEventListener("click", () => {
      stopPlayback();
      selectFrame(state.frameIndex + 1);
    });
    $("playBtn").addEventListener("click", togglePlayback);

    const range = $("timelineRange");
    range.addEventListener("input", (e) => {
      stopPlayback();
      selectFrame(Number(e.target.value));
    });
    const wrap = $("scrubberWrap");
    const tooltip = $("scrubberTooltip");
    wrap.addEventListener("mousemove", (e) => {
      const frames = (state.day && state.day.frames) || [];
      if (!frames.length) return;
      const rect = wrap.getBoundingClientRect();
      const ratio = Math.max(0, Math.min(1, (e.clientX - rect.left) / rect.width));
      const idx = Math.round(ratio * (frames.length - 1));
      const f = frames[idx];
      tooltip.textContent = `${fmtTime(f.ts_ms)} · ${f.app_name || "未知"}`;
      tooltip.style.left = `${Math.max(40, Math.min(rect.width - 40, e.clientX - rect.left))}px`;
      tooltip.classList.remove("hidden");
    });
    wrap.addEventListener("mouseleave", () => tooltip.classList.add("hidden"));

    $("toggleOcrBtn").addEventListener("click", () => {
      state.ocrOpen = !state.ocrOpen;
      $("ocrPanel").classList.toggle("hidden", !state.ocrOpen);
    });
    $("closeOcrBtn").addEventListener("click", () => {
      state.ocrOpen = false;
      $("ocrPanel").classList.add("hidden");
    });
    $("copyOcrBtn").addEventListener("click", async () => {
      const txt = state.currentFrameDetail && state.currentFrameDetail.ocr_text;
      if (!txt) return;
      try {
        await navigator.clipboard.writeText(txt);
        toast("已复制 OCR 文本");
      } catch {
        toast("复制失败");
      }
    });

    $("settingsForm").addEventListener("submit", saveSettings);

    document.addEventListener("keydown", (e) => {
      const tag = (e.target && e.target.tagName) || "";
      const typing = tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT";
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
        e.preventDefault();
        $("searchInput").focus();
        $("searchInput").select();
        return;
      }
      if (e.key === "Escape") {
        $("searchResults").classList.add("hidden");
        if (typing) e.target.blur();
        return;
      }
      if (typing || state.view !== "timeline") return;
      if (e.key === "ArrowLeft") {
        e.preventDefault();
        stopPlayback();
        selectFrame(state.frameIndex - 1);
      } else if (e.key === "ArrowRight") {
        e.preventDefault();
        stopPlayback();
        selectFrame(state.frameIndex + 1);
      } else if (e.key === " ") {
        e.preventDefault();
        togglePlayback();
      } else if (e.key === "/") {
        e.preventDefault();
        $("searchInput").focus();
      }
    });
  }

  async function init() {
    bindEvents();
    syncViewFromHash();
    await Promise.all([loadStatus(), loadDates()]);
    const initialDate = state.dates.length ? state.dates[0].date : localDateToday();
    await loadDay(initialDate);
    setInterval(loadStatus, 10000);
  }

  init();
})();
