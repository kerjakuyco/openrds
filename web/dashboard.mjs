// The landing page: a guided start for a new server, then how everything is
// doing and the one thing to do next.
import { h, icon, engineLogo, panel, empty, status, statusOf, bytes, mib, plural, ago, isLive, isRunning, needsAttention, percent } from "./lib.mjs";
import { state, subscribe, can, go } from "./store.mjs";
import { cpuShare } from "./databases.mjs";
import { preferEngine } from "./forms.mjs";
import { alarmValue } from "./alarms.mjs";
import { patchReady, buildName, builtOn } from "./patches.mjs";

// "PostgreSQL 18.7 is ready. It runs PostgreSQL 18.6.", or for a rebuild, the build it replaces.
function patchContext(d) {
  const now = d.patch.kind === "version" ? `It runs ${buildName(d)}.` : d.build?.builtAt ? `It runs the build from ${builtOn(d.build)}.` : "";
  return `${patchReady(d)} ${now}`.trim();
}

const CARDS = 6;
const ENGINES = [
  ["postgres", "PostgreSQL", "Powerful SQL with JSON."],
  ["mysql", "MySQL", "The popular SQL database."],
  ["valkey", "Valkey", "Fast cache and key-value store."],
];

function greeting(me) {
  const hour = new Date().getHours();
  const part = hour < 12 ? "Good morning" : hour < 18 ? "Good afternoon" : "Good evening";
  return me && !me.token ? `${part}, ${me.name.split(/\s+/)[0]}` : part;
}

function bar(share) {
  const s = Math.max(0, Math.min(1, share || 0));
  const fill = h("span");
  fill.style.width = `${(s * 100).toFixed(1)}%`;
  return h("span", { class: `bar${s >= 0.9 ? " critical" : s >= 0.75 ? " warn" : ""}`, "aria-hidden": "true" }, fill);
}

const DISK_TROUBLE = { missing: "is not attached", unmounted: "is not mounted", conflict: "needs attention" };

// Recommendations, most severe first, each with the place to fix it.
function recommendations(dbs, now, host) {
  const out = [];
  const add = (tone, title, detail, href, action) => out.push({ tone, title, detail, href, action });
  const disk = host?.backupDisk;
  if (disk && disk.freeBytes < 2 * disk.reserveBytes) {
    add(disk.freeBytes < disk.reserveBytes ? "critical" : "warn", disk.freeBytes < disk.reserveBytes ? "Backups are paused: disk almost full" : "Disk space is running low",
      `${bytes(disk.freeBytes)} free. Backups stop below ${bytes(disk.reserveBytes)} so databases keep running.`, "#/backups/snapshots", "Review snapshots");
  }
  for (const s of (state.servers || []).filter(s => !s.reachable)) {
    add("critical", `${s.name} is unreachable`, `OpenRDS can’t manage, back up or monitor its ${plural(s.databases.length, "database")}.`, "#/servers", "Review");
  }
  // Server disks: one OpenRDS can't use, and any nearly full.
  const several = (state.servers || []).length > 1;
  for (const s of (state.servers || []).filter(s => s.reachable)) {
    const on = (name) => several ? `${name} on ${s.name}` : name;
    for (const d of (s.disks || []).filter(d => DISK_TROUBLE[d.state])) {
      add("critical", `${on(d.name)} ${DISK_TROUBLE[d.state]}`, "Databases on it can’t start until it’s back.", `#/servers/${s.id}/disks`, "Review");
    }
    for (const d of [s.systemDisk && { ...s.systemDisk, name: "System disk" }, ...(s.disks || [])].filter(d => d?.state === "ready" && d.sizeBytes && d.freeBytes < d.sizeBytes / 10)) {
      add("warn", `${on(d.name)} is almost full`, `${bytes(d.freeBytes)} free of ${bytes(d.sizeBytes)}. Grow it, or move databases to another disk.`, `#/servers/${s.id}/disks`, "Review");
    }
  }
  for (const d of dbs.filter(d => needsAttention(d) && d.status !== "unreachable")) {
    add("critical", `${d.name} needs attention`, d.pendingRestore ? "Restore didn’t finish." : `Status: ${d.status}.`, `#/databases/${d.name}/logs`, "Open logs");
  }
  const firing = dbs.flatMap(d => (d.alarms || []).map(a => ({ d, a })));
  firing.sort((x, y) => (y.a.severity === "critical") - (x.a.severity === "critical"));
  for (const { d, a } of firing) {
    add(a.severity === "critical" ? "critical" : "warn", `${d.name}: ${a.title}`, `Averaging ${alarmValue(a)} · firing for ${ago(a.since, now).replace(/ ago$/, "")}.`, `#/databases/${d.name}/monitoring`, "Monitoring");
  }
  for (const d of dbs.filter(d => d.backupRetentionDays && isRunning(d))) {
    const last = d.latestBackupAt ? Date.parse(d.latestBackupAt) : 0;
    if (now - Math.max(last, Date.parse(d.createdAt)) > (d.backupIntervalHours || 24) * 3600000 + 2 * 3600000) {
      add("warn", `${d.name} has no recent backup`, last ? `Last one ${ago(d.latestBackupAt, now)}.` : "No backup yet.", `#/databases/${d.name}/backups`, "Review");
    }
  }
  const unprotected = dbs.filter(d => !d.backupRetentionDays);
  if (unprotected.length) {
    add("warn", `Backups off for ${plural(unprotected.length, "database")}`, unprotected.slice(0, 4).map(d => d.name).join(", ") + (unprotected.length > 4 ? "…" : ""),
      unprotected.length === 1 ? `#/databases/${unprotected[0].name}/modify` : "#/backups/schedules", unprotected.length === 1 ? "Turn on" : "Review");
  }
  for (const d of dbs.filter(d => d.lastDrill && !d.lastDrill.ok)) {
    add("warn", `${d.name}: a backup didn’t restore`, `Restore drill ${ago(d.lastDrill.at, now)}: ${d.lastDrill.detail}`, `#/databases/${d.name}/backups`, "Review");
  }
  tokenReminders(now).forEach(r => add(...r));
  for (const d of dbs.filter(d => d.applied)) add("info", `${d.name} needs a restart`, "To apply new settings.", `#/databases/${d.name}/configuration`, "Review");
  const ready = dbs.filter(d => d.patch && !d.autoPatch); // automatic ones apply in their window
  if (ready.length === 1) add("info", `Engine patch ready for ${ready[0].name}`, patchContext(ready[0]), `#/databases/${ready[0].name}/configuration`, "Review");
  else if (ready.length) add("info", `Engine patches ready for ${plural(ready.length, "database")}`, ready.slice(0, 4).map(d => d.name).join(", ") + (ready.length > 4 ? "…" : ""),
    can("admin") ? "#/settings/updates" : `#/databases/${ready[0].name}/configuration`, "Review");
  const prod = dbs.filter(d => !d.deletionProtection && Object.entries(d.tags || {}).some(([k, v]) => /^env(ironment)?$/i.test(k) && /^prod(uction)?$/i.test(v)));
  for (const d of prod) add("info", `Protect ${d.name} from deletion`, "Tagged production.", `#/databases/${d.name}/backups`, "Turn on");
  for (const d of dbs.filter(d => d.publicAccess)) {
    const rules = d.firewall || [];
    if (!d.requireTLS) add("warn", `${d.name} is public without TLS`, "Traffic isn’t encrypted.", `#/databases/${d.name}/modify`, "Require TLS");
    if (rules.some(r => r.cidr === "0.0.0.0/0" || r.cidr === "::/0")) add("warn", `${d.name} is open to everyone`, "The firewall allows any address.", `#/databases/${d.name}/connectivity`, "Review");
    else if (!rules.length) add("info", `${d.name} allows no sources`, "Nothing can connect yet.", `#/databases/${d.name}/connectivity`, "Add one");
  }
  const older = dbs.filter(d => isRunning(d) && !d.tlsReady);
  if (older.length) add("info", `${plural(older.length, "database")} ${older.length === 1 ? "needs" : "need"} a reboot`, `To turn on TLS and users: ${older.slice(0, 4).map(d => d.name).join(", ")}${older.length > 4 ? "…" : ""}.`,
    `#/databases/${older[0].name}/connectivity`, "Review");
  if (dbs.length && state.storage && !state.storage.enabled) add("info", "Backups are only on this server", "Copy them to S3-compatible storage.", "#/settings/backup-storage", "Set up");
  if (dbs.length && can("admin") && host && !host.notificationChannels) add("info", "No one gets alerts", "Send problems to Slack, Telegram or email.", "#/settings/notifications", "Set up");
  if (can("admin") && host?.update?.behind && !host.update.running) {
    add("info", host.update.version ? `OpenRDS ${host.update.version} is out` : "A new version of OpenRDS is out", `${plural(host.update.behind, "change")} since yours.`, "#/settings/updates", "Review");
  }
  if (state.storage?.enabled && !state.storage.encryption && can("admin")) add("info", "Backup copies aren’t encrypted", "Anyone who can read the bucket can read them.", "#/settings/backup-storage", "Turn on");
  if (state.me && !state.me.token && !state.me.twoFactor) add("info", "Turn on two-factor sign-in", "So a stolen password alone can’t open OpenRDS.", "#/settings/account", "Set up");
  if (state.storage?.failed) add("warn", `${plural(state.storage.failed, "backup")} not copied to storage`, state.storage.lastError || "Copies failed.", "#/settings/backup-storage", "Review");
  const uncapped = dbs.filter(d => isLive(d) && !d.memoryMiB);
  if (uncapped.length) add("info", `${plural(uncapped.length, "database")} without a memory limit`, "One could slow the others.", uncapped.length === 1 ? `#/databases/${uncapped[0].name}/modify` : "#/databases", "Review");
  return out;
}

// The signed-in person's API tokens that expire within a week, and the ones
// in use that just expired.
function tokenReminders(now) {
  const tokens = state.tokens?.tokens || [];
  const out = [];
  const soon = tokens.filter(t => t.state === "expiring");
  if (soon.length === 1) out.push(["warn", `API token “${soon[0].name}” expires ${ago(soon[0].expiresAt, now)}`, "Make a new secret for it, then update what uses it.", "#/settings/account", "Review"]);
  else if (soon.length) out.push(["warn", `${plural(soon.length, "API token")} expire this week`, soon.map(t => t.name).join(", "), "#/settings/account", "Review"]);
  const week = 7 * 86400000;
  const ended = tokens.filter(t => t.state === "expired" && now - Date.parse(t.expiresAt) < week && t.lastUsedAt && Date.parse(t.expiresAt) - Date.parse(t.lastUsedAt) < week);
  for (const t of ended) out.push(["warn", `API token “${t.name}” expired`, `It was in use until ${ago(t.lastUsedAt, now)}. Scripts that send it now fail.`, "#/settings/account", "Review"]);
  return out;
}

function databaseCard(d, host) {
  const st = statusOf(d);
  const running = isLive(d) && d.live;
  const cpu = cpuShare(d);
  const memLimit = d.memoryMiB ? d.memoryMiB * 1048576 : host?.memoryBytes;
  return h("article", { class: "db-card" },
    h("div", { class: "db-card-head" },
      engineLogo(d.engine),
      // The status sits under the name, so a long name has the whole width.
      h("span", { class: "stack" }, h("a", { class: "open-link", href: `#/databases/${d.name}`, title: d.name }, h("strong", null, d.name)),
        h("span", { class: "db-card-meta" }, h("small", null, d.engineLabel), status(d)))),
    running ? h("div", { class: "usage" },
      h("div", { class: "usage-row" }, h("span", null, "CPU"), bar(cpu / 100), h("strong", null, percent(cpu))),
      h("div", { class: "usage-row" }, h("span", null, "Memory"), bar(memLimit ? d.live.memory / memLimit : 0), h("strong", null, d.memoryMiB ? `${bytes(d.live.memory)} / ${mib(d.memoryMiB)}` : bytes(d.live.memory))))
      : h("p", { class: "muted usage-empty" }, d.busy ? "Working…" : st.tone === "neutral" ? "Stopped." : "No usage yet."),
    h("div", { class: "db-card-foot" },
      h("span", null, `Port ${d.port} · ${d.backupRetentionDays ? `backups ${plural(d.backupRetentionDays, "day")}` : "no backups"}`),
      h("a", { class: "connect", href: `#/databases/${d.name}/connectivity` }, "Connect", icon("arrow"))));
}

// A new server: pick an engine and go.
function firstRun() {
  if (!can("operator")) return h("div", { class: "panel" }, empty("db", "No databases yet", "Ask an operator to create one."));
  const pick = (key) => { preferEngine(key); go("#/databases/new"); };
  return h("div", { class: "first-run" },
    h("section", { class: "panel first-pick", "aria-labelledby": "first-title" },
      h("div", { class: "first-head" }, h("h2", { id: "first-title" }, "Create your first database"), h("p", { class: "muted" }, "Pick an engine. It’s ready in about a minute.")),
      h("div", { class: "engine-picks" }, ENGINES.map(([key, title, text]) =>
        h("button", { type: "button", class: "engine-pick", onclick: () => pick(key) },
          engineLogo(key),
          h("span", { class: "stack" }, h("strong", null, title), h("small", null, text)),
          icon("arrow"))))),
    h("ol", { class: "how-it-works", "aria-label": "How it works" },
      [["db", "Create", "Choose an engine and a size."], ["link", "Connect", "Copy a ready-made snippet."], ["history", "Relax", "Backups run every day."]].map(([symbol, title, text], i) =>
        h("li", null, h("span", { class: "how-icon" }, icon(symbol)), h("span", null, h("small", null, `Step ${i + 1}`), h("strong", null, title), h("span", { class: "muted" }, text))))));
}

export function dashboardView() {
  const hero = h("div", { class: "dash-hero" });
  const body = h("div");
  const el = h("div", null, hero, body);

  function render() {
    const dbs = state.instances, snapshots = state.backups?.kinds?.manual, host = state.host, now = Date.now();
    const trouble = dbs?.filter(needsAttention).length || 0, up = dbs?.filter(isRunning).length || 0;
    const summary = !dbs ? [h("span", null, "Loading…")]
      : !dbs.length ? [h("span", null, "Welcome to OpenRDS.")]
        : trouble ? [h("span", { class: "dot critical" }), h("span", null, `${plural(trouble, "database")} ${trouble === 1 ? "needs" : "need"} attention`)]
          : up === dbs.length ? [h("span", { class: "dot good" }), h("span", null, dbs.length === 1 ? "Your database is running" : `All ${dbs.length} databases are running`)]
            : [h("span", { class: "dot neutral" }), h("span", null, `${up} of ${plural(dbs.length, "database")} running`)];
    hero.replaceChildren(
      h("div", null, h("p", { class: "kicker" }, "Dashboard"), h("h1", null, greeting(state.me)), h("p", { class: "summary" }, summary)));

    if (!dbs) { body.replaceChildren(h("div", { class: "panel" }, empty("db", "Loading your databases…", ""))); return; }
    if (!dbs.length) { body.replaceChildren(firstRun()); return; }

    const sorted = [...dbs].sort((a, b) => needsAttention(b) - needsAttention(a) || a.name.localeCompare(b.name));
    const cards = h("section", { "aria-labelledby": "dash-dbs" },
      h("div", { class: "section-head" }, h("h2", { id: "dash-dbs" }, "Your databases"), h("a", { href: "#/databases" }, `View all ${dbs.length}`)),
      h("div", { class: "db-cards" }, sorted.slice(0, CARDS).map(d => databaseCard(d, host)),
        can("operator") && dbs.length < CARDS ? h("a", { class: "db-card add", href: "#/databases/new" }, icon("plus"), "Create database") : null));

    const list = recommendations(dbs, now, host);
    const attention = panel("Needs attention", { counter: list.length || null },
      list.length ? h("ul", { class: "attention" }, list.slice(0, 4).map(r => h("li", { class: r.tone },
        icon(r.tone === "critical" ? "error" : r.tone === "warn" ? "alert" : "info"),
        h("div", null, h("strong", null, r.title), h("p", { class: "muted" }, r.detail)),
        can("operator") || r.href.endsWith("/logs") || r.href === "#/settings/account" ? h("a", { class: "btn small", href: r.href }, r.action) : null)))
        : h("div", { class: "all-good" }, icon("ok"), h("div", null, h("strong", null, "All clear"), h("p", { class: "muted" }, "Nothing needs you."))));

    const scheduled = dbs.filter(d => d.backupRetentionDays).length;
    const row = (symbol, label, value, href) => h("a", { class: "res-row", href }, icon(symbol), h("span", null, label), h("strong", null, value), icon("chevron-right"));
    const live = dbs.filter(isLive);
    const cpu = live.reduce((n, d) => n + (d.cpus || 0), 0), mem = live.reduce((n, d) => n + (d.memoryMiB || 0), 0) * 1048576;
    const line = (label, value, share) => h("div", { class: "cap-line" }, h("div", null, h("span", null, label), h("strong", null, value)), bar(share));
    const resources = panel("Resources", {},
      h("div", { class: "res-list" },
        row("db", "Databases", `${up} of ${dbs.length} running`, "#/databases"),
        row("camera", "Snapshots", snapshots ? `${snapshots.count.toLocaleString()} · ${bytes(snapshots.bytes)}` : "—", "#/backups/snapshots"),
        row("history", "Automated backups", `${scheduled} of ${dbs.length} on`, "#/backups/schedules"),
        row("cloud", "Backup storage", state.storage?.enabled ? `${state.storage.copied} copied${state.storage.encryption ? " · encrypted" : ""}` : "Off", "#/settings/backup-storage"),
        (state.servers || []).length > 1 ? row("host", "Servers", `${state.servers.filter(s => s.reachable).length} of ${state.servers.length} reachable`, "#/servers") : null),
      (state.servers || []).length > 1 ? h("div", { class: "cap" }, state.servers.filter(s => s.info).map(s =>
        line(`${s.name} memory`, `${bytes(s.allocatedMemoryMiB * 1048576)} of ${bytes(s.info.memoryBytes)}`, s.allocatedMemoryMiB * 1048576 / s.info.memoryBytes)))
      : host ? h("div", { class: "cap" },
        line("Memory limits", `${bytes(mem)} of ${bytes(host.memoryBytes)}`, mem / host.memoryBytes),
        line("CPU limits", `${Number(cpu.toFixed(2))} of ${host.cpus} vCPU`, cpu / host.cpus)) : null);

    // One line per action: its outcome, or "started" while it still runs.
    const all = state.activity?.items || [];
    const key = (e) => `${e.name}|${e.action}|${e.actor}`; // newest first, so an outcome comes before its start
    const events = all.filter((e, i) => e.result !== "started" || !all.slice(0, i).some(x => x.result !== "started" && key(x) === key(e))).slice(0, 5);
    const activity = panel("Recent activity", { actions: [h("a", { class: "btn small ghost", href: "#/events" }, "View all")] },
      events.length ? h("ul", { class: "activity" }, events.map(e => h("li", { class: e.result },
        icon(e.result === "completed" ? "ok" : e.result === "failed" ? "error" : "pending"),
        h("div", null, h("strong", null, e.action),
          h("small", { class: "muted" }, e.kind ? e.name : h("a", { href: `#/databases/${e.name}` }, e.name),
            e.actor && e.actor !== "system" && e.actor !== e.name ? ` · ${e.actor}` : "", ` · ${ago(e.at, now)}`)))))
        : empty("bell", "Nothing yet", "Actions show up here."));

    body.replaceChildren(h("div", { class: "dash-main" }, cards, h("div", { class: "side-stack" }, attention, resources, activity)));
  }
  render();
  const stop = subscribe(render);
  return { el, title: "Dashboard", nav: "dashboard", crumbs: [["Dashboard"]], destroy: stop };
}
