// The signed-in person's own account.
import { h, icon, api, panel, keyValues, alertBox, setAlert, toast, avatar, ROLES, nextId, modal, dataTable, empty, chip, ago, when, btn } from "./lib.mjs";
import { state, subscribe } from "./store.mjs";
import { twoFactorPanel } from "./twofactor.mjs";
import { tokensPanel } from "./tokens.mjs";
import { scoped, scopeText } from "./scope.mjs";

export function passwordField(label, { autocomplete = "new-password", hint = "" } = {}) {
  const input = h("input", { type: "password", id: nextId("pw"), autocomplete, required: true, maxlength: "128" });
  const toggle = h("button", { type: "button", class: "icon-btn ghost reveal", "aria-label": `Show ${label.toLowerCase()}`, "aria-pressed": "false" }, icon("eye"));
  toggle.addEventListener("click", () => {
    const show = input.type === "password";
    input.type = show ? "text" : "password";
    toggle.setAttribute("aria-pressed", String(show));
    toggle.setAttribute("aria-label", `${show ? "Hide" : "Show"} ${label.toLowerCase()}`);
  });
  const field = h("div", { class: "field" }, h("label", { class: "field-label", for: input.id }, label), h("div", { class: "password" }, input, toggle), hint && h("p", { class: "hint" }, hint));
  field.input = input;
  return field;
}

// A panel with a small form: run() may return a message to show when it succeeds.
export function formPanel(title, description, fields, submitLabel, run) {
  const note = h("div", { class: "alert", role: "status", hidden: true });
  const submit = h("button", { type: "submit", class: "btn primary" }, submitLabel);
  const f = h("form", { class: "stack-form", novalidate: true }, ...fields, note, h("div", { class: "row" }, submit));
  f.addEventListener("submit", async (e) => {
    e.preventDefault();
    submit.disabled = true; setAlert(note, "");
    try { const message = await run(); if (message) setAlert(note, message, "success"); }
    catch (err) { setAlert(note, err.message, "error"); }
    finally { submit.disabled = false; }
  });
  return panel(title, { description }, f);
}

// Signed-in browsers, with a way to end each. The user page shows someone
// else's: path and end name the API calls.
export function sessionsPanel({ path, end, others = false, who = "" }) {
  const list = h("div", { class: "flush" }, empty("clock", "Loading…", ""));
  const actions = others ? [btn([icon("exit"), "Sign out other sessions"], () => modal({
    title: "Sign out everywhere else?", kicker: "Sessions", confirm: "Sign out other sessions",
    body: h("p", { class: "muted" }, "Other browsers must sign in again."),
    run: async () => { await api("account/signout", { method: "POST" }); toast("Other sessions were signed out.", "success"); await load(); },
  }), "small")] : [];
  const el = panel("Sessions", { description: who ? `Where ${who} is signed in.` : "Where you’re signed in.", actions }, list);
  async function load() {
    let items;
    try { items = await api(path); }
    catch (err) { list.replaceChildren(empty("error", "Could not load sessions", err.message)); return; }
    list.replaceChildren(items.length ? dataTable({ caption: "Sessions", rows: items, columns: [
      { key: "device", label: "Device", value: s => h("div", { class: "stack" },
        h("strong", null, s.device, s.current ? h("span", { class: "chip info you-chip" }, "This browser") : null),
        h("small", null, s.ip || "Unknown address")) },
      { key: "created", label: "Signed in", value: s => h("span", { title: when(s.createdAt) }, ago(s.createdAt)) },
      { key: "active", label: "Last active", value: s => h("span", { title: when(s.lastActiveAt) }, ago(s.lastActiveAt)) },
      { key: "ends", label: "Ends", value: s => h("span", { title: when(s.expiresAt) }, ago(s.expiresAt)) },
      { key: "actions", label: h("span", { class: "sr-only" }, "Actions"), cls: "actions", value: s => s.current ? null
        : btn("Sign out", () => modal({
          title: `Sign out ${s.device}?`, kicker: "Sessions", confirm: "Sign out",
          body: h("p", { class: "muted" }, `The browser at ${s.ip || "an unknown address"} must sign in again.`),
          run: async () => { await api(end(s), { method: "DELETE" }); toast("Signed out.", "success"); await load(); },
        }), "small ghost") },
    ] }) : empty("clock", who ? `${who} isn’t signed in` : "No sessions", ""));
  }
  load();
  el.reload = load;
  return el;
}

// The shortest password the security settings allow, as the session said
// last: a saved profile answers without it.
let minLength = 10;

export function accountView({ onIdentity }) {
  const el = h("div", { class: "stack-gap" });
  function render() {
    const me = state.me;
    if (!me) return;
    if (me.passwordMinLength) minLength = me.passwordMinLength;
    if (me.token) {
      const setup = state.users && !state.users.length;
      const name = h("input", { type: "text", id: nextId("n"), autocomplete: "name", maxlength: "64" });
      const username = h("input", { type: "text", id: nextId("u"), autocomplete: "username", spellcheck: "false", maxlength: "32", required: true });
      const pw = passwordField("Password", { hint: "At least 10 characters." }), confirm = passwordField("Confirm password");
      el.replaceChildren(
        h("div", { class: "page-head" }, h("div", null, h("h1", null, "Account"), h("p", { class: "muted" }, "Signed in with the API key."))),
        alertBox("The API key is for scripts. Create an account to sign in with.", "info"),
        setup ? formPanel("Create your administrator account", "Use it from now on.", [
          h("div", { class: "form-grid" }, h("div", { class: "field" }, h("label", { class: "field-label", for: name.id }, "Name"), name),
            h("div", { class: "field" }, h("label", { class: "field-label", for: username.id }, "Username"), username)), pw, confirm,
        ], "Create account", async () => {
          if (pw.input.value !== confirm.input.value) throw new Error("The passwords do not match.");
          const id = await api("setup", { method: "POST", body: { name: name.value, username: username.value, password: pw.input.value } });
          toast(`Welcome, ${id.name}.`, "success");
          onIdentity(id);
          location.hash = "#/getting-started";
        }) : panel("Accounts", {}, h("p", { class: "muted" }, "Accounts already exist. Sign out and sign in with one."), h("a", { class: "btn", href: "#/settings/users" }, "Open Users")));
      return;
    }
    const name = h("input", { type: "text", id: nextId("n"), value: me.name, autocomplete: "name", maxlength: "64" });
    const current = passwordField("Current password", { autocomplete: "current-password" });
    const next = passwordField("New password", { hint: `At least ${minLength} characters.` });
    const again = passwordField("Confirm new password");
    const role = ROLES[me.role];
    const sessions = sessionsPanel({ path: "account/sessions", end: (s) => `account/sessions/${s.id}`, others: true });
    el.replaceChildren(
      h("div", { class: "page-head" }, h("div", { class: "row" }, avatar(me.name, "large"), h("div", null, h("h1", null, me.name), h("p", { class: "muted" }, `${me.username} · ${role.label}`)))),
      h("div", { class: "tab-grid" },
        formPanel("Profile", "Shown in the sidebar and events.", [h("div", { class: "field" }, h("label", { class: "field-label", for: name.id }, "Display name"), name)], "Save", async () => {
          const id = await api("account", { method: "PATCH", body: { name: name.value } });
          onIdentity(id);
          return "Saved.";
        }),
        panel("Your access", {}, keyValues([["Username", me.username], ["Role", role.label]], "cols-2"), h("p", { class: "muted" }, role.text),
          me.role !== "admin" && scoped(me.scope) ? h("p", { class: "note-line" }, icon("lock"), h("span", null, `Only databases ${scopeText(me.scope)}.`)) : null,
          h("p", { class: "muted" }, "Only an admin can change it."))),
      h("div", { class: "tab-grid" },
        formPanel("Password", "Signs you out everywhere else.", [current, next, again], "Change password", async () => {
          if (next.input.value !== again.input.value) throw new Error("The new passwords do not match.");
          await api("account/password", { method: "POST", body: { current: current.input.value, password: next.input.value } });
          [current, next, again].forEach(f => { f.input.value = ""; });
          sessions.reload();
          return "Password changed. Other sessions were signed out.";
        }),
        twoFactorPanel(me, { onIdentity })),
      tokensPanel({ me, list: async () => (await api("account/tokens")).tokens }),
      sessions);
  }
  // Render again when who you are changes or, signed in with the API key,
  // when the first account appears: not on every change to the users list,
  // such as a token's last use, which would close an open menu and clear
  // half-typed passwords.
  const shown = () => JSON.stringify([state.me, state.me?.token ? state.users && state.users.length > 0 : null]);
  let last = shown();
  render();
  const stop = subscribe(changed => {
    if (!changed.has("users") && !changed.has("me")) return;
    const next = shown();
    if (next !== last) { last = next; render(); }
  });
  return { el, title: "Account", nav: "account", crumbs: [["Account"]], destroy: stop };
}
