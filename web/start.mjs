// Getting started: a checklist that ticks itself off from what OpenRDS sees.
// The next step stands out with its button; the rest wait below it.
import { h, icon, btn, panel } from "./lib.mjs";
import { state, can, subscribe } from "./store.mjs";

const flag = (key) => { try { return localStorage.getItem(key) === "1"; } catch { return false; } };
const setFlag = (key, on) => { try { on ? localStorage.setItem(key, "1") : localStorage.removeItem(key); } catch { /* private mode */ } };
export const markDownloaded = () => setFlag("openrds-downloaded", true);

export function steps() {
  const dbs = state.instances || [];
  const first = [...dbs].sort((a, b) => a.name.localeCompare(b.name))[0];
  const unprotected = dbs.find(d => !d.backupRetentionDays);
  const list = [];
  if (state.me?.token && state.users && !state.users.length) {
    list.push({ id: "account", icon: "key", title: "Create your admin account", done: false, href: "#/settings/account",
      text: "Sign in as yourself, not with the API key.", action: "Create account" });
  }
  list.push(
    { id: "create", icon: "db", title: "Create a database", done: dbs.length > 0, href: "#/databases/new", action: "Create database",
      text: "PostgreSQL, MySQL or Valkey, ready in a minute." },
    { id: "connect", icon: "link", title: "Connect your app", done: flag("openrds-connected"), href: first ? `#/databases/${first.name}` : "#/databases/new", action: "Show me how",
      text: "Copy a ready-made snippet for your language." },
    { id: "backups", icon: "history", title: "Turn on automated backups", done: dbs.length > 0 && !unprotected, href: unprotected ? `#/databases/${unprotected.name}/modify` : "#/backups/schedules", action: "Set a schedule",
      text: "Choose how often, and how long to keep them." },
    { id: "offsite", icon: "cloud", title: "Keep a copy off the server", done: flag("openrds-downloaded") || Boolean(state.storage?.enabled), href: "#/settings/backup-storage", action: "Connect storage",
      text: "Copy backups to S3-compatible storage." },
  );
  if (can("admin") && !state.me?.token) {
    list.push({ id: "team", icon: "users", title: "Invite your team", done: (state.users?.length || 0) > 1, href: "#/settings/users", action: "Invite people",
      text: "Everyone gets their own sign-in." });
  }
  return list;
}

export const remaining = () => steps().filter(s => !s.done).length;
export const dismissed = () => flag("openrds-start-dismissed");
export const hideStart = () => { setFlag("openrds-start-dismissed", true); window.dispatchEvent(new Event("openrds:start")); };

const showStart = () => { setFlag("openrds-start-dismissed", false); window.dispatchEvent(new Event("openrds:start")); };

function progress(list) {
  const done = list.filter(s => s.done).length;
  const fill = h("span", { class: "progress-fill" });
  fill.style.width = `${Math.round(done / list.length * 100)}%`;
  return h("div", { class: "start-progress" },
    h("span", { class: "start-count" }, h("strong", null, String(done)), ` of ${list.length} done`),
    h("span", { class: "progress", role: "progressbar", "aria-valuemin": "0", "aria-valuemax": String(list.length), "aria-valuenow": String(done), "aria-label": "Getting started progress" }, fill));
}

// Steps a viewer can still do themselves: they can't create or change databases.
const canDo = (s) => can("operator") || ["connect", "offsite", "account"].includes(s.id);

export function startView() {
  const body = h("div", { class: "stack-gap" });
  const hide = btn("Hide from sidebar", () => { hideStart(); render(); }, "");
  const show = btn("Show in sidebar", () => { showStart(); render(); }, "");
  function render() {
    const list = steps();
    const next = list.find(s => !s.done && canDo(s));
    const card = h("section", { class: "panel start-panel", "aria-label": "Your steps" }, progress(list));
    if (next) {
      card.append(h("div", { class: "start-next" },
        h("span", { class: "start-icon", "aria-hidden": "true" }, icon(next.icon)),
        h("div", { class: "start-next-text" }, h("p", { class: "kicker" }, "Next step"), h("h2", null, next.title), h("p", { class: "muted" }, next.text)),
        h("a", { class: "btn primary", href: next.href }, next.action, icon("arrow"))));
    } else {
      card.append(h("div", { class: "start-next done" },
        h("span", { class: "start-icon", "aria-hidden": "true" }, icon("check")),
        h("div", { class: "start-next-text" }, h("h2", null, list.every(s => s.done) ? "You’re all set" : "Nothing left for you"),
          h("p", { class: "muted" }, list.every(s => s.done) ? "Your databases are backed up, and your team can sign in." : "An operator or admin can finish the rest."))));
    }
    card.append(h("ol", { class: "start-steps" }, list.filter(s => s !== next).map(s => h("li", { class: s.done ? "done" : "" },
      h("span", { class: "check-mark", "aria-hidden": "true" }, s.done ? icon("check") : String(list.indexOf(s) + 1)),
      h("div", { class: "start-step-text" }, h("strong", null, s.title, s.done ? h("span", { class: "sr-only" }, " (done)") : null), s.done ? null : h("p", { class: "muted" }, s.text)),
      s.done ? h("span", { class: "start-done" }, "Done") : canDo(s) ? h("a", { class: "btn small", href: s.href }, s.action) : null))));
    body.replaceChildren(card,
      panel("Good to know", {}, h("ul", { class: "start-facts" }, FACTS.map(([symbol, title, text]) => h("li", null,
        h("span", { class: "fact-icon", "aria-hidden": "true" }, icon(symbol)), h("div", null, h("strong", null, title), h("p", { class: "muted" }, text)))))));
    hide.hidden = dismissed();
    show.hidden = !dismissed();
  }
  render();
  const stop = subscribe(render);
  const head = h("div", { class: "page-head" }, h("div", null, h("h1", null, "Getting started"), h("p", { class: "muted" }, "A few steps to a database you can rely on.")),
    h("div", { class: "page-actions" }, hide, show));
  return { el: h("div", { class: "start-page" }, head, body), title: "Getting started", nav: "start", crumbs: [["Getting started"]], destroy: stop };
}

const FACTS = [
  ["lock", "Private by default", "Databases answer only on this server until you turn on public or private access."],
  ["camera", "Snapshots stay", "Automated backups expire. Snapshots you take stay until you delete them."],
  ["shield", "Deletion protection", "Blocks deleting a database until you turn it off."],
  ["users", "Roles", "Admins manage everything, operators run databases, viewers look."],
];
