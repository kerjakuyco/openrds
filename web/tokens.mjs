// API access: personal tokens on the account page (and, for administrators,
// on a person's page), and the shared API key on the Security page. Secrets
// show once, in a dialog that stays until it's closed.
import { h, icon, api, btn, modal, menu, panel, dataTable, empty, alertBox, keyValues, codeBlock, toast, nextId, when, ago, plural, ROLES } from "./lib.mjs";
import { sync } from "./store.mjs";
import { field, select } from "./forms.mjs";

const DAYS = [[7, "7 days"], [30, "30 days"], [90, "90 days"], [365, "1 year"]];
const LEVEL = { viewer: 1, operator: 2, admin: 3 };
const DAY = 86400000;
const day = (v) => new Date(v).toLocaleDateString(undefined, { dateStyle: "medium" });

// How long a token lasts, with the date it would end.
function lifetime(value = 90) {
  const control = select(DAYS, value);
  const hint = h("p", { class: "hint" });
  const show = () => { hint.textContent = `Until ${day(Date.now() + Number(control.value) * DAY)}. Every token expires.`; };
  control.addEventListener("change", show);
  show();
  const el = field("Expires after", control);
  el.append(hint);
  el.days = () => Number(control.value);
  return el;
}

function roleChoice(mine) {
  const name = nextId("token-role");
  const roles = Object.entries(ROLES).filter(([key]) => LEVEL[key] <= LEVEL[mine]);
  const group = h("div", { class: `cards cols-${roles.length}`, role: "radiogroup", "aria-label": "Role" }, roles.map(([key, r]) => {
    const input = h("input", { type: "radio", name, value: key, checked: key === mine, id: nextId("token-role") });
    return h("label", { class: "card-choice", for: input.id }, input, h("span", { class: "card-body" }, h("strong", null, r.label), h("small", null, r.text)));
  }));
  group.value = () => group.querySelector("input:checked").value;
  return group;
}

// The secret, this once.
function secretDialog(res, { fresh = true } = {}) {
  const t = res.token;
  modal({
    title: fresh ? "Copy your new token" : `New secret for “${t.name}”`, kicker: "API tokens", confirm: "Done", cancel: "", wide: true, dismissible: false,
    body: [
      h("div", { class: "key-reveal" },
        alertBox("OpenRDS shows it only now. Keep it where your script keeps secrets.", "warn"),
        codeBlock(res.secret, { label: "Copy token" }),
        keyValues([["Name", t.name], ["Role", ROLES[t.role]?.label || t.role], ["Expires", when(t.expiresAt)]], "cols-3")),
      h("p", { class: "muted" }, "Scripts send it in a header:"),
      codeBlock(`curl -H "Authorization: Bearer $OPENRDS_TOKEN" \\
  ${location.origin}/api/instances`, { label: "Copy" }),
    ],
    run: async () => {},
  });
}

function newToken(me, done) {
  const name = h("input", { type: "text", id: nextId("token-name"), maxlength: "64", autocomplete: "off", placeholder: "CI deploys", required: true });
  const roles = roleChoice(me.role);
  const life = lifetime();
  modal({
    title: "New API token", kicker: "API tokens", confirm: "Create token", wide: true,
    body: [
      field("Name", name, { hint: "What uses it, so you know which to revoke." }),
      h("p", { class: "field-label" }, "Role"), roles,
      h("p", { class: "hint" }, "Give it the lowest role the script needs. It can’t change your account."),
      life,
    ],
    run: async () => {
      const res = await api("account/tokens", { method: "POST", body: { name: name.value, role: roles.value(), days: life.days() } });
      done();
      secretDialog(res);
    },
  });
  name.focus();
}

function regenerate(t, done) {
  const life = lifetime();
  modal({
    title: `New secret for “${t.name}”?`, kicker: "API tokens", confirm: "Make new secret",
    body: [h("p", { class: "muted" }, "The current secret stops working at once. Update what uses it."), life],
    run: async () => {
      const res = await api(`account/tokens/${t.id}/regenerate`, { method: "POST", body: { days: life.days() } });
      done();
      secretDialog(res, { fresh: false });
    },
  });
}

function revoke(t, path, done, whose = "") {
  modal({
    title: `Revoke “${t.name}”?`, kicker: "API tokens", confirm: "Revoke", tone: "danger",
    body: h("p", { class: "muted" }, `Scripts that use ${whose ? `${whose}’s` : "this"} token stop working at once.`,
      t.lastUsedAt ? ` It was last used ${ago(t.lastUsedAt)}${t.lastIp ? ` from ${t.lastIp}` : ""}.` : " It was never used."),
    run: async () => {
      await api(path, { method: "DELETE" });
      toast(`“${t.name}” was revoked.`, "success");
      done();
    },
  });
}

function expiresCell(t, now) {
  const title = when(t.expiresAt), date = day(t.expiresAt), left = ago(t.expiresAt, now);
  if (t.state === "expired") return h("div", { class: "stack", title }, h("span", { class: "status critical" }, icon("error"), "Expired"), h("small", null, `${date}, ${left}`));
  if (t.state === "expiring") return h("div", { class: "stack", title }, h("span", { class: "status warn" }, icon("alert"), left.replace(/^in /, "In ")), h("small", null, date));
  return h("div", { class: "stack", title }, h("span", null, date), h("small", null, left));
}

// A person's tokens. own: the signed-in person's, with every action; else an
// administrator's view of someone's, who can only revoke them.
export function tokensPanel({ me, list, remove, own = true, who = "" }) {
  const body = h("div", { class: "flush" }, empty("key", "Loading…", ""));
  const reload = async () => { await load(); sync(); }; // the dashboard counts expiring tokens
  const create = own ? btn([icon("plus"), "New token"], () => newToken(me, reload), "small primary") : null;
  const el = panel("API tokens", { description: own ? "For scripts that act as you." : `Scripts that act as ${who}.`, actions: create ? [create] : [] }, body);
  async function load() {
    let tokens;
    try { tokens = await list(); }
    catch (err) { body.replaceChildren(empty("error", "Could not load tokens", err.message)); return; }
    const now = Date.now();
    el.querySelector(".panel-counter")?.remove();
    if (!tokens.length) {
      body.replaceChildren(own
        ? empty("key", "No tokens yet", "Make one for each script, so each can be revoked alone.", btn([icon("plus"), "New token"], () => newToken(me, reload), "small"))
        : empty("key", `${who} has no tokens`, ""));
      return;
    }
    body.replaceChildren(dataTable({ caption: "API tokens", rows: tokens, columns: [
      { key: "name", label: "Token", value: t => h("div", { class: "stack" }, h("strong", null, t.name), h("small", null, h("code", null, `${t.hint}…`))) },
      { key: "role", label: "Role", value: t => h("div", { class: "stack" }, h("span", null, ROLES[t.role]?.label || t.role),
        t.actsAs ? h("small", { class: "warn-text", title: "A token never does more than its owner." }, `Acts as ${ROLES[t.actsAs]?.label || t.actsAs}`) : null) },
      { key: "used", label: "Last used", value: t => t.lastUsedAt
        ? h("div", { class: "stack" }, h("span", { title: when(t.lastUsedAt) }, ago(t.lastUsedAt, now)), t.lastIp ? h("small", null, t.lastIp) : null)
        : h("span", { class: "muted" }, "Never") },
      { key: "expires", label: "Expires", value: t => expiresCell(t, now) },
      { key: "actions", label: h("span", { class: "sr-only" }, "Actions"), cls: "actions", value: t => own
        ? menu("", [
          { label: "New secret…", icon: "refresh", run: () => regenerate(t, reload) },
          { label: "Revoke…", icon: "trash", danger: true, run: () => revoke(t, `account/tokens/${t.id}`, reload) },
        ], { cls: "small ghost icon-only", labelIcon: "more", chevron: false, ariaLabel: `Actions for ${t.name}` })
        : btn("Revoke", () => revoke(t, remove(t), reload, who), "small ghost") },
    ] }));
  }
  load();
  el.reload = load;
  return el;
}

// ---------- the shared API key

const FROM = { script: "a script", "command line": "the command line", browser: "a browser" };

function keyDialog(key) {
  modal({
    title: "Copy the new API key", kicker: "Security", confirm: "Done", cancel: "", wide: true, dismissible: false,
    body: h("div", { class: "key-reveal" },
      alertBox("The old key no longer works. Give scripts that used it this one.", "warn"),
      codeBlock(key, { label: "Copy key" }),
      h("p", { class: "muted" }, "To print it again on the server:"),
      codeBlock("docker compose exec openrds openrds api-key", { label: "Copy" })),
    run: async () => {},
  });
}

export function apiKeyPanel() {
  const body = h("div", null, h("p", { class: "muted" }, "Loading…"));
  const rotate = btn([icon("refresh"), "Rotate key"], () => modal({
    title: "Rotate the API key?", kicker: "Security", confirm: "Rotate key", tone: "danger",
    body: [
      h("p", { class: "muted" }, "Scripts that send the current key stop working until they get the new one. So do browsers signed in with it, except this one."),
      alertBox("The command line on the server keeps working: it reads the new key itself.", "info"),
    ],
    run: async () => {
      const res = await api("api-key/rotate", { method: "POST" });
      load();
      keyDialog(res.key);
    },
  }), "small");
  const el = panel("API key", { description: "Shared by scripts and the command line, with the Admin role.", actions: [rotate] }, body);
  async function load() {
    let k;
    try { k = await api("api-key"); }
    catch (err) { body.replaceChildren(alertBox(err.message, "error")); return; }
    const u = k.usage || {}, t = k.tokens || {};
    body.replaceChildren(h("div", { class: "stack-gap" },
      keyValues([
        ["Key", h("code", null, `…${k.ending}`)],
        ["Last used", u.lastUsedAt ? h("div", { class: "stack" }, h("span", { title: when(u.lastUsedAt) }, ago(u.lastUsedAt)),
          h("small", null, [FROM[u.lastFrom], u.lastIp].filter(Boolean).join(" · "))) : "Not recently"],
        ["Rotated", u.rotatedAt ? h("span", { title: when(u.rotatedAt) }, ago(u.rotatedAt)) : "Never"],
        ["Personal tokens", t.active ? h("div", { class: "stack" }, h("span", null, `${t.active} active · ${plural(t.owners, "person", "people")}`),
          t.admin ? h("small", null, `${t.admin} with the Admin role`) : null) : "None"],
      ], "cols-4"),
      h("p", { class: "muted note-line" }, icon("key"), h("span", null, "Better for scripts: personal tokens. Each person makes their own under ",
        h("a", { href: "#/settings/account" }, "Account"), ", and each one can be revoked alone."))));
  }
  load();
  return el;
}
