"use strict";
const TOKEN = document.querySelector('meta[name="arm-token"]').content;
const $ = (s, el = document) => el.querySelector(s);
const $$ = (s, el = document) => [...el.querySelectorAll(s)];
const esc = (s) => String(s ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));

async function api(path, body, opts = {}) {
  const init = { method: body === undefined ? "GET" : "POST", headers: { "X-ARM-Token": TOKEN } };
  if (body instanceof Blob || body instanceof ArrayBuffer) {
    init.body = body;
    Object.assign(init.headers, opts.headers || {});
  } else if (body !== undefined) {
    init.body = JSON.stringify(body);
    init.headers["Content-Type"] = "application/json";
  }
  const r = await fetch(path, init);
  const ct = r.headers.get("Content-Type") || "";
  const data = ct.includes("json") ? await r.json() : await r.text();
  if (!r.ok) throw new Error((data && data.error) || r.statusText);
  return data;
}

// Downloads go through fetch so the token header is sent.
async function download(path, fallbackName) {
  try {
    const r = await fetch(path, { headers: { "X-ARM-Token": TOKEN } });
    if (!r.ok) throw new Error((await r.json().catch(() => ({}))).error || r.statusText);
    const blob = await r.blob();
    const cd = r.headers.get("Content-Disposition") || "";
    const m = cd.match(/filename="?([^"]+)"?/);
    const a = Object.assign(document.createElement("a"), { href: URL.createObjectURL(blob), download: m ? m[1] : fallbackName });
    a.click();
    setTimeout(() => URL.revokeObjectURL(a.href), 2000);
  } catch (e) { toast(e.message, "err"); }
}

let toastTimer;
function toast(msg, kind = "") {
  const t = $("#toast");
  t.textContent = msg;
  t.className = "toast " + kind;
  clearTimeout(toastTimer);
  toastTimer = setTimeout(() => t.classList.add("hidden"), 4200);
}

const STATUS = {
  pending: "Pending", ignored: "Ignored", owned: "Already in destination", roblox: "Roblox-owned",
  unauthorized: "Unauthorized", unknown: "Unknown", ready: "Ready", working: "Working",
  done: "Migrated", reused: "Reused", failed: "Failed",
};
const PHASE = { idle: "Scanned — needs resolving", resolving: "Resolving owners…", resolved: "Resolved",
  migrating: "Migrating…", finished: "Finished", cancelled: "Cancelled" };

// ------------------------------------------------------------ navigation
$$("nav button").forEach((b) => b.addEventListener("click", () => {
  $$("nav button").forEach((x) => x.classList.toggle("active", x === b));
  $$(".view").forEach((v) => v.classList.toggle("active", v.id === "view-" + b.dataset.view));
  if (b.dataset.view === "history") loadHistory();
  if (b.dataset.view === "creds" || b.dataset.view === "settings") loadConfig();
}));

// ------------------------------------------------------------ status loop
let filter = "all";
let lastRowsKey = "";
let expanded = new Set();
let lastStatus = null;

async function refresh() {
  let st;
  try { st = await api("/api/status"); } catch { return; }
  lastStatus = st;
  renderStudio(st);
  const pw = $("#portWarn");
  if (st.port !== st.configPort) {
    pw.classList.remove("hidden");
    pw.textContent = `Port ${st.configPort} was busy; the app is using ${st.port}. Reinstall the plugin (Settings) or change the port.`;
  } else pw.classList.add("hidden");
  renderProject(st);
}

function renderStudio(st) {
  const p = st.plugin || {};
  const pill = $("#studioPill");
  pill.classList.toggle("on", !!p.connected);
  pill.querySelector("span").textContent = p.connected ? `Studio: ${p.placeName || "unnamed place"}` : "Studio disconnected";
  $("#btnStudioScan").disabled = !p.connected;
  $("#btnStudioApply").disabled = !(p.connected && st.source === "studio");
  if (p.connected) {
    $("#studioTitle").textContent = p.placeName || "Place open in Studio";
    let hint = `PlaceId ${p.placeId || "unpublished"} · owner ${p.creatorType || "?"} ${p.creatorId || ""}`;
    if (st.source === "studio" && (p.replaced || p.failed)) hint += ` · ${p.replaced} replacements in Studio` + (p.failed ? `, ${p.failed} errors` : "");
    $("#studioHint").textContent = hint;
  } else {
    $("#studioTitle").textContent = "Place open in Studio";
    $("#studioHint").textContent = "Install the plugin from Settings and press “Connect” on the Plugins toolbar.";
  }
}

function renderProject(st) {
  const has = !!st.project;
  $("#projectPanel").classList.toggle("hidden", !has);
  if (!has) return;
  const pr = st.project, job = st.job || { phase: "idle", items: [], log: [], counts: {} };
  $("#projFormat").textContent = pr.format === "studio" ? "Roblox Studio (live)" : pr.format === "rbxl" ? "Binary file" : "XML file";
  $("#projName").textContent = pr.name;
  $("#projMeta").textContent = `${pr.refs} references · ${pr.unique} unique IDs` + (pr.path ? ` · ${pr.path}` : "");

  const busy = job.phase === "resolving" || job.phase === "migrating";
  $("#btnResolve").disabled = busy;
  $("#btnMigrate").disabled = busy;
  $("#btnRescan").disabled = busy;
  $("#btnPause").classList.toggle("hidden", !busy);
  $("#btnCancel").classList.toggle("hidden", !busy);
  $("#btnPause").textContent = job.paused ? "Resume" : "Pause";

  const isFile = st.source === "file";
  const mapped = (job.counts.done || 0) + (job.counts.reused || 0);
  $("#btnExport").disabled = !isFile || busy;
  $("#btnExportDefault").disabled = !isFile || busy;
  $("#btnExport").classList.toggle("hidden", !isFile);
  $("#btnExportDefault").classList.toggle("hidden", !isFile);
  if (!isFile && !$("#exportMsg").dataset.sticky) $("#exportMsg").textContent = "New IDs are applied in Studio as they are published (Ctrl+Z to undo).";
  else if (isFile && !$("#exportMsg").dataset.sticky) $("#exportMsg").textContent = mapped ? (mapped === 1 ? "1 ID ready to replace." : `${mapped} IDs ready to replace.`) : "";

  const pct = job.total ? Math.round((job.done / job.total) * 100) : (job.phase === "finished" || job.phase === "resolved" ? 100 : 0);
  $("#bar").style.width = pct + "%";
  $("#phaseText").textContent = (PHASE[job.phase] || job.phase) + (job.paused ? " (paused)" : "");
  $("#countText").textContent = job.total ? `${job.done} / ${job.total}` : "";

  renderFilters(job);
  renderRows(job);
  renderLog(job.log || []);
}

function renderFilters(job) {
  const order = ["ready", "working", "done", "reused", "failed", "unauthorized", "unknown", "owned", "roblox", "pending", "ignored"];
  const total = (job.items || []).length;
  let html = `<button class="chip ${filter === "all" ? "active" : ""}" data-f="all">All<b>${total}</b></button>`;
  for (const k of order) if (job.counts[k]) html += `<button class="chip ${filter === k ? "active" : ""}" data-f="${k}">${STATUS[k]}<b>${job.counts[k]}</b></button>`;
  if (job.counts.noise) html += `<span class="muted small" style="align-self:center;margin-left:6px">${job.counts.noise} numbers in scripts were not assets</span>`;
  const el = $("#filters");
  if (el.innerHTML !== html) el.innerHTML = html;
}
$("#filters").addEventListener("click", (e) => {
  const b = e.target.closest(".chip");
  if (!b) return;
  filter = b.dataset.f;
  lastRowsKey = "";
  refresh();
});

function creatorText(c) {
  if (!c || !c.id) return "—";
  return (c.type === "Group" ? "Group " : "User ") + c.id;
}

function renderRows(job) {
  const items = (job.items || []).filter((it) => filter === "all" || it.status === filter);
  const key = JSON.stringify([filter, [...expanded], items.map((i) => [i.id, i.status, i.step, i.newId, i.error, i.name])]);
  if (key === lastRowsKey) return;
  lastRowsKey = key;
  const LIMIT = 1500;
  let html = "";
  for (const it of items.slice(0, LIMIT)) {
    const st = it.status === "working" && it.step ? it.step : STATUS[it.status] || it.status;
    html += `<tr data-id="${it.id}">
      <td class="mono copy" title="Copiar">${it.id}</td>
      <td>${esc(it.name || "")}</td>
      <td>${esc(it.type || it.expect || "")}</td>
      <td class="small">${creatorText(it.creator)}${it.via ? ` <span class="muted">· ${esc(it.via)}</span>` : ""}</td>
      <td class="num">${it.refs}</td>
      <td><span class="st ${it.status}">${esc(st)}</span></td>
      <td class="mono copy">${it.newId || ""}</td></tr>`;
    if (expanded.has(it.id)) {
      html += `<tr class="detail"><td colspan="7">${(it.paths || []).map((p) => `<div>${esc(p)}</div>`).join("")}${it.refs > (it.paths || []).length ? `<div>… and ${it.refs - it.paths.length} more</div>` : ""}${it.error ? `<div style="color:var(--warn)">${esc(it.error)}</div>` : ""}</td></tr>`;
    }
  }
  if (items.length > LIMIT) html += `<tr><td colspan="7" class="muted">Showing ${LIMIT} of ${items.length}. Use the filters.</td></tr>`;
  $("#rows").innerHTML = html;
  $("#emptyRows").classList.toggle("hidden", items.length > 0);
}
$("#rows").addEventListener("click", (e) => {
  const cell = e.target.closest(".copy");
  if (cell && cell.textContent.trim()) {
    navigator.clipboard?.writeText(cell.textContent.trim());
    toast("Copied " + cell.textContent.trim());
    return;
  }
  const tr = e.target.closest("tr[data-id]");
  if (!tr) return;
  const id = Number(tr.dataset.id);
  expanded.has(id) ? expanded.delete(id) : expanded.add(id);
  lastRowsKey = "";
  refresh();
});

let lastLogLen = -1;
function renderLog(lines) {
  if (lines.length === lastLogLen) return;
  lastLogLen = lines.length;
  const el = $("#log");
  const atBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 30;
  el.innerHTML = lines.slice(-400).map((l) => `<div class="${l.level}"><span class="t">${new Date(l.time).toLocaleTimeString()}</span>${esc(l.text)}</div>`).join("");
  if (atBottom) el.scrollTop = el.scrollHeight;
}

// ------------------------------------------------------------ actions
async function act(fn, okMsg) {
  try {
    const r = await fn();
    if (okMsg) toast(typeof okMsg === "function" ? okMsg(r) : okMsg, "ok");
    lastRowsKey = ""; lastLogLen = -1;
    await refresh();
    return r;
  } catch (e) { toast(e.message, "err"); }
}

function resetExportMsg() { delete $("#exportMsg").dataset.sticky; $("#exportMsg").textContent = ""; }

$("#btnOpen").onclick = () => act(async () => { const r = await api("/api/project/dialog", {}); if (!r.cancelled) { resetExportMsg(); expanded.clear(); } return r; });
$("#btnOpenPath").onclick = () => { const p = $("#pathInput").value.trim(); if (p) act(() => api("/api/project/open", { path: p }).then((r) => { resetExportMsg(); return r; }), "Project opened"); };
$("#pathInput").addEventListener("keydown", (e) => { if (e.key === "Enter") $("#btnOpenPath").click(); });
$("#btnRescan").onclick = () => act(() => api("/api/project/rescan", {}), "Re-scanned");
$("#btnResolve").onclick = () => act(() => api("/api/resolve", {}));
$("#btnMigrate").onclick = () => act(() => api("/api/migrate", {}));
$("#btnPause").onclick = () => act(() => api("/api/pause", { paused: !(lastStatus?.job?.paused) }));
$("#btnCancel").onclick = () => act(() => api("/api/cancel", {}));
$("#btnStudioScan").onclick = () => act(() => api("/api/studio/scan", {}), "Scan requested from plugin…");
$("#btnStudioApply").onclick = () => act(() => api("/api/studio/apply", {}), (r) => `${r.queued} pairs sent to the plugin`);
$("#btnMapping").onclick = (e) => { e.preventDefault(); download("/api/run.json", "mapping.json"); };

function exportDone(r) {
  if (!r || r.cancelled) return;
  const m = $("#exportMsg");
  m.dataset.sticky = "1";
  m.textContent = `Saved (${r.replaced} replacements): ${r.path}`;
  toast("Project exported", "ok");
}
$("#btnExport").onclick = async () => {
  if (lastStatus?.message === "uploaded") return download("/api/export/download", "migrated.rbxl");
  try { exportDone(await api("/api/export", { dialog: true })); } catch (e) { toast(e.message, "err"); }
};
$("#btnExportDefault").onclick = async () => {
  if (lastStatus?.message === "uploaded") return download("/api/export/download", "migrated.rbxl");
  try { exportDone(await api("/api/export", {})); } catch (e) { toast(e.message, "err"); }
};

// drag & drop
const dz = $("#dropZone");
["dragenter", "dragover"].forEach((ev) => document.addEventListener(ev, (e) => { e.preventDefault(); dz.classList.add("drag"); }));
["dragleave", "drop"].forEach((ev) => document.addEventListener(ev, (e) => { e.preventDefault(); if (ev === "drop" || !e.relatedTarget) dz.classList.remove("drag"); }));
document.addEventListener("drop", async (e) => {
  const f = e.dataTransfer?.files?.[0];
  if (!f) return;
  if (!/\.(rbxl|rbxlx|rbxm|rbxmx)$/i.test(f.name)) return toast("Unsupported format: " + f.name, "err");
  resetExportMsg(); expanded.clear();
  await act(() => api("/api/project/upload", f, { headers: { "X-File-Name": f.name } }), "File loaded: " + f.name);
});

// ------------------------------------------------------------ config
let cfg = null;

async function loadConfig() {
  const r = await api("/api/config");
  cfg = r.config;
  $("#dataDir").textContent = r.dataDir;
  $("#pluginMsg").textContent = r.pluginsDir ? "Folder: " + r.pluginsDir : "";
  renderCreds();
  renderSettings();
}

function credRow(c, slot, removable) {
  const div = document.createElement("div");
  div.className = "cred";
  div.dataset.slot = slot;
  div.innerHTML = `
    <input class="input" data-f="label" placeholder="Label" value="${esc(c.label || "")}">
    <select class="input" data-f="type"><option value="User">User</option><option value="Group">Group</option></select>
    <input class="input" data-f="id" placeholder="User/group ID" value="${c.creator?.id || ""}">
    <input class="input" data-f="key" type="password" placeholder="Open Cloud API key" value="${esc(c.apiKey || "")}" autocomplete="off">
    <button class="btn" data-a="verify">Verify</button>
    ${removable ? '<button class="btn ghost danger" data-a="remove">Remove</button>' : "<span></span>"}
    <div class="verify"></div>`;
  $('[data-f="type"]', div).value = c.creator?.type || "User";
  $('[data-a="verify"]', div).onclick = () => verify(div);
  if (removable) $('[data-a="remove"]', div).onclick = () => { div.remove(); renumber(); };
  return div;
}
function renumber() { $$("#sources .cred").forEach((d, i) => (d.dataset.slot = "src:" + i)); }

function renderCreds() {
  const s = cfg.settings;
  $("#destCred").replaceWith(Object.assign(credRow(s.destination || {}, "dest", false), { id: "destCred" }));
  const box = $("#sources");
  box.innerHTML = "";
  (s.sources || []).forEach((c, i) => box.appendChild(credRow(c, "src:" + i, true)));
}
$("#btnAddSource").onclick = () => { $("#sources").appendChild(credRow({}, "src:" + $$("#sources .cred").length, true)); };

function readCred(div) {
  return {
    label: $('[data-f="label"]', div).value.trim(),
    creator: { type: $('[data-f="type"]', div).value, id: Number($('[data-f="id"]', div).value.trim()) || 0 },
    apiKey: $('[data-f="key"]', div).value.trim(),
  };
}

async function verify(div) {
  const out = $(".verify", div);
  out.textContent = "Verifying…";
  const c = readCred(div);
  try {
    const r = await api("/api/introspect", { apiKey: c.apiKey, slot: div.dataset.slot });
    const yn = (b, t) => `<span class="${b ? "yes" : "no"}">${b ? "✓" : "✗"} ${t}</span>`;
    out.innerHTML = `Key “${esc(r.info.name)}” · user ${r.authorizedUser}${r.groupIds?.length ? " · groups " + r.groupIds.join(", ") : ""} · ` +
      [yn(r.canRead, "asset:read"), yn(r.canWrite, "asset:write"), yn(r.canDownload, "legacy-asset:manage")].join(" · ") +
      (r.info.enabled === false || r.info.expired ? ' · <span class="no">key disabled/expired</span>' : "");
    const idInput = $('[data-f="id"]', div);
    if (!idInput.value) {
      if (c.creator.type === "Group" && r.groupIds?.length) idInput.value = r.groupIds[0];
      else if (c.creator.type === "User") idInput.value = r.authorizedUser;
    }
  } catch (e) { out.innerHTML = `<span class="no">${esc(e.message)}</span>`; }
}

$("#btnSaveCreds").onclick = async () => {
  cfg.settings.destination = readCred($("#destCred"));
  cfg.settings.sources = $$("#sources .cred").map(readCred).filter((c) => c.creator.id || c.apiKey);
  try {
    const r = await api("/api/config", cfg);
    cfg = r.config;
    renderCreds();
    $("#credMsg").textContent = "Saved";
    toast("Credentials saved", "ok");
  } catch (e) { toast(e.message, "err"); }
};

function renderSettings() {
  const s = cfg.settings, sc = cfg.scan;
  $$("[data-kind]").forEach((cb) => (cb.checked = (s.kinds || []).includes(cb.dataset.kind)));
  $$("[data-scan]").forEach((cb) => (cb.checked = !!sc[cb.dataset.scan]));
  $("#optConc").value = s.concurrency;
  $("#optRate").value = s.perMinute;
  $("#optPublic").checked = s.usePublicInfo;
  $("#optFallback").checked = s.accessFallback;
  $("#optReuse").checked = s.reuseHistory;
  $("#optPort").value = cfg.port;
}

$("#btnSaveSettings").onclick = async () => {
  const s = cfg.settings;
  s.kinds = $$("[data-kind]").filter((c) => c.checked).map((c) => c.dataset.kind);
  $$("[data-scan]").forEach((cb) => (cfg.scan[cb.dataset.scan] = cb.checked));
  s.concurrency = Number($("#optConc").value) || 4;
  s.perMinute = Number($("#optRate").value) || 60;
  s.usePublicInfo = $("#optPublic").checked;
  s.accessFallback = $("#optFallback").checked;
  s.reuseHistory = $("#optReuse").checked;
  cfg.port = Number($("#optPort").value) || cfg.port;
  try {
    cfg = (await api("/api/config", cfg)).config;
    $("#setMsg").textContent = "Saved. Re-scan the project to apply scan options.";
    toast("Settings saved", "ok");
  } catch (e) { toast(e.message, "err"); }
};

$("#btnInstallPlugin").onclick = async () => {
  try {
    const r = await api("/api/plugin/install", {});
    $("#pluginMsg").textContent = "Installed at " + r.path + ". Restart Studio (or reload plugins).";
    toast("Plugin installed", "ok");
  } catch (e) { toast(e.message, "err"); }
};
$("#btnPluginFile").onclick = (e) => { e.preventDefault(); download("/api/plugin/download", "AssetMigrator.rbxmx"); };

// ------------------------------------------------------------ history
async function loadHistory() {
  const rows = await api("/api/history");
  $("#histRows").innerHTML = rows.map((r) => `<tr>
    <td class="small">${new Date(r.time).toLocaleString()}</td><td>${esc(r.type)}</td><td>${esc(r.name)}</td>
    <td class="mono copy">${r.oldId}</td><td class="mono copy">${r.newId}</td>
    <td class="small">${esc(r.source)}</td><td class="small">${esc(r.destination)}</td><td class="small">${esc(r.project)}</td></tr>`).join("");
  $("#histEmpty").classList.toggle("hidden", rows.length > 0);
}
$("#histRows").addEventListener("click", (e) => {
  const c = e.target.closest(".copy");
  if (c) { navigator.clipboard?.writeText(c.textContent.trim()); toast("Copied " + c.textContent.trim()); }
});
$("#btnCSV").onclick = (e) => { e.preventDefault(); download("/api/history.csv", "migraciones.csv"); };
$("#btnClearHist").onclick = async () => {
  if (!confirm("Clear the history? Future migrations will not be able to reuse already-uploaded IDs.")) return;
  await act(() => api("/api/history/clear", {}), "History cleared");
  loadHistory();
};

// Tell the app the window closed so it can exit (a reload re-pings right away).
window.addEventListener("pagehide", () => navigator.sendBeacon("/bye?t=" + encodeURIComponent(TOKEN)));

refresh();
setInterval(refresh, 800);
