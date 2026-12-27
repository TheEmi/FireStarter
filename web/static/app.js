// FireStarter UI — dependency-free single page app.
"use strict";

const $ = (sel, root = document) => root.querySelector(sel);
const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];
const root = () => $("#app");

// ---------------- utilities ----------------

const esc = (v) => String(v ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" }[c]));

async function api(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: body !== undefined ? { "Content-Type": "application/json" } : {},
    body: body !== undefined ? JSON.stringify(body) : undefined,
    credentials: "same-origin",
  });
  let data = null;
  try { data = await res.json(); } catch { /* empty */ }
  if (res.status === 401 && !path.startsWith("/api/login") && !path.startsWith("/api/auth")) {
    go("/login");
    throw new Error("authentication required");
  }
  if (!res.ok) throw new Error((data && data.error) || res.statusText);
  return data;
}

function toast(msg, isErr = false) {
  let wrap = $(".toast-wrap");
  if (!wrap) { wrap = document.createElement("div"); wrap.className = "toast-wrap"; document.body.append(wrap); }
  const t = document.createElement("div");
  t.className = "toast" + (isErr ? " err" : "");
  t.textContent = msg;
  wrap.append(t);
  setTimeout(() => t.remove(), isErr ? 7000 : 3500);
}

async function act(fn, okMsg) {
  try { const r = await fn(); if (okMsg) toast(okMsg); return r; }
  catch (e) { toast(e.message, true); throw e; }
}

function fmtBytes(n, digits = 1) {
  if (!n) return "0 B";
  const u = ["B", "KiB", "MiB", "GiB", "TiB"];
  const i = Math.min(u.length - 1, Math.floor(Math.log(n) / Math.log(1024)));
  return (n / 1024 ** i).toFixed(i === 0 ? 0 : digits) + " " + u[i];
}
const fmtRate = (n) => fmtBytes(n) + "/s";
const fmtPct = (n) => (n ?? 0).toFixed(1) + "%";
const fmtTime = (ms) => new Date(ms).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", second: "2-digit" });

function ago(ts) {
  if (!ts) return "";
  const s = Math.round((Date.now() - new Date(ts).getTime()) / 1000);
  if (s < 60) return s + "s ago";
  if (s < 3600) return Math.floor(s / 60) + "m ago";
  if (s < 86400) return Math.floor(s / 3600) + "h ago";
  return Math.floor(s / 86400) + "d ago";
}
function duration(a, b) {
  if (!a || !b) return "";
  const s = Math.round((new Date(b) - new Date(a)) / 1000);
  return s < 60 ? s + "s" : Math.floor(s / 60) + "m " + (s % 60) + "s";
}
function fmtUptime(s) {
  const d = Math.floor(s / 86400), h = Math.floor((s % 86400) / 3600), m = Math.floor((s % 3600) / 60);
  return d ? `${d}d ${h}h` : h ? `${h}h ${m}m` : `${m}m`;
}

// ---------------- icons & status ----------------

const FIRE_LOGO = '<svg xmlns="http://www.w3.org/2000/svg" width="22" height="22" viewBox="0 0 24 24"><defs><linearGradient id="fire-grad" x1="0" y1="1" x2="0" y2="0"><stop offset="0" stop-color="#e8401c"/><stop offset=".55" stop-color="#f7811e"/><stop offset="1" stop-color="#ffc43d"/></linearGradient></defs><path fill="url(#fire-grad)" d="M12 23c-4.4 0-7.5-3-7.5-7.2 0-3.6 2.3-5.9 3.9-8.4.4 2 1.5 3.3 2.7 3.8C11 7.4 12.6 4.4 15 1.5c.4 3.8 4.5 7.2 4.5 13.1 0 5-3.1 8.4-7.5 8.4z"/><path fill="#ffe08a" d="M12 23c-2 0-3.4-1.5-3.4-3.5 0-2.1 1.7-3.3 2.6-5.1.9 1.3 1.6 1.8 2.5 2.1.7 1 1 1.9 1 2.9 0 2.1-.9 3.6-2.7 3.6z"/></svg>';

const ICONS = {
  check: '<svg class="ico" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8"><circle cx="8" cy="8" r="6.5"/><path d="M5 8.2l2 2 4-4.2"/></svg>',
  warn: '<svg class="ico" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8"><path d="M8 1.8l6.5 11.7h-13z" stroke-linejoin="round"/><path d="M8 6.3v3.4M8 11.6v.1"/></svg>',
  x: '<svg class="ico" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8"><circle cx="8" cy="8" r="6.5"/><path d="M5.7 5.7l4.6 4.6M10.3 5.7l-4.6 4.6"/></svg>',
  stop: '<svg class="ico" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8"><circle cx="8" cy="8" r="6.5"/><rect x="5.8" y="5.8" width="4.4" height="4.4" rx=".6" fill="currentColor" stroke="none"/></svg>',
  spin: '<svg class="ico spin" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8"><path d="M8 1.5a6.5 6.5 0 1 1-6.5 6.5" stroke-linecap="round"/></svg>',
  moon: '<svg class="ico" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8"><path d="M13.2 10.1A5.8 5.8 0 0 1 5.9 2.8a5.8 5.8 0 1 0 7.3 7.3z" stroke-linejoin="round"/></svg>',
  dash: '<svg class="ico" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.8"><circle cx="8" cy="8" r="6.5"/><path d="M5.5 8h5"/></svg>',
};

function statusHTML(kind, icon, label) {
  return `<span class="status s-${kind}">${ICONS[icon]}${esc(label)}</span>`;
}

function appStatus(a) {
  if (a.building) return statusHTML("active", "spin", "Deploying");
  switch (a.status.state) {
    case "running": return statusHTML("good", "check", "Running");
    case "unhealthy": return statusHTML("warning", "warn", "Unhealthy");
    case "crashed": return statusHTML("critical", "x", "Crashed");
    case "sleeping": return statusHTML("neutral", "moon", "Sleeping");
    case "waking": return statusHTML("active", "spin", "Waking");
    default: return statusHTML("neutral", "stop", a.active_deployment ? "Stopped" : "Not deployed");
  }
}

function depStatus(d) {
  switch (d.status) {
    case "queued": return statusHTML("active", "spin", "Queued");
    case "building": return statusHTML("active", "spin", "Building");
    case "starting": return statusHTML("active", "spin", "Starting");
    case "running": return statusHTML("good", "check", "Live");
    case "failed": return statusHTML("critical", "x", "Failed");
    case "cancelled": return statusHTML("neutral", "dash", "Cancelled");
    case "replaced": return statusHTML("neutral", "dash", "Replaced");
  }
  return esc(d.status);
}
const depActive = (d) => ["queued", "building", "starting"].includes(d.status);
const kindBadge = (k) => `<span class="badge">${k === "microvm" ? "microVM" : "unikernel"}</span>`;

// ---------------- charts ----------------
// Single-axis line/area charts with crosshair tooltip and a table view.

function niceMax(v) {
  if (!(v > 0)) return 1;
  const p = 10 ** Math.floor(Math.log10(v));
  for (const m of [1, 2, 2.5, 5, 10]) if (m * p >= v) return m * p;
  return 10 * p;
}

function chartCard({ id, title, now = "", legend = null }) {
  const leg = legend ? `<div class="legend">${legend.map((l) => `<span><i style="background:${l.color}"></i>${esc(l.name)}</span>`).join("")}</div>` : "";
  return `<div class="card chart-card" id="${id}">
    <div class="head"><div><div class="muted small">${esc(title)}</div><div class="now">${now}</div></div>
    <div style="display:flex;gap:12px;align-items:center">${leg}<a href="#" class="view-toggle" data-toggle>Table</a></div></div>
    <div class="chart"></div></div>`;
}

function drawChart(card, { times, series, fmt, max }) {
  const box = $(".chart", card);
  if (!box) return;
  const tableMode = card.dataset.table === "1";
  const tog = $("[data-toggle]", card);
  if (tog && !tog.dataset.bound) {
    tog.dataset.bound = "1";
    tog.onclick = (e) => { e.preventDefault(); card.dataset.table = card.dataset.table === "1" ? "0" : "1"; tog.textContent = card.dataset.table === "1" ? "Chart" : "Table"; drawChart(card, card._last); };
  }
  card._last = { times, series, fmt, max };
  if (!times.length) { box.style.height = ""; box.innerHTML = '<div class="empty">Collecting samples…</div>'; return; }

  if (tableMode) {
    const rows = times.map((t, i) => [t, i]).slice(-12).reverse();
    box.style.height = "auto";
    box.innerHTML = `<table><tr><th>Time</th>${series.map((s) => `<th class="num">${esc(s.name)}</th>`).join("")}</tr>
      ${rows.map(([t, i]) => `<tr><td>${fmtTime(t)}</td>${series.map((s) => `<td class="num">${fmt(s.values[i])}</td>`).join("")}</tr>`).join("")}</table>`;
    return;
  }
  box.style.height = "";

  const W = box.clientWidth || 400, H = box.clientHeight || 150;
  const L = 52, R = 8, T = 8, B = 20;
  const pw = W - L - R, ph = H - T - B;
  const peak = Math.max(...series.flatMap((s) => s.values), 0);
  const yMax = max ?? niceMax(peak * 1.1);
  const t0 = times[0], t1 = times[times.length - 1] === t0 ? t0 + 1 : times[times.length - 1];
  const x = (t) => L + ((t - t0) / (t1 - t0)) * pw;
  const y = (v) => T + ph - (Math.min(v, yMax) / yMax) * ph;

  let svg = `<svg viewBox="0 0 ${W} ${H}" role="img" aria-label="${esc(card.querySelector(".muted")?.textContent || "chart")}">`;
  for (const f of [0, 0.5, 1]) {
    const yy = T + ph - f * ph;
    svg += `<line x1="${L}" x2="${W - R}" y1="${yy}" y2="${yy}" stroke="${f === 0 ? "var(--axis)" : "var(--grid)"}" stroke-width="1"/>`;
    svg += `<text class="tick" x="${L - 8}" y="${yy + 3.5}" text-anchor="end">${fmt(yMax * f)}</text>`;
  }
  svg += `<text class="tick" x="${L}" y="${H - 4}">${fmtTime(t0)}</text><text class="tick" x="${W - R}" y="${H - 4}" text-anchor="end">${fmtTime(t1)}</text>`;
  for (const s of series) {
    const pts = s.values.map((v, i) => `${x(times[i]).toFixed(1)},${y(v).toFixed(1)}`);
    if (series.length === 1) {
      svg += `<path d="M${pts[0]} L${pts.join(" L")} L${x(times[times.length - 1]).toFixed(1)},${T + ph} L${L},${T + ph} Z" fill="${s.color}" fill-opacity=".14"/>`;
    }
    svg += `<polyline points="${pts.join(" ")}" fill="none" stroke="${s.color}" stroke-width="2" stroke-linejoin="round" stroke-linecap="round"/>`;
  }
  svg += `<g class="hover" style="display:none"><line class="xh" y1="${T}" y2="${T + ph}" stroke="var(--text-secondary)" stroke-width="1" stroke-dasharray="3 3"/>${series.map((s) => `<circle r="4" fill="${s.color}" stroke="var(--surface-1)" stroke-width="2"/>`).join("")}</g>`;
  svg += `<rect x="${L}" y="0" width="${pw}" height="${H}" fill="transparent" class="hit"/></svg><div class="tip" style="display:none"></div>`;
  box.innerHTML = svg;

  const g = $(".hover", box), tip = $(".tip", box), hit = $(".hit", box);
  const show = (clientX) => {
    const r = box.getBoundingClientRect();
    const px = ((clientX - r.left) / r.width) * W;
    const tt = t0 + ((px - L) / pw) * (t1 - t0);
    let i = 0, best = Infinity;
    times.forEach((t, j) => { const d = Math.abs(t - tt); if (d < best) { best = d; i = j; } });
    const cx = x(times[i]);
    g.style.display = "";
    $(".xh", g).setAttribute("x1", cx); $(".xh", g).setAttribute("x2", cx);
    $$("circle", g).forEach((c, k) => { c.setAttribute("cx", cx); c.setAttribute("cy", y(series[k].values[i])); });
    tip.style.display = "";
    tip.innerHTML = `<div class="t">${fmtTime(times[i])}</div>` + series.map((s) => `<div class="r"><span class="swatch" style="background:${s.color}"></span>${esc(s.name)} <b>${fmt(s.values[i])}</b></div>`).join("");
    const left = (cx / W) * r.width;
    tip.style.left = Math.min(r.width - tip.offsetWidth, Math.max(0, left + 12 > r.width - tip.offsetWidth ? left - tip.offsetWidth - 12 : left + 12)) + "px";
    tip.style.top = "0px";
  };
  hit.addEventListener("pointermove", (e) => show(e.clientX));
  hit.addEventListener("pointerleave", () => { g.style.display = "none"; tip.style.display = "none"; });
}

// ---------------- router ----------------

let polls = [];
function poll(fn, ms) { const id = setInterval(fn, ms); polls.push(id); return id; }
function clearPolls() { polls.forEach(clearInterval); polls = []; }

const routes = [
  [/^\/login$/, pageLogin, false],
  [/^\/setup$/, pageSetup, false],
  [/^\/$/, pageDashboard, true],
  [/^\/apps$/, pageApps, true],
  [/^\/apps\/new$/, pageNewApp, true],
  [/^\/apps\/([\w]+)(?:\/(\w+))?$/, pageApp, true],
  [/^\/deployments$/, pageDeployments, true],
  [/^\/sources$/, pageSources, true],
  [/^\/storage$/, pageStorage, true],
  [/^\/notifications$/, pageNotifications, true],
  [/^\/settings$/, pageSettings, true],
];

function go(path, replace = false) {
  if (replace) history.replaceState(null, "", path); else history.pushState(null, "", path);
  render();
}

document.addEventListener("click", (e) => {
  const a = e.target.closest("a[href]");
  if (!a || a.target || e.metaKey || e.ctrlKey || e.shiftKey || a.hasAttribute("data-toggle")) return;
  const href = a.getAttribute("href");
  if (!href.startsWith("/") || href.startsWith("/api/") || href.startsWith("/webhooks/")) return;
  e.preventDefault();
  go(href);
});
window.addEventListener("popstate", render);

// Copy / Show buttons (no inline handlers: the Content-Security-Policy forbids them).
// data-copy is an element id (#x) or a selector within the button's card.
document.addEventListener("click", (e) => {
  const c = e.target.closest("[data-copy]");
  if (c) {
    const sel = c.dataset.copy;
    const src = sel.startsWith("#") ? document.getElementById(sel.slice(1)) : c.closest(".card")?.querySelector(sel);
    if (src) copyText(src.value).then(() => toast("Copied"), (err) => toast(err.message, true));
    return;
  }
  const r = e.target.closest("[data-reveal]");
  if (r) {
    const i = document.getElementById(r.dataset.reveal);
    if (i) i.type = i.type === "password" ? "text" : "password";
  }
});

let authChecked = false;
async function render() {
  clearPolls();
  const path = location.pathname;
  const match = routes.find(([re]) => re.test(path));
  if (!match) { go("/", true); return; }
  const [re, page, needsAuth] = match;
  if (needsAuth && !authChecked) {
    const st = await api("GET", "/api/auth/state");
    if (st.setup_needed) return go("/setup", true);
    if (!st.authed) return go("/login", true);
    authChecked = true;
  }
  if (needsAuth) shell(path); else root().innerHTML = "";
  const target = needsAuth ? $("main") : root();
  try {
    await page(target, ...(path.match(re).slice(1)));
  } catch (e) {
    if (e.message !== "authentication required") target.innerHTML = `<div class="card">Error: ${esc(e.message)}</div>`;
  }
}

const NAV = [
  ["/", "Dashboard", '<path d="M2 9h5V2H2zM9 14h5V7H9zM2 14h5v-3H2zM9 5h5V2H9z"/>'],
  ["/apps", "Applications", '<rect x="2" y="2" width="12" height="5" rx="1"/><rect x="2" y="9" width="12" height="5" rx="1"/><path d="M4.5 4.5h.1M4.5 11.5h.1"/>'],
  ["/deployments", "Deployments", '<path d="M8 2v8M5 7l3 3 3-3M3 13h10"/>'],
  ["/sources", "Git sources", '<circle cx="4" cy="4" r="1.6"/><circle cx="4" cy="12" r="1.6"/><circle cx="12" cy="6" r="1.6"/><path d="M4 5.6v4.8M12 7.6c0 2.4-3 2.4-6.6 3.4"/>'],
  ["/storage", "Storage", '<ellipse cx="8" cy="3.8" rx="5.5" ry="2"/><path d="M2.5 3.8v8.4c0 1.1 2.5 2 5.5 2s5.5-.9 5.5-2V3.8M2.5 8c0 1.1 2.5 2 5.5 2s5.5-.9 5.5-2"/>'],
  ["/notifications", "Notifications", '<path d="M4 6.5a4 4 0 0 1 8 0c0 3.5 1.5 4.5 1.5 4.5h-11S4 10 4 6.5M6.6 13.5a1.5 1.5 0 0 0 2.8 0"/>'],
  ["/settings", "Settings", '<circle cx="8" cy="8" r="2.2"/><path d="M8 1.5v2M8 12.5v2M1.5 8h2M12.5 8h2M3.4 3.4l1.4 1.4M11.2 11.2l1.4 1.4M3.4 12.6l1.4-1.4M11.2 4.8l1.4-1.4"/>'],
];

function shell(path) {
  if (!$(".shell")) {
    root().innerHTML = `<div class="shell"><nav class="nav">
      <div class="nav-top"><div class="brand">${FIRE_LOGO}FireStarter</div>
        <button type="button" class="menu-btn" id="menu-btn" aria-label="Menu" aria-expanded="false"><svg width="20" height="20" viewBox="0 0 20 20" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round"><path d="M3 5h14M3 10h14M3 15h14"/></svg></button></div>
      <div class="nav-links">${NAV.map(([href, label, icon]) => `<a href="${href}" data-nav="${href}"><svg width="16" height="16" viewBox="0 0 16 16" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round">${icon}</svg>${label}</a>`).join("")}
      <div class="spacer"></div><a href="#" id="logout">Sign out</a></div></nav><main></main></div>`;
    $("#menu-btn").onclick = () => { const open = $(".nav").classList.toggle("open"); $("#menu-btn").setAttribute("aria-expanded", open); };
    $("#logout").onclick = async (e) => { e.preventDefault(); await api("POST", "/api/logout"); authChecked = false; go("/login"); };
  }
  $$("[data-nav]").forEach((a) => {
    const h = a.dataset.nav;
    a.classList.toggle("active", h === "/" ? path === "/" : path.startsWith(h));
  });
  $(".nav").classList.remove("open");
  $("#menu-btn").setAttribute("aria-expanded", "false");
  $("main").innerHTML = "";
}

// Wide tables scroll sideways inside their card instead of widening the page on phones.
new MutationObserver(() => {
  for (const t of document.querySelectorAll("#app table")) {
    if (!t.parentElement.classList.contains("table-wrap")) {
      const w = document.createElement("div");
      w.className = "table-wrap";
      t.replaceWith(w);
      w.append(t);
    }
  }
}).observe(document.getElementById("app"), { childList: true, subtree: true });

// ---------------- auth pages ----------------

async function pageLogin(el) {
  el.innerHTML = `<div class="center-box"><form class="card auth" id="f">
    <div class="brand" style="padding:0 0 16px">${FIRE_LOGO}FireStarter</div>
    <div class="field"><label>Password</label><input type="password" name="password" autofocus required></div>
    <button class="primary" style="width:100%;justify-content:center">Sign in</button></form></div>`;
  $("#f").onsubmit = async (e) => {
    e.preventDefault();
    await act(() => api("POST", "/api/login", { password: e.target.password.value }));
    authChecked = false;
    go("/");
  };
}

async function pageSetup(el) {
  el.innerHTML = `<div class="center-box"><form class="card auth" id="f">
    <h2 class="brand" style="padding:0 0 4px">${FIRE_LOGO}Welcome to FireStarter</h2><p class="muted small">Set the admin password for this host.</p>
    ${location.protocol === "http:" && !["localhost", "127.0.0.1", "[::1]"].includes(location.hostname) ? `<div class="callout warn small">This connection is not encrypted: the password travels in clear text. Prefer an SSH tunnel (<span class="mono">ssh -L 8080:127.0.0.1:8080 host</span>) or a dashboard domain with HTTPS.</div>` : ""}
    <div class="field"><label>Setup code</label><input type="text" name="code" required autocomplete="off" class="mono" value="${esc(new URLSearchParams(location.search).get("code") || "")}">
      <div class="hint">Printed by the installer. On the host: <span class="mono">sudo firestarter setup-code</span> or <span class="mono">journalctl -u firestarter</span>.</div></div>
    <div class="field"><label>Admin password</label><input type="password" name="password" minlength="8" required autofocus></div>
    <div class="field"><label>Public URL</label><input type="url" name="url" value="${esc(location.origin)}">
      <div class="hint">Used for webhook URLs; must be reachable by GitHub / Forgejo.</div></div>
    <button class="primary" style="width:100%;justify-content:center">Create admin</button></form></div>`;
  $("#f").onsubmit = async (e) => {
    e.preventDefault();
    await act(() => api("POST", "/api/setup", { code: e.target.code.value, password: e.target.password.value, public_url: e.target.url.value }));
    authChecked = false;
    go("/");
  };
}

// ---------------- dashboard ----------------

async function pageDashboard(el) {
  el.innerHTML = `<div class="page-head"><h1>Dashboard</h1><div class="grow"></div><a class="btn primary" href="/apps/new">New application</a></div>
    <div id="info" class="muted small" style="margin:-10px 0 16px"></div>
    <div class="tiles" id="tiles"></div>
    <div class="grid cols-3" style="margin-bottom:16px">
      ${chartCard({ id: "c-cpu", title: "Host CPU" })}
      ${chartCard({ id: "c-mem", title: "Host memory used" })}
      ${chartCard({ id: "c-net", title: "Host network", legend: [{ name: "RX", color: "var(--series-1)" }, { name: "TX", color: "var(--series-2)" }] })}
    </div>
    <div class="grid cols-2"><div class="card"><h2>Virtual machines</h2><div id="vms"></div></div>
    <div class="card"><h2>Recent deployments</h2><div id="deps"></div></div></div>`;

  const load = async () => {
    const o = await api("GET", "/api/overview");
    const i = o.info, h = o.host, last = h[h.length - 1] || {};
    $("#info", el).innerHTML = `${esc(i.hostname)} · ${esc(i.cpu_model)} · ${i.cpus} CPUs · Linux ${esc(i.kernel)} · up ${fmtUptime(i.uptime)} · ` +
      (i.kvm ? statusHTML("good", "check", "KVM available") : statusHTML("critical", "x", "/dev/kvm missing"));
    const running = o.apps.filter((a) => a.status.pid > 0).length;
    const asleep = o.apps.filter((a) => a.status.state === "sleeping").length;
    const tile = (label, value, sub, frac) => `<div class="tile"><div class="label">${label}</div><div class="value">${value}</div><div class="sub">${sub}</div>${frac !== undefined ? `<div class="meter"><div style="width:${Math.min(100, frac * 100).toFixed(1)}%"></div></div>` : ""}</div>`;
    $("#tiles", el).innerHTML =
      tile("CPU", fmtPct(last.cpu), `load ${(last.load1 ?? 0).toFixed(2)}`, (last.cpu || 0) / 100) +
      tile("Memory", fmtBytes(last.mem_used), `of ${fmtBytes(last.mem_total)}`, last.mem_total ? last.mem_used / last.mem_total : 0) +
      tile("Disk (data dir)", fmtBytes(last.disk_used), `of ${fmtBytes(last.disk_total)}`, last.disk_total ? last.disk_used / last.disk_total : 0) +
      tile("VMs running", `${running} / ${o.apps.length}`, `${fmtBytes(last.vm_mem_alloc)} guest memory assigned${asleep ? ` · ${asleep} asleep` : ""}`, last.mem_total ? (last.vm_mem_alloc || 0) / last.mem_total : 0) +
      tile("Network", fmtRate((last.net_rx || 0) + (last.net_tx || 0)), `↓ ${fmtRate(last.net_rx)} ↑ ${fmtRate(last.net_tx)}`);
    const times = h.map((s) => s.t);
    drawChart($("#c-cpu", el), { times, series: [{ name: "CPU", color: "var(--series-1)", values: h.map((s) => s.cpu) }], fmt: (v) => fmtPct(v).replace(".0%", "%"), max: 100 });
    drawChart($("#c-mem", el), { times, series: [{ name: "Used", color: "var(--series-1)", values: h.map((s) => s.mem_used) }], fmt: (v) => fmtBytes(v, 1), max: last.mem_total || undefined });
    drawChart($("#c-net", el), { times, series: [{ name: "RX", color: "var(--series-1)", values: h.map((s) => s.net_rx) }, { name: "TX", color: "var(--series-2)", values: h.map((s) => s.net_tx) }], fmt: fmtRate });
    $("#c-cpu .now", el).textContent = fmtPct(last.cpu);
    $("#c-mem .now", el).textContent = fmtBytes(last.mem_used);
    $("#c-net .now", el).textContent = `${fmtRate(last.net_rx)} in · ${fmtRate(last.net_tx)} out`;

    learnGroups(o.apps);
    $("#vms", el).innerHTML = o.apps.length ? `<table><tr><th>Application</th><th>Status</th><th>Address</th><th class="num">CPU</th><th class="num">Memory</th></tr>
      ${o.apps.map((a) => `<tr class="click" data-go="/apps/${a.id}"><td>${esc(a.name)} ${kindBadge(a.kind)} ${groupTag(a.group)}</td><td>${appStatus(a)}</td><td class="mono">${esc(a.net.ip)}</td>
      <td class="num">${a.metrics ? fmtPct(a.metrics.cpu) : "—"}</td><td class="num">${a.metrics ? fmtBytes(a.metrics.rss) + ` <span class="muted">/ ${a.runtime.memory_mb} MiB</span>` : "—"}</td></tr>`).join("")}</table>`
      : `<div class="empty-state">No applications yet. <a href="/apps/new">Create one</a>.</div>`;
    $("#deps", el).innerHTML = depTable(o.deployments, o.names);
    bindRowLinks(el);
  };
  await load();
  poll(load, 5000);
}

function bindRowLinks(el) {
  $$("[data-go]", el).forEach((tr) => (tr.onclick = (e) => { if (!e.target.closest("a")) go(tr.dataset.go); }));
}

function depTable(deps, names) {
  if (!deps.length) return `<div class="empty-state">No deployments yet.</div>`;
  return `<table><tr>${names ? "<th>Application</th>" : ""}<th>Status</th><th>Commit</th><th>Trigger</th><th>When</th><th class="num">Took</th></tr>
    ${deps.map((d) => `<tr class="click" data-go="/apps/${d.app_id}/deployments?d=${d.id}">
      ${names ? `<td>${esc(names[d.app_id] || d.app_id)}</td>` : ""}<td>${depStatus(d)}</td>
      <td><span class="mono">${esc((d.commit || "").slice(0, 7) || "—")}</span> <span class="muted small">${esc((d.message || "").slice(0, 60))}</span></td>
      <td class="muted small">${esc(d.trigger)}</td><td class="muted small">${ago(d.created_at)}</td><td class="num muted small">${duration(d.created_at, d.finished_at)}</td></tr>`).join("")}</table>`;
}

// ---------------- applications ----------------

// Groups: a free-form label per app. Each group's colour is picked from a hash of its name, so it
// stays put when other groups come or go; two groups that hash alike are moved apart (in name order),
// and only beyond eight groups do colours repeat. The name is always shown next to the dot.
const GROUP_COLORS = ["#338ced", "#e76624", "#2fb09c", "#c55fd4", "#d9a514", "#5fa83a", "#e0577f", "#8a8ff0"];
let groupColorMap = new Map();
function groupHash(name) {
  let h = 2166136261;
  for (const ch of name) h = Math.imul(h ^ ch.codePointAt(0), 16777619) >>> 0;
  return h % GROUP_COLORS.length;
}
function learnGroups(apps) {
  const m = new Map(), used = new Set();
  for (const g of groupsOf(apps)) {
    let i = groupHash(g);
    if (used.size < GROUP_COLORS.length) while (used.has(i)) i = (i + 1) % GROUP_COLORS.length;
    used.add(i);
    m.set(g, GROUP_COLORS[i]);
  }
  groupColorMap = m;
  return apps;
}
const groupColor = (name) => groupColorMap.get(name) || GROUP_COLORS[groupHash(name)];
const groupDot = (name) => `<span class="gdot" style="background:${groupColor(name)}"></span>`;
const groupTag = (name) => name ? `<a class="gtag" href="/apps?group=${encodeURIComponent(name)}">${groupDot(name)}${esc(name)}</a>` : "";
const groupsOf = (apps) => [...new Set(apps.map((a) => a.group).filter(Boolean))].sort((x, y) => x.localeCompare(y));

const collapsedGroups = () => new Set(JSON.parse(localStorage.getItem("fs-collapsed-groups") || "[]"));
function toggleGroup(name) {
  const s = collapsedGroups();
  s.has(name) ? s.delete(name) : s.add(name);
  localStorage.setItem("fs-collapsed-groups", JSON.stringify([...s]));
}

async function pageApps(el) {
  const params = new URLSearchParams(location.search);
  let query = params.get("q") || "";
  let only = params.get("group") || "";
  el.innerHTML = `<div class="page-head"><h1>Applications</h1><div class="grow"></div><a class="btn primary" id="new-app" href="/apps/new">New application</a></div>
    <div class="apps-tools"><input type="text" id="q" placeholder="Filter by name, group, repository, domain or address" value="${esc(query)}"><select id="g"></select></div>
    <div id="list"></div>`;
  let apps = [];
  const matches = (a) => {
    if (only && (only === "\u0000" ? a.group : a.group !== only)) return false;
    if (!query) return true;
    const hay = [a.name, a.group, a.repo_url, a.image, a.net.private_network, a.branch, a.net.ip, ...(a.net.domains || []), ...(a.net.ports || []).map((p) => String(p.host_port))].join(" ").toLowerCase();
    return query.toLowerCase().split(/\s+/).every((w) => hay.includes(w));
  };
  const table = (list) => `<table><tr><th>Name</th><th>Status</th><th>Repository</th><th>Address</th><th>Domains / ports</th><th class="num">Resources</th></tr>
      ${list.map((a) => `<tr class="click" data-go="/apps/${a.id}"><td class="app-name"><b>${esc(a.name)}</b> ${kindBadge(a.kind)}</td><td>${appStatus(a)}</td>
        <td class="small">${a.image ? `<span class="mono">${esc(a.image)}</span> <span class="muted">image</span>` : `<span class="mono">${esc(a.repo_url.replace(/^https?:\/\//, ""))}</span> <span class="muted">@ ${esc(a.branch)}</span>`}</td>
        <td class="mono">${esc(a.net.ip)}</td>
        <td class="small">${[...(a.net.domains || []), ...(a.net.ports || []).map((p) => `:${p.host_port}→${p.guest_port}/${p.proto}`)].map(esc).join("<br>") || '<span class="muted">—</span>'}</td>
        <td class="num small">${a.runtime.vcpus} vCPU · ${a.runtime.memory_mb} MiB</td></tr>`).join("")}</table>`;
  const draw = () => {
    const groups = groupsOf(apps);
    const sel = $("#g", el);
    sel.innerHTML = `<option value="">All groups</option>${groups.map((g) => `<option value="${esc(g)}">${esc(g)}</option>`).join("")}${apps.some((a) => !a.group) && groups.length ? `<option value="\u0000">Ungrouped</option>` : ""}`;
    sel.value = only;
    if (sel.value !== only) { only = ""; sel.value = ""; }
    sel.style.display = groups.length ? "" : "none";
    $("#new-app", el).href = only && only !== "\u0000" ? `/apps/new?group=${encodeURIComponent(only)}` : "/apps/new";
    const list = $("#list", el);
    if (!apps.length) {
      list.innerHTML = `<div class="card empty-state">No applications yet.<br><br><a class="btn primary" href="/apps/new">Create your first application</a></div>`;
      return;
    }
    const shown = apps.filter(matches);
    if (!shown.length) { list.innerHTML = `<div class="card empty-state">No applications match.</div>`; return; }
    if (!groups.length) { list.innerHTML = `<div class="card">${table(shown)}</div>`; bindRowLinks(el); return; }
    const collapsed = collapsedGroups();
    const sections = [...groups.map((g) => [g, shown.filter((a) => a.group === g)]), ["", shown.filter((a) => !a.group)]].filter(([, l]) => l.length);
    list.innerHTML = sections.map(([g, l]) => {
      const running = l.filter((a) => a.status?.state === "running").length;
      const asleep = l.filter((a) => a.status?.state === "sleeping").length;
      const broken = l.filter((a) => ["crashed", "unhealthy"].includes(a.status?.state)).length;
      const isOpen = !collapsed.has(g) || !!query;
      return `<section class="card group-card${isOpen ? "" : " closed"}">
        <button type="button" class="group-head" data-group="${esc(g)}" aria-expanded="${isOpen}">
          <svg class="chev" width="12" height="12" viewBox="0 0 12 12" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M4 2.5 7.5 6 4 9.5"/></svg>
          ${g ? groupDot(g) : '<span class="gdot none"></span>'}<span class="gname">${g ? esc(g) : "Ungrouped"}</span>
          <span class="muted small">${l.length} app${l.length === 1 ? "" : "s"} · ${running} running${asleep ? ` · ${asleep} asleep` : ""}</span>${broken ? `<span class="small s-critical">${broken} need${broken === 1 ? "s" : ""} attention</span>` : ""}</button>
        ${isOpen ? table(l) : ""}</section>`;
    }).join("");
    $$(".group-head", el).forEach((b) => (b.onclick = () => { toggleGroup(b.dataset.group); draw(); }));
    bindRowLinks(el);
  };
  const sync = () => {
    const p = new URLSearchParams();
    if (query) p.set("q", query);
    if (only) p.set("group", only);
    history.replaceState(null, "", "/apps" + (p.toString() ? "?" + p : ""));
  };
  $("#q", el).oninput = (e) => { query = e.target.value.trim(); sync(); draw(); };
  $("#g", el).onchange = (e) => { only = e.target.value; sync(); draw(); };
  const load = async () => { apps = learnGroups(await api("GET", "/api/apps")); draw(); };
  await load();
  poll(load, 5000);
}

// key=value textarea helpers
const mapToLines = (m) => Object.entries(m || {}).map(([k, v]) => `${k}=${v}`).join("\n");
function linesToMap(s) {
  const out = {};
  for (const line of s.split("\n")) {
    const t = line.trim();
    if (!t || t.startsWith("#")) continue;
    const i = t.indexOf("=");
    if (i > 0) out[t.slice(0, i).trim()] = t.slice(i + 1);
  }
  return out;
}
const lines = (s) => s.split("\n").map((x) => x.trim()).filter(Boolean);

function appForm(a, sources, apps = []) {
  const b = a.build || {}, r = a.runtime || {}, n = a.net || {};
  const groups = groupsOf(apps);
  const nets = [...new Set(apps.map((x) => x.net?.private_network).filter(Boolean))].sort();
  const opt = (v, cur, label) => `<option value="${esc(v)}" ${v === cur ? "selected" : ""}>${esc(label ?? v)}</option>`;
  return `
  <div class="card" style="margin-bottom:16px"><h2>Source</h2>
    <div class="field"><label>Type</label><div class="seg" id="kind">
      <button type="button" data-k="unikernel" class="${a.kind !== "microvm" ? "on" : ""}">Unikernel (kraft)</button>
      <button type="button" data-k="microvm" class="${a.kind === "microvm" ? "on" : ""}">Linux microVM</button></div>
      <div class="hint" id="kind-hint"></div></div>
    <div class="field only-vm"><label>Source</label><div class="seg" id="srck">
      <button type="button" data-s="git" class="${!a.image ? "on" : ""}">Git repository (Dockerfile)</button>
      <button type="button" data-s="image" class="${a.image ? "on" : ""}">Container image</button></div></div>
    <div class="row">
      <div class="field"><label>Name</label><input type="text" name="name" value="${esc(a.name)}" required></div>
      <div class="field"><label>Group <span class="muted">(optional)</span></label><input type="text" name="group" list="group-list" maxlength="48" value="${esc(a.group || "")}" placeholder="e.g. production, client-x, tools">
        <datalist id="group-list">${groups.map((g) => `<option value="${esc(g)}">`).join("")}</datalist></div>
    </div>
    <div class="field only-image"><label>Image</label><input type="text" name="image" value="${esc(a.image || "")}" placeholder="nginx:1.27 · ghcr.io/owner/app:tag · registry.example.com/app@sha256:…">
      <div class="hint">Pulled with <span class="mono">docker pull</span> on every deploy, so deploying again picks up a moved tag. For private registries run <span class="mono">docker login</span> on the host as root. The image needs <span class="mono">/bin/sh</span>.</div></div>
    <div class="row only-git">
      <div class="field"><label>Git source</label><select name="source_id">${opt("", a.source_id, "Public repository / deploy key")}${sources.map((s) => opt(s.id, a.source_id, `${s.name} (${s.kind.replace("_", " ")})`)).join("")}</select></div>
    </div>
    <div class="row only-git">
      <div class="field" style="grid-column:span 2"><label>Repository URL</label><div class="copy"><input type="text" name="repo_url" value="${esc(a.repo_url)}" placeholder="https://github.com/owner/repo or git@host:owner/repo.git" required>
        <button type="button" id="browse" class="sm">Browse</button></div><select id="repo-pick" style="display:none;margin-top:6px"></select></div>
      <div class="field"><label>Branch</label><input type="text" name="branch" value="${esc(a.branch || "main")}"></div>
    </div>
    <div class="only-git">
    <label class="check"><input type="checkbox" name="auto_deploy" ${a.auto_deploy !== false ? "checked" : ""}> Deploy automatically on push (webhook)</label>
    <label class="check"><input type="checkbox" name="use_deploy_key" ${a.use_deploy_key ? "checked" : ""}> Clone over SSH with this app's deploy key</label></div>
  </div>

  <div class="card" style="margin-bottom:16px"><h2>Build</h2>
    <div class="row">
      <div class="field only-git"><label>Base directory</label><input type="text" name="context_dir" value="${esc(b.context_dir)}" placeholder="/"></div>
      <div class="field only-uk"><label>Kraftfile</label><input type="text" name="kraftfile" value="${esc(b.kraftfile)}" placeholder="Kraftfile"></div>
      <div class="field only-uk"><label>Target</label><input type="text" name="target" value="${esc(b.target)}" placeholder="auto (fc/x86_64)"></div>
      <div class="field only-uk"><label>Root filesystem format</label><select name="rootfs_type">${opt("", b.rootfs_type, "cpio (default)")}${opt("erofs", b.rootfs_type, "erofs")}</select></div>
      <div class="field only-vm only-git"><label>Dockerfile</label><input type="text" name="dockerfile" value="${esc(b.dockerfile)}" placeholder="Dockerfile"></div>
      <div class="field only-vm"><label>Rootfs size (MiB)</label><input type="number" name="rootfs_size_mb" value="${b.rootfs_size_mb || ""}" placeholder="auto"></div>
    </div>
    <div class="row only-git">
      <div class="field"><label>Build arguments <span class="muted">(KEY=value per line)</span></label><textarea name="build_args">${esc(mapToLines(b.build_args))}</textarea></div>
      <div class="field"><label>Extra build flags <span class="muted">(one per line)</span></label><textarea name="extra_flags">${esc((b.extra_flags || []).join("\n"))}</textarea></div>
    </div>
    <div class="row"><div class="field"><label>Kernel override <span class="muted">(host path)</span></label><input type="text" name="kernel_override" value="${esc(b.kernel_override)}" placeholder="use built / default kernel"></div></div>
    <label class="check only-git"><input type="checkbox" name="no_cache" ${b.no_cache ? "checked" : ""}> Always build from scratch (no cache)</label>
  </div>

  <div class="card" style="margin-bottom:16px"><h2>Runtime</h2>
    <div class="row">
      <div class="field"><label>vCPUs</label><input type="number" name="vcpus" min="1" max="32" value="${r.vcpus || 1}"></div>
      <div class="field"><label>Memory (MiB)</label><input type="number" name="memory_mb" min="16" value="${r.memory_mb || ""}" placeholder="64 unikernel / 256 microVM"></div>
      <div class="field"><label>Restart policy</label><select name="restart">${opt("on-failure", r.restart || "on-failure", "On failure")}${opt("always", r.restart, "Always")}${opt("never", r.restart, "Never")}</select></div>
      <div class="field"><label>Health check path</label><input type="text" name="health_path" value="${esc(r.health_path)}" placeholder="/healthz (uses the proxy port)"></div>
      <div class="field"><label>Stop timeout (seconds)</label><input type="number" name="stop_timeout_sec" min="0" max="900" value="${r.stop_timeout_sec || ""}" placeholder="30">
        <div class="hint">How long a stop waits for the app to save and exit (it gets SIGTERM) before the VM is killed.</div></div>
    </div>
    <div class="row">
      <div class="field"><label>Application arguments</label><input type="text" name="args" value="${esc(r.args)}" placeholder="from Kraftfile cmd / image CMD"></div>
      <div class="field"><label>Extra kernel arguments</label><input type="text" name="kernel_args" value="${esc(r.kernel_args)}"></div>
    </div>
    <div class="field env-field">
      <div class="env-head"><label>Environment variables <span class="muted">(stored encrypted)</span></label>
        <div class="btns"><button type="button" class="sm" id="env-copy" title="Copy all variables as a .env file">Copy .env</button>
        <div class="seg seg-sm" id="env-mode"><button type="button" data-m="normal">Normal</button><button type="button" data-m="dev">Developer</button></div></div></div>
      <div id="env-normal"><div id="env-rows">${Object.entries(r.secrets || {}).sort(([x], [y]) => x.localeCompare(y)).map(([k, v]) => envRow(k, v)).join("")}</div>
        <button type="button" class="sm" id="add-env">Add variable</button>
        <span class="muted small" style="margin-left:8px">or paste KEY=value lines into a name field</span></div>
      <div id="env-dev" hidden><textarea id="env-text" class="env-text" spellcheck="false" autocomplete="off" placeholder="DATABASE_URL=postgres://…&#10;MODE=production&#10;# paste a whole .env file"></textarea>
        <div class="hint">One <span class="mono">KEY=value</span> per line, as in a .env file: quotes, <span class="mono">export</span> and <span class="mono">#</span> comments are understood. Delete a line to remove the variable.</div></div>
      <div class="hint" id="secret-hint"></div></div>
    <label class="check"><input type="checkbox" name="zero_downtime" ${r.zero_downtime ? "checked" : ""}> Zero-downtime deploys</label>
    <div class="hint" style="margin:-4px 0 12px">The new deployment boots next to the running VM on a second address; once it accepts connections on the guest port (and passes the health check, if set), traffic moves over and the old VM stops after a few seconds. If it never becomes ready, the old one simply keeps running. Needs a guest port and an app without volumes. The app's address alternates between two IPs${n.alt_ip ? ` (${esc(n.ip)} and ${esc(n.alt_ip)})` : ""}, which domains and port forwards follow automatically.</div>
    <label class="check"><input type="checkbox" name="to_zero" ${r.scale?.to_zero ? "checked" : ""}> Scale to zero when idle</label>
    <div class="row" id="scale-opts">
      <div class="field"><label>When idle</label><select name="scale_mode">${opt("suspend", r.scale?.mode || "suspend", "Suspend to a snapshot (resume keeps memory)")}${opt("stop", r.scale?.mode, "Shut down (cold boot on wake)")}</select></div>
      <div class="field"><label>Sleep after (minutes without traffic)</label><input type="number" name="idle_min" min="1" max="10080" value="${r.scale?.idle_min || ""}" placeholder="10"></div>
      <div class="field"><label>Wake timeout (seconds)</label><input type="number" name="wake_timeout_sec" min="1" max="600" value="${r.scale?.wake_timeout_sec || ""}" placeholder="30">
        <div class="hint">How long the first request waits for the guest port to accept.</div></div>
    </div>
    <div class="hint" style="margin:-4px 0 12px">After this long without a request or connection through a domain or a TCP port forward, the VM sleeps; the next one wakes it. <b>Suspend</b> pauses the VM and writes its memory to disk (the pages the guest has touched; see the balloon option under Advanced to leave out memory it freed); waking resumes it where it stopped, usually in milliseconds. The guest clock lags by the time asleep until it resyncs. If the snapshot cannot be used (configuration or Firecracker changed, load failed), the app cold-boots instead. <b>Shut down</b> frees the disk too, and the app starts fresh. TCP forwards of such apps go through FireStarter (the guest sees the bridge gateway as client address); UDP forwards and VM-to-VM traffic do not wake it.</div>
    <details><summary>Advanced</summary>
      <div class="field"><label>Full kernel command line override</label><input type="text" name="boot_args" value="${esc(r.boot_args)}" placeholder="placeholders: {ip} {gw} {bits} {mask} {dns} {args} {name}">
      <div class="hint">Replaces the generated command line entirely.</div></div>
      <label class="check"><input type="checkbox" name="smt" ${r.smt ? "checked" : ""}> Enable SMT (hyperthreading) in guest</label>
      <label class="check"><input type="checkbox" name="track_dirty" ${r.track_dirty ? "checked" : ""}> Track dirty pages (for snapshots)</label>
      <div class="only-vm"><label class="check"><input type="checkbox" name="balloon" ${r.balloon ? "checked" : ""}> Return freed memory to the host (balloon with free page reporting)</label>
      <div class="hint">The guest kernel hands memory it frees back to the host, so the VM holds what it uses rather than its peak, and suspend snapshots of an app that freed memory need less disk. Page cache is not free memory and still counts. Needs a guest kernel with <code>CONFIG_VIRTIO_BALLOON</code> and <code>CONFIG_PAGE_REPORTING</code>; without them it does nothing. Changing it makes the next wake a cold boot.</div></div>
    </details>
  </div>

  <div class="card" style="margin-bottom:16px"><h2>Networking</h2>
    <div class="row">
      <div class="field"><label>Guest IP</label><input type="text" name="ip" value="${esc(n.ip)}" placeholder="allocated automatically"></div>
      <div class="field"><label>Rate limit (Mbit/s)</label><input type="number" name="rate_mbps" min="0" value="${n.rate_mbps || ""}" placeholder="unlimited"></div>
    </div>
    <div class="row">
      <div class="field"><label>Domains <span class="muted">(one per line, served by the reverse proxy)</span></label><textarea name="domains" style="min-height:60px">${esc((n.domains || []).join("\n"))}</textarea></div>
      <div class="field"><label>Guest port for domains / health checks</label><input type="number" name="proxy_port" value="${n.proxy_port || ""}" placeholder="e.g. 8080"></div>
    </div>
    <div class="field"><label>Traefik middlewares <span class="muted">(one per line, e.g. auth@file; Traefik proxy mode only)</span></label><textarea name="middlewares" style="min-height:44px">${esc((n.middlewares || []).join("\n"))}</textarea>
      <div class="hint">Define them in Traefik's own configuration. Traefik drops the app's routes while a listed middleware doesn't exist.</div></div>
    <label>Port forwards <span class="muted">(host → guest)</span></label>
    <div id="ports">${(n.ports || []).map(portRow).join("")}</div>
    <button type="button" class="sm" id="add-port">Add port</button>
    <div class="sep"></div>
    <div class="field" style="max-width:420px"><label>Private network <span class="muted">(optional)</span></label>
      <input type="text" name="private_network" list="net-list" maxlength="32" value="${esc(n.private_network || "")}" placeholder="e.g. shop">
      <datalist id="net-list">${nets.map((x) => `<option value="${esc(x)}">`).join("")}</datalist>
      <div class="hint">VMs in the same private network reach each other; other VMs can't reach them, and they can't reach VMs outside it. The internet, the reverse proxy and port forwards work as before. Takes effect immediately.</div></div>
    <label class="check"><input type="checkbox" name="no_egress" ${n.no_egress ? "checked" : ""}> Block outbound traffic from this VM (no internet access)</label>
  </div>`;
}

// ---------------- environment variables ----------------
// The configuration tab loads the values from /api/apps/{id}/env (app
// views only carry the names) and saves them all back with ?env=exact.

function envRow(name = "", value = "") {
  return `<div class="env-row"><input type="text" data-s="name" placeholder="NAME" value="${esc(name)}" class="mono" autocomplete="off" spellcheck="false">
    <input type="text" data-s="value" value="${esc(value)}" placeholder="value" class="mono" autocomplete="off" spellcheck="false">
    <button type="button" class="sm icon-btn" data-del title="Remove" aria-label="Remove">✕</button></div>`;
}

// copyText copies to the clipboard. navigator.clipboard only exists on HTTPS
// and localhost, and the dashboard often runs on http://<host>:8080.
async function copyText(text) {
  if (navigator.clipboard && window.isSecureContext) {
    try { return await navigator.clipboard.writeText(text); } catch {} // e.g. permission denied: try the old way
  }
  const ta = document.createElement("textarea");
  ta.value = text;
  ta.setAttribute("readonly", "");
  ta.style.cssText = "position:fixed;top:0;left:0;opacity:0";
  document.body.append(ta);
  ta.select();
  const ok = document.execCommand("copy");
  ta.remove();
  if (!ok) throw new Error("The browser refused to copy; select the text and copy it by hand");
}

// parseEnv reads .env text into [[name, value]]; it throws on lines it can't read.
function parseEnv(text) {
  const out = [], bad = [];
  text.split(/\r?\n/).forEach((raw, i) => {
    let line = raw.trim();
    if (!line || line.startsWith("#")) return;
    line = line.replace(/^export\s+/, "");
    const eq = line.indexOf("=");
    const name = eq > 0 ? line.slice(0, eq).trim() : "";
    if (!/^[A-Za-z_][A-Za-z0-9_]*$/.test(name)) { bad.push(i + 1); return; }
    let v = line.slice(eq + 1).trim();
    // A quoted value may be followed by a comment: KEY="a b" # note
    const dq = v.match(/^"((?:[^"\\]|\\.)*)"\s*(?:#.*)?$/), sq = v.match(/^'([^']*)'\s*(?:#.*)?$/);
    if (dq) v = dq[1].replace(/\\(["\\nrt$`])/g, (_, c) => ({ n: "\n", r: "\r", t: "\t" })[c] ?? c);
    else if (sq) v = sq[1];
    else v = v.replace(/\s+#.*$/, ""); // inline comment after an unquoted value
    out.push([name, v]);
  });
  if (bad.length) throw new Error(`Environment: can't read line${bad.length > 1 ? "s" : ""} ${bad.slice(0, 5).join(", ")} (expected NAME=value)`);
  return out;
}

function envLine(name, value) {
  if (value === "" || /^[\w@%+=:,./~-]*$/.test(value)) return `${name}=${value}`;
  return `${name}="${value.replace(/(["\\$`])/g, "\\$1").replace(/\n/g, "\\n")}"`;
}

// bindEnvEditor wires the normal / developer editor and returns a function
// giving the variables to save ({name: value}).
function bindEnvEditor(el) {
  const rowsEl = $("#env-rows", el), text = $("#env-text", el);
  const rows = () => $$(".env-row", rowsEl).map((row) => [$("[data-s=name]", row).value.trim(), $("[data-s=value]", row).value]).filter(([k]) => k);
  // Merge pairs into the rows: same names are replaced, new ones appended.
  const setRows = (pairs, replace) => {
    if (replace) rowsEl.innerHTML = "";
    $$(".env-row", rowsEl).forEach((row) => { if (!$("[data-s=name]", row).value.trim() && !$("[data-s=value]", row).value) row.remove(); });
    for (const [k, v] of pairs) {
      const existing = $$(".env-row", rowsEl).find((row) => $("[data-s=name]", row).value.trim() === k);
      if (existing) $("[data-s=value]", existing).value = v; else rowsEl.insertAdjacentHTML("beforeend", envRow(k, v));
    }
  };
  const toText = (pairs = rows()) => pairs.map(([k, v]) => envLine(k, v)).join("\n") + (pairs.length ? "\n" : "");

  let mode = localStorage.getItem("fs.envMode") === "dev" ? "dev" : "normal";
  const show = () => {
    $$("#env-mode button", el).forEach((b) => b.classList.toggle("on", b.dataset.m === mode));
    $("#env-normal", el).hidden = mode !== "normal";
    $("#env-dev", el).hidden = mode !== "dev";
  };
  $$("#env-mode button", el).forEach((b) => (b.onclick = () => {
    if (b.dataset.m === mode) return;
    if (b.dataset.m === "dev") text.value = toText();
    else {
      try { setRows(parseEnv(text.value), true); } catch (e) { toast(e.message, true); return; }
    }
    mode = b.dataset.m;
    localStorage.setItem("fs.envMode", mode);
    show();
  }));
  if (mode === "dev") text.value = toText();
  show();

  const current = () => (mode === "dev" ? parseEnv(text.value) : rows());
  $("#env-copy", el).onclick = async () => {
    try {
      const pairs = current();
      if (!pairs.length) return toast("No variables to copy", true);
      await copyText(toText(pairs));
      toast(`Copied ${pairs.length} variable${pairs.length > 1 ? "s" : ""}`);
    } catch (e) { toast(e.message, true); }
  };

  $("#add-env", el).onclick = () => { rowsEl.insertAdjacentHTML("beforeend", envRow()); $$(".env-row [data-s=name]", rowsEl).pop().focus(); };
  rowsEl.addEventListener("click", (e) => { if (e.target.closest("[data-del]")) e.target.closest(".env-row").remove(); });
  // Pasting KEY=value lines into a row fills as many rows as there are lines.
  rowsEl.addEventListener("paste", (e) => {
    const t = e.clipboardData?.getData("text") || "";
    const isName = e.target.matches("[data-s=name]");
    if (!t.includes("\n") && !(isName && t.includes("="))) return;
    let pairs;
    try { pairs = parseEnv(t); } catch (err) { if (!isName) return; e.preventDefault(); toast(err.message, true); return; }
    if (!pairs.length) return;
    e.preventDefault();
    const row = e.target.closest(".env-row");
    if (row && !$("[data-s=name]", row).value.trim() && !$("[data-s=value]", row).value) row.remove();
    setRows(pairs, false);
    toast(`${pairs.length} variable${pairs.length > 1 ? "s" : ""} added`);
  });

  return () => Object.fromEntries(current());
}

function portRow(p = {}) {
  return `<div class="ports-row"><input type="number" placeholder="host port" data-p="host_port" value="${p.host_port || ""}">
    <input type="number" placeholder="guest port" data-p="guest_port" value="${p.guest_port || ""}">
    <select data-p="proto"><option ${p.proto !== "udp" ? "selected" : ""}>tcp</option><option ${p.proto === "udp" ? "selected" : ""}>udp</option></select>
    <button type="button" class="sm" data-del title="Remove">✕</button></div>`;
}

function bindAppForm(el, a, sources) {
  let kind = a.kind || "unikernel";
  let src = a.image ? "image" : "git";
  const applyKind = () => {
    const image = kind === "microvm" && src === "image";
    $$("#kind button", el).forEach((b) => b.classList.toggle("on", b.dataset.k === kind));
    $$("#srck button", el).forEach((b) => b.classList.toggle("on", b.dataset.s === src));
    $$(".only-uk", el).forEach((x) => (x.style.display = kind === "unikernel" ? "" : "none"));
    $$(".only-vm", el).forEach((x) => (x.style.display = kind === "microvm" && !(x.classList.contains("only-git") && image) ? "" : "none"));
    $$(".only-git:not(.only-vm)", el).forEach((x) => (x.style.display = image ? "none" : ""));
    $$(".only-image", el).forEach((x) => (x.style.display = image ? "" : "none"));
    $("[name=repo_url]", el).required = !image;
    $("[name=image]", el).required = image;
    $("#kind-hint", el).textContent = kind === "unikernel"
      ? "Built with `kraft build --plat fc`. The repository needs a Kraftfile with a Firecracker target (or a runtime)."
      : image ? "The image's filesystem becomes an ext4 rootfs, booted with the Linux kernel from Settings → Build; its ENTRYPOINT/CMD, ENV, WORKDIR and USER apply."
      : "Built with `docker build`, exported to an ext4 rootfs and booted with the Linux kernel from Settings → Build. The image needs /bin/sh.";
    $("#secret-hint", el).textContent = kind === "unikernel"
      ? "Unikernels receive their variables on the kernel command line: encrypted at rest and hidden here, but readable inside the guest. Changes apply on the next restart."
      : "MicroVMs receive their variables on a read-only drive, not the kernel command line (deployments built before this existed use the command line until redeployed). Changes apply on the next restart.";
  };
  $$("#kind button", el).forEach((b) => (b.onclick = () => { kind = b.dataset.k; applyKind(); }));
  $$("#srck button", el).forEach((b) => (b.onclick = () => { src = b.dataset.s; applyKind(); }));
  applyKind();

  const envVars = bindEnvEditor(el);

  const ports = $("#ports", el);
  $("#add-port", el).onclick = () => ports.insertAdjacentHTML("beforeend", portRow());
  ports.addEventListener("click", (e) => { if (e.target.closest("[data-del]")) e.target.closest(".ports-row").remove(); });

  $("#browse", el).onclick = async () => {
    const sid = $("[name=source_id]", el).value;
    if (!sid) return toast("Pick a GitHub App or Forgejo source to browse repositories", true);
    const repos = await act(() => api("GET", `/api/sources/${sid}/repos`));
    const pick = $("#repo-pick", el);
    pick.style.display = "";
    pick.innerHTML = `<option value="">— ${repos.length} repositories —</option>` + repos.map((r, i) => `<option value="${i}">${esc(r.full_name)}${r.private ? " (private)" : ""}</option>`).join("");
    pick.onchange = () => {
      const r = repos[pick.value];
      if (!r) return;
      $("[name=repo_url]", el).value = r.clone_url;
      if (r.default_branch) $("[name=branch]", el).value = r.default_branch;
      if (!$("[name=name]", el).value) $("[name=name]", el).value = r.full_name.split("/").pop();
    };
  };

  return () => {
    const v = (name) => $(`[name=${name}]`, el)?.value ?? "";
    const c = (name) => !!$(`[name=${name}]`, el)?.checked;
    const num = (name) => parseInt(v(name), 10) || 0;
    return {
      ...a,
      name: v("name"), group: v("group"), kind, image: kind === "microvm" && src === "image" ? v("image").trim() : "", source_id: v("source_id"), repo_url: v("repo_url"), branch: v("branch"),
      auto_deploy: c("auto_deploy"), use_deploy_key: c("use_deploy_key"),
      build: {
        context_dir: v("context_dir"), kraftfile: v("kraftfile"), target: v("target"), rootfs_type: v("rootfs_type"),
        dockerfile: v("dockerfile"), rootfs_size_mb: num("rootfs_size_mb"), build_args: linesToMap(v("build_args")),
        extra_flags: lines(v("extra_flags")), kernel_override: v("kernel_override"), no_cache: c("no_cache"),
      },
      runtime: {
        vcpus: num("vcpus"), memory_mb: num("memory_mb"), restart: v("restart"), health_path: v("health_path"), stop_timeout_sec: num("stop_timeout_sec"),
        env: null, args: v("args"), kernel_args: v("kernel_args"), boot_args: v("boot_args"),
        smt: c("smt"), track_dirty: c("track_dirty"), balloon: c("balloon"), zero_downtime: c("zero_downtime"),
        secrets: envVars(),
        scale: { to_zero: c("to_zero"), mode: v("scale_mode"), idle_min: num("idle_min"), wake_timeout_sec: num("wake_timeout_sec") },
      },
      net: {
        ...(a.net || {}),
        ip: v("ip"), private_network: v("private_network").trim(), rate_mbps: num("rate_mbps"), domains: lines(v("domains")), proxy_port: num("proxy_port"), no_egress: c("no_egress"), middlewares: lines(v("middlewares")),
        ports: $$(".ports-row", el).map((r) => ({
          host_port: parseInt($("[data-p=host_port]", r).value, 10) || 0,
          guest_port: parseInt($("[data-p=guest_port]", r).value, 10) || 0,
          proto: $("[data-p=proto]", r).value,
        })).filter((p) => p.host_port || p.guest_port),
      },
    };
  };
}

async function pageNewApp(el) {
  const [sources, apps] = await Promise.all([api("GET", "/api/sources"), api("GET", "/api/apps").then(learnGroups)]);
  const a = { kind: "unikernel", auto_deploy: true, branch: "main", group: new URLSearchParams(location.search).get("group") || "" };
  el.innerHTML = `<div class="page-head"><h1>New application</h1></div><form id="f">${appForm(a, sources, apps)}
    <div class="btns"><button class="primary">Create application</button><label class="check" style="margin:0 0 0 8px"><input type="checkbox" id="deploy-now" checked> Deploy right away</label></div></form>`;
  const collect = bindAppForm(el, a, sources);
  $("#f", el).onsubmit = async (e) => {
    e.preventDefault();
    const app = await act(() => api("POST", "/api/apps", collect()), "Application created");
    if ($("#deploy-now", el).checked) await act(() => api("POST", `/api/apps/${app.id}/deploy`, {}));
    go(`/apps/${app.id}/${$("#deploy-now", el).checked ? "deployments" : "webhooks"}`);
  };
}

async function pageApp(el, id, tab = "overview") {
  const [a, sources] = await Promise.all([api("GET", `/api/apps/${id}`), api("GET", "/api/sources"), api("GET", "/api/apps").then(learnGroups)]);
  const tabs = [["overview", "Overview"], ["deployments", "Deployments"], ["console", "Console"], ...(a.kind === "microvm" ? [["shell", "Shell"]] : []),
    ["storage", "Storage"], ["config", "Configuration"], ["notifications", "Notifications"], ["webhooks", a.image ? "Image" : "Git & webhooks"]];
  el.innerHTML = `<div class="page-head"><h1>${esc(a.name)}</h1> ${kindBadge(a.kind)} ${groupTag(a.group)} <span id="st">${appStatus(a)}</span><div class="grow"></div>
    <div class="btns" id="actions"></div></div>
    <div class="tabs">${tabs.map(([t, l]) => `<a href="/apps/${id}${t === "overview" ? "" : "/" + t}" class="${t === tab ? "on" : ""}">${l}</a>`).join("")}</div><div id="tab"></div>`;

  const renderActions = (a) => {
    const running = a.status.pid > 0;
    const scaled = a.runtime.scale?.to_zero;
    $("#actions", el).innerHTML = `<button class="primary" data-a="deploy">${a.active_deployment ? "Redeploy" : "Deploy"}</button>
      ${running && scaled ? `<button data-a="sleep" title="Shut the VM down now; the next request wakes it">Sleep now</button>` : ""}
      ${a.status.state === "sleeping" ? `<button data-a="wake">Wake</button>` : ""}
      ${running ? `<button data-a="restart">Restart</button><button data-a="stop">Stop</button>` : a.active_deployment && a.status.state !== "sleeping" ? `<button data-a="start">Start</button>` : a.status.state === "sleeping" ? `<button data-a="stop">Stop</button>` : ""}`;
    $$("#actions [data-a]", el).forEach((b) => (b.onclick = async () => {
      b.disabled = true;
      try {
        if (b.dataset.a === "deploy") { await act(() => api("POST", `/api/apps/${id}/deploy`, {}), "Deployment queued"); go(`/apps/${id}/deployments`); return; }
        const next = await act(() => api("POST", `/api/apps/${id}/${b.dataset.a}`), `${b.textContent} done`);
        refreshHead(next);
      } finally { b.disabled = false; }
    }));
  };
  const refreshHead = (a) => { $("#st", el).innerHTML = appStatus(a); renderActions(a); $("#tab", el).onAppUpdate?.(a); };
  renderActions(a);
  poll(async () => refreshHead(await api("GET", `/api/apps/${id}`)), 4000);

  const t = $("#tab", el);
  ({ overview: tabOverview, deployments: tabDeployments, console: tabConsole, shell: tabShell, storage: tabStorage, config: tabConfig, notifications: tabNotifications, webhooks: tabWebhooks }[tab] || tabOverview)(t, a, sources);
}

async function tabOverview(el, a) {
  const d = a.deployment;
  el.innerHTML = `<div class="grid cols-2" style="margin-bottom:16px">
    <div class="card"><h2>Details</h2><dl class="kv">
      <dt>Status</dt><dd id="ov-st"></dd>
      <dt>Guest address</dt><dd class="mono">${esc(a.net.ip)} <span class="muted">(${esc(a.net.mac)})</span>${a.net.alt_ip ? `<br><span class="muted small">next zero-downtime deploy boots on ${esc(a.net.alt_ip)}</span>` : ""}</dd>
      ${a.net.private_network ? `<dt>Private network</dt><dd>${esc(a.net.private_network)}</dd>` : ""}
      <dt>Resources</dt><dd>${a.runtime.vcpus} vCPU · ${a.runtime.memory_mb} MiB</dd>
      ${a.image ? `<dt>Image</dt><dd class="mono">${esc(a.image)}</dd>` : `<dt>Repository</dt><dd class="mono">${esc(a.repo_url)} @ ${esc(a.branch)}</dd>`}
      ${Object.keys(a.runtime.secrets || {}).length ? `<dt>Secrets</dt><dd>${Object.keys(a.runtime.secrets).sort().map((k) => `<span class="badge mono">${esc(k)}</span>`).join(" ")}</dd>` : ""}
      <dt>Live deployment</dt><dd>${d ? `<span class="mono">${esc((d.commit || "").slice(0, 7))}</span> ${esc(d.message || "")} <span class="muted">· ${ago(d.created_at)}</span>` : '<span class="muted">none</span>'}</dd>
      <dt>Domains</dt><dd>${(a.net.domains || []).map((x) => `<a href="http://${esc(x)}" target="_blank" rel="noopener">${esc(x)}</a>`).join("<br>") || '<span class="muted">—</span>'}</dd>
      <dt>Port forwards</dt><dd class="mono">${(a.net.ports || []).map((p) => `${p.host_port} → ${esc(a.net.ip)}:${p.guest_port}/${p.proto}`).join("<br>") || '<span class="muted">—</span>'}</dd>
      <dt>Process</dt><dd id="ov-pid"></dd>
      ${a.runtime.scale?.to_zero || a.sleeping ? `<dt>Scale to zero</dt><dd id="ov-scale"></dd>` : ""}
    </dl></div>
    <div class="card"><h2>Kernel command line</h2><pre class="log" style="height:auto;min-height:80px" id="boot"></pre>
      <div class="muted small" style="margin-top:8px">Generated from the networking and runtime configuration; applied on next boot.</div></div>
  </div>
  <div class="grid cols-3">
    ${chartCard({ id: "v-cpu", title: "vCPU usage (% of one host core)" })}
    ${chartCard({ id: "v-mem", title: "Firecracker resident memory" })}
    ${chartCard({ id: "v-net", title: "Guest network", legend: [{ name: "RX", color: "var(--series-1)" }, { name: "TX", color: "var(--series-2)" }] })}
  </div>`;
  api("GET", `/api/apps/${a.id}/bootargs`).then((r) => ($("#boot", el).textContent = r.boot_args)).catch((e) => ($("#boot", el).textContent = e.message));

  let since = 0, samples = [];
  const load = async () => {
    const [app, fresh] = await Promise.all([api("GET", `/api/apps/${a.id}`), api("GET", `/api/apps/${a.id}/metrics?since=${since}`)]);
    samples = samples.concat(fresh).slice(-720);
    if (samples.length) since = samples[samples.length - 1].t;
    const st = app.status;
    $("#ov-st", el).innerHTML = appStatus(app) + (st.health ? ` <span class="muted small">health ${st.health.ok ? "ok" : esc(st.health.error)} · ${ago(st.health.checked)}</span>` : "");
    if ($("#ov-scale", el)) $("#ov-scale", el).innerHTML = scaleInfo(app);
    $("#ov-pid", el).innerHTML = st.pid ? `firecracker pid <span class="mono">${st.pid}</span>` : `<span class="muted">${esc(st.last_exit || "not running")}</span>`;
    const recent = samples.filter((s) => s.t > Date.now() - 15 * 60e3);
    const times = recent.map((s) => s.t);
    drawChart($("#v-cpu", el), { times, series: [{ name: "CPU", color: "var(--series-1)", values: recent.map((s) => s.cpu) }], fmt: fmtPct, max: Math.max(100, niceMax(Math.max(0, ...recent.map((s) => s.cpu)))) });
    drawChart($("#v-mem", el), { times, series: [{ name: "RSS", color: "var(--series-1)", values: recent.map((s) => s.rss) }], fmt: (v) => fmtBytes(v, 0) });
    drawChart($("#v-net", el), { times, series: [{ name: "RX", color: "var(--series-1)", values: recent.map((s) => s.net_rx) }, { name: "TX", color: "var(--series-2)", values: recent.map((s) => s.net_tx) }], fmt: fmtRate });
    const last = recent[recent.length - 1];
    $("#v-cpu .now", el).textContent = last ? fmtPct(last.cpu) : "—";
    $("#v-mem .now", el).textContent = last ? `${fmtBytes(last.rss)} of ${app.runtime.memory_mb} MiB assigned` : "—";
    $("#v-net .now", el).textContent = last ? `${fmtRate(last.net_rx)} in · ${fmtRate(last.net_tx)} out` : "—";
  };
  await load();
  poll(load, 5000);
}

function scaleInfo(a) {
  const s = a.status.scale, cfg = a.runtime.scale || {};
  if (!s) return '<span class="muted">off</span>';
  const parts = [];
  if (s.sleeping) parts.push(`${s.snapshot && !s.snapshot.consumed ? "suspended" : "shut down"}${s.slept_at ? " " + ago(s.slept_at) : ""}; the next request ${s.snapshot && !s.snapshot.consumed ? "resumes" : "boots"} it`);
  else if (s.waking) parts.push("waking up…");
  else if (s.connections) parts.push(`${s.connections} open connection${s.connections === 1 ? "" : "s"}`);
  else if (s.sleeps_at) {
    const left = Math.max(0, (new Date(s.sleeps_at) - Date.now()) / 1000);
    parts.push(`sleeps in ${left < 60 ? Math.round(left) + "s" : Math.ceil(left / 60) + " min"} without traffic`);
  }
  parts.push(`${s.mode === "stop" ? "shuts down" : "suspends"} after ${cfg.idle_min || 10} min idle`);
  let html = esc(parts.join(" · "));
  const dur = (ms) => (ms < 1000 ? ms + " ms" : (ms / 1000).toFixed(1) + " s");
  const facts = [];
  if (s.snapshot && !s.snapshot.consumed) facts.push(`snapshot ${fmtBytes(s.snapshot.bytes)} on disk, written in ${dur(s.snapshot.took_ms)}`);
  if (s.wake_ms) facts.push(`last wake: ${s.wake_kind === "resume" ? "resumed" : "cold boot"} in ${dur(s.wake_ms)}`);
  facts.push(`${s.wakes} wake${s.wakes === 1 ? "" : "s"}, ${s.sleeps} sleep${s.sleeps === 1 ? "" : "s"} since FireStarter started`);
  html += `<br><span class="muted small">${esc(facts.join(" · "))}</span>`;
  if (s.snapshot_note) html += `<br>${statusHTML("warning", "warn", "Snapshot")} <span class="small">${esc(s.snapshot_note)}</span>`;
  if (s.last_wake_error) html += `<br>${statusHTML("critical", "x", "Wake failed")} <span class="small">${esc(s.last_wake_error)}</span>`;
  for (const e of s.listen_errors || []) html += `<br>${statusHTML("warning", "warn", "Listener")} <span class="small">${esc(e)}</span>`;
  return html;
}

function logViewer(el, url, isLive) {
  const pre = $("pre", el);
  let offset = 0, stopped = false;
  const tick = async () => {
    if (stopped) return;
    const r = await api("GET", `${url}?offset=${offset}`);
    if (r.data) {
      const atBottom = pre.scrollHeight - pre.scrollTop - pre.clientHeight < 40;
      pre.textContent += r.data;
      if (pre.textContent.length > 2e6) pre.textContent = pre.textContent.slice(-1e6);
      if (atBottom || offset === 0) pre.scrollTop = pre.scrollHeight;
    }
    offset = r.offset;
    if (offset === 0 && !pre.textContent) pre.textContent = "";
  };
  tick();
  const id = poll(async () => { await tick(); if (isLive && !isLive()) { await tick(); clearInterval(id); } }, 1500);
  return () => { stopped = true; clearInterval(id); };
}

async function tabDeployments(el, a) {
  el.innerHTML = `<div class="grid split split-5-7"><div class="card"><div id="list"></div></div>
    <div class="card" id="logcard"><div class="muted">Select a deployment to see its build log.</div></div></div>`;
  let selected = new URLSearchParams(location.search).get("d");
  let stopLog = null, deps = [];
  const showLog = (d) => {
    selected = d.id;
    if (stopLog) stopLog();
    history.replaceState(null, "", `/apps/${a.id}/deployments?d=${d.id}`);
    const lc = $("#logcard", el);
    lc.innerHTML = `<div class="page-head" style="margin-bottom:10px"><div><h2 style="margin:0">Deployment <span class="mono">${esc(d.id)}</span></h2>
      <div class="muted small">${esc(d.trigger)} · ${new Date(d.created_at).toLocaleString()}</div></div><div class="grow"></div><div class="btns">
      ${depActive(d) ? `<button class="danger sm" id="cancel">Cancel</button>` : ""}
      ${!d.pruned && (["replaced", "running"].includes(d.status) || (d.status === "failed" && d.kernel)) ? `<button class="sm" id="rollback">Boot this deployment</button>` : ""}
      ${d.pruned ? `<span class="muted small">artifacts pruned by retention</span>` : ""}</div></div>
      ${d.error ? `<div class="callout">${statusHTML("critical", "x", "Error")} ${esc(d.error)}</div>` : ""}<pre class="log"></pre>`;
    $("#cancel", lc) && ($("#cancel", lc).onclick = () => act(() => api("POST", `/api/deployments/${d.id}/cancel`), "Cancelling…"));
    $("#rollback", lc) && ($("#rollback", lc).onclick = () => act(() => api("POST", `/api/deployments/${d.id}/redeploy`), "Booted deployment " + d.id));
    stopLog = logViewer(lc, `/api/deployments/${d.id}/log`, () => { const cur = deps.find((x) => x.id === d.id); return cur && depActive(cur); });
    renderList();
  };
  const renderList = () => {
    $("#list", el).innerHTML = deps.length ? `<table><tr><th>Status</th><th>Commit</th><th>When</th></tr>${deps.map((d) => `<tr class="click" data-id="${d.id}" style="${d.id === selected ? "background:var(--surface-3)" : ""}">
      <td>${depStatus(d)}</td><td><span class="mono">${esc((d.commit || "").slice(0, 7) || "—")}</span> <span class="muted small">${esc((d.message || "").slice(0, 48))}</span></td>
      <td class="muted small">${ago(d.created_at)}<br>${esc(d.trigger)}</td></tr>`).join("")}</table>` : `<div class="empty-state">No deployments yet.</div>`;
    $$("[data-id]", el).forEach((tr) => (tr.onclick = () => showLog(deps.find((x) => x.id === tr.dataset.id))));
  };
  const load = async () => {
    const prev = deps.find((x) => x.id === selected);
    deps = await api("GET", `/api/apps/${a.id}/deployments`);
    const cur = deps.find((x) => x.id === selected);
    renderList();
    if (!prev && deps.length && !$("#logcard pre", el)) showLog(cur || deps[0]);
    else if (prev && cur && prev.status !== cur.status && !depActive(cur)) showLog(cur);
  };
  await load();
  poll(load, 3000);
}

async function tabConsole(el, a) {
  el.innerHTML = `<div class="card"><div class="page-head" style="margin-bottom:10px"><h2 style="margin:0">Serial console</h2><div class="grow"></div>
    <span class="muted small">Guest output from ttyS0, live</span></div><pre class="log" style="height:620px"></pre></div>`;
  logViewer(el, `/api/apps/${a.id}/console`);
}

async function tabConfig(el, a, sources) {
  const [apps, env] = await Promise.all([api("GET", "/api/apps").then(learnGroups), api("GET", `/api/apps/${a.id}/env`)]);
  a = { ...a, runtime: { ...a.runtime, secrets: env.env } };
  el.innerHTML = `<form id="f">${appForm(a, sources, apps)}
    <div class="btns"><button class="primary">Save</button><button type="button" id="save-restart">Save & restart</button></div>
    <div class="muted small" style="margin-top:8px">Build settings apply to the next deployment; runtime and networking changes apply on the next boot. Firewall and proxy changes apply immediately.</div>
    <div class="card" style="margin-top:28px;border-color:rgba(220,60,61,.4)"><h2>Danger zone</h2>
    <p class="muted small">Deleting stops the VM and removes all deployments, artifacts, logs <b>and persistent volumes</b> of this application.</p>
    <button type="button" class="danger solid" id="del">Delete application</button></div></form>`;
  const collect = bindAppForm(el, a, sources);
  const save = () => act(() => api("PUT", `/api/apps/${a.id}?env=exact`, collect()), "Saved");
  $("#f", el).onsubmit = async (e) => { e.preventDefault(); await save(); };
  $("#save-restart", el).onclick = async () => { await save(); await act(() => api("POST", `/api/apps/${a.id}/restart`), "Restarted"); };
  $("#del", el).onclick = async () => {
    if (prompt(`Type "${a.name}" to delete this application`) !== a.name) return;
    await act(() => api("DELETE", `/api/apps/${a.id}`), "Deleted");
    go("/apps");
  };
}

function copyField(value, secret = false) {
  const id = "c" + Math.random().toString(36).slice(2, 8);
  return `<div class="copy"><input type="${secret ? "password" : "text"}" readonly value="${esc(value)}" id="${id}">
    ${secret ? `<button type="button" class="sm" data-reveal="${id}">Show</button>` : ""}
    <button type="button" class="sm" data-copy="#${id}">Copy</button></div>`;
}

// ---------------- shell ----------------

let xtermLoading;
function loadXterm() {
  if (window.Terminal && window.FitAddon) return Promise.resolve();
  xtermLoading ??= new Promise((resolve, reject) => {
    const css = document.createElement("link");
    css.rel = "stylesheet";
    css.href = "/vendor/xterm/xterm.css";
    document.head.append(css);
    const load = (src) => new Promise((ok, fail) => { const s = document.createElement("script"); s.src = src; s.onload = ok; s.onerror = fail; document.head.append(s); });
    load("/vendor/xterm/xterm.js").then(() => load("/vendor/xterm/addon-fit.js")).then(resolve, reject);
  });
  return xtermLoading;
}

async function tabShell(el, a) {
  // Re-render when the VM starts, wakes or stops, without leaving the tab.
  const running = a.status.pid > 0;
  const woke = el.shellWoke;
  el.shellWoke = false;
  el.onAppUpdate = async (next) => {
    if ((next.status.pid > 0) === running && next.active_deployment === a.active_deployment) return;
    el.onAppUpdate = null;
    try {
      el.shellWoke = !running; // just started: the guest agent may need a moment
      await tabShell(el, await api("GET", `/api/apps/${a.id}`));
    } catch (e) { toast(e.message, true); }
  };
  const d = a.deployment;
  const why = a.status.pid <= 0 ? "The VM is not running. Start or wake it to open a shell."
    : d && !d.agent ? "This deployment was built without the guest agent, so it has no shell. Deploy again (with firestarter-agent installed next to firestarter, as install.sh does)."
    : "";
  el.innerHTML = `<div class="card shell-card"><div class="page-head" style="margin-bottom:10px"><h2 style="margin:0">Shell</h2>
      <span class="muted small" id="sh-state"></span><div class="grow"></div>
      <button class="sm" id="sh-reconnect" hidden>Reconnect</button></div>
    ${why ? `<div class="empty-state">${esc(why)}</div>` : `<div class="term" id="term"></div>`}
    <div class="muted small" style="margin-top:8px">A root shell inside the VM with the app's environment, through the guest agent over vsock. From a terminal: <span class="mono">firestarter shell ${esc(a.name)}</span></div></div>`;
  if (why) return;
  await loadXterm();
  const term = new Terminal({ cursorBlink: true, fontFamily: getComputedStyle(document.documentElement).getPropertyValue("--mono"), fontSize: 13,
    theme: { background: "#050505", foreground: "#d6d6d6", cursor: "#efefef", selectionBackground: "#338ced66" }, scrollback: 5000 });
  const fit = new FitAddon.FitAddon();
  term.loadAddon(fit);
  term.open($("#term", el));
  fit.fit();
  const state = (t) => ($("#sh-state", el).textContent = t);
  const enc = new TextEncoder();
  let ws;
  // Right after a start or wake the agent may not be listening yet: retry
  // for a while instead of showing the error.
  let retries = woke ? 15 : 0, waiting = false;
  const connect = () => {
    $("#sh-reconnect", el).hidden = true;
    state(retries && waiting ? "waiting for the VM…" : "connecting…");
    ws = new WebSocket(`${location.protocol === "https:" ? "wss" : "ws"}://${location.host}/api/apps/${a.id}/shell`);
    ws.binaryType = "arraybuffer";
    ws.onopen = () => { ws.send(JSON.stringify({ type: "start", rows: term.rows, cols: term.cols, tty: true })); state("connected"); term.focus(); };
    ws.onmessage = (e) => {
      if (typeof e.data !== "string") { term.write(new Uint8Array(e.data)); return; }
      const m = JSON.parse(e.data);
      if (m.type === "exit") { term.write(`\r\n\x1b[90m[session ended${m.code ? `, exit code ${m.code}` : ""}${m.message ? `: ${m.message}` : ""}]\x1b[0m\r\n`); }
      if (m.type === "error") {
        if (retries > 0) { retries--; waiting = true; ws.onclose = null; ws.close(); setTimeout(() => { if (document.body.contains(termEl)) connect(); }, 1000); return; }
        term.write(`\r\n\x1b[31m${m.message}\x1b[0m\r\n`);
      }
      retries = 0;
    };
    ws.onclose = () => { state("disconnected"); $("#sh-reconnect", el).hidden = false; };
  };
  term.onData((data) => { if (ws?.readyState === 1) ws.send(enc.encode(data)); });
  term.onResize(({ rows, cols }) => { if (ws?.readyState === 1) ws.send(JSON.stringify({ type: "resize", rows, cols })); });
  const termEl = $("#term", el);
  const ro = new ResizeObserver(() => { try { fit.fit(); } catch {} });
  ro.observe(termEl);
  $("#sh-reconnect", el).onclick = () => { term.reset(); connect(); };
  // Leaving the tab (or re-rendering it) closes the session.
  const obs = new MutationObserver(() => { if (!document.body.contains(termEl)) { retries = 0; if (ws) { ws.onclose = null; ws.close(); } ro.disconnect(); term.dispose(); obs.disconnect(); } });
  obs.observe(document.getElementById("app"), { childList: true, subtree: true });
  connect();
}

async function tabWebhooks(el, a, sources) {
  if (a.image) {
    el.innerHTML = `<div class="card" style="max-width:760px"><h2>Container image</h2>
      <p class="mono">${esc(a.image)}</p>
      <p class="muted small">Image apps don't use git webhooks. Every deploy pulls the image again, so to roll out a new version, push it to the registry and deploy, from the dashboard, from CI with the API, or with the CLI:</p>
      <pre class="log" style="height:auto">firestarter deploy ${esc(a.name)}</pre>
      <p class="muted small">The API equivalent: <span class="mono">curl -X POST -H "Authorization: Bearer $TOKEN" ${esc(location.origin)}/api/apps/${esc(a.id)}/deploy</span> (token under Settings → General).</p></div>`;
    return;
  }
  const src = sources.find((s) => s.id === a.source_id);
  el.innerHTML = `
  ${src && src.kind === "github_app" ? `<div class="callout">This app uses the GitHub App <b>${esc(src.name)}</b>: pushes arrive through the app's webhook automatically, and clones use short-lived installation tokens. Nothing to configure on the repository.</div>` : ""}
  <div class="grid cols-2">
  <div class="card"><h2>Repository webhook</h2>
    <p class="muted small">Add this webhook to the repository to deploy on every push to <b>${esc(a.branch)}</b>${a.auto_deploy ? "" : " (auto deploy is currently <b>off</b>)"}.</p>
    <div class="field"><label>Payload URL</label>${copyField(a.webhook_url)}</div>
    <div class="field"><label>Secret</label>${copyField(a.webhook_secret, true)}</div>
    <button class="sm" id="regen-secret">Regenerate secret</button>
    <h3>GitHub</h3><ol class="small muted" style="padding-left:18px;line-height:1.7">
      <li>Repository → Settings → Webhooks → <b>Add webhook</b></li>
      <li>Payload URL and secret from above; content type <b>application/json</b></li>
      <li>Events: <b>Just the push event</b></li></ol>
    <h3>Forgejo / Gitea</h3><ol class="small muted" style="padding-left:18px;line-height:1.7">
      <li>Repository → Settings → Webhooks → <b>Add webhook → Forgejo</b></li>
      <li>Target URL and secret from above; HTTP method <b>POST</b>, content type <b>application/json</b></li>
      <li>Trigger on: <b>Push events</b>, branch filter <span class="mono">${esc(a.branch)}</span></li></ol>
  </div>
  <div class="card"><h2>Deploy key</h2>
    <p class="muted small">For private repositories without a GitHub App or token: add this public key as a <b>read-only deploy key</b> on the repository and enable "Clone over SSH with this app's deploy key" in Configuration${a.use_deploy_key ? " (enabled)" : ""}.</p>
    <div class="field"><label>Public key</label><textarea readonly style="min-height:70px">${esc(a.deploy_key_pub)}</textarea></div>
    <div class="btns"><button class="sm" data-copy="textarea">Copy</button><button class="sm" id="regen-key">Regenerate key</button></div>
    <h3>Where to add it</h3><ul class="small muted" style="padding-left:18px;line-height:1.7">
      <li>GitHub: Repository → Settings → Deploy keys → Add deploy key</li>
      <li>Forgejo: Repository → Settings → Deploy keys → Add key</li></ul>
    <p class="muted small">Clone URL used: <span class="mono">${esc(a.use_deploy_key ? a.repo_url.replace(/^https?:\/\/([^/]+)\//, "git@$1:") : a.repo_url)}</span></p>
  </div></div>`;
  $("#regen-secret", el).onclick = async () => { if (confirm("Existing webhooks will stop working until updated. Continue?")) { await act(() => api("POST", `/api/apps/${a.id}/webhook-secret`), "Secret regenerated"); render(); } };
  $("#regen-key", el).onclick = async () => { if (confirm("The old key will stop working. Continue?")) { await act(() => api("POST", `/api/apps/${a.id}/deploy-key`), "Key regenerated"); render(); } };
}

// ---------------- deployments ----------------

async function pageDeployments(el) {
  el.innerHTML = `<div class="page-head"><h1>Deployments</h1></div><div class="card" id="list"></div>`;
  const load = async () => { const r = await api("GET", "/api/deployments"); $("#list", el).innerHTML = depTable(r.deployments, r.names); bindRowLinks(el); };
  await load();
  poll(load, 4000);
}

// ---------------- sources ----------------

async function pageSources(el) {
  const q = new URLSearchParams(location.search);
  const sources = await api("GET", "/api/sources");
  const kindLabel = { github_app: "GitHub App", forgejo: "Forgejo / Gitea", github: "GitHub (deploy keys)" };
  el.innerHTML = `<div class="page-head"><h1>Git sources</h1></div>
    ${q.get("install") ? `<div class="callout">${statusHTML("good", "check", "GitHub App created.")} Now <a href="${esc(q.get("install"))}" target="_blank" rel="noopener"><b>install it on your repositories</b></a>, then pick them when creating an application.</div>` : ""}
    <div class="grid cols-2" style="margin-bottom:24px">${sources.map((s) => `<div class="card">
      <div class="page-head" style="margin-bottom:8px"><h2 style="margin:0">${esc(s.name)}</h2><span class="badge">${kindLabel[s.kind]}</span><div class="grow"></div>
      <button class="sm" data-test="${s.id}">Test</button><button class="sm danger" data-del="${s.id}">Delete</button></div>
      <dl class="kv small"><dt>URL</dt><dd>${esc(s.base_url)}</dd>
      ${s.kind === "github_app" ? `<dt>App</dt><dd>${s.app_id ? `${esc(s.app_slug || "")} (id ${esc(s.app_id)}) · key ${s.has_private_key ? "stored" : "missing"}` : statusHTML("warning", "warn", "setup not completed")}</dd>` : ""}
      ${s.kind === "forgejo" ? `<dt>Token</dt><dd>${s.has_token ? "stored" : '<span class="muted">none (public repos / deploy keys)</span>'}</dd>` : ""}
      ${s.kind !== "github" ? `<dt>Source webhook</dt><dd>${copyField(s.webhook_url)}</dd><dt>Secret</dt><dd>${copyField(s.webhook_secret, true)}</dd>` : ""}</dl>
      ${s.kind === "forgejo" ? `<p class="muted small">Optional: add the source webhook to a Forgejo organisation or user to cover every repository at once.</p>` : ""}
      </div>`).join("") || `<div class="card empty-state" style="grid-column:span 2">No git sources yet. Public repositories work without one.</div>`}</div>

    <h3>Add a source</h3>
    <div class="grid cols-2">
      <form class="card" id="gh-auto"><h2>GitHub App <span class="badge">recommended</span></h2>
        <p class="muted small">Creates a private GitHub App for this server in one click (contents: read, push events). Requires the public URL in Settings to be reachable from GitHub.</p>
        <div class="row"><div class="field"><label>App name</label><input type="text" name="name" placeholder="firestarter-myhost" required></div>
        <div class="field"><label>Organisation <span class="muted">(optional)</span></label><input type="text" name="org" placeholder="personal account"></div></div>
        <div class="field"><label>GitHub URL</label><input type="text" name="base_url" value="https://github.com"><div class="hint">Change for GitHub Enterprise Server.</div></div>
        <button class="primary">Create on GitHub</button></form>

      <form class="card" id="forgejo"><h2>Forgejo / Gitea</h2>
        <div class="row"><div class="field"><label>Name</label><input type="text" name="name" placeholder="codeberg" required></div>
        <div class="field"><label>Instance URL</label><input type="text" name="base_url" placeholder="https://codeberg.org" required></div></div>
        <div class="field"><label>Access token <span class="muted">(optional, read:repository)</span></label><input type="password" name="token" autocomplete="off">
        <div class="hint">Used to clone private repositories over HTTPS and to browse repositories. Without it, use deploy keys.</div></div>
        <button class="primary">Add Forgejo source</button></form>

      <form class="card" id="gh-manual"><h2>GitHub App (existing)</h2>
        <div class="row"><div class="field"><label>Name</label><input type="text" name="name" required></div>
        <div class="field"><label>App ID</label><input type="text" name="app_id" required></div></div>
        <div class="field"><label>Private key (PEM)</label><textarea name="private_key" required placeholder="-----BEGIN RSA PRIVATE KEY-----"></textarea></div>
        <div class="row"><div class="field"><label>Webhook secret</label><input type="password" name="webhook_secret" placeholder="generated if empty"></div>
        <div class="field"><label>GitHub URL</label><input type="text" name="base_url" value="https://github.com"></div></div>
        <p class="muted small">Point the app's webhook to the source webhook URL shown after saving.</p>
        <button class="primary">Add GitHub App</button></form>

      <form class="card" id="gh-plain"><h2>GitHub (deploy keys)</h2>
        <p class="muted small">No credentials: clone public repositories or private ones with per-app deploy keys, and use per-app repository webhooks.</p>
        <div class="field"><label>Name</label><input type="text" name="name" value="github" required></div>
        <button class="primary">Add GitHub source</button></form>
    </div>`;

  $$("[data-test]", el).forEach((b) => (b.onclick = async () => { const r = await act(() => api("POST", `/api/sources/${b.dataset.test}/test`)); toast(r.message); }));
  $$("[data-del]", el).forEach((b) => (b.onclick = async () => { if (confirm("Delete this source?")) { await act(() => api("DELETE", `/api/sources/${b.dataset.del}`), "Deleted"); render(); } }));
  const formData = (f) => Object.fromEntries(new FormData(f).entries());

  $("#gh-auto", el).onsubmit = async (e) => {
    e.preventDefault();
    const r = await act(() => api("POST", "/api/github-app/manifest", formData(e.target)));
    const f = document.createElement("form");
    f.method = "post"; f.action = r.action;
    const inp = document.createElement("input");
    inp.type = "hidden"; inp.name = "manifest"; inp.value = r.manifest;
    f.append(inp); document.body.append(f); f.submit();
  };
  $("#forgejo", el).onsubmit = async (e) => { e.preventDefault(); await act(() => api("POST", "/api/sources", { ...formData(e.target), kind: "forgejo" }), "Source added"); render(); };
  $("#gh-manual", el).onsubmit = async (e) => { e.preventDefault(); await act(() => api("POST", "/api/sources", { ...formData(e.target), kind: "github_app" }), "Source added"); render(); };
  $("#gh-plain", el).onsubmit = async (e) => { e.preventDefault(); await act(() => api("POST", "/api/sources", { ...formData(e.target), kind: "github" }), "Source added"); render(); };
}

// ---------------- settings ----------------

// ---------------- notifications ----------------

const NOTIFY_EVENTS = [["deploy_succeeded", "Deployment succeeded"], ["deploy_failed", "Deployment failed"], ["crashed", "VM crashed or crash-looping"],
  ["unhealthy", "Health check failing (and recovered)"], ["disk_low", "Host disk space low"]];

function notifyEditor(n = {}, { hostEvents = true } = {}) {
  const tg = n.telegram || {}, wh = n.webhook || {}, ev = n.events || {};
  return `<div class="grid cols-2 notify-grid">
      <div><label class="check"><input type="checkbox" name="tg_on" ${tg.enabled ? "checked" : ""}> <b>Telegram</b></label>
        <div class="field"><label>Bot token</label><input type="password" name="tg_token" value="${esc(tg.bot_token || "")}" placeholder="123456:ABC… from @BotFather" autocomplete="off"></div>
        <div class="field"><label>Chat id</label><input type="text" name="tg_chat" value="${esc(tg.chat_id || "")}" placeholder="e.g. 123456789, -100… for groups, @channel"></div>
        <div class="hint">Create a bot with @BotFather, send it a message (or add it to a group), then read the chat id from <span class="mono">https://api.telegram.org/bot&lt;token&gt;/getUpdates</span>.</div>
        <div class="btns" style="margin-top:8px"><button type="button" class="sm" data-test="telegram">Send test message</button> <span class="small" id="st-telegram"></span></div></div>
      <div><label class="check"><input type="checkbox" name="wh_on" ${wh.enabled ? "checked" : ""}> <b>Webhook</b></label>
        <div class="field"><label>URL</label><input type="url" name="wh_url" value="${esc(wh.url || "")}" placeholder="https://example.com/hooks/firestarter"></div>
        <div class="field"><label>Signing secret <span class="muted">(optional)</span></label><input type="password" name="wh_secret" value="${esc(wh.secret || "")}" autocomplete="off"></div>
        <div class="hint">A JSON <span class="mono">POST</span> per event (<span class="mono">event</span>, <span class="mono">title</span>, <span class="mono">message</span>, <span class="mono">app</span>, <span class="mono">deployment</span>, <span class="mono">time</span>). With a secret, <span class="mono">X-FireStarter-Signature: sha256=&lt;HMAC of the body&gt;</span>.</div>
        <div class="btns" style="margin-top:8px"><button type="button" class="sm" data-test="webhook">Send test</button> <span class="small" id="st-webhook"></span></div></div>
    </div>
    <div class="sep"></div>
    <label>Notify about</label>
    <div class="event-checks">${NOTIFY_EVENTS.filter(([k]) => hostEvents || k !== "disk_low").map(([k, l]) => `<label class="check"><input type="checkbox" name="ev_${k}" ${ev[k] !== false ? "checked" : ""}> ${l}</label>`).join("")}</div>`;
}

// bindNotifyEditor wires the test buttons and delivery status of a
// notifyEditor and returns a function reading its current values.
function bindNotifyEditor(el, testPath, loadStatus) {
  const v = (k) => $(`[name=${k}]`, el).value, c = (k) => $(`[name=${k}]`, el)?.checked ?? false;
  const value = () => ({
    telegram: { enabled: c("tg_on"), bot_token: v("tg_token").trim(), chat_id: v("tg_chat").trim() },
    webhook: { enabled: c("wh_on"), url: v("wh_url").trim(), secret: v("wh_secret") },
    events: Object.fromEntries(NOTIFY_EVENTS.map(([k]) => [k, c("ev_" + k)])),
  });
  const showStatus = async () => {
    const st = await loadStatus();
    for (const ch of ["telegram", "webhook"]) {
      const x = st[ch];
      $(`#st-${ch}`, el).innerHTML = !x ? "" : x.ok
        ? `${statusHTML("good", "check", "Delivered")} <span class="muted">${ago(x.at)} · ${esc(x.event)}</span>`
        : `${statusHTML("critical", "x", "Failed")} <span class="muted">${ago(x.at)} · ${esc(x.error)}</span>`;
    }
  };
  $$("[data-test]", el).forEach((btn) => (btn.onclick = async () => {
    btn.disabled = true;
    try { await act(() => api("POST", testPath, { channel: btn.dataset.test, notify: value() }), "Test sent"); }
    finally { btn.disabled = false; showStatus().catch(() => {}); }
  }));
  showStatus().catch(() => {});
  return value;
}

async function pageNotifications(el) {
  const [r, apps] = await Promise.all([api("GET", "/api/notify"), api("GET", "/api/apps")]);
  const own = apps.filter((a) => a.notify?.custom).sort((x, y) => x.name.localeCompare(y.name));
  el.innerHTML = `<div class="page-head"><h1>Notifications</h1></div>
  <form class="card" id="f" style="margin-bottom:16px"><h2>System configuration</h2>
    <p class="muted small" style="margin-top:0">Where the events of every application go, unless the application has its own configuration (its Notifications tab), and host events such as low disk space.</p>
    <div id="ne">${notifyEditor(r.notify)}</div>
    <div class="sep"></div><button class="primary">Save</button></form>
  <div class="card"><h2>Applications with their own configuration</h2>
    ${own.length ? `<p class="muted small" style="margin-top:0">These send their events only to their own channels, not to the ones above.</p>
      <div class="chips">${own.map((a) => `<a class="chip" href="/apps/${a.id}/notifications">${groupTag(a.group)}${esc(a.name)}</a>`).join("")}</div>`
    : `<p class="muted small" style="margin:0">None. To send one application's events somewhere else, for example to the team that owns it, open the application's <b>Notifications</b> tab and turn off "Use the system configuration".</p>`}</div>`;
  const value = bindNotifyEditor($("#ne", el), "/api/notify/test", async () => (await api("GET", "/api/notify")).status);
  $("#f", el).onsubmit = async (e) => {
    e.preventDefault();
    await act(() => api("PUT", "/api/notify", value()), "Notifications saved");
  };
}

async function tabNotifications(el, a) {
  const r = await api("GET", `/api/apps/${a.id}/notify`);
  const sys = [r.system.telegram && "Telegram", r.system.webhook && "the webhook"].filter(Boolean).join(" and ");
  el.innerHTML = `<form class="card" id="nf"><h2>Notifications</h2>
    <label class="check"><input type="checkbox" name="use_system" ${!r.notify.custom ? "checked" : ""}> Use the system configuration</label>
    <div class="hint" id="sys-hint" style="margin-bottom:0">${sys
      ? `${esc(a.name)} sends its events to ${sys}, as set on the <a href="/notifications">Notifications</a> page.`
      : `No channel is enabled on the <a href="/notifications">Notifications</a> page, so ${esc(a.name)} sends no notifications. Set one up there, or give this application its own configuration.`}</div>
    <div id="own"><div class="hint" style="margin-bottom:12px">${esc(a.name)} sends its events only to the channels below, not to the system configuration.</div>
      <div id="ne">${notifyEditor(r.notify, { hostEvents: false })}</div></div>
    <div class="sep"></div><button class="primary">Save</button></form>`;
  const value = bindNotifyEditor($("#ne", el), `/api/apps/${a.id}/notify/test`, async () => (await api("GET", `/api/apps/${a.id}/notify`)).status);
  const useSys = $("[name=use_system]", el);
  const sync = () => { $("#own", el).hidden = useSys.checked; $("#sys-hint", el).hidden = !useSys.checked; };
  useSys.onchange = sync;
  sync();
  $("#nf", el).onsubmit = async (e) => {
    e.preventDefault();
    await act(() => api("PUT", `/api/apps/${a.id}/notify`, { custom: !useSys.checked, ...value() }), "Notifications saved");
  };
}

async function pageSettings(el) {
  const s = await api("GET", "/api/settings");
  const n = s.network, b = s.build, p = s.proxy, t = p.traefik || {}, sec = s.security || {};
  const plain = location.protocol === "http:" && !["localhost", "127.0.0.1", "[::1]"].includes(location.hostname);
  const opt = (val, cur, label) => `<option value="${esc(val)}" ${val === cur ? "selected" : ""}>${esc(label ?? val)}</option>`;
  el.innerHTML = `<div class="page-head"><h1>Settings</h1></div><form id="f">
  ${plain ? `<div class="callout warn">You are using the dashboard over plain HTTP, so your password and session travel unencrypted. Set a <b>dashboard domain</b> under Reverse proxy to get HTTPS, and then reach port ${esc(location.port || "80")} only through an SSH tunnel or bind it to 127.0.0.1.</div>` : ""}
  <div class="card" style="margin-bottom:16px"><h2>General</h2>
    <div class="field"><label>Public URL</label><input type="url" name="public_url" value="${esc(s.public_url)}"><div class="hint">Base for webhook URLs and the GitHub App callback.</div></div>
    <div class="field"><label>API token <span class="muted">(Authorization: Bearer …)</span></label><div class="copy"><input type="text" name="api_token" value="${esc(s.api_token)}" placeholder="disabled"><button type="button" class="sm" id="gen-token">Generate</button></div></div>
  </div>
  <div class="card" style="margin-bottom:16px"><h2>Network</h2>
    <div class="row">
      <div class="field"><label>Bridge</label><input type="text" name="bridge" value="${esc(n.bridge)}" maxlength="15"></div>
      <div class="field"><label>Subnet</label><input type="text" name="subnet" value="${esc(n.subnet)}"><div class="hint">Gateway is the first address. Changing it re-addresses all apps (stop VMs first).</div></div>
      <div class="field"><label>Guest DNS servers</label><input type="text" name="dns" value="${esc((n.dns || []).join(", "))}"></div>
      <div class="field"><label>NAT egress interface</label><input type="text" name="egress_iface" value="${esc(n.egress_iface)}" placeholder="any"></div>
    </div>
    <label class="check"><input type="checkbox" name="nat" ${n.nat ? "checked" : ""}> Masquerade (NAT) guest traffic leaving the host</label>
    <label class="check"><input type="checkbox" name="isolate_vms" ${n.isolate_vms ? "checked" : ""}> Isolate VMs from each other (bridge port isolation; applies on next boot)</label>
    <label class="check"><input type="checkbox" name="docker_fix" ${n.docker_fix ? "checked" : ""}> Allow bridge traffic through Docker's FORWARD policy (DOCKER-USER rules)</label>
    <div class="row" style="margin-top:8px">
      <div class="field"><label>Host ports VMs may reach</label><input type="text" name="host_ports" value="${esc((n.host_ports || []).join(", "))}" placeholder="none">
        <div class="hint">VMs reach the internet and each other as before, but on the host itself only these TCP ports, plus the built-in proxy's ports (so apps can call each other by domain) and DNS when the gateway is a nameserver. The dashboard, SSH and other host services are blocked.</div></div>
    </div>
    <label class="check"><input type="checkbox" name="host_access" ${n.host_access ? "checked" : ""}> Let VMs reach every service on the host (not recommended)</label>
    <details id="rules-d"><summary>Show generated nftables rules</summary><pre class="log" style="height:auto;max-height:400px" id="rules"></pre></details>
  </div>
  <div class="callout">Retention, cache limits, the free-space guard and volume limits are on the <a href="/storage">Storage</a> page; Telegram and webhook alerts on the <a href="/notifications">Notifications</a> page.</div>
  <div class="card" style="margin-bottom:16px"><h2>Build & runtime</h2>
    <div class="row">
      <div class="field"><label>kraft binary</label><input type="text" name="kraft_bin" value="${esc(b.kraft_bin)}"></div>
      <div class="field"><label>Firecracker binary</label><input type="text" name="firecracker_bin" value="${esc(b.firecracker_bin)}"></div>
      <div class="field"><label>Docker binary</label><input type="text" name="docker_bin" value="${esc(b.docker_bin)}"></div>
      <div class="field"><label>Architecture</label><select name="arch"><option ${b.arch === "x86_64" ? "selected" : ""}>x86_64</option><option ${b.arch === "arm64" ? "selected" : ""}>arm64</option></select></div>
    </div>
    <div class="field"><label>MicroVM Linux kernel (vmlinux)</label><input type="text" name="microvm_kernel" value="${esc(b.microvm_kernel)}" placeholder="default: <data dir>/kernels/vmlinux (set up by install.sh)">
      <div class="hint">Uncompressed kernel used for Dockerfile-based microVMs. Needs virtio-mmio block/net and CONFIG_IP_PNP (Firecracker's CI kernels work).</div></div>
    <div class="row">
      <div class="field"><label>Concurrent builds</label><input type="number" name="max_concurrent" min="1" value="${b.max_concurrent}"></div>
      <div class="field"><label>Build timeout (minutes)</label><input type="number" name="build_timeout_min" min="1" value="${b.build_timeout_min}"></div>
    </div>
  </div>
  <div class="card" style="margin-bottom:16px"><h2>Security</h2>
    <label class="check"><input type="checkbox" name="jailer" ${sec.jailer ? "checked" : ""}> Run VMs in Firecracker's jailer (chroot, an unprivileged user per VM)</label>
    <div class="hint" style="margin:-4px 0 8px 26px">Without it Firecracker runs as root: a guest that escapes the VM is root on the host. Applies to the next boot of each VM; sleeping VMs cold-boot once.</div>
    <label class="check"><input type="checkbox" name="jail_cgroups" ${sec.jail_cgroups ? "checked" : ""}> Limit each jailed VM's CPU, memory and processes (cgroup v2)</label>
    <div class="row" style="margin-top:8px">
      <div class="field"><label>Jailer binary</label><input type="text" name="jailer_bin" value="${esc(sec.jailer_bin)}" placeholder="jailer"></div>
      <div class="field"><label>First VM uid</label><input type="number" name="jail_uid_base" min="1000" value="${sec.jail_uid_base || 900000}">
        <div class="hint">VMs run as uid/gid from here up (60000 ids); keep the range free of real users.</div></div>
    </div>
    <div class="row">
      <div class="field"><label>Unikernel build user</label><input type="text" name="build_user" value="${esc(sec.build_user)}" placeholder="none: builds run as root">
        <div class="hint">kraft runs the repository's Makefiles and scripts on the host; as this user, a malicious push doesn't get root. Created by install.sh. Dockerfile-based microVMs build in containers either way.</div></div>
      <div class="field"><label>BuildKit for unprivileged builds</label><input type="text" name="buildkit_host" value="${esc(sec.buildkit_host)}" placeholder="unix:///run/firestarter-buildkit/buildkitd.sock">
        <div class="hint">Kraftfiles with a Dockerfile <span class="mono">rootfs</span> need BuildKit; the build user has no Docker access. install.sh runs one.</div></div>
    </div>
    <div class="field"><label>Trusted reverse proxies</label><input type="text" name="trusted_proxies" value="${esc((sec.trusted_proxies || []).join(", "))}">
      <div class="hint">Addresses or CIDRs whose <span class="mono">X-Forwarded-For</span> / <span class="mono">X-Forwarded-Proto</span> are believed (for login rate limits and secure cookies). Add Traefik's address if it runs in a Docker network.</div></div>
  </div>
  <div class="card" style="margin-bottom:16px"><h2>Reverse proxy</h2>
    <label class="check"><input type="checkbox" name="proxy_enabled" ${p.enabled ? "checked" : ""}> Route application domains to their VMs</label>
    <div class="field" style="max-width:420px"><label>Dashboard domain</label><input type="text" name="dashboard_domain" value="${esc(p.dashboard_domain)}" placeholder="e.g. firestarter.example.com">
      <div class="hint">Serve this dashboard on its own domain through the proxy, with HTTPS (Let's Encrypt in built-in mode, the certificate resolver with Traefik). Point the domain's DNS at this host.</div></div>
    <div class="field" style="max-width:420px"><label>Proxy</label><select name="proxy_mode">
      ${opt("builtin", p.mode || "builtin", "Built-in (FireStarter listens on 80/443)")}${opt("traefik", p.mode, "Traefik (Traefik reads routes from FireStarter)")}</select></div>
    <div id="px-builtin">
      <div class="row">
        <div class="field"><label>HTTP listen address</label><input type="text" name="http_addr" value="${esc(p.http_addr)}"></div>
        <div class="field"><label>HTTPS listen address</label><input type="text" name="https_addr" value="${esc(p.https_addr)}"></div>
        <div class="field"><label>ACME e-mail</label><input type="text" name="acme_email" value="${esc(p.acme_email)}"></div>
      </div>
      <label class="check"><input type="checkbox" name="acme" ${p.acme ? "checked" : ""}> Obtain Let's Encrypt certificates automatically (HTTP redirects to HTTPS)</label>
    </div>
    <div id="px-traefik">
      <div class="row">
        <div class="field"><label>HTTP entry point</label><input type="text" name="t_http_ep" value="${esc(t.http_entry_point)}" placeholder="web"></div>
        <div class="field"><label>HTTPS entry point</label><input type="text" name="t_https_ep" value="${esc(t.https_entry_point)}" placeholder="websecure"></div>
        <div class="field"><label>Certificate resolver</label><input type="text" name="t_resolver" value="${esc(t.cert_resolver)}" placeholder="none: Traefik's default certificate">
          <div class="hint">The name under <span class="mono">certificatesResolvers</span> in Traefik's static configuration.</div></div>
      </div>
      <label class="check"><input type="checkbox" name="t_tls" ${t.tls ? "checked" : ""}> Serve apps over HTTPS on the HTTPS entry point</label>
      <label class="check"><input type="checkbox" name="t_redirect" ${t.redirect_https ? "checked" : ""}> Redirect HTTP to HTTPS</label>
      <div class="row" style="margin-top:8px">
        <div class="field"><label>Wake endpoint (listen address)</label><input type="text" name="t_wake_listen" value="${esc(t.wake_listen)}" placeholder="127.0.0.1:8099">
          <div class="hint">Traefik sends scale-to-zero apps here, so a request can wake the VM. Always-on apps go straight to the guest.</div></div>
        <div class="field"><label>Wake URL as Traefik sees it</label><input type="text" name="t_wake_url" value="${esc(t.wake_url)}" placeholder="http://<wake endpoint>">
          <div class="hint">Only needed when Traefik can't reach the listen address, e.g. in a Docker bridge network.</div></div>
      </div>
      <div class="field"><label>Dashboard URL as Traefik sees it</label><input type="text" name="t_dash_url" value="${esc(t.dashboard_url)}" placeholder="http://127.0.0.1:8080">
        <div class="hint">Where Traefik sends the dashboard domain. In a Docker bridge network use the host's address on it, and add that network to Trusted reverse proxies.</div></div>
      <div class="field"><label>Provider token</label><div class="copy"><input type="text" name="t_token" value="${esc(t.token)}" placeholder="generated on save" class="mono"><button type="button" class="sm" id="gen-ttoken">Regenerate</button></div></div>
      <div id="t-status" class="small" style="margin:4px 0 12px"></div>
      <details><summary>Traefik static configuration</summary>
        <div class="hint" style="margin:8px 0">Add this to Traefik's <span class="mono">traefik.yml</span> (the provider block is what connects it to FireStarter), then restart Traefik. Run Traefik on this host, or in Docker with <span class="mono">network_mode: host</span>, so it can reach the guest network.</div>
        <pre class="log" style="height:auto" id="t-static"></pre></details>
    </div>
  </div>
  <button class="primary">Save settings</button></form>
  <div class="card" id="upd" style="margin-top:24px"><h2>Updates</h2><div id="upd-body" class="small muted">Loading…</div></div>
  <form class="card" id="pw" style="margin-top:24px;max-width:520px"><h2>Change password</h2>
    <div class="field"><label>Current password</label><input type="password" name="current" required></div>
    <div class="field"><label>New password</label><input type="password" name="new" minlength="8" required></div>
    <button>Change password</button></form>`;

  $("#rules-d", el).ontoggle = async () => { $("#rules", el).textContent = (await api("GET", "/api/network/rules")).rules; };
  $("#gen-token", el).onclick = () => { const a = new Uint8Array(24); crypto.getRandomValues(a); $("[name=api_token]", el).value = [...a].map((x) => x.toString(16).padStart(2, "0")).join(""); };
  $("#f", el).onsubmit = async (e) => {
    e.preventDefault();
    const v = (k) => $(`[name=${k}]`, el).value, c = (k) => $(`[name=${k}]`, el).checked, num = (k) => parseInt(v(k), 10) || 0;
    const list = (k) => v(k).split(/[\s,]+/).filter(Boolean);
    const body = {
      public_url: v("public_url"), api_token: v("api_token"),
      network: { bridge: v("bridge"), subnet: v("subnet"), dns: list("dns"), egress_iface: v("egress_iface"), nat: c("nat"), isolate_vms: c("isolate_vms"), docker_fix: c("docker_fix"),
        host_ports: list("host_ports").map((x) => parseInt(x, 10)).filter((x) => x > 0), host_access: c("host_access") },
      security: { jailer: c("jailer"), jail_cgroups: c("jail_cgroups"), jailer_bin: v("jailer_bin"), jail_uid_base: num("jail_uid_base"),
        build_user: v("build_user"), buildkit_host: v("buildkit_host"), trusted_proxies: list("trusted_proxies") },
      build: { kraft_bin: v("kraft_bin"), firecracker_bin: v("firecracker_bin"), docker_bin: v("docker_bin"), arch: v("arch"), microvm_kernel: v("microvm_kernel"), max_concurrent: num("max_concurrent"), build_timeout_min: num("build_timeout_min") },
      proxy: { enabled: c("proxy_enabled"), mode: v("proxy_mode"), http_addr: v("http_addr"), https_addr: v("https_addr"), acme: c("acme"), acme_email: v("acme_email"),
        dashboard_domain: v("dashboard_domain"),
        traefik: { token: v("t_token"), http_entry_point: v("t_http_ep"), https_entry_point: v("t_https_ep"), cert_resolver: v("t_resolver"),
          tls: c("t_tls"), redirect_https: c("t_redirect"), wake_listen: v("t_wake_listen"), wake_url: v("t_wake_url"), dashboard_url: v("t_dash_url") } },
    };
    const r = await act(() => api("PUT", "/api/settings", body), "Settings saved");
    (r.warnings || []).forEach((w) => toast(w, true));
    $("[name=t_token]", el).value = r.settings.proxy.traefik.token;
    traefikInfo();
  };
  const pxMode = () => {
    const tr = v("proxy_mode") === "traefik";
    $("#px-builtin", el).hidden = tr;
    $("#px-traefik", el).hidden = !tr;
    $("#t-static", el).textContent = traefikStatic();
  };
  const v = (k) => $(`[name=${k}]`, el).value, c = (k) => $(`[name=${k}]`, el).checked;
  let status = {};
  const traefikStatic = () => {
    const http = v("t_http_ep") || "web", https = v("t_https_ep") || "websecure", res = v("t_resolver");
    return `entryPoints:
  ${http}:
    address: ":80"
  ${https}:
    address: ":443"
${res ? `
certificatesResolvers:
  ${res}:
    acme:
      email: you@example.com        # change me
      storage: /var/lib/traefik/acme.json
      httpChallenge:
        entryPoint: ${http}
` : ""}
providers:
  http:
    endpoint: "${status.provider_url || "http://127.0.0.1:8080/api/traefik/config"}"
    pollInterval: "5s"
    headers:
      Authorization: "Bearer ${v("t_token") || "<save first>"}"
`;
  };
  const traefikInfo = async () => {
    status = await api("GET", "/api/traefik/status");
    const st = $("#t-status", el);
    const fresh = status.last_fetch && Date.now() - new Date(status.last_fetch) < 60e3;
    st.innerHTML = (status.last_fetch
      ? `${fresh ? statusHTML("good", "check", "Traefik connected") : statusHTML("warning", "warn", "Traefik stopped polling")} <span class="muted">last fetch ${ago(status.last_fetch)} from ${esc(status.from)} · ${status.routers} router${status.routers === 1 ? "" : "s"}</span>`
      : `${statusHTML("neutral", "dash", "Traefik has not fetched the configuration yet")}`) +
      (status.last_denied && (!status.last_fetch || new Date(status.last_denied) > new Date(status.last_fetch)) ? `<br>${statusHTML("critical", "x", "Rejected")} <span class="muted">a request with a wrong token ${ago(status.last_denied)}</span>` : "");
    $("#t-static", el).textContent = traefikStatic();
  };
  $("[name=proxy_mode]", el).onchange = pxMode;
  ["t_http_ep", "t_https_ep", "t_resolver"].forEach((k) => ($(`[name=${k}]`, el).oninput = () => ($("#t-static", el).textContent = traefikStatic())));
  $("#gen-ttoken", el).onclick = () => { const a = new Uint8Array(24); crypto.getRandomValues(a); $("[name=t_token]", el).value = [...a].map((x) => x.toString(16).padStart(2, "0")).join(""); $("#t-static", el).textContent = traefikStatic(); };
  pxMode();
  traefikInfo().catch(() => {});
  poll(() => traefikInfo(), 10000);
  $("#pw", el).onsubmit = async (e) => {
    e.preventDefault();
    await act(() => api("POST", "/api/password", { current: e.target.current.value, new: e.target.new.value }), "Password changed");
    e.target.reset();
  };
  updatesCard($("#upd-body", el));
}

// Settings → Updates: the running version, what the recorded checkout's
// upstream has, and an update that runs outside the service.
async function updatesCard(box) {
  let info = await api("GET", "/api/update");
  const startedFrom = info.commit || info.version;
  let watching = false, prevStart = null; // started_at of the run before ours
  const ver = (i) => `<b class="mono">${esc(i.version)}</b>${i.commit ? ` <span class="muted mono">(${esc(i.commit.slice(0, 12))})</span>` : ""}`;
  const draw = () => {
    const st = info.status, last = info.last;
    let state = "";
    if (info.config_error) state = `<div class="callout">${esc(info.config_error)}</div>`;
    else if (info.check_error) state = `<p>${statusHTML("serious", "x", "Check failed")} ${esc(info.check_error)}</p>`;
    else if (st) {
      if (st.fetch_error) state = `<p>${statusHTML("warning", "warn", "Could not fetch")} ${esc(st.fetch_error)}</p>`;
      else if (!st.upstream) state = `<p class="muted">The checkout has no upstream branch: Update rebuilds it as it is.</p>`;
      else if (st.behind === 0 && (!info.commit || st.head === info.commit)) state = `<p>${statusHTML("good", "check", "Up to date")} with <span class="mono">${esc(st.upstream)}</span>, checked ${ago(st.checked_at)}.</p>`;
      else if (st.behind === 0) state = `<p>${statusHTML("warning", "warn", "Not installed yet")} The checkout is at <span class="mono">${esc(st.head.slice(0, 12))}</span>; Update builds and installs it.</p>`;
      else state = `<p>${statusHTML("warning", "warn", `${st.behind} new commit${st.behind === 1 ? "" : "s"}`)} on <span class="mono">${esc(st.upstream)}</span>:</p>
        <ul class="mono" style="padding-left:18px;line-height:1.7">${(st.commits || []).map((c) => `<li>${esc(c.hash)} <span class="muted">${esc(c.date)}</span> ${esc(c.subject)}</li>`).join("")}</ul>`;
      if (st.dirty) state += `<p class="muted">The checkout has uncommitted changes; they are built too.</p>`;
      if (st.owner) state += `<p class="muted">The checkout belongs to <b>${esc(st.owner)}</b>, who decides what an update installs.</p>`;
    }
    const busy = info.in_progress || watching;
    let lastLine = "";
    if (last && last.finished_at && !busy) lastLine = last.ok ? `<p class="muted">Last update ${ago(last.finished_at)}: installed <span class="mono">${esc((last.to || "").slice(0, 12))}</span>.</p>`
      : `<p>${statusHTML("serious", "x", "Last update failed")} ${ago(last.finished_at)}: ${esc(last.error || "")}</p>`;
    box.className = "";
    box.innerHTML = `<p>Running ${ver(info)}${info.source_dir ? `, installed from <span class="mono">${esc(info.source_dir)}</span>` : ""}.</p>
      ${state}${lastLine}
      <div class="btns"><button type="button" class="sm" id="upd-check" ${busy || info.config_error ? "disabled" : ""}>Check for updates</button>
        <button type="button" class="sm primary" id="upd-go" ${busy || info.config_error ? "disabled" : ""}>${busy ? "Updating…" : "Update now"}</button></div>
      <p class="hint">Pulls the checkout, rebuilds FireStarter and restarts it; VMs keep running. On the host: <span class="mono">sudo firestarter update</span>. Firecracker, kraft and the kernel are left as they are; rerun <span class="mono">deploy/install.sh</span> to upgrade those.</p>
      ${info.log && (busy || (last && !last.ok)) ? `<pre class="log" style="height:auto;max-height:320px" id="upd-log"></pre>` : ""}`;
    const pre = $("#upd-log", box);
    if (pre) { pre.textContent = info.log; pre.scrollTop = pre.scrollHeight; }
    $("#upd-check", box).onclick = async () => {
      $("#upd-check", box).disabled = true;
      try { await api("POST", "/api/update/check"); } catch {}
      info = await api("GET", "/api/update");
      draw();
    };
    $("#upd-go", box).onclick = async () => {
      if (!confirm("Install the update and restart FireStarter? VMs keep running; the dashboard is unavailable for a few seconds.")) return;
      prevStart = info.last?.started_at || "";
      await act(() => api("POST", "/api/update"));
      watching = true;
      draw();
      watch();
    };
  };
  // While an update runs the service restarts: keep asking until it answers
  // with the update finished, then reload into the new version.
  const watch = async () => {
    for (let i = 0; i < 300 && box.isConnected; i++) {
      await new Promise((r) => setTimeout(r, 2000));
      try { info = await api("GET", "/api/update"); } catch { continue; }
      const ours = info.last && (prevStart === null || info.last.started_at !== prevStart);
      if (!info.in_progress && ours && info.last.finished_at) {
        watching = false;
        if (info.last.ok && (info.commit || info.version) !== startedFrom) { toast(`Updated to ${info.version}`); setTimeout(() => location.reload(), 800); }
        else if (info.last.ok) toast("Update installed");
        else toast("Update failed: " + (info.last.error || ""), true);
        draw();
        return;
      }
      draw();
    }
  };
  draw();
  if (info.in_progress) { watching = true; draw(); watch(); }
}

render();
