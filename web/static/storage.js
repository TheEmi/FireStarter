// FireStarter UI — storage page and per-app volumes. Loaded before app.js; uses its
// helpers ($, api, act, esc, fmtBytes, …) at call time.
"use strict";

const pct = (a, b) => (b > 0 ? Math.min(100, (a / b) * 100) : 0);
const meter = (frac, color = "var(--series-1)") => `<div class="meter"><div style="width:${(frac * 100).toFixed(1)}%;background:${color}"></div></div>`;
const fmtMiB = (mb) => (mb >= 1024 ? (mb / 1024).toFixed(mb % 1024 ? 1 : 0) + " GiB" : mb + " MiB");

async function pageStorage(el) {
  el.innerHTML = `<div class="page-head"><h1>Storage</h1><div class="grow"></div><button id="refresh">Recalculate</button><button class="primary" id="clean">Run cleanup now</button></div>
    <div class="tiles" id="tiles"></div>
    <div class="grid cols-2" style="margin-bottom:16px"><div class="card"><h2>Where the space goes</h2><div id="breakdown"></div></div>
    <div class="card"><h2>Last cleanup</h2><div id="report"></div></div></div>
    <div class="card" style="margin-bottom:16px"><h2>Applications</h2><div id="apps"></div></div>
    <form class="card" id="f"></form>`;

  const load = async (refresh = false) => {
    const r = await api("GET", "/api/storage" + (refresh ? "?refresh=1" : ""));
    const u = r.usage, st = r.settings;
    const used = u.disk_total - u.disk_free;
    const ours = u.volumes + u.deployments + u.logs + u.kraft_cache + u.builds + u.database + u.other;
    const quota = st.volume_quota_gb * 2 ** 30;
    const floor = st.min_free_gb * 2 ** 30;
    const low = floor > 0 && u.disk_free < floor;
    const tile = (label, value, sub, bar = "") => `<div class="tile"><div class="label">${label}</div><div class="value">${value}</div><div class="sub">${sub}</div>${bar}</div>`;
    $("#tiles", el).innerHTML =
      tile("Free disk", fmtBytes(u.disk_free), `of ${fmtBytes(u.disk_total)} · ${low ? statusHTML("critical", "x", "below build floor") : floor ? `builds need ${st.min_free_gb} GiB` : "no build floor"}`,
        meter(pct(used, u.disk_total) / 100, low ? "var(--critical)" : undefined)) +
      tile("FireStarter data", fmtBytes(ours), `<span class="mono">${esc(r.data_dir)}</span>`) +
      tile("Volumes", fmtBytes(u.volumes), `used on host · ${fmtBytes(u.volumes_size)} provisioned${quota ? ` of ${st.volume_quota_gb} GiB quota` : ""}`, quota ? meter(pct(u.volumes_size, quota) / 100) : "") +
      tile("Build caches", fmtBytes(u.kraft_cache), `kraft${st.kraft_cache_max_gb ? ` (cap ${st.kraft_cache_max_gb} GiB)` : ""} · docker ${esc(u.docker_cache || "n/a")}`) +
      tile("Measured", ago(u.time), "refreshed every 5 min");

    const rows = [["Persistent volumes (used on host)", u.volumes], ["Deployment artifacts", u.deployments], ["Suspended VM snapshots", u.snapshots || 0], ["Build & console logs", u.logs],
      ["kraft package cache", u.kraft_cache], ["Build workspaces", u.builds], ["Database", u.database], ["Other", u.other]];
    $("#breakdown", el).innerHTML = `<table><tr><th>Category</th><th class="num">Size</th><th style="width:35%">Share of FireStarter data</th></tr>
      ${rows.map(([n, v]) => `<tr><td>${n}</td><td class="num">${fmtBytes(v)}</td><td>${meter(pct(v, ours) / 100)}</td></tr>`).join("")}
      <tr><td>Docker build cache <span class="muted small">(in Docker's storage)</span></td><td class="num">${esc(u.docker_cache || "n/a")}</td><td></td></tr></table>`;

    const ids = Object.keys(u.apps).sort((a, b) => u.apps[b].total - u.apps[a].total);
    $("#apps", el).innerHTML = ids.length ? `<table><tr><th>Application</th><th class="num">Artifacts</th><th class="num">Build logs</th><th class="num">Console logs</th><th class="num">Volumes (used / provisioned)</th><th class="num">Snapshot</th><th class="num">Total on host</th></tr>
      ${ids.map((id) => {
        const a = u.apps[id];
        return `<tr class="click" data-go="/apps/${id}/storage"><td>${esc(r.names[id] || id)}</td><td class="num">${fmtBytes(a.artifacts)}</td><td class="num">${fmtBytes(a.build_logs)}</td><td class="num">${fmtBytes(a.console_logs)}</td>
        <td class="num">${a.volumes_size ? `${fmtBytes(a.volumes_used)} / ${fmtBytes(a.volumes_size)}` : '<span class="muted">—</span>'}</td><td class="num">${a.snapshots ? fmtBytes(a.snapshots) : '<span class="muted">—</span>'}</td><td class="num"><b>${fmtBytes(a.total)}</b></td></tr>`;
      }).join("")}</table>`
      : `<div class="empty-state">No applications.</div>`;
    bindRowLinks(el);

    const rep = r.last_cleanup;
    $("#report", el).innerHTML = rep ? `<p class="small">${rep.errors.length ? statusHTML("warning", "warn", "Finished with errors") : statusHTML("good", "check", "Finished")}
        <span class="muted">· ${esc(rep.trigger)} · ${ago(rep.time)} · freed ${fmtBytes(rep.freed)}</span></p>
      <ul class="small" style="padding-left:18px;line-height:1.7;max-height:220px;overflow:auto;margin:0">
        ${rep.actions.map((x) => `<li>${esc(x)}</li>`).join("")}
        ${rep.skipped.map((x) => `<li class="muted">skipped: ${esc(x)}</li>`).join("")}
        ${rep.errors.map((x) => `<li class="s-critical">${esc(x)}</li>`).join("")}
        ${!rep.actions.length && !rep.skipped.length && !rep.errors.length ? '<li class="muted">nothing to clean</li>' : ""}</ul>`
      : `<div class="muted small">No cleanup has run yet. It runs every ${st.cleanup_interval_min} minutes, before builds when disk space is low, and on demand.</div>`;
    return r;
  };

  const r = await load();
  const st = r.settings;
  const num = (name, label, val, hint, min = 0) =>
    `<div class="field"><label>${label}</label><input type="number" min="${min}" name="${name}" value="${val}"><div class="hint">${hint}</div></div>`;
  $("#f", el).innerHTML = `<h2>Retention & limits</h2>
    <h3>Retention</h3><div class="row">
      ${num("keep_deployments", "Older deployments kept for rollback", st.keep_deployments, "Their kernel and rootfs stay on disk; the live one is always kept.")}
      ${num("history_keep", "Deployment records kept per app", st.history_keep, "Older records and their build logs are deleted. 0 = keep all.")}
      ${num("console_log_max_mb", "Console log size (MiB)", st.console_log_max_mb, "Rotated once to console.log.1, so at most 2× this per app.", 1)}
    </div>
    <h3>Caches & cleanup</h3><div class="row">
      ${num("docker_cache_max_gb", "Docker build cache cap (GiB)", st.docker_cache_max_gb, "docker builder prune down to this size. 0 = don't touch.")}
      ${num("kraft_cache_max_gb", "kraft cache cap (GiB)", st.kraft_cache_max_gb, "Cleared when exceeded; packages are re-pulled on the next build. 0 = no cap.")}
      ${num("cleanup_interval_min", "Cleanup interval (minutes)", st.cleanup_interval_min, "It also runs before a build when space is low.", 5)}
      ${num("min_free_gb", "Minimum free space for builds (GiB)", st.min_free_gb, "Below this, a build first runs a cleanup and fails if still short. 0 = off.")}
    </div>
    <h3>Volume limits</h3><div class="row">
      ${num("max_volume_gb", "Largest volume (GiB)", st.max_volume_gb, "Per volume.", 1)}
      ${num("max_volumes_per_app", "Volumes per app", st.max_volumes_per_app, "1–24.", 1)}
      ${num("volume_quota_gb", "Host volume quota (GiB)", st.volume_quota_gb, "Sum of the provisioned sizes of all volumes. 0 = unlimited.")}
    </div>
    <button class="primary">Save</button>`;
  $("#f", el).onsubmit = async (e) => {
    e.preventDefault();
    const storage = {};
    $$("#f input", el).forEach((i) => (storage[i.name] = parseInt(i.value, 10) || 0));
    await act(() => api("PUT", "/api/settings", { storage }), "Storage settings saved");
    load();
  };
  $("#clean", el).onclick = async (e) => {
    e.target.disabled = true;
    try {
      const rep = await act(() => api("POST", "/api/storage/cleanup"));
      toast(`Cleanup freed ${fmtBytes(rep.freed)}`);
      await load();
    } finally { e.target.disabled = false; }
  };
  $("#refresh", el).onclick = () => load(true);
  poll(() => load(), 30000);
}

async function tabStorage(el, app) {
  const st = (await api("GET", "/api/storage")).settings;

  const draw = (a) => {
    const running = a.status.pid > 0;
    const d = a.disk;
    const vols = a.volume_info || [];
    el.innerHTML = `
    ${a.kind === "unikernel"
      ? `<div class="callout">${statusHTML("warning", "warn", "Unikernel volumes need kernel support.")} Volumes are attached as raw virtio-blk disks (${vols.length ? vols.map((v) => "/dev/" + v.device).join(", ") : "/dev/vda, /dev/vdb, …"}) holding an ext4 filesystem.
        The prebuilt kraft runtimes (base, node, python…) cannot mount them: you need a Unikraft kernel with virtio-blk and an ext4 driver (e.g. lib-lwext4), mounted through your own <code>vfs.fstab</code> in the kernel command line override.</div>`
      : `<div class="callout">Volumes are ext4 disks mounted by <code>/firestarter-init</code> at boot. They live outside deployments, so their data survives redeploys and rollbacks. A fresh volume is handed to the image's USER.</div>`}
    <div class="grid split split-8-4" style="margin-bottom:16px">
    <div class="card"><h2>Persistent volumes</h2>
      ${vols.length ? `<table><tr><th>Name</th><th>Mount</th><th>Device</th><th class="num">Size</th><th style="width:20%">Used on host</th><th></th></tr>
        ${vols.map((v) => `<tr><td><b>${esc(v.name)}</b> ${v.read_only ? '<span class="badge">read-only</span>' : ""} ${v.preallocate ? '<span class="badge">preallocated</span>' : ""}</td>
          <td class="mono">${esc(v.mount_path)}</td><td class="mono">/dev/${esc(v.device)}</td>
          <td class="num">${fmtMiB(v.size_mb)}${v.file_size_mb < v.size_mb ? `<br>${statusHTML("active", "spin", "grows on restart")}` : ""}</td>
          <td><span class="small">${fmtBytes(v.allocated)}</span>${meter(pct(v.allocated, v.size_mb * 2 ** 20) / 100)}</td>
          <td class="num"><div class="btns" style="justify-content:flex-end">
            <button class="sm" data-resize="${v.id}">Resize</button>
            <button class="sm" data-ro="${v.id}">${v.read_only ? "Make writable" : "Make read-only"}</button>
            <button class="sm danger" data-delvol="${v.id}" ${running ? 'disabled title="Stop the app first"' : ""}>Delete</button></div></td></tr>`).join("")}</table>
        <p class="muted small">"Used on host" counts blocks the guest has written at least once; it does not shrink when files are deleted inside the VM. Volumes can only grow. Changes to a running app apply on its next restart.</p>`
        : `<div class="empty-state">No volumes. Data written inside the VM is lost on the next deployment.</div>`}
    </div>
    <div class="card"><h2>Disk usage</h2>${d ? `<dl class="kv">
      <dt>Artifacts</dt><dd>${fmtBytes(d.artifacts)}</dd><dt>Build logs</dt><dd>${fmtBytes(d.build_logs)}</dd>
      <dt>Console logs</dt><dd>${fmtBytes(d.console_logs)}</dd><dt>Volumes</dt><dd>${fmtBytes(d.volumes_used)} of ${fmtBytes(d.volumes_size)}</dd>
      <dt>Memory snapshot</dt><dd>${d.snapshots ? fmtBytes(d.snapshots) : '<span class="muted">none</span>'}</dd>
      <dt>Total</dt><dd><b>${fmtBytes(d.total)}</b></dd></dl>` : '<div class="muted small">Not measured yet.</div>'}
      <p class="muted small" style="margin-top:12px">Keeps ${st.keep_deployments} older deployment(s) for rollback and ${st.history_keep || "all"} records. <a href="/storage">Storage settings</a></p></div></div>

    <form class="card" id="addvol" style="max-width:900px"><h2>Add volume</h2>
      <div class="row">
        <div class="field"><label>Name</label><input type="text" name="name" placeholder="data" required></div>
        <div class="field"><label>Mount path</label><input type="text" name="mount_path" placeholder="/var/lib/data" required></div>
        <div class="field"><label>Size</label><div class="copy"><input type="number" name="size" min="1" value="1" required><select name="unit" style="width:90px"><option>GiB</option><option>MiB</option></select></div>
          <div class="hint">16 MiB – ${st.max_volume_gb} GiB${st.volume_quota_gb ? `, host quota ${st.volume_quota_gb} GiB` : ""}; ${vols.length}/${st.max_volumes_per_app} volumes used.</div></div>
      </div>
      <label class="check"><input type="checkbox" name="preallocate"> Preallocate (reserve the full size on the host now instead of a sparse file)</label>
      <label class="check"><input type="checkbox" name="read_only"> Read-only</label>
      <button class="primary" ${vols.length >= st.max_volumes_per_app ? "disabled" : ""}>Create volume</button>
      ${running ? '<span class="muted small" style="margin-left:8px">Attached on the next restart.</span>' : ""}</form>`;

    const after = (r) => {
      if (r.warning) toast(r.warning, /larger than the free/.test(r.warning));
      draw(r.app);
    };
    $("#addvol", el).onsubmit = async (e) => {
      e.preventDefault();
      const f = e.target, n = parseInt(f.size.value, 10) || 0;
      after(await act(() => api("POST", `/api/apps/${a.id}/volumes`, {
        name: f.name.value, mount_path: f.mount_path.value, size_mb: f.unit.value === "GiB" ? n * 1024 : n,
        preallocate: f.preallocate.checked, read_only: f.read_only.checked,
      }), "Volume created"));
    };
    $$("[data-resize]", el).forEach((b) => (b.onclick = async () => {
      const v = vols.find((x) => x.id === b.dataset.resize);
      const cur = fmtMiB(v.size_mb).replace(" GiB", "G").replace(" MiB", "M");
      const ans = prompt(`New size for "${v.name}" (e.g. 20G or 512M). Currently ${fmtMiB(v.size_mb)}; volumes can only grow.`, cur);
      if (!ans) return;
      const m = ans.trim().match(/^(\d+(?:\.\d+)?)\s*([gm])?i?b?$/i);
      if (!m) return toast("Use a size like 20G or 512M", true);
      const mb = Math.round(parseFloat(m[1]) * ((m[2] || "g").toLowerCase() === "g" ? 1024 : 1));
      after(await act(() => api("PUT", `/api/apps/${a.id}/volumes/${v.id}`, { size_mb: mb, read_only: v.read_only }), "Volume resized"));
    }));
    $$("[data-ro]", el).forEach((b) => (b.onclick = async () => {
      const v = vols.find((x) => x.id === b.dataset.ro);
      after(await act(() => api("PUT", `/api/apps/${a.id}/volumes/${v.id}`, { size_mb: v.size_mb, read_only: !v.read_only }), "Saved"));
    }));
    $$("[data-delvol]", el).forEach((b) => (b.onclick = async () => {
      const v = vols.find((x) => x.id === b.dataset.delvol);
      if (prompt(`This permanently destroys all data on "${v.name}". Type the volume name to confirm.`) !== v.name) return;
      after(await act(() => api("DELETE", `/api/apps/${a.id}/volumes/${v.id}`), "Volume deleted"));
    }));
  };
  draw(app);
}
