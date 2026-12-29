(() => {
  const TOKEN_KEY = "screenlog_server_token";
  const THEME_KEY = "screenlog_server_theme";
  const $ = (id) => document.getElementById(id);

  const APP_PALETTE = [
    "#2563eb", "#0891b2", "#059669", "#7c3aed", "#d97706",
    "#db2777", "#4f46e5", "#0d9488", "#ea580c", "#65a30d",
  ];

  const state = {
    token: sessionStorage.getItem(TOKEN_KEY) || "",
    route: "overview",
    deviceId: "",
    status: null,
    devices: [],
    segments: [],
    uploads: [],
    ocrJobs: [],
    dates: [],
    dayData: null,
    currentDate: "",
    tlMode: "day", // day | search | moment
    tlAppFilter: "",
    tlSelectedBlockIdx: -1,
    tlCurrentOcr: "",
    searchItems: [],
    searchQuery: "",
    searchSelectedFrame: null,
    segStateFilter: "",
    segTextFilter: "",
    ocrStatusFilter: "",
    ocrPendingFile: null,
    mcpSessionId: "",
    mcpReqId: 1,
    mcpLastResult: "",
    autoRefreshTimer: null,
    modalConfirmFn: null,
  };

  /* -------------------- Utilities -------------------- */

  function escapeHTML(s) {
    return String(s == null ? "" : s).replace(/[&<>"']/g, (c) => (
      { "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]
    ));
  }

  function fmtBytes(n) {
    const v = Number(n || 0);
    if (v <= 0) return "0 B";
    const units = ["B", "KiB", "MiB", "GiB", "TiB"];
    let i = 0;
    let x = v;
    while (x >= 1024 && i < units.length - 1) { x /= 1024; i++; }
    return `${x < 10 && i > 0 ? x.toFixed(2) : x < 100 && i > 0 ? x.toFixed(1) : Math.round(x)} ${units[i]}`;
  }

  function fmtDuration(sec) {
    const s = Math.max(0, Math.round(Number(sec || 0)));
    if (s < 60) return `${s}s`;
    const m = Math.floor(s / 60);
    const rs = s % 60;
    if (m < 60) return rs ? `${m}m ${rs}s` : `${m}m`;
    const h = Math.floor(m / 60);
    const rm = m % 60;
    return rm ? `${h}h ${rm}m` : `${h}h`;
  }

  function fmtUptime(sec) {
    const s = Math.max(0, Number(sec || 0));
    if (s < 60) return `${s}s`;
    const m = Math.floor(s / 60);
    if (m < 60) return `${m}m`;
    const h = Math.floor(m / 60);
    if (h < 24) return `${h}h ${m % 60}m`;
    const d = Math.floor(h / 24);
    return `${d}d ${h % 24}h`;
  }

  function fmtTime(v) {
    const d = new Date(v);
    if (Number.isNaN(d.getTime())) return String(v || "—");
    return d.toLocaleTimeString([], { hour12: false });
  }

  function fmtDateTime(v) {
    if (!v) return "—";
    const d = new Date(v);
    if (Number.isNaN(d.getTime())) return String(v);
    return d.toLocaleString([], { hour12: false });
  }

  function fmtRelative(v) {
    if (!v) return "—";
    const d = new Date(v);
    if (Number.isNaN(d.getTime())) return String(v);
    const diff = Math.round((Date.now() - d.getTime()) / 1000);
    if (diff < 10) return "刚刚";
    if (diff < 60) return `${diff} 秒前`;
    if (diff < 3600) return `${Math.floor(diff / 60)} 分钟前`;
    if (diff < 86400) return `${Math.floor(diff / 3600)} 小时前`;
    return `${Math.floor(diff / 86400)} 天前`;
  }

  function localDateISO(d = new Date()) {
    const y = d.getFullYear();
    const m = String(d.getMonth() + 1).padStart(2, "0");
    const day = String(d.getDate()).padStart(2, "0");
    return `${y}-${m}-${day}`;
  }

  function localDateTimeValue(d = new Date()) {
    const pad = (n) => String(n).padStart(2, "0");
    return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}:${pad(d.getSeconds())}`;
  }

  function shiftDate(dateStr, deltaDays) {
    const parts = (dateStr || localDateISO()).split("-").map(Number);
    const dt = new Date(parts[0], (parts[1] || 1) - 1, (parts[2] || 1) + deltaDays);
    return localDateISO(dt);
  }

  function appColor(name) {
    const str = String(name || "unknown");
    let h = 0;
    for (let i = 0; i < str.length; i++) h = (h * 31 + str.charCodeAt(i)) >>> 0;
    return APP_PALETTE[h % APP_PALETTE.length];
  }

  function highlightText(text, query) {
    const safe = escapeHTML(text || "");
    const q = (query || "").trim();
    if (!q) return safe;
    const terms = Array.from(new Set(q.split(/\s+/).filter((t) => t.length > 0))).slice(0, 6);
    if (!terms.length) return safe;
    const pat = terms.map((t) => escapeHTML(t).replace(/[.*+?^${}()|[\]\\]/g, "\\$&")).join("|");
    try {
      return safe.replace(new RegExp(`(${pat})`, "gi"), "<mark>$1</mark>");
    } catch {
      return safe;
    }
  }

  function storageStateMeta(st) {
    switch (st) {
      case "relayed": return { label: "已中转", cls: "badge-ok" };
      case "staged": return { label: "待中转", cls: "badge-info" };
      case "relay_failed": return { label: "中转失败", cls: "badge-danger" };
      case "auth_paused": return { label: "鉴权暂停", cls: "badge-warn" };
      case "deleted": return { label: "已删除", cls: "" };
      default: return { label: st || "未知", cls: "" };
    }
  }

  function ocrStatusMeta(st) {
    switch (st) {
      case "done": return { label: "已完成", cls: "badge-ok" };
      case "queued": return { label: "队列中", cls: "badge-info" };
      case "failed": return { label: "失败", cls: "badge-danger" };
      case "purged": return { label: "已清理", cls: "" };
      default: return { label: st || "—", cls: "" };
    }
  }

  function pauseReasonLabel(r) {
    const map = {
      user: "用户手动暂停",
      lock: "系统锁屏",
      display_off: "显示器息屏",
      sleep: "系统休眠",
      excluded_app: "排除隐私应用",
    };
    return map[r] || r || "暂停";
  }

  function toast(msg, kind = "") {
    const stack = $("toastStack");
    const el = document.createElement("div");
    el.className = "toast" + (kind ? " " + kind : "");
    el.textContent = msg;
    stack.appendChild(el);
    setTimeout(() => { el.remove(); }, 3200);
  }

  async function copyText(text, label = "已复制到剪贴板") {
    if (!text) return;
    try {
      await navigator.clipboard.writeText(text);
      toast(label, "ok");
    } catch {
      const ta = document.createElement("textarea");
      ta.value = text;
      document.body.appendChild(ta);
      ta.select();
      document.execCommand("copy");
      ta.remove();
      toast(label, "ok");
    }
  }

  function openConfirm(title, message, onConfirm) {
    $("modalTitle").textContent = title;
    $("modalMessage").textContent = message;
    state.modalConfirmFn = onConfirm;
    $("modalBackdrop").classList.remove("hidden");
  }

  function closeConfirm() {
    state.modalConfirmFn = null;
    $("modalBackdrop").classList.add("hidden");
  }

  /* -------------------- Theme -------------------- */

  function applyTheme(mode) {
    const root = document.documentElement;
    if (mode === "light" || mode === "dark") {
      root.setAttribute("data-theme", mode);
    } else {
      root.removeAttribute("data-theme");
      mode = "auto";
    }
    localStorage.setItem(THEME_KEY, mode);
    const btn = $("themeToggleBtn");
    if (btn) {
      btn.textContent = mode === "dark" ? "☾" : mode === "light" ? "☀" : "◐";
      btn.title = `当前主题：${mode === "dark" ? "深色" : mode === "light" ? "浅色" : "跟随系统"}（点击切换）`;
    }
  }

  function cycleTheme() {
    const cur = localStorage.getItem(THEME_KEY) || "auto";
    const next = cur === "auto" ? "dark" : cur === "dark" ? "light" : "auto";
    applyTheme(next);
  }

  /* -------------------- API Client -------------------- */

  async function api(path, opts = {}) {
    const headers = Object.assign({ Authorization: "Bearer " + state.token }, opts.headers || {});
    const res = await fetch(path, Object.assign({}, opts, { headers }));
    if (res.status === 401 || res.status === 403 || res.status === 503) {
      let errMsg = res.status === 503 ? "服务端未配置 SCREENLOG_SERVER_TOKEN" : "访问令牌无效或已变更";
      try {
        const j = await res.json();
        if (j && j.error) errMsg = `${errMsg} (${j.error})`;
      } catch {}
      throw Object.assign(new Error(errMsg), { auth: true });
    }
    if (!res.ok) {
      let body = await res.text();
      try { body = JSON.parse(body).error || body; } catch {}
      throw new Error(body || `HTTP ${res.status}`);
    }
    return res.json();
  }

  async function probeHealth() {
    const dot = $("probeDot");
    const txt = $("probeText");
    try {
      const res = await fetch("/healthz", { cache: "no-store" });
      if (!res.ok) throw new Error(`HTTP ${res.status}`);
      const h = await res.json();
      if (h.auth_ready) {
        dot.className = "dot dot-ok";
        txt.textContent = `服务在线 · API ${h.api || "v1"} · relay: ${h.relay_mode || "none"} · ocr: ${h.ocr_engine || "disabled"}`;
      } else {
        dot.className = "dot dot-warn";
        txt.textContent = "服务在线，但未设置 SCREENLOG_SERVER_TOKEN（/v1 与 /mcp 将返回 503）";
      }
    } catch (err) {
      dot.className = "dot dot-danger";
      txt.textContent = `无法连接服务端 /healthz：${err.message}`;
    }
  }

  /* -------------------- Auth & Shell -------------------- */

  function showAuth(msg = "") {
    stopAutoRefresh();
    $("appRoot").classList.add("hidden");
    $("authGate").classList.remove("hidden");
    const errEl = $("authError");
    if (msg) {
      errEl.textContent = msg;
      errEl.classList.remove("hidden");
    } else {
      errEl.classList.add("hidden");
    }
    probeHealth();
  }

  function showApp() {
    $("authGate").classList.add("hidden");
    $("appRoot").classList.remove("hidden");
  }

  function setRoute(route, pushHash = true) {
    const valid = ["overview", "timeline", "segments", "ocr", "integrations"];
    if (!valid.includes(route)) route = "overview";
    state.route = route;
    if (pushHash && location.hash !== "#" + route) {
      history.replaceState(null, "", "#" + route);
    }
    document.querySelectorAll(".nav-item").forEach((el) => {
      el.classList.toggle("active", el.dataset.route === route);
    });
    valid.forEach((v) => {
      const sec = $("view-" + v);
      if (sec) sec.classList.toggle("hidden", v !== route);
    });
    closeMobileSidebar();
    loadActiveView();
  }

  function closeMobileSidebar() {
    $("sidebar").classList.remove("open");
    $("sidebarBackdrop").classList.add("hidden");
  }

  /* -------------------- Core Data Loading -------------------- */

  async function refreshCore() {
    const [status, devResp] = await Promise.all([
      api("/v1/status"),
      api("/v1/devices"),
    ]);
    state.status = status;
    state.devices = devResp.devices || [];
    syncGlobalChrome();
  }

  function syncGlobalChrome() {
    const st = state.status || {};
    const stats = st.stats || {};

    $("sidebarApiTag").textContent = `SERVER · ${st.api || "v1"}`;
    $("sidebarUptime").textContent = `运行 ${fmtUptime(st.uptime_sec)}`;
    $("sidebarRelayTag").textContent = `relay: ${st.relay_mode || "none"}`;

    // Privacy posture indicator in sidebar
    const frames = stats.frame_count || 0;
    if (frames > 0) {
      $("postureDot").className = "dot dot-info";
      $("postureTitle").textContent = "已启用明文索引同步";
      $("postureDesc").textContent = `${frames.toLocaleString()} 帧可检索 · 视频仍 E2EE`;
    } else {
      $("postureDot").className = "dot dot-ok";
      $("postureTitle").textContent = "E2EE 纯密文模式";
      $("postureDesc").textContent = "服务端仅存密文，无明文 OCR";
    }

    // Sidebar badges
    const fb = $("navFramesBadge");
    fb.textContent = frames > 9999 ? `${(frames / 1000).toFixed(1)}k` : String(frames);
    fb.classList.toggle("hidden", frames === 0);

    const relayAlerts = (stats.failed_segments || 0) + (stats.auth_paused_segments || 0);
    const rb = $("navRelayAlertBadge");
    rb.textContent = String(relayAlerts);
    rb.classList.toggle("hidden", relayAlerts === 0);

    const ocrQueued = stats.ocr_jobs_queued || 0;
    const ob = $("navOCRBadge");
    ob.textContent = String(ocrQueued);
    ob.classList.toggle("hidden", ocrQueued === 0);

    // Global device dropdown
    const sel = $("globalDeviceSelect");
    const prev = state.deviceId;
    sel.innerHTML = `<option value="">全部设备 (${state.devices.length})</option>`;
    state.devices.forEach((d) => {
      const opt = document.createElement("option");
      opt.value = d.device_id;
      const label = d.display_name && d.display_name !== d.device_id
        ? `${d.display_name} (${d.device_id})`
        : d.device_id;
      opt.textContent = `${label} · ${d.segment_count}段/${d.frame_count}帧`;
      sel.appendChild(opt);
    });
    if (prev && state.devices.some((d) => d.device_id === prev)) {
      sel.value = prev;
    } else if (prev) {
      state.deviceId = "";
      sel.value = "";
    }
  }

  async function loadActiveView() {
    const btn = $("refreshNowBtn");
    btn.classList.add("spinning");
    try {
      await refreshCore();
      if (state.route === "overview") await loadOverview();
      else if (state.route === "timeline") await loadTimelineView();
      else if (state.route === "segments") await loadSegmentsView();
      else if (state.route === "ocr") await loadOCRView();
      else if (state.route === "integrations") renderIntegrationsView();
    } catch (err) {
      if (err.auth) {
        sessionStorage.removeItem(TOKEN_KEY);
        showAuth(err.message);
      } else {
        toast("加载失败：" + err.message, "danger");
      }
    } finally {
      btn.classList.remove("spinning");
    }
  }

  /* -------------------- VIEW 1: OVERVIEW -------------------- */

  async function loadOverview() {
    const qs = new URLSearchParams({ limit: "8" });
    if (state.deviceId) qs.set("device_id", state.deviceId);
    const segResp = await api("/v1/segments?" + qs.toString());
    const recentSegs = segResp.items || [];

    const st = state.status || {};
    const stats = st.stats || {};

    $("ovSubtitle").textContent = `监听 ${st.listen_addr || "—"} · 已运行 ${fmtUptime(st.uptime_sec)} · 保留 ${st.retention_days || 30} 天`;

    // Attention banner
    const banner = $("ovAlertBanner");
    const used = Number(st.disk_used_bytes || 0);
    const cap = Number(st.disk_cap_bytes || 1);
    const pct = Math.min(100, (used / Math.max(1, cap)) * 100);
    if ((stats.auth_paused_segments || 0) > 0) {
      banner.className = "alert-banner";
      banner.innerHTML = `
        <span><strong>中转已暂停：</strong>有 ${stats.auth_paused_segments} 个密文分段因云端凭证过期/失效处于 <code>auth_paused</code> 状态。更新凭证后点击右侧按钮恢复。</span>
        <button type="button" class="btn btn-primary btn-sm" id="bannerRetryAuthBtn">重置并重试中转</button>
      `;
      banner.classList.remove("hidden");
      $("bannerRetryAuthBtn").onclick = () => triggerRelay(true);
    } else if ((stats.failed_segments || 0) > 0) {
      banner.className = "alert-banner danger";
      banner.innerHTML = `
        <span><strong>中转存在失败分段：</strong>有 ${stats.failed_segments} 个分段处于指数退避重试中。</span>
        <button type="button" class="btn btn-primary btn-sm" id="bannerRelayBtn">立即重试中转</button>
      `;
      banner.classList.remove("hidden");
      $("bannerRelayBtn").onclick = () => triggerRelay(false);
    } else if (pct >= 85) {
      banner.className = "alert-banner danger";
      banner.innerHTML = `
        <span><strong>磁盘接近上限：</strong>当前已使用 ${pct.toFixed(1)}%（${fmtBytes(used)} / ${fmtBytes(cap)}），超出上限将自动淘汰最旧分段。</span>
        <button type="button" class="btn btn-primary btn-sm" id="bannerPruneBtn">立即清理</button>
      `;
      banner.classList.remove("hidden");
      $("bannerPruneBtn").onclick = triggerPrune;
    } else {
      banner.classList.add("hidden");
    }

    // KPI Cards
    $("kpiDevices").textContent = String(stats.device_count || 0);
    const newestDev = state.devices[0];
    $("kpiDevicesSub").textContent = newestDev
      ? `最近活跃：${newestDev.display_name || newestDev.device_id} (${fmtRelative(newestDev.last_seen_at)})`
      : "尚未有客户端注册";

    $("kpiSegments").textContent = String(stats.segment_count || 0);
    $("kpiSegmentsSub").textContent = `总密文 ${fmtBytes(stats.total_cipher_bytes || 0)} · 已中转 ${stats.relayed_segments || 0}`;

    $("kpiFrames").textContent = (stats.frame_count || 0).toLocaleString();
    $("kpiFramesSub").textContent = (stats.frame_count || 0) > 0
      ? `去重文本 ${(stats.unique_ocr_texts || 0).toLocaleString()} 条`
      : "默认隐私模式 · 仅中转密文";

    const ocrTotal = (stats.ocr_jobs_done || 0) + (stats.ocr_jobs_queued || 0) + (stats.ocr_jobs_failed || 0);
    $("kpiOCR").textContent = String(ocrTotal);
    $("kpiOCRSub").textContent = `引擎 ${st.ocr_engine || "disabled"} · 队列 ${stats.ocr_jobs_queued || 0} / 失败 ${stats.ocr_jobs_failed || 0}`;

    // Storage & Retention Card
    $("ovDataDir").textContent = st.data_dir || "—";
    $("ovDataDir").title = st.data_dir || "";
    $("ovDiskPct").textContent = `${pct.toFixed(1)}%`;
    $("ovDiskUsed").textContent = fmtBytes(used);
    $("ovDiskCap").textContent = `上限 ${fmtBytes(cap)}`;
    const bar = $("ovDiskBar");
    bar.style.width = `${Math.max(used > 0 ? 1 : 0, pct).toFixed(1)}%`;
    bar.className = "progress-fill" + (pct >= 90 ? " danger" : pct >= 75 ? " warn" : "");

    $("ovRetentionDays").textContent = `${st.retention_days || 30} 天`;
    $("ovPruneInterval").textContent = `每 ${st.prune_interval_minutes || 15} 分钟`;
    $("ovOpenUploads").textContent = `${stats.open_uploads || 0} 个`;
    $("ovUploadTTL").textContent = `${st.upload_session_ttl_hours || 24} 小时`;

    // Relay Pipeline Card
    const rMode = st.relay_mode || "none";
    $("ovRelayModeBadge").textContent = rMode;
    let rTarget = "仅本地暂存（未配置远端中转目标）";
    if (rMode === "local") rTarget = `本地中转目录：${st.local_relay_dir || "—"}`;
    else if (rMode === "s3") rTarget = `S3 Bucket：${st.s3_bucket || "—"} ${st.s3_endpoint ? `(${st.s3_endpoint})` : ""}`;
    else if (rMode === "gdrive") rTarget = st.gdrive_configured ? "Google Drive v3（已配置 Client ID）" : "Google Drive（未配置 Client ID）";
    $("ovRelayTarget").textContent = rTarget;
    $("ovRelayTarget").title = rTarget;

    const relayed = stats.relayed_segments || 0;
    const staged = stats.staged_segments || 0;
    const failed = stats.failed_segments || 0;
    const paused = stats.auth_paused_segments || 0;
    const totalPipe = Math.max(1, relayed + staged + failed + paused);
    $("pipeRelayed").style.width = `${(relayed / totalPipe) * 100}%`;
    $("pipeStaged").style.width = `${(staged / totalPipe) * 100}%`;
    $("pipeFailed").style.width = `${(failed / totalPipe) * 100}%`;
    $("pipePaused").style.width = `${(paused / totalPipe) * 100}%`;
    $("statRelayed").textContent = String(relayed);
    $("statStaged").textContent = String(staged);
    $("statFailed").textContent = String(failed);
    $("statPaused").textContent = String(paused);
    $("ovRunRelayBtn").disabled = rMode === "none";
    $("ovRetryAuthBtn").disabled = rMode === "none" || paused === 0;

    // Device List Card
    const devBox = $("ovDeviceList");
    if (!state.devices.length) {
      devBox.innerHTML = `<div class="empty-state">暂无已注册设备。请前往「接入与 MCP」查看客户端连接方式。</div>`;
    } else {
      devBox.innerHTML = "";
      state.devices.slice(0, 6).forEach((d) => {
        const row = document.createElement("div");
        row.className = "list-row";
        row.innerHTML = `
          <div class="list-row-main">
            <div class="list-row-title">
              <span>${escapeHTML(d.display_name || d.device_id)}</span>
              ${d.platform ? `<span class="badge">${escapeHTML(d.platform)}</span>` : ""}
            </div>
            <div class="list-row-sub mono">${escapeHTML(d.device_id)} · 最近活跃 ${escapeHTML(fmtRelative(d.last_seen_at))}</div>
          </div>
          <div class="list-row-right mono">
            <span class="badge">${d.segment_count} 段</span>
            <span class="badge badge-info">${d.frame_count} 帧</span>
          </div>
        `;
        row.onclick = () => {
          state.deviceId = d.device_id;
          $("globalDeviceSelect").value = d.device_id;
          setRoute("segments");
        };
        devBox.appendChild(row);
      });
    }

    // Recent Segments Card
    const segBox = $("ovRecentSegments");
    if (!recentSegs.length) {
      segBox.innerHTML = `<div class="empty-state">尚未接收到加密视频分段。</div>`;
    } else {
      segBox.innerHTML = "";
      recentSegs.forEach((seg) => {
        const sm = storageStateMeta(seg.storage_state);
        const row = document.createElement("div");
        row.className = "list-row";
        row.innerHTML = `
          <div class="list-row-main">
            <div class="list-row-title">
              <span class="mono">${escapeHTML(fmtTime(seg.start_time))}–${escapeHTML(fmtTime(seg.end_time))}</span>
              <span class="muted">${escapeHTML(seg.device_id)}</span>
            </div>
            <div class="list-row-sub mono">${escapeHTML(seg.codec || "—")} · ${seg.width || 0}×${seg.height || 0} · ${seg.frame_count || 0}f · ${fmtBytes(seg.cipher_bytes)}</div>
          </div>
          <div class="list-row-right">
            <span class="badge ${sm.cls}">${sm.label}</span>
          </div>
        `;
        row.onclick = () => openSegmentDrawer(seg);
        segBox.appendChild(row);
      });
    }
  }

  async function triggerPrune() {
    const btn = $("ovPruneBtn");
    btn.disabled = true;
    try {
      const rep = await api("/v1/admin/prune", { method: "POST" });
      const resBox = $("ovPruneResult");
      resBox.textContent = `清理完成：过期上传 ${rep.expired_uploads} · 过期OCR图 ${rep.purged_ocr_images} · 过期段 ${rep.deleted_by_age} · 配额淘汰 ${rep.deleted_by_cap} · 释放 ${fmtBytes(rep.freed_bytes)}（${fmtBytes(rep.disk_used_before)} → ${fmtBytes(rep.disk_used_after)}）`;
      resBox.classList.remove("hidden");
      toast(`保留清理完成，释放 ${fmtBytes(rep.freed_bytes)}`, "ok");
      await loadActiveView();
    } catch (err) {
      toast("清理失败：" + err.message, "danger");
    } finally {
      btn.disabled = false;
    }
  }

  async function triggerRelay(retryAuth = false) {
    try {
      const path = retryAuth ? "/v1/admin/relay?retry_auth=1" : "/v1/admin/relay";
      const rep = await api(path, { method: "POST" });
      const resBox = $("ovRelayResult");
      if (resBox) {
        resBox.textContent = `中转执行完成（mode=${rep.relay_mode}）：本次成功中转 ${rep.relayed} 个分段`;
        resBox.classList.remove("hidden");
      }
      toast(`中转完成：处理 ${rep.relayed} 个分段`, "ok");
      await loadActiveView();
    } catch (err) {
      toast("中转触发失败：" + err.message, "danger");
    }
  }

  /* -------------------- VIEW 2: TIMELINE & SEARCH -------------------- */

  function setTimelineMode(mode) {
    state.tlMode = mode;
    document.querySelectorAll("#tlModeTabs .seg-tab").forEach((b) => {
      b.classList.toggle("active", b.dataset.tlMode === mode);
    });
    $("tlDayWrap").classList.toggle("hidden", mode !== "day");
    $("tlSearchWrap").classList.toggle("hidden", mode !== "search");
    $("tlMomentWrap").classList.toggle("hidden", mode !== "moment");
    $("exportMdBtn").classList.toggle("hidden", mode !== "day");

    if (mode === "moment" && !$("momentTimeInput").value) {
      $("momentTimeInput").value = localDateTimeValue(new Date());
    }
  }

  async function loadTimelineView() {
    const framesTotal = (state.status && state.status.stats && state.status.stats.frame_count) || 0;
    $("tlPrivacyNotice").classList.toggle("hidden", framesTotal > 0);

    const tz = Intl.DateTimeFormat().resolvedOptions().timeZone || "";
    const qs = new URLSearchParams({ tz });
    if (state.deviceId) qs.set("device_id", state.deviceId);
    const dResp = await api("/v1/dates?" + qs.toString());
    state.dates = dResp.dates || [];

    renderDateChips();
    const target = state.currentDate && (state.dates.includes(state.currentDate) || state.dates.length === 0)
      ? state.currentDate
      : (state.dates[0] || localDateISO());

    if (state.tlMode === "day") {
      await loadDay(target);
    } else if (state.tlMode === "search" && state.searchQuery) {
      await runAdvancedSearch();
    }
  }

  function renderDateChips() {
    const chips = $("dateChips");
    chips.innerHTML = "";
    state.dates.slice(0, 7).forEach((dt) => {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "chip" + (dt === state.currentDate ? " active" : "");
      btn.textContent = dt;
      btn.onclick = () => loadDay(dt);
      chips.appendChild(btn);
    });
  }

  async function loadDay(date) {
    state.currentDate = date || localDateISO();
    state.tlAppFilter = "";
    state.tlSelectedBlockIdx = -1;
    $("datePicker").value = state.currentDate;
    renderDateChips();

    const tz = Intl.DateTimeFormat().resolvedOptions().timeZone || "";
    const qs = new URLSearchParams({ date: state.currentDate, tz });
    if (state.deviceId) qs.set("device_id", state.deviceId);
    const data = await api("/v1/day?" + qs.toString());
    state.dayData = data;
    renderDay();
  }

  function renderDay() {
    const data = state.dayData || { blocks: [], frames: [], pauses: [], date: state.currentDate };
    const blocks = data.blocks || [];
    const frames = data.frames || [];
    const pauses = data.pauses || [];

    const totalActiveSec = blocks.reduce((acc, b) => acc + (b.duration_sec || 0), 0);
    $("tlDaySummary").textContent = `${data.date} · 活跃 ${fmtDuration(totalActiveSec)} · ${blocks.length} 段活动 · ${frames.length} 帧 · ${pauses.length} 次暂停`;
    $("tlListTitle").textContent = `活动块 (${blocks.length})`;

    renderVisualTrack(blocks, pauses);
    renderAppBreakdown(blocks, totalActiveSec);
    renderBlockList(blocks, pauses);

    $("tlDetailTitle").textContent = "详情与帧级 OCR";
    $("tlCopyOcrBtn").classList.add("hidden");
    $("tlDetailBody").innerHTML = `<div class="empty-state">点击左侧任意时间块或顶部时间条查看活动摘要、关联分段与逐帧 OCR 原文。</div>`;
  }

  function renderVisualTrack(blocks, pauses) {
    const track = $("visualTrack");
    track.innerHTML = "";
    if (!blocks.length && !pauses.length) {
      $("trackStartLbl").textContent = "00:00";
      $("trackMidLbl").textContent = "12:00";
      $("trackEndLbl").textContent = "23:59";
      return;
    }

    const times = [];
    blocks.forEach((b) => {
      times.push(new Date(b.start_time).getTime(), new Date(b.end_time).getTime());
    });
    pauses.forEach((p) => {
      times.push(p.start_ms, p.end_ms);
    });
    const minT = Math.min(...times);
    const maxT = Math.max(...times);
    const span = Math.max(60 * 1000, maxT - minT);

    $("trackStartLbl").textContent = fmtTime(minT);
    $("trackMidLbl").textContent = fmtTime(minT + span / 2);
    $("trackEndLbl").textContent = fmtTime(maxT);

    pauses.forEach((p) => {
      const left = ((p.start_ms - minT) / span) * 100;
      const width = Math.max(0.4, ((p.end_ms - p.start_ms) / span) * 100);
      const el = document.createElement("div");
      el.className = "vtrack-pause";
      el.style.left = `${left}%`;
      el.style.width = `${width}%`;
      el.title = `暂停 (${pauseReasonLabel(p.reason)}) ${fmtTime(p.start_ms)}–${fmtTime(p.end_ms)}`;
      track.appendChild(el);
    });

    blocks.forEach((b, idx) => {
      const s = new Date(b.start_time).getTime();
      const e = new Date(b.end_time).getTime();
      const left = ((s - minT) / span) * 100;
      const width = Math.max(0.6, ((e - s) / span) * 100);
      const el = document.createElement("div");
      el.className = "vtrack-block" + (idx === state.tlSelectedBlockIdx ? " active" : "");
      el.style.left = `${left}%`;
      el.style.width = `${width}%`;
      el.style.background = appColor(b.app_name);
      el.title = `${fmtTime(s)}–${fmtTime(e)} · ${b.app_name || "(unknown)"} — ${b.window_title || ""} (${fmtDuration(b.duration_sec)})`;
      el.onclick = () => selectDayBlock(idx);
      track.appendChild(el);
    });
  }

  function renderAppBreakdown(blocks, totalActiveSec) {
    const box = $("appBreakdown");
    box.innerHTML = "";
    if (!blocks.length) return;

    const map = new Map();
    blocks.forEach((b) => {
      const app = b.app_name || "(unknown)";
      map.set(app, (map.get(app) || 0) + (b.duration_sec || 0));
    });
    const sorted = Array.from(map.entries()).sort((a, b) => b[1] - a[1]);

    sorted.slice(0, 10).forEach(([app, sec]) => {
      const pct = totalActiveSec > 0 ? Math.round((sec / totalActiveSec) * 100) : 0;
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "app-pill" + (state.tlAppFilter === app ? " active" : "");
      btn.innerHTML = `
        <span class="app-swatch" style="background:${appColor(app)}"></span>
        <span>${escapeHTML(app)}</span>
        <span class="mono muted">${fmtDuration(sec)} (${pct}%)</span>
      `;
      btn.onclick = () => {
        state.tlAppFilter = state.tlAppFilter === app ? "" : app;
        renderAppBreakdown(blocks, totalActiveSec);
        renderBlockList(blocks, (state.dayData && state.dayData.pauses) || []);
      };
      box.appendChild(btn);
    });
  }

  function renderBlockList(blocks, pauses) {
    const list = $("tlBlockList");
    list.innerHTML = "";

    const appFilter = state.tlAppFilter;
    $("tlActiveAppFilter").textContent = appFilter ? `应用：${appFilter}` : "";
    $("tlClearAppFilterBtn").classList.toggle("hidden", !appFilter);

    const entries = [];
    blocks.forEach((b, idx) => {
      if (appFilter && (b.app_name || "(unknown)") !== appFilter) return;
      entries.push({ t: new Date(b.start_time).getTime(), kind: "block", idx, data: b });
    });
    if (!appFilter) {
      pauses.forEach((p) => entries.push({ t: p.start_ms, kind: "pause", data: p }));
    }
    entries.sort((a, b) => a.t - b.t);

    if (!entries.length) {
      list.innerHTML = `<div class="empty-state">${appFilter ? "该应用当日无匹配时间块。" : "当日暂无已同步的 OCR 活动记录。"}</div>`;
      return;
    }

    entries.forEach((e) => {
      if (e.kind === "pause") {
        const el = document.createElement("div");
        el.className = "pause-row";
        el.innerHTML = `
          <span>⏸ ${escapeHTML(pauseReasonLabel(e.data.reason))}</span>
          <span>${fmtTime(e.data.start_ms)} – ${e.data.ongoing ? "进行中" : fmtTime(e.data.end_ms)}</span>
        `;
        list.appendChild(el);
        return;
      }
      const b = e.data;
      const el = document.createElement("div");
      el.className = "tl-item" + (e.idx === state.tlSelectedBlockIdx ? " active" : "");
      el.dataset.blockIdx = String(e.idx);
      el.innerHTML = `
        <div class="tl-item-top">
          <span class="tl-item-app">
            <span class="app-swatch" style="background:${appColor(b.app_name)}"></span>
            <span>${escapeHTML(b.app_name || "(unknown)")}</span>
          </span>
          <span class="tl-item-time">${fmtTime(b.start_time)}–${fmtTime(b.end_time)} · ${fmtDuration(b.duration_sec)} · ${b.frame_count}f</span>
        </div>
        <div class="tl-item-win">${escapeHTML(b.window_title || "—")}</div>
        ${b.summary_text ? `<div class="tl-item-snip">${escapeHTML(b.summary_text)}</div>` : ""}
      `;
      el.onclick = () => selectDayBlock(e.idx);
      list.appendChild(el);
    });
  }

  function selectDayBlock(idx) {
    const blocks = (state.dayData && state.dayData.blocks) || [];
    const frames = (state.dayData && state.dayData.frames) || [];
    const b = blocks[idx];
    if (!b) return;
    state.tlSelectedBlockIdx = idx;

    document.querySelectorAll("#tlBlockList .tl-item").forEach((n) => {
      n.classList.toggle("active", Number(n.dataset.blockIdx) === idx);
    });
    document.querySelectorAll("#visualTrack .vtrack-block").forEach((n, i) => {
      n.classList.toggle("active", i === idx);
    });

    const startMs = new Date(b.start_time).getTime();
    const endMs = new Date(b.end_time).getTime();
    const matchedFrames = frames.filter((f) => f.ts_ms >= startMs - 1000 && f.ts_ms <= endMs + 1000);

    state.tlCurrentOcr = b.summary_text || "";
    $("tlDetailTitle").textContent = `${b.app_name || "(unknown)"} · 活动详情`;
    $("tlCopyOcrBtn").classList.toggle("hidden", !state.tlCurrentOcr);

    const segLinks = (b.segment_ids || []).map((sid) =>
      `<button type="button" class="btn-link mono" data-open-seg="${escapeHTML(sid)}">${escapeHTML(sid)}</button>`
    ).join(" ");

    const body = $("tlDetailBody");
    body.innerHTML = `
      <div class="detail-kv">
        <div class="detail-k">应用</div><div class="detail-v"><strong>${escapeHTML(b.app_name || "(unknown)")}</strong></div>
        <div class="detail-k">窗口</div><div class="detail-v">${escapeHTML(b.window_title || "—")}</div>
        <div class="detail-k">时间范围</div><div class="detail-v mono">${fmtTime(b.start_time)} – ${fmtTime(b.end_time)}（${fmtDuration(b.duration_sec)}）</div>
        <div class="detail-k">变化帧数</div><div class="detail-v mono">${b.frame_count} 帧</div>
        <div class="detail-k">关联分段</div><div class="detail-v">${segLinks || '<span class="muted">无（仅文本索引）</span>'}</div>
      </div>

      ${matchedFrames.length ? `
        <div class="frame-strip">
          <div class="frame-strip-head">
            <span>逐帧查看完整 OCR（共 ${matchedFrames.length} 帧）</span>
            <button type="button" class="btn-link" id="tlShowSummaryBtn">回到聚合摘要</button>
          </div>
          <div class="frame-chips" id="tlFrameChips"></div>
        </div>
      ` : ""}

      <div class="muted" id="tlOcrHeading">去重聚合 OCR 摘要</div>
      <pre class="ocr-pre" id="tlOcrPre">${escapeHTML(b.summary_text || "[该时间块无 OCR 文本]")}</pre>
    `;

    body.querySelectorAll("[data-open-seg]").forEach((btn) => {
      btn.onclick = () => fetchAndOpenSegment(btn.dataset.openSeg);
    });

    if (matchedFrames.length) {
      const chipsWrap = $("tlFrameChips");
      matchedFrames.forEach((fr) => {
        const chip = document.createElement("button");
        chip.type = "button";
        chip.className = "frame-chip";
        chip.textContent = `${fmtTime(fr.ts_ms)} #${fr.frame_index}`;
        chip.title = fr.snippet || fr.window_title || "";
        chip.onclick = async () => {
          chipsWrap.querySelectorAll(".frame-chip").forEach((c) => c.classList.remove("active"));
          chip.classList.add("active");
          $("tlOcrHeading").textContent = `加载帧 ${fr.frame_id}…`;
          try {
            const full = await api("/v1/frames/" + encodeURIComponent(fr.frame_id));
            state.tlCurrentOcr = full.ocr_text || "";
            $("tlCopyOcrBtn").classList.toggle("hidden", !state.tlCurrentOcr);
            $("tlOcrHeading").textContent = `单帧完整 OCR · ${fmtTime(full.captured_at)} · 设备 ${full.device_id || "—"} · 引擎 ${full.ocr_engine || "—"}`;
            $("tlOcrPre").textContent = full.ocr_text || "[该帧无 OCR 文本]";
          } catch (err) {
            toast("读取帧失败：" + err.message, "danger");
          }
        };
        chipsWrap.appendChild(chip);
      });
      $("tlShowSummaryBtn").onclick = () => {
        chipsWrap.querySelectorAll(".frame-chip").forEach((c) => c.classList.remove("active"));
        state.tlCurrentOcr = b.summary_text || "";
        $("tlCopyOcrBtn").classList.toggle("hidden", !state.tlCurrentOcr);
        $("tlOcrHeading").textContent = "去重聚合 OCR 摘要";
        $("tlOcrPre").textContent = b.summary_text || "[该时间块无 OCR 文本]";
      };
    }
  }

  function exportDayMarkdown() {
    const data = state.dayData;
    if (!data || !(data.blocks || []).length) {
      toast("当日无活动记录可导出", "warn");
      return;
    }
    const blocks = data.blocks;
    const totalSec = blocks.reduce((a, b) => a + (b.duration_sec || 0), 0);
    const appTotals = new Map();
    blocks.forEach((b) => {
      const k = b.app_name || "(unknown)";
      appTotals.set(k, (appTotals.get(k) || 0) + (b.duration_sec || 0));
    });
    const lines = [
      `# ScreenLog 活动日报 — ${data.date}`,
      ``,
      `- 设备范围：${data.device_id || "全部设备"}`,
      `- 活跃总时长：${fmtDuration(totalSec)}（${blocks.length} 个活动块）`,
      ``,
      `## 应用时长分布`,
    ];
    Array.from(appTotals.entries()).sort((a, b) => b[1] - a[1]).forEach(([app, sec]) => {
      lines.push(`- **${app}**：${fmtDuration(sec)}`);
    });
    lines.push("", "## 活动时间线");
    blocks.forEach((b) => {
      const sum = (b.summary_text || "").replace(/\s+/g, " ").trim();
      lines.push(`- **${fmtTime(b.start_time)}–${fmtTime(b.end_time)}** (${fmtDuration(b.duration_sec)}) \`${b.app_name || "(unknown)"}\` — ${b.window_title || ""}${sum ? `\n  > ${sum}` : ""}`);
    });
    const md = lines.join("\n") + "\n";
    copyText(md, "已复制 Markdown 日报到剪贴板");

    // Also offer quick file download
    const blob = new Blob([md], { type: "text/markdown;charset=utf-8" });
    const url = URL.createObjectURL(blob);
    const a = document.createElement("a");
    a.href = url;
    a.download = `screenlog-${data.date}.md`;
    a.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000);
  }

  /* ---- Advanced Search ---- */

  async function runAdvancedSearch() {
    const q = $("advSearchQuery").value.trim();
    const app = $("advSearchApp").value.trim();
    const startVal = $("advSearchStart").value;
    const endVal = $("advSearchEnd").value;
    const limit = $("advSearchLimit").value || "50";
    state.searchQuery = q;

    const qs = new URLSearchParams({ limit });
    if (q) qs.set("q", q);
    if (app) qs.set("app_name", app);
    if (state.deviceId) qs.set("device_id", state.deviceId);
    if (startVal) qs.set("start_time", new Date(startVal).toISOString());
    if (endVal) qs.set("end_time", new Date(endVal).toISOString());

    const data = await api("/v1/search?" + qs.toString());
    const items = data.items || [];
    state.searchItems = items;
    $("searchListTitle").textContent = q ? `搜索：“${q}”` : "最新同步帧";
    $("searchListMeta").textContent = `${items.length} 条命中`;

    const list = $("searchResultList");
    list.innerHTML = "";
    if (!items.length) {
      list.innerHTML = `<div class="empty-state">没有匹配的 OCR 记录。尝试放宽时间范围或更换关键词。</div>`;
      $("searchDetailBody").innerHTML = `<div class="empty-state">无结果</div>`;
      $("searchJumpDayBtn").classList.add("hidden");
      $("searchCopyOcrBtn").classList.add("hidden");
      return;
    }

    items.forEach((f, idx) => {
      const el = document.createElement("div");
      el.className = "tl-item";
      el.innerHTML = `
        <div class="tl-item-top">
          <span class="tl-item-app">
            <span class="app-swatch" style="background:${appColor(f.app_name)}"></span>
            <span>${escapeHTML(f.app_name || "(unknown)")}</span>
            <span class="badge">${escapeHTML(f.device_id || "—")}</span>
          </span>
          <span class="tl-item-time">${escapeHTML(fmtDateTime(f.captured_at))}</span>
        </div>
        <div class="tl-item-win">${highlightText(f.window_title || "", q)}</div>
        <div class="tl-item-snip">${highlightText((f.ocr_text || "").slice(0, 220), q)}</div>
      `;
      el.onclick = () => showSearchFrameDetail(f, el, q);
      list.appendChild(el);
      if (idx === 0) showSearchFrameDetail(f, el, q);
    });
  }

  function showSearchFrameDetail(f, el, query) {
    state.searchSelectedFrame = f;
    document.querySelectorAll("#searchResultList .tl-item").forEach((n) => n.classList.remove("active"));
    if (el) el.classList.add("active");
    $("searchJumpDayBtn").classList.remove("hidden");
    $("searchCopyOcrBtn").classList.toggle("hidden", !f.ocr_text);

    const body = $("searchDetailBody");
    body.innerHTML = `
      <div class="detail-kv">
        <div class="detail-k">设备</div><div class="detail-v mono">${escapeHTML(f.device_id || "—")}</div>
        <div class="detail-k">应用</div><div class="detail-v"><strong>${escapeHTML(f.app_name || "(unknown)")}</strong></div>
        <div class="detail-k">窗口</div><div class="detail-v">${highlightText(f.window_title || "—", query)}</div>
        <div class="detail-k">时间</div><div class="detail-v mono">${escapeHTML(fmtDateTime(f.captured_at))}</div>
        <div class="detail-k">OCR 引擎</div><div class="detail-v mono">${escapeHTML(f.ocr_engine || "—")}</div>
        <div class="detail-k">关联分段</div><div class="detail-v mono">${f.segment_id ? `<button type="button" class="btn-link mono" id="srchOpenSegBtn">${escapeHTML(f.segment_id)}</button> #${f.frame_index || 0}` : "—"}</div>
      </div>
      <pre class="ocr-pre">${highlightText(f.ocr_text || "[无 OCR 文本]", query)}</pre>
    `;
    const segBtn = $("srchOpenSegBtn");
    if (segBtn) segBtn.onclick = () => fetchAndOpenSegment(f.segment_id);
  }

  /* ---- Moment Lookup ---- */

  async function runMomentLookup() {
    const val = $("momentTimeInput").value;
    if (!val) return;
    const targetDate = new Date(val);
    if (Number.isNaN(targetDate.getTime())) {
      toast("请选择有效时间", "warn");
      return;
    }
    const winSec = $("momentWindowSelect").value || "60";
    const qs = new URLSearchParams({
      timestamp: targetDate.toISOString(),
      window_sec: winSec,
    });
    if (state.deviceId) qs.set("device_id", state.deviceId);
    const data = await api("/v1/moment?" + qs.toString());
    const card = $("momentResultCard");
    if (!data.found || !data.frame) {
      card.innerHTML = `<div class="empty-state">在 ${escapeHTML(fmtDateTime(targetDate))} 前后 ±${escapeHTML(winSec)} 秒内没有找到同步记录。可尝试扩大容差窗口。</div>`;
      return;
    }
    const f = data.frame;
    const deltaSec = Math.round((new Date(f.captured_at).getTime() - targetDate.getTime()) / 1000);
    const deltaLabel = deltaSec === 0 ? "精确命中" : `${deltaSec > 0 ? "+" : ""}${deltaSec}s`;
    card.innerHTML = `
      <div class="card-head">
        <div>
          <h2>${escapeHTML(f.app_name || "(unknown)")} — ${escapeHTML(f.window_title || "—")}</h2>
          <div class="card-sub mono">捕获于 ${escapeHTML(fmtDateTime(f.captured_at))}（偏差 ${escapeHTML(deltaLabel)}）· 设备 ${escapeHTML(f.device_id || "—")}</div>
        </div>
        <div class="card-head-actions">
          <button type="button" class="btn btn-ghost btn-sm" id="momentJumpBtn">打开当日时间轴</button>
          <button type="button" class="btn btn-ghost btn-sm" id="momentCopyBtn">复制 OCR</button>
        </div>
      </div>
      <pre class="ocr-pre">${escapeHTML(f.ocr_text || "[无 OCR 文本]")}</pre>
    `;
    $("momentCopyBtn").onclick = () => copyText(f.ocr_text || "");
    $("momentJumpBtn").onclick = () => {
      const day = localDateISO(new Date(f.captured_at));
      setTimelineMode("day");
      loadDay(day);
    };
  }

  /* -------------------- VIEW 3: DEVICES & SEGMENTS -------------------- */

  async function loadSegmentsView() {
    const qs = new URLSearchParams({ limit: "200" });
    if (state.deviceId) qs.set("device_id", state.deviceId);
    if (state.segStateFilter) qs.set("state", state.segStateFilter);

    const upQs = new URLSearchParams({ limit: "50" });
    if (state.deviceId) upQs.set("device_id", state.deviceId);

    const [segResp, upResp] = await Promise.all([
      api("/v1/segments?" + qs.toString()),
      api("/v1/uploads?" + upQs.toString()),
    ]);
    state.segments = segResp.items || [];
    state.uploads = upResp.items || [];

    const rMode = (state.status && state.status.relay_mode) || "none";
    const paused = (state.status && state.status.stats && state.status.stats.auth_paused_segments) || 0;
    $("segRelayNowBtn").disabled = rMode === "none";
    $("segRetryAuthBtn").disabled = rMode === "none" || paused === 0;

    renderDeviceCards();
    renderSegmentsTable();
    renderUploadsTable();
  }

  function renderDeviceCards() {
    const grid = $("segDeviceCards");
    grid.innerHTML = "";
    if (!state.devices.length) {
      grid.innerHTML = `<div class="card"><div class="empty-state">暂无已注册设备。</div></div>`;
      return;
    }
    state.devices.forEach((d) => {
      const card = document.createElement("div");
      card.className = "device-card" + (state.deviceId === d.device_id ? " active" : "");
      card.innerHTML = `
        <div class="device-card-head">
          <div class="device-name">${escapeHTML(d.display_name || d.device_id)}</div>
          ${d.platform ? `<span class="badge">${escapeHTML(d.platform)}</span>` : ""}
        </div>
        <div class="mono muted">${escapeHTML(d.device_id)}</div>
        <div class="device-stats">
          <span>${d.segment_count} 分段</span>
          <span>${d.frame_count} 帧</span>
          <span class="muted">${escapeHTML(fmtRelative(d.last_seen_at))}</span>
        </div>
      `;
      card.onclick = () => {
        state.deviceId = state.deviceId === d.device_id ? "" : d.device_id;
        $("globalDeviceSelect").value = state.deviceId;
        loadSegmentsView();
      };
      grid.appendChild(card);
    });
  }

  function renderSegmentsTable() {
    const tbody = $("segTableBody");
    const needle = state.segTextFilter.trim().toLowerCase();
    const rows = state.segments.filter((s) => {
      if (!needle) return true;
      return (
        (s.segment_id || "").toLowerCase().includes(needle) ||
        (s.device_id || "").toLowerCase().includes(needle) ||
        (s.remote_key || "").toLowerCase().includes(needle) ||
        (s.codec || "").toLowerCase().includes(needle) ||
        (s.relay_error || "").toLowerCase().includes(needle)
      );
    });

    $("segCountLabel").textContent = `${rows.length} 条`;
    tbody.innerHTML = "";
    if (!rows.length) {
      tbody.innerHTML = `<tr><td colspan="7"><div class="empty-state">当前筛选条件下暂无分段记录。</div></td></tr>`;
      return;
    }

    rows.forEach((seg) => {
      const sm = storageStateMeta(seg.storage_state);
      const dur = Math.max(0, Math.round((new Date(seg.end_time) - new Date(seg.start_time)) / 1000));
      const tr = document.createElement("tr");
      tr.innerHTML = `
        <td>
          <div class="mono">${escapeHTML(fmtDateTime(seg.start_time))}</div>
          <div class="muted mono">${escapeHTML(fmtTime(seg.start_time))}–${escapeHTML(fmtTime(seg.end_time))} (${fmtDuration(dur)})</div>
        </td>
        <td class="mono">${escapeHTML(seg.device_id)}</td>
        <td>
          <div class="mono">${escapeHTML(seg.codec || "—")}</div>
          <div class="muted mono">${seg.width || 0}×${seg.height || 0} · ${seg.frame_count || 0} 帧</div>
        </td>
        <td>
          <div class="mono">${fmtBytes(seg.cipher_bytes)}</div>
          ${seg.plaintext_bytes ? `<div class="muted mono">原文 ${fmtBytes(seg.plaintext_bytes)}</div>` : ""}
        </td>
        <td>
          <span class="badge">${escapeHTML(seg.encryption_mode || "e2ee")}</span>
          ${seg.key_id ? `<div class="muted mono">${escapeHTML(seg.key_id)}</div>` : ""}
        </td>
        <td>
          <span class="badge ${sm.cls}">${sm.label}</span>
          ${seg.relay_error ? `<div class="muted" style="max-width:160px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap;" title="${escapeHTML(seg.relay_error)}">${escapeHTML(seg.relay_error)}</div>` : ""}
        </td>
        <td class="td-right">
          <button type="button" class="btn btn-ghost btn-sm" data-action="inspect">详情</button>
          <button type="button" class="btn btn-danger-ghost btn-sm" data-action="delete">删除</button>
        </td>
      `;
      tr.onclick = (e) => {
        const act = e.target.closest("[data-action]");
        if (act && act.dataset.action === "delete") {
          e.stopPropagation();
          confirmDeleteSegment(seg);
          return;
        }
        openSegmentDrawer(seg);
      };
      tbody.appendChild(tr);
    });
  }

  function renderUploadsTable() {
    const tbody = $("uploadsTableBody");
    const items = state.uploads || [];
    $("uploadsCountLabel").textContent = `${items.length} 条记录`;
    tbody.innerHTML = "";
    if (!items.length) {
      tbody.innerHTML = `<tr><td colspan="6"><div class="empty-state">暂无分片上传会话。</div></td></tr>`;
      return;
    }
    items.forEach((u) => {
      const pct = u.total_parts > 0 ? Math.min(100, Math.round((u.received_parts / u.total_parts) * 100)) : 0;
      const stCls = u.status === "committed" ? "badge-ok" : u.status === "open" ? "badge-info" : "";
      const tr = document.createElement("tr");
      tr.innerHTML = `
        <td class="mono">${escapeHTML(u.upload_id)}</td>
        <td class="mono">${escapeHTML(u.segment_id)}</td>
        <td class="mono">${escapeHTML(u.device_id)}</td>
        <td>
          <div class="mini-progress">
            <div class="mini-progress-bar"><div class="mini-progress-fill" style="width:${pct}%"></div></div>
            <span>${u.received_parts}/${u.total_parts} (${fmtBytes(u.chunk_size)}/片)</span>
          </div>
        </td>
        <td><span class="badge ${stCls}">${escapeHTML(u.status)}</span></td>
        <td class="mono muted">${escapeHTML(fmtDateTime(u.expires_at))}</td>
      `;
      tbody.appendChild(tr);
    });
  }

  async function fetchAndOpenSegment(segID) {
    try {
      const seg = await api("/v1/segments/" + encodeURIComponent(segID));
      openSegmentDrawer(seg);
    } catch (err) {
      toast("无法加载分段详情：" + err.message, "danger");
    }
  }

  function openSegmentDrawer(seg) {
    const sm = storageStateMeta(seg.storage_state);
    $("drawerTitle").textContent = "密文分段详情";
    $("drawerSub").textContent = seg.segment_id;

    $("drawerBody").innerHTML = `
      <div class="detail-kv">
        <div class="detail-k">状态</div><div class="detail-v"><span class="badge ${sm.cls}">${sm.label}</span>${seg.relay_attempts ? ` <span class="muted">尝试 ${seg.relay_attempts} 次</span>` : ""}</div>
        <div class="detail-k">设备</div><div class="detail-v mono">${escapeHTML(seg.device_id)} (Display #${seg.display_id || 1})</div>
        <div class="detail-k">时间范围</div><div class="detail-v mono">${escapeHTML(fmtDateTime(seg.start_time))}<br/>→ ${escapeHTML(fmtDateTime(seg.end_time))}</div>
        <div class="detail-k">视频规格</div><div class="detail-v mono">${escapeHTML(seg.codec || "—")} · ${seg.width || 0}×${seg.height || 0} · ${seg.frame_count || 0} 帧</div>
        <div class="detail-k">体积</div><div class="detail-v mono">密文 ${fmtBytes(seg.cipher_bytes)} / 原文 ${fmtBytes(seg.plaintext_bytes)}</div>
        <div class="detail-k">加密模式</div><div class="detail-v mono">${escapeHTML(seg.encryption_mode || "e2ee")} ${seg.key_id ? `· key_id=${escapeHTML(seg.key_id)}` : ""}</div>
        <div class="detail-k">SHA-256</div><div class="detail-v mono">${escapeHTML(seg.sha256_cipher || "—")}</div>
        <div class="detail-k">远端路径</div><div class="detail-v mono">${escapeHTML(seg.remote_key || "—")}</div>
        <div class="detail-k">中转完成</div><div class="detail-v mono">${escapeHTML(fmtDateTime(seg.relayed_at))}</div>
        <div class="detail-k">接收时间</div><div class="detail-v mono">${escapeHTML(fmtDateTime(seg.created_at))}</div>
      </div>
      ${seg.relay_error ? `
        <div class="callout callout-compact">
          <div class="callout-icon">⚠️</div>
          <div class="callout-body">
            <strong>最近一次中转错误</strong>
            <p class="mono">${escapeHTML(seg.relay_error)}</p>
          </div>
        </div>
      ` : ""}
      <div class="callout callout-compact">
        <div class="callout-icon">🔐</div>
        <div class="callout-body">
          <strong>零知识加密保护</strong>
          <p>该分段为客户端加密的 <code>SLG1</code> 密文，服务端仅保存元数据与密文分块，无法直接播放或解密视频内容。</p>
        </div>
      </div>
    `;

    $("drawerFoot").innerHTML = `
      <button type="button" class="btn btn-ghost btn-sm" id="drawerCopyShaBtn">复制 SHA-256</button>
      <button type="button" class="btn btn-danger btn-sm" id="drawerDeleteBtn">删除本地分段</button>
    `;
    $("drawerCopyShaBtn").onclick = () => copyText(seg.sha256_cipher || seg.segment_id, "已复制 SHA-256");
    $("drawerDeleteBtn").onclick = () => confirmDeleteSegment(seg);

    $("drawerBackdrop").classList.remove("hidden");
    $("detailDrawer").classList.remove("hidden");
  }

  function closeDrawer() {
    $("drawerBackdrop").classList.add("hidden");
    $("detailDrawer").classList.add("hidden");
  }

  function confirmDeleteSegment(seg) {
    openConfirm(
      "删除本地分段",
      `确定删除分段 ${seg.segment_id}？此操作会移除服务端本地暂存密文文件并级联删除关联的同步 OCR 帧（已中转到远端 S3/Drive 的副本不受影响）。`,
      async () => {
        try {
          const res = await api("/v1/segments/" + encodeURIComponent(seg.segment_id), { method: "DELETE" });
          closeDrawer();
          toast(`已删除分段，释放 ${fmtBytes(res.freed_bytes)}`, "ok");
          await loadActiveView();
        } catch (err) {
          toast("删除失败：" + err.message, "danger");
        }
      }
    );
  }

  /* -------------------- VIEW 4: CLOUD OCR -------------------- */

  async function loadOCRView() {
    const st = state.status || {};
    const stats = st.stats || {};
    const engine = st.ocr_engine || "disabled";

    $("ocrEngineBadge").textContent = `engine: ${engine}`;
    $("ocrEngineBadge").className = "badge " + (engine === "disabled" ? "" : "badge-ok");
    $("ocrKpiEngine").textContent = engine;
    $("ocrKpiWorkers").textContent = `${st.ocr_workers || 1} 个工作协程`;
    $("ocrKpiQueued").textContent = String(stats.ocr_jobs_queued || 0);
    $("ocrKpiQueueCap").textContent = `队列上限 ${st.ocr_queue_size || 16}`;
    $("ocrKpiDone").textContent = String(stats.ocr_jobs_done || 0);
    $("ocrKpiRetention").textContent = (st.ocr_retention_hours || 0) === 0 ? "立即销毁 (0h)" : `${st.ocr_retention_hours} 小时`;

    const disabled = engine === "disabled";
    $("ocrDisabledCallout").classList.toggle("hidden", !disabled);
    $("ocrSubmitBtn").disabled = disabled || !state.ocrPendingFile;

    const qs = new URLSearchParams({ limit: "60" });
    if (state.deviceId) qs.set("device_id", state.deviceId);
    if (state.ocrStatusFilter) qs.set("status", state.ocrStatusFilter);
    const resp = await api("/v1/ocr/jobs?" + qs.toString());
    state.ocrJobs = resp.items || [];

    const doneWithLat = state.ocrJobs.filter((j) => j.status === "done" && j.latency_ms > 0);
    if (doneWithLat.length) {
      const avg = Math.round(doneWithLat.reduce((a, b) => a + b.latency_ms, 0) / doneWithLat.length);
      $("ocrKpiAvgLatency").textContent = `最近平均耗时 ${avg} ms`;
    } else {
      $("ocrKpiAvgLatency").textContent = `失败 ${stats.ocr_jobs_failed || 0} 条`;
    }

    renderOCRJobs();
  }

  function renderOCRJobs() {
    const list = $("ocrJobList");
    list.innerHTML = "";
    if (!state.ocrJobs.length) {
      list.innerHTML = `<div class="empty-state">暂无云端 OCR 任务记录。</div>`;
      $("ocrJobDetail").classList.add("hidden");
      return;
    }
    state.ocrJobs.forEach((j) => {
      const sm = ocrStatusMeta(j.status);
      const el = document.createElement("div");
      el.className = "tl-item";
      el.innerHTML = `
        <div class="tl-item-top">
          <span class="tl-item-app">
            <span class="badge ${sm.cls}">${sm.label}</span>
            <span class="mono">${escapeHTML(j.engine || "—")}</span>
            <span class="muted">${escapeHTML(j.device_id || "—")}</span>
          </span>
          <span class="tl-item-time">${j.latency_ms ? `${j.latency_ms}ms · ` : ""}${escapeHTML(fmtRelative(j.created_at))}</span>
        </div>
        <div class="tl-item-win mono">${escapeHTML(j.job_id)} ${j.skip_index ? "· skip_index" : ""}</div>
        <div class="tl-item-snip">${escapeHTML(j.error || (j.full_text || "").slice(0, 140) || "[无文本]")}</div>
      `;
      el.onclick = () => showOCRJobDetail(j, el);
      list.appendChild(el);
    });
  }

  function showOCRJobDetail(j, el) {
    document.querySelectorAll("#ocrJobList .tl-item").forEach((n) => n.classList.remove("active"));
    if (el) el.classList.add("active");
    const box = $("ocrJobDetail");
    box.classList.remove("hidden");
    box.innerHTML = `
      <div class="card-head">
        <strong>任务详情 · ${escapeHTML(j.job_id)}</strong>
        <button type="button" class="btn btn-ghost btn-sm" id="ocrJobCopyBtn">复制识别文本</button>
      </div>
      <div class="muted mono">设备: ${escapeHTML(j.device_id)} · 耗时: ${j.latency_ms || 0}ms · skip_index: ${j.skip_index ? "true" : "false"} · 创建: ${escapeHTML(fmtDateTime(j.created_at))}</div>
      ${j.error ? `<div class="auth-error">${escapeHTML(j.error)}</div>` : ""}
      <pre class="ocr-pre">${escapeHTML(j.full_text || "[无识别文本]")}</pre>
    `;
    $("ocrJobCopyBtn").onclick = () => copyText(j.full_text || "");
  }

  function handleOCRFileSelect(file) {
    if (!file) return;
    if (!["image/png", "image/jpeg", "image/webp"].includes(file.type)) {
      toast("仅支持 PNG / JPEG / WebP 图片", "warn");
      return;
    }
    const reader = new FileReader();
    reader.onload = () => {
      const dataURL = String(reader.result || "");
      const b64 = dataURL.includes(",") ? dataURL.split(",")[1] : dataURL;
      state.ocrPendingFile = { mime: file.type, base64: b64, name: file.name, size: file.size };
      $("ocrPreviewImg").src = dataURL;
      $("ocrPreviewImg").classList.remove("hidden");
      $("ocrDropPrompt").classList.add("hidden");
      $("ocrClearFileBtn").classList.remove("hidden");
      const engine = (state.status && state.status.ocr_engine) || "disabled";
      $("ocrSubmitBtn").disabled = engine === "disabled";
    };
    reader.readAsDataURL(file);
  }

  function clearOCRFile() {
    state.ocrPendingFile = null;
    $("ocrFileInput").value = "";
    $("ocrPreviewImg").src = "";
    $("ocrPreviewImg").classList.add("hidden");
    $("ocrDropPrompt").classList.remove("hidden");
    $("ocrClearFileBtn").classList.add("hidden");
    $("ocrSubmitBtn").disabled = true;
  }

  async function submitOCRTest(e) {
    e.preventDefault();
    if (!state.ocrPendingFile) return;
    const btn = $("ocrSubmitBtn");
    btn.disabled = true;
    const resBox = $("ocrLiveResult");
    resBox.classList.remove("hidden");
    resBox.innerHTML = `<div class="muted">正在提交 OCR 任务…</div>`;

    try {
      const langs = $("ocrLangInput").value.split(",").map((s) => s.trim()).filter(Boolean);
      const dev = $("ocrDeviceInput").value.trim() || "webui-test";
      const skipIndex = $("ocrSkipIndexCheck").checked;
      let job = await api("/v1/ocr/jobs", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({
          frame_id: "webui-" + Date.now(),
          device_id: dev,
          captured_at: new Date().toISOString(),
          app_name: "WebUI OCR Test",
          window_title: state.ocrPendingFile.name,
          languages: langs,
          image_mime: state.ocrPendingFile.mime,
          image_base64: state.ocrPendingFile.base64,
          retention_hours: 0,
          skip_index: skipIndex,
        }),
      });

      resBox.innerHTML = `<div class="muted mono">任务已入队 (${escapeHTML(job.job_id)})，等待识别结果…</div>`;
      for (let i = 0; i < 60 && job.status === "queued"; i++) {
        await new Promise((r) => setTimeout(r, 250));
        job = await api("/v1/ocr/jobs/" + encodeURIComponent(job.job_id));
      }

      const sm = ocrStatusMeta(job.status);
      resBox.innerHTML = `
        <div class="card-head">
          <span><span class="badge ${sm.cls}">${sm.label}</span> <span class="mono muted">${escapeHTML(job.engine || "")} · ${job.latency_ms || 0}ms</span></span>
          <button type="button" class="btn btn-ghost btn-sm" id="ocrLiveCopyBtn">复制文本</button>
        </div>
        ${job.error ? `<div class="auth-error">${escapeHTML(job.error)}</div>` : ""}
        <pre class="ocr-pre">${escapeHTML(job.full_text || "[未识别到文字]")}</pre>
      `;
      $("ocrLiveCopyBtn").onclick = () => copyText(job.full_text || "");
      await loadOCRView();
    } catch (err) {
      resBox.innerHTML = `<div class="auth-error">识别失败：${escapeHTML(err.message)}</div>`;
    } finally {
      btn.disabled = false;
    }
  }

  /* -------------------- VIEW 5: INTEGRATIONS & MCP -------------------- */

  function renderIntegrationsView() {
    const origin = window.location.origin;
    const reveal = $("revealTokenCheck").checked;
    const tokDisplay = reveal ? state.token : "<SCREENLOG_SERVER_TOKEN>";
    const st = state.status || {};

    $("mcpEndpointUrl").textContent = `POST ${origin}/mcp (Streamable HTTP + Bearer Token)`;

    $("snippetMcpJson").textContent = JSON.stringify({
      mcpServers: {
        "screenlog-server": {
          url: `${origin}/mcp`,
          headers: {
            Authorization: `Bearer ${tokDisplay}`,
          },
        },
      },
    }, null, 2);

    $("snippetClientCfg").textContent = [
      `// 客户端 ~/.screenlog/config.json 关键项`,
      JSON.stringify({
        storage_mode: "relay",
        server_url: origin,
        server_token_env: "SCREENLOG_SERVER_TOKEN",
        server_sync_index: false,
        encrypt_local: true,
      }, null, 2),
      ``,
      `# 启动客户端前注入令牌与主密钥（不写入配置文件）：`,
      `export SCREENLOG_SERVER_TOKEN="${tokDisplay}"`,
      `screenlog-client run`,
    ].join("\n");

    $("snippetCurl").textContent = [
      `# 1. 健康探针（公开）`,
      `curl -s ${origin}/healthz`,
      ``,
      `# 2. 查询服务端状态（需 Bearer）`,
      `curl -s ${origin}/v1/status -H "Authorization: Bearer ${tokDisplay}"`,
      ``,
      `# 3. 探测 MCP 工具列表`,
      `curl -s -X POST ${origin}/mcp \\`,
      `  -H "Authorization: Bearer ${tokDisplay}" \\`,
      `  -H "Content-Type: application/json" \\`,
      `  -H "Accept: application/json, text/event-stream" \\`,
      `  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"curl","version":"1.0"}}}'`,
    ].join("\n");

    // Runtime summary grid
    const rows = [
      ["监听地址", st.listen_addr || "—"],
      ["数据目录", st.data_dir || "—"],
      ["中转模式", st.relay_mode || "none"],
      ["云端 OCR", `${st.ocr_engine || "disabled"} (${st.ocr_workers || 1}w)`],
      ["保留策略", `${st.retention_days || 30} 天 / 上限 ${fmtBytes(st.disk_cap_bytes)}`],
      ["自动清理", `每 ${st.prune_interval_minutes || 15} 分钟`],
      ["启动时间", fmtDateTime(st.started_at)],
      ["运行时长", fmtUptime(st.uptime_sec)],
    ];
    $("runtimeInfoGrid").innerHTML = rows.map(([k, v]) => `
      <div class="kv-item"><span>${escapeHTML(k)}</span><strong>${escapeHTML(v)}</strong></div>
    `).join("");

    renderMcpDynamicFields();
  }

  function renderMcpDynamicFields() {
    const tool = $("mcpToolSelect").value;
    const wrap = $("mcpDynamicFields");
    const dev = state.deviceId || "";
    const today = state.dates[0] || localDateISO();

    if (tool === "screenlog_status" || tool === "screenlog_devices") {
      wrap.innerHTML = `<div class="muted">该工具无需参数，可直接执行。</div>`;
    } else if (tool === "screenlog_daily_timeline") {
      wrap.innerHTML = `
        <label class="field-group"><span class="field-label">日期 (YYYY-MM-DD)</span><input type="date" id="mcpArgDate" class="input-ctrl mono" value="${escapeHTML(today)}" /></label>
        <label class="field-group"><span class="field-label">设备 ID（可选）</span><input type="text" id="mcpArgDevice" class="input-ctrl mono" value="${escapeHTML(dev)}" placeholder="留空表示全部设备" /></label>
        <label class="field-group"><span class="field-label">最小合并时长 (秒)</span><input type="number" id="mcpArgMinBlock" class="input-ctrl mono" value="30" min="1" max="3600" /></label>
      `;
    } else if (tool === "screenlog_search") {
      wrap.innerHTML = `
        <label class="field-group"><span class="field-label">关键词 (query)</span><input type="text" id="mcpArgQuery" class="input-ctrl" placeholder="例如：ScreenLog 或 断点续传" /></label>
        <label class="field-group"><span class="field-label">应用过滤（可选）</span><input type="text" id="mcpArgApp" class="input-ctrl" placeholder="例如：VS Code" /></label>
        <label class="field-group"><span class="field-label">设备 ID（可选）</span><input type="text" id="mcpArgDevice" class="input-ctrl mono" value="${escapeHTML(dev)}" /></label>
      `;
    } else if (tool === "screenlog_get_moment") {
      wrap.innerHTML = `
        <label class="field-group"><span class="field-label">时刻 (本地时间，自动转 RFC3339)</span><input type="datetime-local" id="mcpArgTime" class="input-ctrl mono" step="1" value="${escapeHTML(localDateTimeValue())}" /></label>
        <label class="field-group"><span class="field-label">窗口容差 (秒)</span><input type="number" id="mcpArgWindow" class="input-ctrl mono" value="60" min="1" max="3600" /></label>
        <label class="field-group"><span class="field-label">设备 ID（可选）</span><input type="text" id="mcpArgDevice" class="input-ctrl mono" value="${escapeHTML(dev)}" /></label>
      `;
    }
  }

  async function mcpRpc(method, params, isNotification = false) {
    const headers = {
      Authorization: "Bearer " + state.token,
      "Content-Type": "application/json",
      Accept: "application/json, text/event-stream",
    };
    if (state.mcpSessionId) {
      headers["Mcp-Session-Id"] = state.mcpSessionId;
    }
    const payload = isNotification
      ? { jsonrpc: "2.0", method, params }
      : { jsonrpc: "2.0", id: state.mcpReqId++, method, params };
    const res = await fetch("/mcp", {
      method: "POST",
      headers,
      body: JSON.stringify(payload),
    });
    const sid = res.headers.get("Mcp-Session-Id");
    if (sid) state.mcpSessionId = sid;
    if (res.status === 202 || res.status === 204) return null;
    const text = await res.text();
    if (!res.ok) throw new Error(`HTTP ${res.status}: ${text}`);
    const ct = res.headers.get("Content-Type") || "";
    if (ct.includes("text/event-stream")) {
      const dataLines = text
        .split(/\r?\n/)
        .filter((l) => l.startsWith("data:"))
        .map((l) => l.slice(5).trim())
        .filter(Boolean);
      for (let i = dataLines.length - 1; i >= 0; i--) {
        try { return JSON.parse(dataLines[i]); } catch {}
      }
      return { raw: text };
    }
    return text ? JSON.parse(text) : null;
  }

  async function ensureMcpSession() {
    if (state.mcpSessionId) return;
    await mcpRpc("initialize", {
      protocolVersion: "2025-11-25",
      capabilities: {},
      clientInfo: { name: "screenlog-server-webui", version: "0.2.0" },
    });
    await mcpRpc("notifications/initialized", {}, true);
    $("mcpConnBadge").textContent = "已握手";
    $("mcpConnBadge").className = "badge badge-ok";
  }

  async function mcpHandshakeAndList() {
    const t0 = performance.now();
    state.mcpSessionId = "";
    $("mcpOutputPre").textContent = "正在执行 MCP initialize 与 tools/list…";
    try {
      await ensureMcpSession();
      const resp = await mcpRpc("tools/list", {});
      const dt = Math.round(performance.now() - t0);
      const out = JSON.stringify(resp && resp.result ? resp.result : resp, null, 2);
      state.mcpLastResult = out;
      $("mcpLatencyLbl").textContent = `${dt} ms · session ${state.mcpSessionId.slice(0, 10) || "stateless"}`;
      $("mcpOutputPre").textContent = out;
      toast("MCP 握手成功", "ok");
    } catch (err) {
      $("mcpConnBadge").textContent = "连接失败";
      $("mcpConnBadge").className = "badge badge-danger";
      $("mcpOutputPre").textContent = "错误：" + err.message;
    }
  }

  async function mcpRunToolCall() {
    const tool = $("mcpToolSelect").value;
    const args = {};
    if (tool === "screenlog_daily_timeline") {
      args.date = ($("mcpArgDate") && $("mcpArgDate").value) || localDateISO();
      const dev = $("mcpArgDevice") && $("mcpArgDevice").value.trim();
      if (dev) args.device_id = dev;
      args.timezone = Intl.DateTimeFormat().resolvedOptions().timeZone || "";
      args.min_block_sec = Number(($("mcpArgMinBlock") && $("mcpArgMinBlock").value) || 30);
    } else if (tool === "screenlog_search") {
      args.query = ($("mcpArgQuery") && $("mcpArgQuery").value.trim()) || "";
      if (!args.query) {
        toast("请输入搜索关键词", "warn");
        return;
      }
      const app = $("mcpArgApp") && $("mcpArgApp").value.trim();
      const dev = $("mcpArgDevice") && $("mcpArgDevice").value.trim();
      if (app) args.app_name = app;
      if (dev) args.device_id = dev;
    } else if (tool === "screenlog_get_moment") {
      const tv = $("mcpArgTime") && $("mcpArgTime").value;
      args.timestamp = tv ? new Date(tv).toISOString() : new Date().toISOString();
      args.window_sec = Number(($("mcpArgWindow") && $("mcpArgWindow").value) || 60);
      const dev = $("mcpArgDevice") && $("mcpArgDevice").value.trim();
      if (dev) args.device_id = dev;
    }

    const t0 = performance.now();
    $("mcpOutputPre").textContent = `正在调用 ${tool}…`;
    try {
      await ensureMcpSession();
      let resp;
      try {
        resp = await mcpRpc("tools/call", { name: tool, arguments: args });
      } catch (e) {
        // Retry once with fresh session in case server restarted
        state.mcpSessionId = "";
        await ensureMcpSession();
        resp = await mcpRpc("tools/call", { name: tool, arguments: args });
      }
      const dt = Math.round(performance.now() - t0);
      const result = resp && resp.result ? resp.result : resp;
      const textParts = (result && Array.isArray(result.content))
        ? result.content.filter((c) => c.type === "text").map((c) => c.text).join("\n")
        : "";
      const structured = result && result.structuredContent
        ? JSON.stringify(result.structuredContent, null, 2)
        : JSON.stringify(result, null, 2);
      const combined = textParts
        ? `=== AI 可读摘要 ===\n${textParts}\n\n=== 结构化 JSON ===\n${structured}`
        : structured;
      state.mcpLastResult = combined;
      $("mcpLatencyLbl").textContent = `${dt} ms · ${tool}`;
      $("mcpOutputPre").textContent = combined;
    } catch (err) {
      $("mcpOutputPre").textContent = "调用失败：" + err.message;
      toast("MCP 调用失败：" + err.message, "danger");
    }
  }

  /* -------------------- Auto Refresh -------------------- */

  function stopAutoRefresh() {
    if (state.autoRefreshTimer) {
      clearInterval(state.autoRefreshTimer);
      state.autoRefreshTimer = null;
    }
  }

  function setAutoRefresh(sec) {
    stopAutoRefresh();
    const n = Number(sec || 0);
    if (n > 0) {
      state.autoRefreshTimer = setInterval(() => {
        if (!document.hidden && state.token) loadActiveView();
      }, n * 1000);
    }
  }

  /* -------------------- Event Wiring -------------------- */

  function bindEvents() {
    // Auth
    $("toggleTokenVisBtn").onclick = () => {
      const inp = $("tokenInput");
      inp.type = inp.type === "password" ? "text" : "password";
    };

    $("authForm").addEventListener("submit", async (e) => {
      e.preventDefault();
      const tok = $("tokenInput").value.trim();
      if (!tok) return;
      state.token = tok;
      const btn = $("authSubmitBtn");
      btn.disabled = true;
      try {
        await refreshCore();
        sessionStorage.setItem(TOKEN_KEY, tok);
        showApp();
        const initialRoute = (location.hash || "#overview").replace(/^#/, "");
        setRoute(initialRoute, false);
      } catch (err) {
        state.token = "";
        sessionStorage.removeItem(TOKEN_KEY);
        showAuth(err.message);
      } finally {
        btn.disabled = false;
      }
    });

    $("logoutBtn").onclick = () => {
      state.token = "";
      state.mcpSessionId = "";
      sessionStorage.removeItem(TOKEN_KEY);
      $("tokenInput").value = "";
      showAuth();
    };

    // Navigation
    document.querySelectorAll("[data-route]").forEach((el) => {
      el.addEventListener("click", (e) => {
        e.preventDefault();
        setRoute(el.dataset.route);
      });
    });
    document.querySelectorAll("[data-jump]").forEach((el) => {
      el.addEventListener("click", () => setRoute(el.dataset.jump));
    });
    window.addEventListener("hashchange", () => {
      if (!state.token) return;
      const r = (location.hash || "#overview").replace(/^#/, "");
      if (r !== state.route) setRoute(r, false);
    });

    // Mobile sidebar
    $("openSidebarBtn").onclick = () => {
      $("sidebar").classList.add("open");
      $("sidebarBackdrop").classList.remove("hidden");
    };
    $("closeSidebarBtn").onclick = closeMobileSidebar;
    $("sidebarBackdrop").onclick = closeMobileSidebar;

    // Topbar controls
    $("globalDeviceSelect").addEventListener("change", (e) => {
      state.deviceId = e.target.value;
      loadActiveView();
    });

    $("globalSearchForm").addEventListener("submit", (e) => {
      e.preventDefault();
      const q = $("globalSearchInput").value.trim();
      $("advSearchQuery").value = q;
      setTimelineMode("search");
      if (state.route !== "timeline") {
        state.searchQuery = q;
        setRoute("timeline");
      } else {
        runAdvancedSearch();
      }
    });

    $("autoRefreshSelect").addEventListener("change", (e) => setAutoRefresh(e.target.value));
    $("refreshNowBtn").onclick = () => loadActiveView();
    $("themeToggleBtn").onclick = cycleTheme;

    // Overview actions
    $("ovPruneBtn").onclick = triggerPrune;
    $("ovRelayBtn").onclick = () => triggerRelay(false);
    $("ovRunRelayBtn").onclick = () => triggerRelay(false);
    $("ovRetryAuthBtn").onclick = () => triggerRelay(true);

    // Timeline controls
    document.querySelectorAll("#tlModeTabs .seg-tab").forEach((btn) => {
      btn.onclick = () => {
        setTimelineMode(btn.dataset.tlMode);
        if (btn.dataset.tlMode === "day" && !state.dayData) loadDay(state.currentDate || localDateISO());
      };
    });
    $("prevDayBtn").onclick = () => loadDay(shiftDate(state.currentDate, -1));
    $("nextDayBtn").onclick = () => loadDay(shiftDate(state.currentDate, 1));
    $("datePicker").addEventListener("change", (e) => { if (e.target.value) loadDay(e.target.value); });
    $("tlClearAppFilterBtn").onclick = () => {
      state.tlAppFilter = "";
      renderDay();
    };
    $("tlCopyOcrBtn").onclick = () => copyText(state.tlCurrentOcr);
    $("exportMdBtn").onclick = exportDayMarkdown;

    // Advanced Search
    $("advSearchForm").addEventListener("submit", (e) => {
      e.preventDefault();
      runAdvancedSearch();
    });
    $("advSearchResetBtn").onclick = () => {
      $("advSearchQuery").value = "";
      $("advSearchApp").value = "";
      $("advSearchStart").value = "";
      $("advSearchEnd").value = "";
      $("globalSearchInput").value = "";
      state.searchQuery = "";
      runAdvancedSearch();
    };
    $("searchCopyOcrBtn").onclick = () => {
      if (state.searchSelectedFrame) copyText(state.searchSelectedFrame.ocr_text || "");
    };
    $("searchJumpDayBtn").onclick = () => {
      if (!state.searchSelectedFrame) return;
      const day = localDateISO(new Date(state.searchSelectedFrame.captured_at));
      setTimelineMode("day");
      loadDay(day);
    };

    // Moment Lookup
    $("momentForm").addEventListener("submit", (e) => {
      e.preventDefault();
      runMomentLookup();
    });
    $("momentNowBtn").onclick = () => {
      $("momentTimeInput").value = localDateTimeValue(new Date());
    };

    // Segments controls
    document.querySelectorAll("#segStateTabs .seg-tab").forEach((btn) => {
      btn.onclick = () => {
        state.segStateFilter = btn.dataset.segState || "";
        document.querySelectorAll("#segStateTabs .seg-tab").forEach((b) => b.classList.toggle("active", b === btn));
        loadSegmentsView();
      };
    });
    $("segFilterInput").addEventListener("input", (e) => {
      state.segTextFilter = e.target.value;
      renderSegmentsTable();
    });
    $("segRelayNowBtn").onclick = () => triggerRelay(false);
    $("segRetryAuthBtn").onclick = () => triggerRelay(true);

    // OCR controls
    document.querySelectorAll("#ocrStatusTabs .seg-tab").forEach((btn) => {
      btn.onclick = () => {
        state.ocrStatusFilter = btn.dataset.ocrStatus || "";
        document.querySelectorAll("#ocrStatusTabs .seg-tab").forEach((b) => b.classList.toggle("active", b === btn));
        loadOCRView();
      };
    });
    const dz = $("ocrDropzone");
    $("ocrFileInput").addEventListener("change", (e) => handleOCRFileSelect(e.target.files[0]));
    dz.addEventListener("dragover", (e) => { e.preventDefault(); dz.classList.add("dragover"); });
    dz.addEventListener("dragleave", () => dz.classList.remove("dragover"));
    dz.addEventListener("drop", (e) => {
      e.preventDefault();
      dz.classList.remove("dragover");
      if (e.dataTransfer && e.dataTransfer.files[0]) handleOCRFileSelect(e.dataTransfer.files[0]);
    });
    $("ocrClearFileBtn").onclick = clearOCRFile;
    $("ocrTestForm").addEventListener("submit", submitOCRTest);

    // Integrations & MCP
    $("revealTokenCheck").addEventListener("change", renderIntegrationsView);
    $("mcpToolSelect").addEventListener("change", renderMcpDynamicFields);
    $("mcpConnectBtn").onclick = mcpHandshakeAndList;
    $("mcpCallBtn").onclick = mcpRunToolCall;
    $("mcpCopyResBtn").onclick = () => copyText(state.mcpLastResult || $("mcpOutputPre").textContent);
    document.querySelectorAll("[data-copy-target]").forEach((btn) => {
      btn.onclick = () => {
        const el = $(btn.dataset.copyTarget);
        if (el) copyText(el.textContent);
      };
    });

    // Drawer & Modal
    $("closeDrawerBtn").onclick = closeDrawer;
    $("drawerBackdrop").onclick = closeDrawer;
    $("modalCancelBtn").onclick = closeConfirm;
    $("modalConfirmBtn").onclick = () => {
      const fn = state.modalConfirmFn;
      closeConfirm();
      if (fn) fn();
    };

    // Keyboard shortcuts
    document.addEventListener("keydown", (e) => {
      if (!state.token) return;
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
        e.preventDefault();
        $("globalSearchInput").focus();
        $("globalSearchInput").select();
        return;
      }
      if (e.key === "Escape") {
        closeDrawer();
        closeConfirm();
        closeMobileSidebar();
        return;
      }
      const tag = (e.target && e.target.tagName) || "";
      if (["INPUT", "TEXTAREA", "SELECT"].includes(tag)) return;
      if (e.key.toLowerCase() === "r" && !e.metaKey && !e.ctrlKey) {
        e.preventDefault();
        loadActiveView();
      } else if (e.key === "1") setRoute("overview");
      else if (e.key === "2") setRoute("timeline");
      else if (e.key === "3") setRoute("segments");
      else if (e.key === "4") setRoute("ocr");
      else if (e.key === "5") setRoute("integrations");
    });
  }

  /* -------------------- Bootstrap -------------------- */

  applyTheme(localStorage.getItem(THEME_KEY) || "auto");
  bindEvents();

  if (state.token) {
    refreshCore()
      .then(() => {
        showApp();
        const initialRoute = (location.hash || "#overview").replace(/^#/, "");
        setRoute(initialRoute, false);
      })
      .catch((err) => {
        state.token = "";
        sessionStorage.removeItem(TOKEN_KEY);
        showAuth(err.message);
      });
  } else {
    showAuth();
  }
})();
