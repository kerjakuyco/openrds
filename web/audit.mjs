// Settings → Audit log: every sign-in, change and password reveal, with who
// did it and from where. The server keeps it for the retention period; the
// newest 20,000 entries show here and an export has them all. Admins only.
import { h, icon, api, btn, dataTable, empty, panel, when, ago, query, serverPager, menu, modal, keyValues, alertBox, ensureConfirmed, toast, plural, ROLES } from "./lib.mjs";
import { can, subscribe } from "./store.mjs";

const PAGE = 50;
const ui = { actor: "", result: "", q: "", days: "", offset: 0 };
const RESULTS = [["", "All outcomes"], ["success", "Succeeded"], ["failure", "Failed"], ["denied", "Denied"]];
const PERIODS = [["", "Any time"], ["1", "Last 24 hours"], ["7", "Last 7 days"], ["30", "Last 30 days"], ["90", "Last 90 days"]];
const OUTCOME = { success: ["good", "ok", "Succeeded"], failure: ["critical", "error", "Failed"], denied: ["warn", "lock", "Denied"] };

// "Chrome on macOS", named as the sessions list names browsers.
const BROWSERS = [["Edg/", "Edge"], ["OPR/", "Opera"], ["Firefox/", "Firefox"], ["Chrome/", "Chrome"], ["Safari/", "Safari"],
  ["curl/", "curl"], ["python-requests", "Python"], ["Python-urllib", "Python"], ["Go-http-client", "Go"]];
const SYSTEMS = [["iPhone", "iPhone"], ["iPad", "iPad"], ["Android", "Android"], ["Mac OS X", "macOS"], ["Macintosh", "macOS"],
  ["Windows", "Windows"], ["CrOS", "ChromeOS"], ["Linux", "Linux"]];
function deviceOf(agent) {
  const browser = BROWSERS.find(([token]) => agent.includes(token))?.[1] || "A browser";
  const system = SYSTEMS.find(([token]) => agent.includes(token))?.[1];
  return system ? `${browser} on ${system}` : browser;
}

const keptFor = (days) => days % 365 === 0 ? plural(days / 365, "year") : plural(days, "day");
const outcome = (result) => {
  const [tone, symbol, label] = OUTCOME[result] || ["neutral", "info", result];
  return h("span", { class: `status ${tone}` }, icon(symbol), label);
};
// A request path may wrap before a slash rather than in the middle of a word.
const pathBreaks = (path) => path.split(/(?=\/)/).flatMap((part, i) => i ? [h("wbr"), part] : [part]);
const options = (list, value) => list.map(([v, label]) => h("option", { value: v, selected: v === value }, label));
// The period slides: "last 7 days" counts back from each read.
const filters = () => ({ actor: ui.actor, result: ui.result, q: ui.q,
  since: ui.days ? new Date(Date.now() - Number(ui.days) * 86400000).toISOString() : "" });

// Downloads are sensitive: the password is asked for before the browser
// leaves for the file, since a download can't show the dialog.
async function download(format) {
  try { await ensureConfirmed(); }
  catch (err) { if (err.code !== "cancelled") toast(err.message, "error"); return; }
  location.href = `/api/audit/export?${query({ format, ...filters() })}`;
}

async function verify() {
  let c;
  try { c = await api("audit/verify"); }
  catch (err) { toast(err.message, "error", { title: "Could not check the log" }); return; }
  modal({
    title: c.ok ? "The log is intact" : "The log was changed", kicker: "Audit log", confirm: "Done", cancel: "",
    body: [
      c.ok ? alertBox("No entry was changed or removed.", "success")
        : alertBox(c.problem, "error", h("p", null, "Compare it with an earlier export. Check who can access the server.")),
      keyValues([["Entries", c.entries.toLocaleString()], ["Months", c.files.toLocaleString()],
        ["Oldest", c.from ? when(c.from) : "—"], ["Newest", c.to ? when(c.to) : "—"]], "cols-2"),
    ],
  });
}

// params: a filter to open with, from a link such as a person's page.
export function auditView(params = new URLSearchParams()) {
  const title = "Audit log", meta = { title, nav: "audit", crumbs: [[title]] };
  if (params.has("actor") || params.has("q")) Object.assign(ui, { actor: params.get("actor") || "", q: params.get("q") || "", result: "", days: "", offset: 0 });
  const subtitle = h("p", { class: "muted" }, "Who did what, and from where.");
  if (!can("admin")) {
    return { ...meta, el: h("div", { class: "stack-gap" }, h("div", { class: "page-head" }, h("div", null, h("h1", null, title), subtitle)),
      panel(title, {}, empty("key", "Admins only", "Ask an admin for the audit log."))) };
  }
  const actorSel = h("select", { "aria-label": "Filter by person" });
  const resultSel = h("select", { "aria-label": "Filter by outcome" }, options(RESULTS, ui.result));
  const periodSel = h("select", { "aria-label": "Filter by time" }, options(PERIODS, ui.days));
  const search = h("input", { type: "search", id: "search", value: ui.q, placeholder: "Filter by action, target or address", "aria-label": "Filter the audit log", autocomplete: "off" });
  let typing = 0;
  actorSel.addEventListener("change", () => { ui.actor = actorSel.value; refilter(); });
  resultSel.addEventListener("change", () => { ui.result = resultSel.value; refilter(); });
  periodSel.addEventListener("change", () => { ui.days = periodSel.value; refilter(); });
  search.addEventListener("input", () => {
    clearTimeout(typing);
    typing = setTimeout(() => { ui.q = search.value.trim(); refilter(); }, 250);
  });
  const count = h("span", { class: "counter" });
  const list = h("div", { id: "audit-list" });
  const pages = h("div");
  const note = h("p", { class: "hint table-note", hidden: true });
  const exportMenu = menu("Export", [
    { label: "CSV, for spreadsheets", icon: "table", run: () => download("csv") },
    { label: "JSON Lines, as stored", icon: "download", run: () => download("json") },
  ], { labelIcon: "download" });
  const el = h("div", null,
    h("div", { class: "page-head" }, h("div", null, h("h1", null, title), subtitle),
      h("div", { class: "page-actions" }, btn([icon("shield"), "Check integrity"], verify), exportMenu)),
    h("section", { class: "panel" },
      h("header", { class: "panel-head" }, h("div", null, h("h2", null, "Entries", count))),
      h("div", { class: "toolbar" }, h("label", { class: "search" }, icon("search"), search, h("kbd", null, "/")), actorSel, resultSel, periodSel),
      list, pages, note));

  let page = null, seq = 0, failed = "";
  function refilter() {
    ui.offset = 0;
    page = null;
    failed = "";
    render();
    load();
  }
  // background: the page following new entries, which doesn't count as using the console.
  async function load(background = false) {
    const mine = ++seq;
    try {
      const next = await api(`audit?${query({ ...filters(), offset: ui.offset, limit: PAGE })}`, { background });
      if (mine !== seq) return;
      page = next;
      failed = "";
      if (page.offset > 0 && page.offset >= page.total) { ui.offset = Math.max(0, Math.floor((page.total - 1) / PAGE) * PAGE); load(); return; }
    } catch (err) {
      if (mine !== seq || background) return;
      failed = err.message;
    }
    render();
  }

  function render() {
    if (!page) { list.replaceChildren(failed ? empty("error", "Could not load the audit log", failed) : empty("list", "Loading…", "")); pages.replaceChildren(); return; }
    const actors = ui.actor && !page.actors.includes(ui.actor) ? [...page.actors, ui.actor].sort() : page.actors;
    actorSel.replaceChildren(h("option", { value: "" }, "Everyone"), ...actors.map(a => h("option", { value: a, selected: a === ui.actor }, a)));
    subtitle.textContent = `Who did what, and from where. Kept for ${keptFor(page.retentionDays)}.`;
    const filtered = ui.actor || ui.result || ui.q || ui.days;
    count.textContent = filtered ? `${page.total.toLocaleString()} of ${page.count.toLocaleString()}` : page.count.toLocaleString();
    list.replaceChildren(page.items.length ? dataTable({ caption: "Audit log", rows: page.items, sorted: true, columns: [
      { key: "at", label: "Time", value: e => h("div", { class: "stack" }, h("span", null, when(e.at)), h("small", null, ago(e.at))) },
      { key: "actor", label: "Person", value: e => h("div", { class: "stack" },
        e.actor ? h("span", null, e.actor) : h("span", { class: "muted" }, "Not signed in"),
        h("small", null, [e.token ? `${e.via} “${e.token}”` : e.via, ROLES[e.role]?.label].filter(Boolean).join(" · "))) },
      { key: "action", label: "Action", cls: "shrink", value: e => h("div", { class: "stack" }, h("strong", null, e.action), e.target ? h("small", null, e.target) : null) },
      { key: "result", label: "Outcome", value: e => outcome(e.result) },
      { key: "from", label: "From", value: e => h("div", { class: "stack" }, h("span", null, e.ip || "—"),
        e.userAgent ? h("small", { title: e.userAgent }, deviceOf(e.userAgent)) : null) },
      { key: "detail", label: "Detail", cls: "wrap", value: e => e.detail || e.request ? h("div", { class: "stack" },
        e.detail ? h("span", null, e.detail) : null, e.request ? h("small", null, h("code", null, pathBreaks(e.request))) : null) : h("span", { class: "muted" }, "—") },
    ] }) : empty("list", page.count ? "No matching entries" : "Nothing recorded yet", page.count ? "Try another filter." : "Sign-ins and changes show up here."));
    pages.replaceChildren(serverPager(page, PAGE, (offset) => { ui.offset = offset; load(); list.scrollIntoView({ block: "nearest" }); }, "Audit log pages"));
    note.hidden = page.count < 20000;
    note.textContent = page.oldestAt ? `Showing entries since ${when(page.oldestAt)}. Export for older ones.` : "";
  }
  render();
  load();
  // New entries show up while the first page is open.
  const stop = subscribe(() => { if (ui.offset === 0) load(true); });
  return { ...meta, el, destroy: () => { stop(); clearTimeout(typing); } };
}
