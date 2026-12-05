// Disks: the storage of one server. Its system disk, the disks OpenRDS
// formatted or took over, and volumes attached at the provider that nothing
// uses yet. Databases keep their data on one of them, chosen when they are
// created and changed with a move.
import { h, icon, btn, api, toast, modal, panel, empty, alertBox, bytes, plural, ago, nextId, menu, meter } from "./lib.mjs";
import { state, subscribe, sync, can } from "./store.mjs";

const STATES = {
  ready: ["good", "ok", "Ready"],
  unmounted: ["warn", "alert", "Not mounted"],
  missing: ["critical", "error", "Not attached"],
  conflict: ["critical", "error", "Needs attention"],
  unknown: ["neutral", "pending", "Checking"],
};
export function diskStatus(state) {
  const [tone, symbol, label] = STATES[state] || STATES.unknown;
  return h("span", { class: `status ${tone}` }, icon(symbol), label);
}
export const diskLabel = (name) => name || "the system disk";

// ---------- choosing a disk, for the forms that place data

// The places a database's data can go on a server, as choice cards: its
// system disk and each disk OpenRDS uses there. "system" stands for the
// system disk, since a card needs a value.
export function diskOptions(server, { except = null } = {}) {
  if (!server) return [];
  const free = (d) => d.sizeBytes ? `${bytes(d.freeBytes)} free of ${bytes(d.sizeBytes)}` : "";
  const list = [{ value: "system", title: "System disk", detail: server.systemDisk ? free(server.systemDisk) : "Docker’s own disk", free: server.systemDisk?.freeBytes ?? -1 }];
  for (const d of server.disks || []) {
    const usable = d.state === "ready" || d.state === "unknown";
    list.push({ value: d.id, title: d.name, detail: d.state === "ready" ? free(d) : (STATES[d.state] || STATES.unknown)[2], free: d.freeBytes ?? -1,
      disabled: !usable, reason: usable ? "" : "Fix it on the Disks page" });
  }
  return list.filter(o => o.value !== except);
}

// The card to start with: the usable place with the most free space.
export function roomiest(options) {
  const usable = options.filter(o => !o.disabled);
  return usable.reduce((best, o) => o.free > best.free ? o : best, usable[0] || { value: "system" }).value;
}

// "system" back to the API's empty disk.
export const diskValue = (choice) => choice && choice !== "system" ? choice : "";

// The same as a select, for the smaller forms. Hidden while the server has
// only its system disk; value() is then undefined, for the API's default.
export function diskPicker(hint = "The disk that keeps its data.") {
  const control = h("select", { id: nextId("disk") });
  const el = h("div", { class: "field" }, h("label", { class: "field-label", for: control.id }, "Storage location"), control, h("p", { class: "hint" }, hint));
  return {
    el,
    show(server, preferred = null) {
      const options = diskOptions(server);
      const pick = options.some(o => o.value === preferred && !o.disabled) ? preferred : roomiest(options);
      control.replaceChildren(...options.map(o => h("option", { value: o.value, disabled: o.disabled, selected: o.value === pick }, o.detail ? `${o.title} · ${o.detail}` : o.title)));
      el.hidden = options.length < 2;
    },
    value: () => el.hidden ? undefined : diskValue(control.value),
    label: () => control.selectedOptions[0]?.textContent.split(" · ")[0] || "",
  };
}

// ---------- the page

// Erasing is formatting, with the device named.
const MODES = { format: "format", keep: "keep", adopt: "adopt", erase: "format" };

function field(label, control, hint = "") {
  control.id ||= nextId("disk");
  return h("div", { class: "field" }, h("label", { class: "field-label", for: control.id }, label), control, hint ? h("p", { class: "hint" }, hint) : null);
}

function nameInput(value = "") {
  return h("input", { type: "text", value, maxlength: "40", spellcheck: "false", autocomplete: "off", placeholder: "orders-data" });
}

// Add a device the server has: format it, keep its files, or use it where it
// is mounted. Erasing a device with something on it needs its name typed.
// A name to start from: the provider's, or the next free disk-N.
function suggestName(c, taken) {
  if (c.suggestedName && !taken.has(c.suggestedName.toLowerCase())) return c.suggestedName;
  let n = 1;
  while (taken.has(`disk-${n}`)) n++;
  return `disk-${n}`;
}

function addDisk(server, c, mode, reload, taken) {
  const name = nameInput(suggestName(c, taken));
  const where = mode === "adopt" ? c.mount : "/mnt/openrds";
  const mounts = h("li", null, h("strong", null, "Mounts it "), "at ", h("code", null, where), ", also after a restart.");
  const text = {
    format: [h("li", null, h("strong", null, "Formats it. "), "It’s empty, so nothing is lost."), mounts],
    erase: [h("li", null, h("strong", null, "Formats it. ")), mounts],
    keep: [h("li", null, h("strong", null, "Keeps its files. ")), mounts],
    adopt: [h("li", null, h("strong", null, "Leaves it mounted "), "at ", h("code", null, where), ", with its files."),
      h("li", null, h("strong", null, "Mounting stays yours. "), "Keep it in /etc/fstab so it mounts after a restart.")],
  }[mode];
  const title = { format: `Format ${c.device}`, erase: `Erase ${c.device}`, keep: `Add ${c.device}`, adopt: `Add ${c.mount}` }[mode];
  modal({
    title, kicker: server.name, confirm: { format: "Format and add", erase: "Erase and add", keep: "Add disk", adopt: "Add disk" }[mode],
    tone: mode === "erase" ? "danger" : "primary", typed: mode === "erase" ? c.device : "",
    body: [
      h("p", { class: "muted" }, [c.model, bytes(c.sizeBytes)].filter(Boolean).join(" · ")),
      mode === "erase" ? alertBox(`Everything on ${c.device} is deleted${c.fsType ? `, including its ${c.fsType} files` : ""}. This can’t be undone.`, "error") : null,
      field("Name", name, "To tell disks apart."),
      h("ul", { class: "plain-list" }, text,
        h("li", null, h("strong", null, "Then use it. "), "Pick it when you create a database, or move one to it.")),
    ],
    run: async () => {
      if (!name.value.trim()) throw new Error("Give the disk a name.");
      const d = await api(`servers/${server.id}/disks`, { method: "POST", body: { device: c.device, name: name.value.trim(), mode: MODES[mode], erase: mode === "erase" ? c.device : "" } });
      toast(`${d.name} is ready for databases.`, "success");
      await reload(true);
      sync();
    },
  });
}

function renameDisk(d, reload) {
  const name = nameInput(d.name);
  modal({
    title: `Rename ${d.name}`, kicker: "Disks", confirm: "Save",
    body: [field("Name", name)],
    run: async () => {
      await api(`disks/${d.id}`, { method: "PUT", body: { name: name.value.trim() } });
      toast("Saved.", "success");
      await reload();
      sync();
    },
  });
}

function growDisk(d, reload) {
  modal({
    title: `Grow ${d.name}?`, kicker: "Disks", confirm: "Grow",
    body: [h("p", null, `From ${bytes(d.sizeBytes)} to ${bytes(d.deviceBytes)}, the volume’s new size.`),
      h("p", { class: "muted" }, "Databases keep running.")],
    run: async () => {
      const r = await api(`disks/${d.id}/grow`, { method: "POST" });
      toast(r.afterBytes > r.beforeBytes ? `${d.name} grew from ${bytes(r.beforeBytes)} to ${bytes(r.afterBytes)}.` : `${d.name} already uses its whole volume.`, "success");
      await reload(true);
      sync();
    },
  });
}

async function mountDisk(d, reload) {
  try {
    await api(`disks/${d.id}/mount`, { method: "POST" });
    toast(`${d.name} is mounted.`, "success");
  } catch (err) { toast(err.message, "error"); }
  await reload(true);
  sync();
}

function releaseDisk(d, reload) {
  modal({
    title: `Stop using ${d.name}?`, kicker: "Disks", confirm: "Stop using", tone: "danger",
    body: [h("p", null, d.managed ? "OpenRDS unmounts it. Its files stay." : `OpenRDS stops using it. It stays mounted at ${d.path}.`),
      h("p", { class: "muted" }, d.managed ? "Then you can detach it at your provider." : "Its files stay.")],
    run: async () => {
      await api(`disks/${d.id}`, { method: "DELETE" });
      toast(`OpenRDS no longer uses ${d.name}.`, "success");
      await reload(true);
      sync();
    },
  });
}

function databaseLinks(names = [], moving = []) {
  if (!names.length && !moving.length) return h("span", { class: "muted" }, "No databases yet");
  return h("div", { class: "disk-dbs" },
    names.map(n => h("a", { class: "tag-chip", href: `#/databases/${n}` }, n)),
    moving.map(n => h("a", { class: "tag-chip pending", href: `#/databases/${n}/configuration`, title: `${n} moves here in its maintenance window` }, icon("clock"), `${n} · moving here`)));
}

function usage(d) {
  if (!d.sizeBytes) return null;
  const used = d.sizeBytes - d.freeBytes;
  return h("div", { class: "disk-usage" },
    h("div", { class: "disk-usage-head" }, h("span", null, `${bytes(used)} used`), h("strong", null, `${bytes(d.freeBytes)} free of ${bytes(d.sizeBytes)}`)),
    meter(used, d.sizeBytes, `${bytes(used)} of ${bytes(d.sizeBytes)} used`));
}

function systemCard(v) {
  const s = v.system;
  return h("article", { class: "disk-card system", "aria-label": "System disk" },
    h("header", { class: "disk-head" },
      h("span", { class: "disk-icon", "aria-hidden": "true" }, icon("host")),
      h("div", { class: "stack" }, h("h3", null, "System disk"),
        h("small", null, ["Docker’s own disk", s.device].filter(Boolean).join(" · "))),
      h("div", { class: "disk-head-end" }, diskStatus("ready"))),
    usage(s),
    h("footer", { class: "disk-foot" }, databaseLinks(s.databases)));
}

function diskCard(d, reload) {
  const admin = can("admin");
  const busy = d.databases.length > 0 || (d.moving || []).length > 0;
  const actions = admin ? menu("", [
    { label: "Rename", icon: "edit", run: () => renameDisk(d, reload) },
    { label: "Stop using", icon: "trash", danger: true, disabled: busy, reason: busy ? "Move its databases first" : "", run: () => releaseDisk(d, reload) },
  ], { cls: "icon-only small ghost", labelIcon: "more", chevron: false, ariaLabel: `Actions for ${d.name}` }) : null;
  const notes = [];
  if (d.state === "ready" && d.growable) {
    notes.push(alertBox(`The volume grew to ${bytes(d.deviceBytes)}. OpenRDS grows the disk within 5 minutes.`, "info",
      admin ? h("div", { class: "row tight disk-note-actions" }, btn("Grow now", () => growDisk(d, reload), "small primary")) : null));
  }
  if (d.state !== "ready" && d.state !== "unknown") {
    notes.push(alertBox(d.problem || "OpenRDS can’t use it right now.", d.state === "unmounted" ? "warn" : "error",
      admin && d.state === "unmounted" && d.managed ? h("div", { class: "row tight disk-note-actions" }, btn("Mount now", (b) => { b.disabled = true; mountDisk(d, reload); }, "small primary")) : null));
  }
  const where = [d.model, d.device].filter(Boolean);
  return h("article", { class: `disk-card${d.state === "ready" || d.state === "unknown" ? "" : " down"}`, "aria-label": d.name },
    h("header", { class: "disk-head" },
      h("span", { class: "disk-icon", "aria-hidden": "true" }, icon("disk")),
      h("div", { class: "stack" }, h("h3", null, d.name, d.managed ? null : h("span", { class: "chip neutral" }, "Mounted by you")),
        h("small", null, where.join(" · "))),
      h("div", { class: "disk-head-end" }, diskStatus(d.state), actions)),
    usage(d), ...notes,
    h("footer", { class: "disk-foot" }, databaseLinks(d.databases, d.moving)));
}

const ACTIONS = {
  format: ["Format and add", "primary"],
  keep: ["Add, keep files", ""],
  adopt: ["Add as is", ""],
  erase: ["Erase and add", "danger"],
};

function foundRow(server, c, reload, taken) {
  const what = c.mount ? `Mounted at ${c.mount}` : c.fsType ? `${c.fsType}${c.label ? ` “${c.label}”` : ""}` : c.kind === "partition" ? "Empty partition" : "Empty";
  const actions = can("admin") ? c.actions.map(a => btn(ACTIONS[a][0], () => addDisk(server, c, a, reload, taken), `small ${ACTIONS[a][1]}`.trim())) : [];
  return h("li", { class: `disk-found${c.actions.length ? "" : " unusable"}` },
    h("span", { class: "disk-icon", "aria-hidden": "true" }, icon("disk")),
    h("div", { class: "stack" },
      h("strong", null, c.device, h("span", { class: "muted" }, ` · ${bytes(c.sizeBytes)}`)),
      h("small", null, [c.model, what, c.mount && c.freeBytes ? `${bytes(c.freeBytes)} free` : ""].filter(Boolean).join(" · ")),
      c.note ? h("small", { class: c.actions.length ? "muted" : "reason" }, c.note) : null),
    actions.length ? h("div", { class: "row tight disk-found-actions" }, actions) : null);
}

function howTo() {
  return panel("Add more storage", { description: "Most providers sell volumes you can attach to a server." },
    h("ol", { class: "disk-steps" },
      h("li", null, h("strong", null, "Attach a volume. "), "Buy one at your provider and attach it to this server. Don’t format it."),
      h("li", null, h("strong", null, "Check again. "), "It shows under Found on this server."),
      h("li", null, h("strong", null, "Format and add. "), "New databases can use it, and you can move others to it.")),
    h("p", { class: "muted" }, h("strong", null, "Need a bigger disk? "), "Resize its volume at your provider. OpenRDS grows the disk, and databases keep running."));
}

export async function disksView(serverID) {
  const server = () => (state.servers || []).find(s => s.id === serverID);
  if (!state.servers) await sync();
  if (!server()) {
    return { el: empty("search", "Server not found", "It may have been removed.", h("a", { class: "btn", href: "#/servers" }, "Back to servers")), title: "Not found", nav: "servers", crumbs: [["Servers", "#/servers"], ["Not found"]] };
  }
  const summary = h("p", { class: "muted fleet-summary" });
  const check = btn([icon("refresh"), "Check again"], async (b) => {
    b.disabled = true;
    try { await load(true); } finally { b.disabled = false; }
  }, "small");
  const head = h("div", { class: "page-head" }, h("div", null, h("h1", null, "Disks"), summary), h("div", { class: "page-actions" }, check));
  const body = h("div", { class: "stack-gap" }, h("p", { class: "muted" }, "Checking the server’s disks…"));
  const el = h("div", { class: "stack-gap" }, head, body);
  let view = null, timer = null, gone = false;

  function render() {
    const s = server();
    if (!view || !s) return;
    const disks = view.disks || [], found = view.found || [];
    summary.textContent = [s.name, plural(disks.length + (view.system ? 1 : 0), "disk"), view.checkedAt ? `checked ${ago(view.checkedAt)}` : ""].filter(Boolean).join(" · ");
    const usable = found.filter(c => c.actions.length);
    body.replaceChildren(
      view.problem ? alertBox(view.problem, "error") : "",
      !view.bootMounts && disks.some(d => d.managed) ? alertBox("This server doesn’t use systemd. After a restart, OpenRDS mounts its disks, then starts their databases.", "info") : "",
      panel("Disks", { counter: disks.length + (view.system ? 1 : 0), description: "Where this server’s databases keep their data." },
        h("div", { class: "disk-grid flush" }, view.system ? systemCard(view) : null, ...disks.map(d => diskCard(d, load)))),
      panel("Found on this server", { counter: usable.length, description: "Attached disks that nothing uses yet." },
        found.length ? h("ul", { class: "disk-found-list flush" }, found.map(c => foundRow(s, c, load, new Set(disks.map(d => d.name.toLowerCase())))))
          : empty("disk", "Nothing new found", "Attach a volume at your provider, then select Check again.")),
      can("admin") ? howTo() : "");
  }

  async function load(fresh = false) {
    try {
      view = await api(`servers/${serverID}/disks${fresh ? "?fresh=1" : ""}`, { background: !fresh });
    } catch (err) {
      if (gone) return;
      if (!view) body.replaceChildren(alertBox(err.message, "error"));
      else toast(err.message, "error");
      return;
    }
    if (!gone) render();
  }

  await load();
  timer = setInterval(() => { if (!document.querySelector("dialog[open]")) load(); }, 30000);
  const stop = subscribe(changed => { if (changed.has("servers") || changed.has("instances")) render(); });
  return {
    el, title: `Disks · ${server().name}`, nav: "servers", crumbs: [["Servers", "#/servers"], [server().name, "#/servers"], ["Disks"]],
    destroy: () => { gone = true; clearInterval(timer); stop(); },
  };
}

// The storage of a server, for its card on the Servers page.
export function diskSummary(s) {
  const list = [s.systemDisk && { ...s.systemDisk, name: "System disk" }, ...(s.disks || [])].filter(Boolean);
  const rows = list.map(d => h("div", { class: "srv-disk" },
    h("span", { class: "srv-disk-name" }, d.name),
    d.state === "ready" && d.sizeBytes ? [meter(d.sizeBytes - d.freeBytes, d.sizeBytes, `${bytes(d.freeBytes)} free of ${bytes(d.sizeBytes)}`), h("small", null, `${bytes(d.freeBytes)} free`)]
      : diskStatus(d.state)));
  return h("div", { class: "srv-disks" },
    h("div", { class: "srv-disks-head" }, h("span", null, "Storage"), h("a", { href: `#/servers/${s.id}/disks` }, list.length > 1 || !can("admin") ? "Disks" : "Add disks", icon("chevron-right"))),
    rows.length ? rows : h("small", { class: "muted" }, "Checking…"));
}

