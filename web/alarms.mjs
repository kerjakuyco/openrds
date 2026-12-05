// Settings → Alarms: metric alarms, like CloudWatch alarms on RDS metrics.
// An alarm fires when a metric's average over a span stays above its
// threshold, and resolves when it falls back. Everyone sees the alarms and
// what fires now; admins change them.
import { h, icon, btn, api, toast, modal, panel, dataTable, empty, alertBox, ago, when, menu, chip, nextId, plural, percent } from "./lib.mjs";
import { state, can } from "./store.mjs";
import { field, select } from "./forms.mjs";

// scope: which databases have the metric; minutes and threshold: what a new alarm starts with.
export const METRICS = [
  { key: "cpu", label: "CPU", unit: "%", what: "Percent of its CPU limit, or of the server’s CPUs without one.", scope: "", threshold: 90, minutes: 10 },
  { key: "memory", label: "Memory", unit: "%", what: "Percent of its memory limit, or of the server’s memory without one.", scope: "", threshold: 90, minutes: 10 },
  { key: "connections", label: "Connections", unit: "%", what: "Percent of the connections the engine allows: max_connections, or maxclients for Valkey.", scope: "", threshold: 80, minutes: 5 },
  { key: "replicaLag", label: "Replica lag", unit: "s", what: "How far a read replica is behind its source. Only read replicas have it.", scope: "Read replicas", threshold: 60, minutes: 5 },
  { key: "disk", label: "Data volume", unit: "%", what: "Percent of its data volume in use, read every 5 minutes. Only databases with a disk size have it.", scope: "Databases with a disk size", threshold: 85, minutes: 5 },
  { key: "longQuery", label: "Long-running statement", unit: "s", what: "How long the longest running statement has run. PostgreSQL and MySQL have it.", scope: "PostgreSQL and MySQL", threshold: 1800, minutes: 1 },
  { key: "diskSpace", label: "Disk space", unit: "%", what: "How full each server disk is: system disks and disks you added. Checked every 5 minutes.", scope: "", threshold: 85, minutes: 5, disks: true },
];
const metricOf = (key) => METRICS.find(m => m.key === key) || { key, label: key, unit: "%", what: "", scope: "", threshold: 90, minutes: 10 };
const SPANS = [1, 5, 10, 15, 30, 60, 120, 360, 720, 1440];
const SEVERITIES = [["warning", "Warning"], ["critical", "Critical"]];

export function secondsLabel(s) {
  if (s < 90) return `${Math.round(s)} s`;
  if (s < 5400) return `${Math.round(s / 60)} min`;
  return `${Math.round(s / 360) / 10} h`;
}
export const alarmValue = (a) => metricOf(a.metric).unit === "s" ? secondsLabel(a.value) : percent(a.value);
export const alarmTone = (a) => a.severity === "critical" ? "critical" : "warn";
const spanLabel = (n) => n % 60 === 0 ? plural(n / 60, "hour") : plural(n, "minute");

function scopeCell(a) {
  const parts = [...(a.databases || []).map(n => h("a", { class: "tag-chip", href: `#/databases/${n}` }, n)),
    ...Object.entries(a.tags || {}).map(([k, v]) => h("span", { class: "tag-chip" }, v ? `${k}: ${v}` : k))];
  const metric = metricOf(a.metric);
  if (metric.disks) return h("span", null, "All server disks");
  return h("div", { class: "stack" },
    parts.length ? h("span", { class: "tag-chips" }, parts) : h("span", null, "All databases"),
    metric.scope ? h("small", null, metric.scope) : null);
}

function stateCell(a) {
  if (!a.enabled) return h("span", { class: "status neutral" }, icon("stopped"), "Off");
  if (a.firing) return h("span", { class: `status ${alarmTone(a)}` }, icon("bell"), `Firing on ${plural(a.firing, metricOf(a.metric).disks ? "disk" : "database")}`);
  return h("span", { class: "status good" }, icon("ok"), "OK");
}

// The threshold in the unit people think in: percent, seconds or minutes.
function thresholdField(metric, value) {
  const number = h("input", { type: "number", class: "num", step: "any", min: "1", required: true });
  const unit = select([["s", "seconds"], ["min", "minutes"]], "s", { "aria-label": "Unit" });
  const percentSign = h("span", { class: "unit" }, "%");
  const wrap = field("Threshold", number, { hint: "It fires above this." });
  const row = h("div", { class: "row tight threshold" });
  number.replaceWith(row);
  row.append(number, unit, percentSign);
  wrap.set = (key, v) => {
    const seconds = metricOf(key).unit === "s";
    unit.hidden = !seconds;
    percentSign.hidden = seconds;
    number.max = seconds ? "" : "100";
    if (v === undefined) return;
    if (seconds && v >= 120 && v % 60 === 0) { unit.value = "min"; number.value = String(v / 60); }
    else { unit.value = "s"; number.value = String(v); }
  };
  wrap.read = () => Number(number.value) * (!unit.hidden && unit.value === "min" ? 60 : 1);
  wrap.set(metric, value);
  return wrap;
}

function alarmForm(current) {
  const metric = select(METRICS.map(m => [m.key, m.label]), current?.metric || "cpu");
  const about = h("p", { class: "hint" });
  const threshold = thresholdField(current?.metric || "cpu", current?.threshold ?? 90);
  const spans = SPANS.includes(current?.minutes) || !current ? SPANS : [...SPANS, current.minutes].sort((a, b) => a - b);
  const minutes = select(spans.map(n => [n, spanLabel(n)]), current?.minutes || 10);
  const severity = select(SEVERITIES, current?.severity || "warning");
  const enabled = h("input", { type: "checkbox", class: "switch", role: "switch", checked: current ? current.enabled : true, id: nextId("alarm-on") });
  let scope = current?.databases?.length ? "databases" : Object.keys(current?.tags || {}).length ? "tags" : "all";
  const scopeName = nextId("scope");
  const radios = [["all", "All databases"], ["tags", "Databases with tags"], ["databases", "Chosen databases"]].map(([value, label]) => {
    const input = h("input", { type: "radio", name: scopeName, value, checked: value === scope, id: nextId("scope") });
    input.addEventListener("change", () => { scope = value; show(); });
    return h("label", { class: "check inline", for: input.id }, input, h("span", null, label));
  });
  const watch = h("fieldset", { class: "scope-choice" }, h("legend", { class: "field-label" }, "Watch"), h("div", { class: "row" }, radios));
  const tags = h("input", { type: "text", spellcheck: "false", autocomplete: "off", placeholder: "env=prod, team=shop",
    value: Object.entries(current?.tags || {}).map(([k, v]) => `${k}=${v}`).join(", ") });
  const tagsField = field("Tags", tags, { hint: "Databases with all of these tags. Separate them with commas." });
  const names = (state.instances || []).map(d => d.name).sort();
  for (const n of current?.databases || []) if (!names.includes(n)) names.push(n);
  const boxes = names.map(n => {
    const input = h("input", { type: "checkbox", value: n, checked: (current?.databases || []).includes(n), id: nextId("alarm-db") });
    return h("label", { class: "check inline", for: input.id }, input, h("span", null, n));
  });
  const picker = h("fieldset", { class: "pick-list" }, h("legend", { class: "sr-only" }, "Databases"),
    boxes.length ? boxes : h("p", { class: "muted" }, "No databases yet."));
  const show = () => {
    about.textContent = metricOf(metric.value).what;
    threshold.set(metric.value);
    const disks = Boolean(metricOf(metric.value).disks);
    watch.hidden = disks;
    tagsField.hidden = disks || scope !== "tags";
    picker.hidden = disks || scope !== "databases";
  };
  // A new alarm starts from the metric's usual threshold and span.
  metric.addEventListener("change", () => {
    const m = metricOf(metric.value);
    threshold.set(metric.value, m.threshold);
    if (!current) minutes.value = String(m.minutes);
    show();
  });
  show();
  const metricField = field("Metric", metric);
  metricField.append(about);
  const el = h("div", { class: "stack-gap" },
    metricField,
    h("div", { class: "form-grid" },
      threshold,
      field("Averaged over", minutes, { hint: "Short spikes don’t fire it." })),
    field("Severity", severity, { hint: "Critical alerts show in red." }),
    watch,
    tagsField, picker,
    h("label", { class: "check", for: enabled.id }, enabled, h("span", null, h("strong", null, "On"), h("small", null, "Turn it off to keep the alarm without it firing."))));
  const read = () => {
    const parsed = {};
    if (scope === "tags") {
      for (const part of tags.value.split(",").map(s => s.trim()).filter(Boolean)) {
        const [k, ...v] = part.split("=");
        parsed[k.trim()] = v.join("=").trim();
      }
      if (!Object.keys(parsed).length) throw new Error("Enter at least one tag, such as env=prod.");
    }
    if (metricOf(metric.value).disks) return { metric: metric.value, threshold: threshold.read(), minutes: Number(minutes.value), severity: severity.value, enabled: enabled.checked, databases: [], tags: {} };
    const chosen = scope === "databases" ? boxes.map(b => b.querySelector("input")).filter(i => i.checked).map(i => i.value) : [];
    if (scope === "databases" && !chosen.length) throw new Error("Choose at least one database.");
    return { metric: metric.value, threshold: threshold.read(), minutes: Number(minutes.value), severity: severity.value, enabled: enabled.checked, databases: chosen, tags: parsed };
  };
  return { el, read };
}

function editAlarm(current, onChange) {
  const form = alarmForm(current);
  modal({
    title: current ? "Edit alarm" : "Add alarm", kicker: current ? current.title : "", confirm: current ? "Save" : "Add alarm", wide: true,
    body: form.el,
    run: async () => {
      const body = form.read();
      if (current) await api(`alarms/${current.id}`, { method: "PATCH", body });
      else await api("alarms", { method: "POST", body });
      toast(current ? "Alarm saved." : "Alarm added.", "success");
      onChange();
    },
  });
}

function deleteAlarm(a, onChange) {
  modal({
    title: "Delete this alarm?", kicker: a.title, confirm: "Delete", tone: "danger",
    body: h("p", { class: "muted" }, a.firing ? "It stops firing now, without a resolved message." : "Databases stop being watched for this."),
    run: async () => {
      await api(`alarms/${a.id}`, { method: "DELETE" });
      toast("Alarm deleted.", "success");
      onChange();
    },
  });
}

async function setEnabled(a, on, onChange) {
  try {
    await api(`alarms/${a.id}`, { method: "PATCH", body: { enabled: on } });
    toast(on ? `${a.title}: on.` : `${a.title}: off.`, "success");
  } catch (err) { toast(err.message, "error"); }
  onChange();
}

export function alarmsView() {
  const admin = can("admin");
  const body = h("div", { class: "stack-gap" }, panel("Alarms", {}, empty("bell", "Loading…", "")));
  const el = h("div", null,
    h("div", { class: "page-head" }, h("div", null, h("h1", null, "Alarms"),
      h("p", { class: "muted" }, "Get told when a database runs hot or a disk fills up. An alarm fires when a metric’s average stays above its threshold, and resolves when it falls back."))),
    body);
  let seq = 0, shown = "";

  // A background refresh leaves the page alone when nothing changed, or while
  // someone has a menu open or works in the table, so it doesn't vanish under them.
  async function load(background = false) {
    const id = ++seq;
    try {
      const v = await api("alarms", { background });
      if (id !== seq) return;
      const sig = JSON.stringify(v);
      if (background && (sig === shown || el.querySelector('[aria-expanded="true"]') || body.contains(document.activeElement))) return;
      shown = sig;
      render(v);
    } catch (err) {
      if (id === seq && !background) body.replaceChildren(alertBox(err.message, "error"));
    }
  }

  function render(v) {
    const add = admin ? btn([icon("plus"), "Add alarm"], () => editAlarm(null, load), "primary small") : null;
    const restore = admin && v.missingRecommended ? btn([icon("restore"), `Restore recommended (${v.missingRecommended})`], async (b) => {
      b.disabled = true;
      try { const next = await api("alarms/recommended", { method: "POST" }); shown = JSON.stringify(next); render(next); toast("Recommended alarms are back.", "success"); }
      catch (err) { toast(err.message, "error"); b.disabled = false; }
    }, "small") : null;
    const firing = v.firing.length ? panel("Firing now", { counter: v.firing.length, description: "Each resolves on its own once the metric falls back." },
      dataTable({ caption: "Alarms firing now", rows: v.firing, columns: [
        { key: "database", label: "Database or disk", value: f => h("a", { href: f.disk ? `#/servers/${f.disk.split("/")[0]}/disks` : `#/databases/${f.database}/monitoring` }, h("strong", null, f.database)) },
        { key: "title", label: "Alarm", cls: "wrap", value: f => h("span", { class: `status ${alarmTone(f)}` }, icon("bell"), f.title) },
        { key: "value", label: "Average", value: f => alarmValue(f) },
        { key: "since", label: "Since", value: f => h("span", { title: when(f.since) }, ago(f.since)) },
      ] })) : null;
    const notice = admin && !v.notified && v.rules.some(a => a.enabled)
      ? alertBox("No notification channel receives alarms, so they show only here, on the dashboard and in Events. ", "info", h("a", { href: "#/settings/notifications" }, "Set up notifications"))
      : null;
    const rules = panel("Alarms", { counter: v.rules.length || null, description: "They watch every database they apply to, new ones too.", actions: [restore, add].filter(Boolean) },
      v.rules.length ? dataTable({ caption: "Alarms", rows: v.rules, columns: [
        { key: "title", label: "Alarm", cls: "wrap", value: a => h("div", { class: "stack" }, h("strong", null, a.title), h("small", null, `Averaged over ${spanLabel(a.minutes)}`)) },
        { key: "scope", label: "Watches", cls: "wrap", value: scopeCell },
        { key: "severity", label: "Severity", value: a => chip(a.severity === "critical" ? "Critical" : "Warning", a.severity === "critical" ? "critical" : "warn") },
        { key: "state", label: "State", value: stateCell },
        admin ? { key: "actions", label: h("span", { class: "sr-only" }, "Actions"), cls: "actions", value: a => {
          const on = h("input", { type: "checkbox", class: "switch", role: "switch", checked: a.enabled, "aria-label": `${a.title}: on` });
          on.addEventListener("change", () => { on.disabled = true; setEnabled(a, on.checked, load); });
          return h("div", { class: "cell-actions" }, on,
            menu("", [
              { label: "Edit", icon: "edit", run: () => editAlarm(a, load) },
              { label: "Delete", icon: "trash", danger: true, run: () => deleteAlarm(a, load) },
            ], { cls: "small ghost icon-only", labelIcon: "more", chevron: false, ariaLabel: `More actions for ${a.title}` }));
        } } : null,
      ].filter(Boolean) }) : empty("bell", "No alarms", "Nothing watches your databases’ metrics.", ...[restore, add].filter(Boolean)));
    body.replaceChildren(...[firing, notice, rules].filter(Boolean));
  }

  load();
  return {
    el, title: "Alarms", nav: "alarms", crumbs: [["Alarms"]],
    // The inventory refreshes every 15 seconds; firing alarms come with it.
    update(changed) { if (changed.has("instances")) load(true); },
  };
}
