// Settings → Security: rules for passwords and sessions, who may reach the
// console, and how long the audit log keeps entries. Administrators only.
import { h, icon, api, panel, alertBox, empty, keyValues, plural, nextId, help } from "./lib.mjs";
import { can } from "./store.mjs";
import { field, select } from "./forms.mjs";
import { rulesEditor } from "./security.mjs";
import { formPanel } from "./account.mjs";
import { apiKeyPanel } from "./tokens.mjs";

const LENGTHS = [10, 12, 14, 16, 20].map(n => [n, `${n} characters`]);
const HOURS = [[1, "1 hour"], [4, "4 hours"], [8, "8 hours"], [12, "12 hours"], [24, "1 day"], [72, "3 days"], [168, "1 week"]];
const IDLE = [[0, "Never"], [15, "15 minutes"], [30, "30 minutes"], [60, "1 hour"], [120, "2 hours"], [240, "4 hours"], [480, "8 hours"]];
const KEEP = [[90, "90 days"], [180, "180 days"], [365, "1 year"], [730, "2 years"], [1095, "3 years"], [1825, "5 years"]];
const REQUIRE = [["off", "No one: each person decides"], ["admins", "Administrators"], ["everyone", "Everyone"]];

// The choices, plus the current value when the API set another.
const choices = (options, value, label) => options.some(([v]) => v === value) ? options
  : [...options, [value, label(value)]].sort((a, b) => a[0] - b[0]);
const labelOf = (options, value, fallback) => options.find(([v]) => v === value)?.[1] || fallback;

function toggle(label, detail, checked) {
  const input = h("input", { type: "checkbox", class: "switch", role: "switch", checked, id: nextId("toggle") });
  const el = h("label", { class: "check", for: input.id }, input, h("span", null, h("strong", null, label), h("small", null, detail)));
  el.input = input;
  return el;
}

export function securityView() {
  const page = { title: "Security", nav: "security", crumbs: [["Security"]] };
  const admin = can("admin");
  const head = h("div", { class: "page-head" }, h("div", null, h("h1", null, "Security"),
    h("p", { class: "muted" }, "Sign-in rules and who can open the console.")),
    admin ? h("div", { class: "page-actions" }, h("a", { class: "btn", href: "#/settings/audit" }, icon("list"), "Audit log")) : null);
  if (!admin) {
    return { ...page, el: h("div", { class: "stack-gap" }, head, panel("Security", {}, empty("key", "Admins only", "Ask an admin to change these settings."))) };
  }
  const el = h("div", { class: "stack-gap" }, head, panel("Security", {}, empty("shield", "Loading…", "")));
  let view = null, facts = null;

  const glance = () => {
    const s = view.settings, tf = view.twoFactor;
    return panel("At a glance", {}, keyValues([
      ["Signed in now", `${plural(view.signedIn, "person", "people")} · ${plural(view.sessions, "session")}`],
      ["You connect from", view.you?.ip || "Unknown"],
      ["Allowed addresses", s.consoleAllowlist.length ? plural(s.consoleAllowlist.length, "address", "addresses") : "Anyone"],
      ["Two-factor sign-in", tf ? `${tf.on} of ${plural(tf.people, "person", "people")}` : "—"],
    ], "cols-4"));
  };

  // Settings are saved whole: each panel sends its changes on top of the rest.
  async function save(changes) {
    view.settings = await api("security", { method: "PUT", body: { ...view.settings, ...changes } });
    facts.replaceWith(facts = glance());
    return "Saved.";
  }

  function render(next) {
    view = next;
    const s = view.settings;
    facts = glance();

    const minLength = select(choices(LENGTHS, s.passwordMinLength, n => `${n} characters`), s.passwordMinLength);
    const guessable = toggle("Block easy-to-guess passwords", "Common words, names, repeats and sequences.", s.blockGuessablePasswords);
    const passwords = formPanel("Passwords", "For new passwords.", [
      field("Minimum length", minLength), guessable,
    ], "Save", () => save({ passwordMinLength: Number(minLength.value), blockGuessablePasswords: guessable.input.checked }));

    const hours = select(choices(HOURS, s.sessionHours, n => `${n} hours`), s.sessionHours);
    const idle = select(choices(IDLE, s.idleMinutes, n => `${n} minutes`), s.idleMinutes);
    const sessions = formPanel("Sessions", "How long a sign-in lasts.", [
      h("div", { class: "form-grid" },
        field("Sign out after", hours, { hint: "Older sessions end at once." }),
        field("Sign out when idle for", idle, { hint: "Auto-refresh doesn’t count.", explain: "Protects a computer left unlocked." })),
      h("p", { class: "muted note-line" }, icon("lock"), h("span", null, "Sensitive actions ask for the password again after 15 minutes.")),
    ], "Save", () => save({ sessionHours: Number(hours.value), idleMinutes: Number(idle.value) }));

    const allow = rulesEditor(s.consoleAllowlist, { example: "203.0.113.7 or 203.0.113.0/24" });
    const proxies = h("input", { type: "text", value: s.trustedProxies.join(", "), placeholder: "172.17.0.1", spellcheck: "false", autocomplete: "off" });
    const you = view.you?.ip ? `You connect from ${view.you.ip}${view.you.remote ? `, through ${view.you.remote}` : ""}.` : "";
    const access = formPanel("Console access", "Who can open OpenRDS.", [
      h("div", { class: "field" }, h("span", { class: "field-label" }, "Allowed addresses ",
        help("Empty allows everyone. The server itself is always allowed, so the command line works.", "About allowed addresses")),
      allow.el, you && h("p", { class: "hint" }, you)),
      field("Trusted proxies", proxies, { optional: true, hint: "Separate with commas.",
        explain: "Only behind a reverse proxy. Visitors then show by their real address." }),
      alertBox("Through an SSH tunnel, everyone shows as one Docker address.", "info"),
    ], "Save", () => save({ consoleAllowlist: allow.value(), trustedProxies: proxies.value.split(/[\s,]+/).filter(Boolean) }));

    const tf = view.twoFactor;
    const require = select(REQUIRE, s.requireTwoFactor || "off");
    const twoFactor = formPanel("Two-factor sign-in", "A code from an app after the password.", [
      field("Require it for", require, { hint: "Anyone without it sets it up before going on.",
        explain: "People turn it on under Account. Anyone signed in without it sets it up at their next click." }),
      tf ? h("p", { class: "muted note-line" }, icon("shield"), h("span", null, `${tf.on} of ${plural(tf.people, "person", "people")} use it`,
        tf.admins ? `, ${tf.adminsOn} of ${plural(tf.admins, "admin")}.` : ".")) : null,
    ], "Save", () => save({ requireTwoFactor: require.value }));

    const keep = select(choices(KEEP, s.auditRetentionDays, n => `${n} days`), s.auditRetentionDays);
    const audit = formPanel("Audit log", "Who did what, and from where.", [
      field("Keep entries for", keep, { hint: "Older months are deleted." }),
    ], "Save", () => save({ auditRetentionDays: Number(keep.value) }));

    el.replaceChildren(head, facts, h("div", { class: "tab-grid" }, passwords, twoFactor), h("div", { class: "tab-grid" }, sessions, audit), access, apiKeyPanel());
  }

  api("security").then(render, (err) => el.replaceChildren(head, panel("Security", {}, empty("error", "Could not load settings", err.message))));
  return { ...page, el };
}
