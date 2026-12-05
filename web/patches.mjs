// Engine builds and patches: what a database runs, what it can move to, and
// the engine images each server keeps up to date.
import { h, icon, api, toast, panel, dataTable, empty, alertBox, when, ago, btn } from "./lib.mjs";
import { can } from "./store.mjs";

// "PostgreSQL" from "PostgreSQL 18", without waiting for the engine catalog.
const titleOf = (d) => d.title || (d.engineLabel || d.engine || "").replace(/ \S+$/, "");

// "PostgreSQL 18.6": the release a build brings, or the major version when unknown.
export function buildName(d, b = d.build) {
  return b?.version ? `${titleOf(d)} ${b.version}` : d.engineLabel || titleOf(d);
}

export const builtOn = (b) => b?.builtAt ? new Date(b.builtAt).toLocaleDateString(undefined, { dateStyle: "medium" }) : "";

// "PostgreSQL 18.7", or "Rebuilt PostgreSQL 18.6 image" for the same release
// built again, as for fixes to the image's operating system.
export function patchName(d, p = d.patch) {
  if (!p) return "";
  return p.kind === "version" ? buildName(d, p.available) : `Rebuilt ${buildName(d, p.available)} image`;
}

// The same, inside a sentence.
export const patchPhrase = (d, p = d.patch) => p?.kind === "version" ? patchName(d, p) : `the rebuilt ${buildName(d, p?.available)} image`;

// "PostgreSQL 18.7 is ready." or "A rebuilt PostgreSQL 18.6 image is ready."
export function patchReady(d, p = d.patch) {
  if (!p) return "";
  return `${p.kind === "version" ? patchName(d, p) : `A rebuilt ${buildName(d, p.available)} image`} is ready.`;
}

// What the database runs now next to what the patch brings.
export function patchIntro(d, p = d.patch) {
  if (!p) return "";
  const built = d.build?.builtAt ? ` built ${builtOn(d.build)}` : "";
  if (p.kind === "version") return `${d.name} runs ${buildName(d)}${built ? `,${built}` : ""}. ${patchName(d, p)} was built ${builtOn(p.available)}.`;
  return `${d.name} runs the ${buildName(d)} image${built}. The rebuild from ${builtOn(p.available)} keeps ${buildName(d, p.available)} and brings fixes to the image’s operating system and libraries.`;
}

// When a patch applies by itself, or that it waits for someone.
export function patchWhen(d) {
  if (!d.patch) return "";
  if (!d.patch.scheduledAt) return "Waiting for you to apply it.";
  return Date.parse(d.patch.scheduledAt) <= Date.now() ? "Applies in the maintenance window open now." : `Applies ${when(d.patch.scheduledAt)}, in the maintenance window.`;
}

// Settings → Updates: the engine images each server keeps, and which
// databases run an older build.
export function enginePatchesPanel() {
  const wrap = h("div", null, panel("Engine patches", {}, empty("spinner", "Loading…", "")));
  let closed = false, timer = 0;

  async function load(background = true) {
    clearTimeout(timer);
    try {
      const v = await api("patches", { background });
      if (closed) return;
      render(v);
      if (v.checking) timer = setTimeout(load, 2000);
    } catch (err) {
      if (!closed) wrap.replaceChildren(panel("Engine patches", {}, alertBox(err.message, "error")));
    }
  }

  async function checkNow(b) {
    b.disabled = true;
    try {
      render(await api("patches/check", { method: "POST" }));
      timer = setTimeout(load, 2000);
    } catch (err) {
      toast(err.message, "error");
      b.disabled = false;
    }
  }

  function databaseLine(img, db) {
    const d = { ...db, title: img.title };
    const link = h("a", { href: `#/databases/${db.name}/configuration` }, db.name);
    if (!db.patch) return h("span", { class: "row tight" }, link, h("small", { class: "muted" }, db.build ? `${buildName(d)} · up to date` : "build unknown"));
    return h("span", { class: "row tight" }, link,
      h("small", { class: "patch-note" }, icon("download"), h("span", null, `${buildName(d)} → ${patchName(d)}`)),
      h("small", { class: "muted" }, !db.patch.scheduledAt ? "you apply it" : Date.parse(db.patch.scheduledAt) <= Date.now() ? "applies in the open window" : `applies ${when(db.patch.scheduledAt)}`));
  }

  function render(v) {
    const multi = v.servers.length > 1;
    const rows = v.servers.flatMap(s => s.images.map(img => ({ ...img, server: s.name, key: `${s.id} ${img.image}` })));
    const checked = v.servers.map(s => s.checkedAt).filter(Boolean).sort().at(-1);
    const behind = rows.reduce((n, r) => n + r.databases.filter(db => db.patch).length, 0);
    const check = can("admin") ? btn([icon("refresh"), h("span", null, v.checking ? "Checking…" : "Check for patches")], checkNow, "small") : null;
    if (check) check.disabled = v.checking;
    const description = v.checking ? "Downloading the engine images your databases use…"
      : `${checked ? `Checked ${ago(checked)}` : "Not checked yet"}. Each server downloads its engine images once a day; a database moves to a newer build only when a patch applies.`;
    const problems = v.servers.filter(s => s.error).map(s => alertBox(`${multi ? `${s.name}: ` : ""}${s.error}`, "warn"));
    const table = rows.length ? dataTable({ caption: "Engine images", rows, columns: [
      multi ? { key: "server", label: "Server", value: r => r.server } : null,
      { key: "image", label: "Image", value: r => h("code", null, r.image) },
      { key: "latest", label: "Newest build", value: r => r.latest
        ? h("div", { class: "stack" }, h("strong", null, buildName({ title: r.title }, r.latest)), h("small", null, `Built ${builtOn(r.latest)}`))
        : h("span", { class: "muted" }, "Not checked") },
      { key: "databases", label: "Databases", cls: "wrap", value: r => h("div", { class: "stack" }, r.databases.map(db => databaseLine(r, db))) },
    ].filter(Boolean) }) : empty("db", "No databases yet", "Their engine images show here.");
    wrap.replaceChildren(panel("Engine patches", { counter: behind || null, description, actions: [check].filter(Boolean) }, ...problems, table));
  }

  load(false);
  return { el: wrap, destroy() { closed = true; clearTimeout(timer); } };
}

// A sentence about the replicas a patch goes through first.
export function replicasFirst(names) {
  return names.length ? `Its read ${names.length === 1 ? "replica goes" : "replicas go"} first: ${names.join(", ")}.` : "";
}
