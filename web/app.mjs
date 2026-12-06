// Sign-in, the workspace shell and the hash router.
import { h, icon, api, onUnauthorized, onConfirm, onEnroll, setAlert, empty, modal, ApiError } from "./lib.mjs";
import { state, sync, startPolling, reset, subscribe, operations, loadEngines, setMe, can, markEventsSeen } from "./store.mjs";
import { dashboardView } from "./dashboard.mjs";
import { databasesView } from "./databases.mjs";
import { instanceView } from "./instance.mjs";
import { createView, modifyView, restoreView } from "./forms.mjs";
import { backupsView } from "./backups.mjs";
import { storageView } from "./storage.mjs";
import { eventsView } from "./events.mjs";
import { usersView } from "./users.mjs";
import { userDetailView } from "./user.mjs";
import { notificationsView } from "./notifications.mjs";
import { alarmsView } from "./alarms.mjs";
import { accountView, passwordField } from "./account.mjs";
import { securityView } from "./policies.mjs";
import { auditView } from "./audit.mjs";
import { updatesView } from "./updates.mjs";
import { siteView } from "./site.mjs";
import { startView } from "./start.mjs";
import { inSettings, settingsSections } from "./settings-hub.mjs";
import { serversView } from "./servers.mjs";
import { disksView } from "./disks.mjs";
import { renderAuth, renderEnroll } from "./auth.mjs";
import { initNav } from "./nav.mjs";

const $ = (id) => document.getElementById(id);

// ---------- theme: light, dark, or follow the system

const THEME = "openrds-theme";
let theme = "system";
try { theme = localStorage.getItem(THEME) || "system"; } catch { /* private mode */ }
function setTheme(choice) {
  theme = ["light", "dark", "system"].includes(choice) ? choice : "system";
  if (theme === "system") delete document.documentElement.dataset.theme;
  else document.documentElement.dataset.theme = theme;
  try { localStorage.setItem(THEME, theme); } catch { /* private mode */ }
}
setTheme(theme);

// ---------- routes

const operatorOnly = (make) => (m) => can("operator") ? make(m)
  : { el: empty("key", "This needs the Operator role", "Viewers can’t change this. Ask an admin.", h("a", { class: "btn", href: "#/databases" }, "Back to databases")), title: "Not allowed", nav: "databases", crumbs: [["Not allowed"]] };

const ROUTES = [
  [/^\/?$|^\/dashboard$/, () => dashboardView()],
  [/^\/getting-started$/, () => startView()],
  [/^\/databases$/, () => databasesView()],
  [/^\/databases\/new$/, operatorOnly(() => createView())],
  [/^\/databases\/([a-z0-9-]+)\/modify$/, operatorOnly(m => modifyView(m[1]))],
  [/^\/databases\/([a-z0-9-]+)(?:\/([a-z]+))?$/, m => instanceView(m[1], m[2]), "instance"],
  [/^\/snapshots\/([a-f0-9]{32})\/restore$/, operatorOnly(m => restoreView(m[1]))],
  [/^\/backups(?:\/(snapshots|automated|schedules))?$/, m => backupsView(m[1] || "")],
  [/^\/servers$/, () => serversView()],
  [/^\/servers\/(local|s[0-9a-f]{8})\/disks$/, m => disksView(m[1])],
  [/^\/events$/, () => { markEventsSeen(); return eventsView(); }],
  [/^\/settings\/backup-storage$/, () => inSettings("storage", storageView())],
  [/^\/settings\/alarms$/, () => inSettings("alarms", alarmsView())],
  [/^\/settings\/notifications$/, () => inSettings("notifications", notificationsView())],
  [/^\/settings\/users$/, () => inSettings("users", usersView())],
  [/^\/settings\/users\/([a-f0-9]{8,64})$/, async m => inSettings("users", await userDetailView(m[1]))],
  [/^\/settings\/security$/, () => inSettings("security", securityView())],
  [/^\/settings\/audit(?:\?(.*))?$/, m => inSettings("audit", auditView(new URLSearchParams(m[1] || "")))],
  [/^\/settings\/updates$/, () => inSettings("updates", updatesView())],
  [/^\/settings\/domain$/, () => inSettings("domain", siteView())],
  [/^\/settings\/account$/, () => inSettings("account", accountView({ onIdentity }))],
];
const LEGACY = { overview: "/", databases: "/databases", backups: "/backups", activity: "/events",
  "/snapshots": "/backups/snapshots", "/automated-backups": "/backups/schedules",
  // Settings pages moved under #/settings.
  "/backup-storage": "/settings/backup-storage", "/notifications": "/settings/notifications", "/users": "/settings/users",
  "/security": "/settings/security", "/audit": "/settings/audit", "/updates": "/settings/updates", "/account": "/settings/account" };

// booting: signed in, with the first sync still on its way. A link followed
// then waits for it, so the page isn't drawn twice and a change typed in the
// first is kept.
let view = null, routeID = 0, booting = false;

function crumbs(list = []) {
  $("crumbs").replaceChildren(h("ol", null, h("li", null, h("a", { href: "#/" }, "OpenRDS")),
    list.map(([label, href], i) => h("li", null, href && i < list.length - 1 ? h("a", { href }, label) : h("span", { "aria-current": "page" }, label)))));
}

async function route() {
  const path = location.hash.replace(/^#/, "");
  if (path.startsWith("/invite/")) { showAuth("invite", { secret: path.slice(8) }); return; }
  if (!state.signedIn || booting) return;
  if (Object.hasOwn(LEGACY, path)) { location.replace(`#${LEGACY[path]}`); return; }
  if (path === "/settings") { location.replace(`#/settings/${settingsSections()[0].path}`); return; }
  const id = ++routeID;
  for (const [pattern, make, kind] of ROUTES) {
    const m = pattern.exec(path);
    if (!m) continue;
    if (kind === "instance" && view?.route?.(m[1], m[2])) return; // another tab of the same database
    view?.destroy?.();
    view = null;
    let next;
    try { next = await make(m); }
    catch (err) { next = { el: empty("alert", "This page could not load", err.message), title: "Error", crumbs: [["Error"]] }; }
    if (id !== routeID) { next.destroy?.(); return; }
    view = next;
    $("content").replaceChildren(view.el);
    document.title = `${view.title} · OpenRDS`;
    crumbs(view.crumbs);
    document.querySelectorAll("[data-nav]").forEach(a => a.dataset.nav === view.nav ? a.setAttribute("aria-current", "page") : a.removeAttribute("aria-current"));
    $("content").focus({ preventScroll: true });
    window.scrollTo(0, 0);
    return;
  }
  view?.destroy?.();
  view = { el: empty("search", "Page not found", "Check the address.", h("a", { class: "btn", href: "#/" }, "Go to the dashboard")), title: "Not found" };
  $("content").replaceChildren(view.el);
  crumbs([["Not found"]]);
}
window.addEventListener("hashchange", route);

// ---------- shell status

subscribe((changed) => {
  if (changed.has("problems") || changed.has("instances") || changed.has("host")) {
    const bad = state.problems.length > 0;
    const link = $("link-state");
    link.className = `link-state ${bad ? "warn" : "good"}`;
    $("host-name").textContent = bad ? "Degraded" : (state.host?.name || "Connected");
    link.title = `${bad ? "Some data could not be refreshed" : "Connected to the Docker host"} · last checked ${new Date(state.syncedAt).toLocaleTimeString()}`;
    setAlert($("sync-error"), bad ? `Some data is out of date. ${state.problems.join(" · ")}` : "", "warn");
  }
  if (changed.has("operations")) {
    const ops = $("ops");
    ops.hidden = operations.size === 0;
    ops.title = [...operations.values()].join("\n");
    ops.replaceChildren(icon("spinner", "icon spin"), `${operations.size} in progress`);
  }
  if (view?.update && !changed.has("operations")) view.update(changed);
});

$("refresh").addEventListener("click", async () => {
  const b = $("refresh");
  b.disabled = true;
  try { await sync(); } finally { b.disabled = false; }
});

document.addEventListener("keydown", (e) => {
  if (e.key === "/" && state.signedIn && !document.querySelector("dialog[open]") && !e.target.closest("input,select,textarea,[contenteditable]")) {
    const search = $("search");
    if (search) { e.preventDefault(); search.focus(); }
  }
});
document.querySelector(".skip").addEventListener("click", (e) => { e.preventDefault(); $("content").focus(); });

// ---------- session

const nav = initNav({ onSignOut: signOut, theme: () => theme, setTheme });

function onIdentity(id) {
  setMe(id);
  nav.render();
  sync();
}

// From the workspace back to the screens before it.
function leaveWorkspace() {
  state.signedIn = false;
  reset();
  nav.reset();
  view?.destroy?.(); view = null;
  document.querySelectorAll("dialog[open]").forEach(d => d.close());
  $("content").replaceChildren();
  $("app").hidden = $("boot").hidden = true;
  $("login").hidden = false;
}

async function showAuth(mode, extra = {}) {
  leaveWorkspace();
  await renderAuth($("auth-panel"), { mode, ...extra, done: showWorkspace });
}

// The security settings require two-factor sign-in and this account hasn't
// set it up: that comes before anything else. Also when an admin requires it
// while someone is signed in.
async function showEnroll(me) {
  leaveWorkspace();
  await renderEnroll($("auth-panel"), { me, done: showWorkspace, signOut });
}
onEnroll(() => { if (state.signedIn && state.me) showEnroll(state.me); });

async function showLogin(message = "") {
  let status = {};
  try { status = await api("status"); } catch { /* show sign-in */ }
  showAuth(status.setup ? "setup" : "login", { message, setupCode: Boolean(status.setupCode) });
}
onUnauthorized(() => { if (state.signedIn) showLogin("Your session ended. Sign in again."); });

// Sensitive actions ask for the password again after a while. The request
// that needed it waits for this dialog, then runs again.
onConfirm(() => new Promise((resolve, reject) => {
  const key = Boolean(state.me?.token);
  const secret = passwordField(key ? "API key" : "Password", { autocomplete: key ? "off" : "current-password" });
  let confirmed = false;
  const dlg = modal({
    title: "Confirm it’s you", kicker: "Security", confirm: "Continue",
    body: [h("p", { class: "muted" }, key ? "Enter the API key to continue." : "Enter your password to continue."), secret],
    run: async () => {
      await api("session/confirm", { method: "POST", body: { password: secret.input.value }, retry: false });
      confirmed = true;
      resolve();
    },
  });
  dlg.classList.add("confirm-dialog");
  dlg.addEventListener("close", () => { if (!confirmed) reject(new ApiError("Not confirmed, so nothing changed.", 403, "cancelled")); });
  secret.input.focus();
}));

async function showWorkspace(id) {
  if (id.mustEnroll) { showEnroll(id); return; }
  setMe(id);
  state.signedIn = true;
  $("auth-panel").replaceChildren(); // drop the sign-in forms, including any typed token
  $("app").hidden = false;
  $("boot").hidden = $("login").hidden = true;
  booting = true;
  try { await Promise.allSettled([sync(), loadEngines()]); }
  finally { booting = false; }
  nav.render();
  startPolling();
  if (location.hash.startsWith("#/invite/")) location.hash = "#/";
  await route();
}

async function signOut() {
  try { await api("session", { method: "DELETE" }); } catch { /* signed out locally either way */ }
  showLogin();
}

(async () => {
  if (location.hash.startsWith("#/invite/")) { route(); return; }
  try { await showWorkspace(await api("session")); }
  catch (err) { if (err.status === 401) showLogin(); else showAuth("login", { message: err.message }); }
})();
