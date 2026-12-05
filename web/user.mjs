// Settings → Users → one person: their account, two-factor sign-in, where
// they're signed in, their API tokens and what they did lately. Admins only.
import { h, icon, api, btn, menu, panel, keyValues, alertBox, empty, dataTable, avatar, when, ago, query, ROLES } from "./lib.mjs";
import { state, sync, can, go } from "./store.mjs";
import { roleCell, statusCell, resetLink, resetTwoFactor, accountActions } from "./users.mjs";
import { sessionsPanel } from "./account.mjs";
import { tokensPanel } from "./tokens.mjs";
import { scopePanel } from "./scope.mjs";

const OUTCOME = { success: ["good", "ok", "Succeeded"], failure: ["critical", "error", "Failed"], denied: ["warn", "lock", "Denied"] };
const RECENT = 8;

// The latest audit entries by the person, or about their account.
function activityPanel(u) {
  const first = u.name.split(/\s+/)[0];
  const ui = { about: false };
  const list = h("div", { class: "flush" }, empty("list", "Loading…", ""));
  const tabs = h("div", { class: "segmented", role: "group", "aria-label": "Entries" });
  const open = h("a", { class: "btn small ghost" }, "Open audit log");
  const el = panel("Recent activity", { description: "From the audit log.", actions: [tabs, open] }, list);
  async function load() {
    tabs.replaceChildren(...[[false, `By ${first}`], [true, "About the account"]].map(([about, label]) =>
      h("button", { type: "button", "aria-pressed": String(ui.about === about), onclick: () => { ui.about = about; load(); } }, label)));
    open.href = ui.about ? `#/settings/audit?q=${encodeURIComponent(u.username)}` : `#/settings/audit?actor=${encodeURIComponent(u.username)}`;
    let page;
    try { page = await api(`audit?${query({ [ui.about ? "target" : "actor"]: ui.about ? u.username : u.id, limit: RECENT })}`); }
    catch (err) { list.replaceChildren(empty("error", "Could not load the audit log", err.message)); return; }
    list.replaceChildren(page.items.length ? dataTable({ caption: "Recent activity", rows: page.items, sorted: true, columns: [
      { key: "at", label: "Time", value: e => h("span", { title: when(e.at) }, ago(e.at)) },
      { key: "action", label: "Action", value: e => h("div", { class: "stack" }, h("strong", null, e.action),
        ui.about ? h("small", null, `By ${e.actor || "someone not signed in"}`) : e.target && e.target !== u.username ? h("small", null, e.target) : null) },
      { key: "result", label: "Outcome", value: e => { const [tone, symbol, label] = OUTCOME[e.result] || ["neutral", "info", e.result]; return h("span", { class: `status ${tone}` }, icon(symbol), label); } },
      { key: "via", label: "Via", value: e => h("div", { class: "stack" }, h("span", null, e.token ? `${e.via} “${e.token}”` : e.via || "—"), h("small", null, e.ip || "")) },
      { key: "detail", label: "Detail", cls: "wrap", value: e => e.detail ? h("span", null, e.detail) : h("span", { class: "muted" }, "—") },
    ] }) : empty("list", ui.about ? "No changes to the account yet" : `${first} hasn’t done anything yet`, ""));
  }
  load();
  return el;
}

export async function userDetailView(id) {
  const crumbsOf = (name) => [["Users", "#/settings/users"], [name]];
  if (!can("admin")) {
    return { el: empty("key", "Administrators only", "Ask an admin to change accounts."), title: "User", nav: "users", crumbs: crumbsOf("User") };
  }
  let u, rules;
  try { [u, rules] = await Promise.all([api(`users/${id}`), api("security").catch(() => null)]); }
  catch (err) {
    return { el: empty(err.status === 404 ? "users" : "error", err.status === 404 ? "Account not found" : "Could not load the account", err.status === 404 ? "It may have been deleted." : err.message,
      h("a", { class: "btn", href: "#/settings/users" }, "All users")), title: "User", nav: "users", crumbs: crumbsOf("User") };
  }
  const el = h("div", { class: "stack-gap" });
  const self = state.me?.id === u.id;
  const reload = async () => {
    try { u = await api(`users/${id}`); } catch (err) { if (err.status === 404) { go("#/settings/users"); return; } }
    await sync();
    render();
  };
  const sessions = sessionsPanel({ path: `users/${id}/sessions`, end: (s) => `users/${id}/sessions/${s.id}`, who: u.name });
  const tokens = tokensPanel({ list: () => api(`users/${id}/tokens`), remove: (t) => `users/${id}/tokens/${t.id}`, own: false, who: u.name });
  const activity = activityPanel(u);

  function render() {
    const required = rules && (rules.settings.requireTwoFactor === "everyone" || (rules.settings.requireTwoFactor === "admins" && u.role === "admin"));
    const actions = self ? [h("a", { class: "btn", href: "#/settings/account" }, icon("key"), "Your account")] : [
      u.status === "invited" ? btn([icon("refresh"), "Resend invite"], () => resetLink(u, reload)) : null,
      menu("Manage", accountActions(u, { done: reload, deleted: async () => { await sync(); go("#/settings/users"); } }), { labelIcon: "settings" }),
    ];
    const head = h("div", { class: "page-head" },
      h("div", { class: "row" }, avatar(u.name, "large"), h("div", null, h("h1", null, u.name),
        h("p", { class: "muted" }, `${u.username} · ${ROLES[u.role]?.label || u.role}`))),
      h("div", { class: "page-actions" }, ...actions));
    const account = panel("Account", {}, keyValues([
      ["Role", self ? h("span", null, ROLES[u.role]?.label || u.role) : roleCell(u, reload)],
      ["Status", statusCell(u)],
      ["Created", h("span", { title: when(u.createdAt) }, ago(u.createdAt))],
      ["Last sign-in", u.lastLoginAt ? h("span", { title: when(u.lastLoginAt) }, ago(u.lastLoginAt)) : "Never"],
    ], "cols-2"), h("p", { class: "muted" }, ROLES[u.role]?.text || ""));
    const twoFactor = panel("Two-factor sign-in", {},
      u.twoFactor ? h("span", { class: "status good" }, icon("ok"), "On") : h("span", { class: "status neutral" }, icon("stopped"), "Off"),
      u.twoFactor ? h("p", { class: "muted" }, "A code from an authenticator app after the password.")
        : required ? alertBox(`Required for ${u.role === "admin" ? "admins" : "everyone"}. ${self ? "You set" : "They set"} it up at the next sign-in.`, "warn")
          : h("p", { class: "muted" }, self ? "Turn it on under Account." : "Only they can turn it on, from their account page."),
      u.twoFactor && !self ? h("div", { class: "row" }, btn([icon("shield"), "Reset"], () => resetTwoFactor(u, reload), "small")) : null,
      u.twoFactor && !self ? h("p", { class: "hint" }, "For a lost phone and lost recovery codes.") : null);
    el.replaceChildren(...[head,
      self ? alertBox(h("span", null, "This is you. Change your own password and two-factor sign-in under ", h("a", { href: "#/settings/account" }, "Account"), "."), "info") : null,
      h("div", { class: "tab-grid" }, account, twoFactor),
      scopePanel(u, reload),
      sessions, tokens, activity].filter(Boolean));
  }
  render();
  return { el, title: u.name, nav: "users", crumbs: crumbsOf(u.name) };
}
