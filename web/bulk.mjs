// Several databases at once: select rows in the list, then start, stop,
// reboot, snapshot or tag them. Each database is its own request, a few at a
// time, so the audit log and access rules see every one. Deleting stays one
// database at a time.
import { h, icon, api, btn, menu, modal, alertBox, engineLogo, isLive, isRunning, plural, toast, nextId } from "./lib.mjs";
import { state, sync, track, instance } from "./store.mjs";
import { scoped, reaches } from "./scope.mjs";

const AT_ONCE = 3;
const MAX_TAGS = 50;
const TAG_KEY = /^[\p{L}\p{N} _.:/=+\-@]{1,128}$/u;
const TAG_VALUE = /^[\p{L}\p{N} _.:/=+\-@]{0,256}$/u;

const post = (path, body) => api(path, { method: "POST", body });
const busy = (d) => d.busy ? "Busy with another operation" : "";
const myScope = () => state.me?.role !== "admin" && scoped(state.me?.scope) ? state.me.scope : null;
const dbs = (n) => plural(n, "database");

const ACTIONS = {
  start: {
    label: "Start", icon: "play", skip: d => busy(d) || (isLive(d) ? "Already running" : ""),
    run: d => post(`instances/${d.name}/start`),
    title: n => `Start ${dbs(n)}?`, note: "Each one takes about a minute.", confirm: n => `Start ${dbs(n)}`,
    progress: n => `Starting ${dbs(n)}`, working: "Starting…", finished: "Running", summary: n => `${dbs(n)} started.`,
  },
  stop: {
    label: "Stop", icon: "stop", skip: d => busy(d) || (!isLive(d) ? "Not running" : ""),
    run: d => post(`instances/${d.name}/stop`),
    title: n => `Stop ${dbs(n)}?`, note: "Connections close. Data stays. Backups pause until you start them.", confirm: n => `Stop ${dbs(n)}`,
    progress: n => `Stopping ${dbs(n)}`, working: "Stopping…", finished: "Stopped", summary: n => `${dbs(n)} stopped.`,
  },
  reboot: {
    label: "Reboot", icon: "reboot", skip: d => busy(d) || (!isLive(d) ? "Not running" : ""),
    run: d => post(`instances/${d.name}/reboot`),
    title: n => `Reboot ${dbs(n)}?`, note: "Each one is back in about a minute. Clients reconnect, and pending changes apply.", confirm: n => `Reboot ${dbs(n)}`,
    progress: n => `Rebooting ${dbs(n)}`, working: "Rebooting…", finished: "Rebooted", summary: n => `${dbs(n)} rebooted.`,
  },
  snapshot: {
    label: "Snapshot", icon: "camera", skip: d => busy(d) || (!isRunning(d) ? "Not running" : ""),
    run: d => post(`instances/${d.name}/backups`),
    title: n => `Take ${plural(n, "snapshot")}?`, note: "One snapshot of each database, kept until you delete it.", confirm: n => `Take ${plural(n, "snapshot")}`,
    progress: n => `Taking ${plural(n, "snapshot")}`, working: "Saving…", finished: "Saved", summary: n => `${plural(n, "snapshot")} saved.`,
  },
};

// Up to limit at a time, in order.
async function pool(items, work, limit) {
  let next = 0;
  const lane = async () => { while (next < items.length) await work(items[next++]); };
  await Promise.all(Array.from({ length: Math.min(limit, items.length) }, lane));
}

const row = (d, ...end) => h("li", null, engineLogo(d.engine, "small"), h("span", { class: "stack" }, h("strong", null, d.name), h("small", null, d.engineLabel)), ...end);
const nameList = (list) => h("ul", { class: "bulk-list" }, list.map(d => row(d)));

// "Skipped: web (not running), cache (busy with another operation)."
function skippedNote(list, why) {
  if (!list.length) return null;
  return alertBox(h("span", null, `Skipped ${list.length === 1 ? "one" : list.length}: `,
    list.map((d, i) => [i ? ", " : "", h("strong", null, d.name), ` (${why(d).toLowerCase()})`]), "."), "info");
}

// Runs one action on each database and shows how it goes. The selection
// clears as it starts; failed ones come back so they can be tried again.
function runBulk(a, list, hooks) {
  const items = list.map(d => {
    const at = h("span", { class: "bulk-state" });
    return { d, at, li: row(d, at) };
  });
  const summary = h("p", { class: "bulk-summary", role: "status" });
  const fill = h("span", { class: "progress-fill" });
  const bar = h("div", { class: "progress", role: "progressbar", "aria-label": a.progress(list.length), "aria-valuemin": "0", "aria-valuemax": String(list.length) }, fill);
  const failed = [];
  let ok = 0, finished = false;
  const set = (item, tone, symbol, text, detail = "") => item.at.replaceChildren(
    h("span", { class: `status ${tone}` }, icon(symbol, `icon${symbol === "spinner" ? " spin" : ""}`), text), detail ? h("small", null, detail) : "");
  items.forEach(item => set(item, "neutral", "clock", "Waiting"));
  const tell = () => {
    const n = ok + failed.length;
    fill.style.width = `${(n / list.length) * 100}%`;
    fill.classList.toggle("failing", failed.length > 0);
    bar.setAttribute("aria-valuenow", String(n));
    summary.textContent = !finished ? `${n} of ${list.length} done${failed.length ? ` · ${failed.length} failed` : ""}. You can close this: it carries on.`
      : failed.length ? `${ok} done, ${failed.length} failed. Failed ones stay selected.` : `All done.`;
  };
  tell();
  const dlg = modal({
    title: a.progress(list.length), kicker: "Bulk action", confirm: "Close", cancel: null,
    body: [h("div", { class: "bulk-meter" }, bar, summary), h("ul", { class: "bulk-list bulk-progress" }, items.map(i => i.li))],
    run: async () => {},
  });
  const work = async (item) => {
    set(item, "info", "spinner", a.working);
    try {
      await a.run(item.d);
      ok++;
      set(item, "good", "ok", a.finished);
    } catch (err) {
      failed.push(item.d.name);
      set(item, "critical", "error", "Failed", err.message);
    }
    tell();
    sync();
  };
  hooks.begin?.();
  const batch = pool(items, work, AT_ONCE).then(() => {
    finished = true;
    tell();
    if (dlg.open) dlg.querySelector(".modal-foot button[type=submit]")?.focus();
    if (!failed.length) toast(a.summary(ok), "success");
    else toast(`${ok ? `${a.summary(ok)} ` : ""}Failed: ${failed.slice(0, 3).join(", ")}${failed.length > 3 ? ` and ${failed.length - 3} more` : ""}.`, ok ? "warn" : "error");
    hooks.end?.(failed);
  });
  track(a.progress(list.length), batch, { success: false });
}

function confirmBulk(kind, list, hooks) {
  const a = ACTIONS[kind];
  const ready = list.filter(d => !a.skip(d)), skipped = list.filter(d => a.skip(d));
  modal({
    title: a.title(ready.length), kicker: `${dbs(list.length)} selected`, confirm: a.confirm(ready.length),
    body: [h("p", { class: "muted" }, a.note), nameList(ready), skippedNote(skipped, a.skip),
      ready.length > AT_ONCE ? h("p", { class: "hint" }, `${AT_ONCE} at a time.`) : null],
    run: async () => { runBulk(a, ready, hooks); },
  });
}

// ---------- tags

// Why a database can't take a tag change: busy, or it would leave the
// person's access.
function tagBlock(d, next) {
  const scope = myScope();
  return busy(d) || (scope && !reaches(scope, { name: d.name, tags: next, server: d.server || "local" }) ? "Would leave your access" : "");
}

function addTag(list, hooks) {
  const known = state.instances || [];
  const keys = h("datalist", { id: nextId("bulk-keys") }, [...new Set(known.flatMap(d => Object.keys(d.tags || {})))].sort().map(k => h("option", { value: k })));
  const values = h("datalist", { id: nextId("bulk-values") }, [...new Set(known.flatMap(d => Object.values(d.tags || {})))].sort().map(v => h("option", { value: v })));
  const key = h("input", { type: "text", id: nextId("bulk-key"), maxlength: "128", list: keys.id, placeholder: "env", spellcheck: "false", autocomplete: "off", required: true });
  const value = h("input", { type: "text", id: nextId("bulk-value"), maxlength: "256", list: values.id, placeholder: "staging", spellcheck: "false", autocomplete: "off" });
  const result = h("div", { class: "bulk-plan" });
  const plan = () => {
    const k = key.value.trim(), v = value.value.trim();
    const why = (d) => {
      const tags = d.tags || {};
      if (Object.hasOwn(tags, k) && tags[k] === v) return "Already tagged";
      if (!Object.hasOwn(tags, k) && Object.keys(tags).length >= MAX_TAGS) return `Has ${MAX_TAGS} tags`;
      return tagBlock(d, { ...tags, [k]: v });
    };
    return { k, v, why, ready: list.filter(d => !why(d)), skipped: list.filter(d => why(d)) };
  };
  const show = () => {
    const p = plan();
    if (!p.k) { result.replaceChildren(nameList(list)); return; }
    const replaced = p.ready.filter(d => Object.hasOwn(d.tags || {}, p.k));
    result.replaceChildren(...[
      p.ready.length ? alertBox(h("span", null, `Adds `, h("strong", null, p.v ? `${p.k}=${p.v}` : p.k), ` to ${dbs(p.ready.length)}.`,
        replaced.length ? ` Replaces the current value on ${replaced.map(d => `${d.name} (${d.tags[p.k] || "empty"})`).join(", ")}.` : ""), "info")
        : alertBox("Nothing to change.", "warn"),
      skippedNote(p.skipped, p.why)].filter(Boolean));
  };
  key.addEventListener("input", show);
  value.addEventListener("input", show);
  show();
  modal({
    title: `Tag ${dbs(list.length)}`, kicker: "Bulk action", confirm: "Add tag",
    body: [
      h("div", { class: "form-grid" },
        h("div", { class: "field" }, h("label", { class: "field-label", for: key.id }, "Key"), key),
        h("div", { class: "field" }, h("label", { class: "field-label", for: value.id }, "Value"), value)),
      result, keys, values,
    ],
    run: async () => {
      const p = plan();
      if (!TAG_KEY.test(p.k) || !TAG_VALUE.test(p.v)) throw new Error("Tag keys have 1–128 characters and values up to 256: letters, digits, spaces and _ . : / = + - @.");
      if (!p.ready.length) throw new Error("Nothing to change: every selected database has that tag or is skipped.");
      runBulk({
        run: d => post(`instances/${d.name}/modify`, { tags: { ...(instance(d.name) || d).tags, [p.k]: p.v } }),
        progress: n => `Tagging ${dbs(n)} ${p.k}=${p.v}`, working: "Saving…", finished: "Tagged", summary: n => `Tagged ${dbs(n)} ${p.k}=${p.v}.`,
      }, p.ready, hooks);
    },
  });
  key.focus();
}

function removeTag(list, hooks) {
  const counts = new Map();
  for (const d of list) for (const k of Object.keys(d.tags || {})) counts.set(k, (counts.get(k) || 0) + 1);
  const keys = [...counts.keys()].sort();
  const pick = h("select", { id: nextId("bulk-untag") }, keys.map(k => h("option", { value: k }, `${k} · on ${dbs(counts.get(k))}`)));
  const result = h("div", { class: "bulk-plan" });
  const plan = () => {
    const k = pick.value;
    const why = (d) => {
      if (!Object.hasOwn(d.tags || {}, k)) return "Doesn’t have it";
      const next = { ...d.tags };
      delete next[k];
      return tagBlock(d, next);
    };
    return { k, why, ready: list.filter(d => !why(d)), skipped: list.filter(d => why(d)) };
  };
  const show = () => {
    const p = plan();
    result.replaceChildren(...[p.ready.length ? nameList(p.ready) : alertBox("Nothing to change.", "warn"), skippedNote(p.skipped, p.why)].filter(Boolean));
  };
  pick.addEventListener("change", show);
  show();
  modal({
    title: `Remove a tag from ${dbs(list.length)}`, kicker: "Bulk action", confirm: "Remove tag",
    body: [h("div", { class: "field" }, h("label", { class: "field-label", for: pick.id }, "Tag"), pick), result],
    run: async () => {
      const p = plan();
      if (!p.ready.length) throw new Error("None of the selected databases can lose that tag.");
      runBulk({
        run: d => {
          const tags = { ...(instance(d.name) || d).tags };
          delete tags[p.k];
          return post(`instances/${d.name}/modify`, { tags });
        },
        progress: n => `Removing ${p.k} from ${dbs(n)}`, working: "Saving…", finished: "Removed", summary: n => `Removed ${p.k} from ${dbs(n)}.`,
      }, p.ready, hooks);
    },
  });
}

// ---------- the bar above the list

// The selected databases and what can be done to them. hidden counts the
// selected ones the filters hide.
export function bulkBar(list, { hidden = 0, clear, ...hooks }) {
  const action = (kind) => {
    const a = ACTIONS[kind], n = list.filter(d => !a.skip(d)).length;
    const b = btn([icon(a.icon), a.label, n && n < list.length ? h("span", { class: "seg-count" }, String(n)) : null], () => confirmBulk(kind, list, hooks), "small",
      { title: n ? `${a.label} ${dbs(n)}` : `None of them can ${a.label.toLowerCase()} now` });
    b.disabled = !n;
    return b;
  };
  const tagged = list.some(d => Object.keys(d.tags || {}).length);
  return h("div", { class: "bulk-bar", role: "region", "aria-label": "Selected databases" },
    h("p", { class: "bulk-count" }, h("strong", null, `${list.length} selected`), hidden ? h("small", null, `${hidden} hidden by filters`) : null),
    h("div", { class: "bulk-actions" }, action("start"), action("stop"), action("reboot"), action("snapshot"),
      menu("Tags", [
        { label: "Add tag…", icon: "tag", run: () => addTag(list, hooks) },
        { label: "Remove tag…", icon: "trash", disabled: !tagged, reason: tagged ? "" : "None of them has tags", run: () => removeTag(list, hooks) },
      ], { cls: "small", labelIcon: "tag", up: matchMedia("(max-width: 760px)").matches })), // on phones the bar sits at the bottom
    btn([icon("close"), "Clear"], clear, "small ghost", { "aria-label": "Clear selection" }));
}

