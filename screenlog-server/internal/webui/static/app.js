(() => {
  const KEY = "screenlog_server_token";
  const $ = (id) => document.getElementById(id);

  let token = sessionStorage.getItem(KEY) || "";
  let currentOCR = "";
  let currentDate = "";

  async function api(path, opts = {}) {
    const headers = Object.assign({ Authorization: "Bearer " + token }, opts.headers || {});
    const res = await fetch(path, Object.assign({}, opts, { headers }));
    if (res.status === 401 || res.status === 403 || res.status === 503) {
      const msg = res.status === 503 ? "服务端未配置访问令牌" : "访问令牌无效";
      throw Object.assign(new Error(msg), { auth: true });
    }
    if (!res.ok) {
      let body = await res.text();
      try { body = JSON.parse(body).error || body; } catch {}
      throw new Error(body || `HTTP ${res.status}`);
    }
    return res.json();
  }

  function showAuth(msg = "") {
    $("appRoot").classList.add("hidden");
    $("authGate").classList.remove("hidden");
    const errEl = $("authError");
    if (msg) { errEl.textContent = msg; errEl.classList.remove("hidden"); }
    else { errEl.classList.add("hidden"); }
  }

  function showApp() {
    $("authGate").classList.add("hidden");
    $("appRoot").classList.remove("hidden");
  }

  function fmtTime(v) {
    const d = new Date(v);
    if (Number.isNaN(d.getTime())) return String(v || "");
    return d.toLocaleTimeString([], { hour12: false });
  }

  function escapeHTML(s) {
    return String(s || "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));
  }

  async function loadBootstrap() {
    const [status, devs, dates] = await Promise.all([
      api("/v1/status"),
      api("/v1/devices"),
      api("/v1/dates"),
    ]);
    const st = status.stats || {};
    $("statusPill").textContent = `${st.segment_count || 0} 段 · ${st.frame_count || 0} 帧 · relay:${status.relay_mode || "none"}`;

    const sel = $("deviceSelect");
    const prev = sel.value;
    sel.innerHTML = `<option value="">全部设备</option>`;
    (devs.devices || []).forEach((d) => {
      const opt = document.createElement("option");
      opt.value = d.device_id;
      opt.textContent = `${d.display_name || d.device_id} (${d.frame_count})`;
      sel.appendChild(opt);
    });
    if (prev) sel.value = prev;

    const list = dates.dates || [];
    const chips = $("dateChips");
    chips.innerHTML = "";
    list.slice(0, 7).forEach((dt) => {
      const btn = document.createElement("button");
      btn.type = "button";
      btn.className = "chip" + (dt === currentDate ? " active" : "");
      btn.textContent = dt;
      btn.onclick = () => { $("datePicker").value = dt; loadDay(dt); };
      chips.appendChild(btn);
    });
    const targetDate = currentDate || list[0] || new Date().toISOString().slice(0, 10);
    $("datePicker").value = targetDate;
    await loadDay(targetDate);
  }

  async function loadDay(date) {
    currentDate = date;
    const dev = $("deviceSelect").value;
    const tz = Intl.DateTimeFormat().resolvedOptions().timeZone || "";
    const qs = new URLSearchParams({ date, tz });
    if (dev) qs.set("device_id", dev);
    const data = await api("/v1/day?" + qs.toString());

    $("listTitle").textContent = `时间轴 · ${data.date}`;
    const blocks = data.blocks || [];
    const pauses = data.pauses || [];
    $("listMeta").textContent = `${blocks.length} 段活动 · ${(data.frames || []).length} 帧`;

    const body = $("listBody");
    body.innerHTML = "";
    if (!blocks.length && !pauses.length) {
      body.innerHTML = `<div class="empty">当日暂无已同步的 OCR 活动记录。</div>`;
      return;
    }

    const entries = [];
    blocks.forEach((b) => entries.push({ t: new Date(b.start_time).getTime(), kind: "block", data: b }));
    pauses.forEach((p) => entries.push({ t: p.start_ms, kind: "pause", data: p }));
    entries.sort((a, b) => a.t - b.t);

    entries.forEach((e) => {
      if (e.kind === "pause") {
        const el = document.createElement("div");
        el.className = "pause-item";
        el.textContent = `⏸ ${fmtTime(e.data.start_ms)} – ${e.data.ongoing ? "进行中" : fmtTime(e.data.end_ms)} · ${e.data.reason || "paused"}`;
        body.appendChild(el);
        return;
      }
      const b = e.data;
      const el = document.createElement("div");
      el.className = "item";
      el.innerHTML = `
        <div class="item-top">
          <span class="item-app">${escapeHTML(b.app_name || "(unknown)")}</span>
          <span class="item-time">${fmtTime(b.start_time)}–${fmtTime(b.end_time)} (${b.duration_sec}s · ${b.frame_count}f)</span>
        </div>
        <div class="item-win">${escapeHTML(b.window_title || "")}</div>
        ${b.summary_text ? `<div class="item-snippet">${escapeHTML(b.summary_text)}</div>` : ""}
      `;
      el.onclick = () => showBlockDetail(b, el);
      body.appendChild(el);
    });
    document.querySelectorAll(".chip").forEach((c) => c.classList.toggle("active", c.textContent === date));
  }

  async function runSearch(query) {
    const q = query.trim();
    if (!q) return loadDay($("datePicker").value || currentDate);
    const dev = $("deviceSelect").value;
    const qs = new URLSearchParams({ q, limit: "50" });
    if (dev) qs.set("device_id", dev);
    const data = await api("/v1/search?" + qs.toString());
    const items = data.items || [];
    $("listTitle").textContent = `搜索：“${q}”`;
    $("listMeta").textContent = `${items.length} 条命中`;
    const body = $("listBody");
    body.innerHTML = "";
    if (!items.length) {
      body.innerHTML = `<div class="empty">没有匹配的 OCR 记录。</div>`;
      return;
    }
    items.forEach((f) => {
      const el = document.createElement("div");
      el.className = "item";
      el.innerHTML = `
        <div class="item-top">
          <span class="item-app">${escapeHTML(f.app_name || "(unknown)")} <span class="muted">${escapeHTML(f.device_id || "")}</span></span>
          <span class="item-time">${escapeHTML(new Date(f.captured_at).toLocaleString())}</span>
        </div>
        <div class="item-win">${escapeHTML(f.window_title || "")}</div>
        <div class="item-snippet">${escapeHTML((f.ocr_text || "").slice(0, 180))}</div>
      `;
      el.onclick = () => showFrameDetail(f, el);
      body.appendChild(el);
    });
  }

  function markActive(el) {
    document.querySelectorAll(".item.active").forEach((n) => n.classList.remove("active"));
    if (el) el.classList.add("active");
  }

  function showBlockDetail(b, el) {
    markActive(el);
    currentOCR = b.summary_text || "";
    $("copyBtn").classList.toggle("hidden", !currentOCR);
    $("detailBody").innerHTML = `
      <div class="kv">
        <div class="kv-k">应用</div><div>${escapeHTML(b.app_name || "(unknown)")}</div>
        <div class="kv-k">窗口</div><div>${escapeHTML(b.window_title || "—")}</div>
        <div class="kv-k">时间</div><div class="kv-v">${escapeHTML(fmtTime(b.start_time))} – ${escapeHTML(fmtTime(b.end_time))} (${b.duration_sec}s)</div>
        <div class="kv-k">帧数</div><div class="kv-v">${b.frame_count}</div>
        <div class="kv-k">分段 ID</div><div class="kv-v">${escapeHTML((b.segment_ids || []).join(", ") || "—")}</div>
      </div>
      <pre class="ocr-pre">${escapeHTML(currentOCR || "[无 OCR 摘要]")}</pre>
    `;
  }

  function showFrameDetail(f, el) {
    markActive(el);
    currentOCR = f.ocr_text || "";
    $("copyBtn").classList.toggle("hidden", !currentOCR);
    $("detailBody").innerHTML = `
      <div class="kv">
        <div class="kv-k">设备</div><div class="kv-v">${escapeHTML(f.device_id || "—")}</div>
        <div class="kv-k">应用</div><div>${escapeHTML(f.app_name || "(unknown)")}</div>
        <div class="kv-k">窗口</div><div>${escapeHTML(f.window_title || "—")}</div>
        <div class="kv-k">时间</div><div class="kv-v">${escapeHTML(f.captured_at)}</div>
        <div class="kv-k">OCR 引擎</div><div class="kv-v">${escapeHTML(f.ocr_engine || "—")}</div>
        <div class="kv-k">分段 ID</div><div class="kv-v">${escapeHTML(f.segment_id || "—")} #${f.frame_index || 0}</div>
      </div>
      <pre class="ocr-pre">${escapeHTML(currentOCR || "[无 OCR 文本]")}</pre>
    `;
  }

  $("authForm").addEventListener("submit", async (e) => {
    e.preventDefault();
    token = $("tokenInput").value.trim();
    if (!token) return;
    try {
      await loadBootstrap();
      sessionStorage.setItem(KEY, token);
      showApp();
    } catch (err) {
      sessionStorage.removeItem(KEY);
      showAuth(err.message);
    }
  });

  $("logoutBtn").addEventListener("click", () => {
    token = "";
    sessionStorage.removeItem(KEY);
    $("tokenInput").value = "";
    showAuth();
  });

  $("deviceSelect").addEventListener("change", () => {
    if ($("searchInput").value.trim()) runSearch($("searchInput").value);
    else loadDay($("datePicker").value || currentDate);
  });
  $("datePicker").addEventListener("change", (e) => { if (e.target.value) loadDay(e.target.value); });
  $("searchForm").addEventListener("submit", (e) => { e.preventDefault(); runSearch($("searchInput").value); });
  $("copyBtn").addEventListener("click", async () => {
    if (!currentOCR) return;
    try { await navigator.clipboard.writeText(currentOCR); } catch {}
  });

  if (token) {
    loadBootstrap().then(showApp).catch((err) => {
      sessionStorage.removeItem(KEY);
      showAuth(err.message);
    });
  } else {
    showAuth();
  }
})();
