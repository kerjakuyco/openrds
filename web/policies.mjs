// Settings → Security: rules for passwords and sessions, who may reach the
// console, and how long the audit log keeps entries. Administrators only.
import { h, icon, api, panel, alertBox, empty, keyValues, plural, nextId, help } from "./lib.mjs";
import { can } from "./store.mjs";
import { field, select } from "./forms.mjs";
import { rulesEditor } from "./security.mjs";
import { formPanel } from "./account.mjs";

const LENGTHS = [10, 12, 14, 16, 20].map(n => [n, `${n} characters`]);
const HOURS = [[1, "1 hour"], [4, "4 hours"], [8, "8 hours"], [12, "12 hours"], [24, "1 day"], [72, "3 days"], [168, "1 week"]];
const IDLE = [[0, "Never"], [15, "15 minutes"], [30, "30 minutes"], [60, "1 hour"], [120, "2 hours"], [240, "4 hours"], [480, "8 hours"]];
const KEEP = [[90, "90 days"], [180, "180 days"], [365, "1 year"], [730, "2 years"], [1095, "3 years"], [1825, "5 years"]];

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
  const head = h("div", { class: "page-head" }, h("div", null, h("h1", null, "Security"),
    h("p", { class: "muted" }, "Rules for signing in and reaching the console.")),
    h("div", { class: "page-actions" }, h("a", { class: "btn", href: "#/audit" }, icon("list"), "Audit log")));
  if (!can("admin")) {
    return { el: empty("shield", "Administrators only", "Ask an admin to change security settings."), title: "Security", nav: "security", crumbs: [["Security"]] };
  }
  const el = h("div", { class: "stack-gap" }, head, empty("shield", "Reading the settings…", ""));
  let view = null, facts = null;

  const glance = () => {
    const s = view.settings;
    return panel("At a glance", {}, keyValues([
      ["Signed in now", `${plural(view.signedIn, "person", "people")} · ${plural(view.sessions, "session")}`],
      ["You connect from", view.you?.ip || "Unknown"],
      ["Console allowlist", s.consoleAllowlist.length ? plural(s.consoleAllowlist.length, "address", "addresses") : "Anyone who reaches it"],
      ["Audit log kept", labelOf(KEEP, s.auditRetentionDays, `${s.auditRetentionDays} days`)],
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
    const guessable = toggle("Block easy-to-guess passwords", "Common words, names, and repeated or sequential characters.", s.blockGuessablePasswords);
    const passwords = formPanel("Passwords", "Apply when someone chooses a password.", [
      field("Minimum length", minLength), guessable,
    ], "Save", () => save({ passwordMinLength: Number(minLength.value), blockGuessablePasswords: guessable.input.checked }));

    const hours = select(choices(HOURS, s.sessionHours, n => `${n} hours`), s.sessionHours);
    const idle = select(choices(IDLE, s.idleMinutes, n => `${n} minutes`), s.idleMinutes);
    const sessions = formPanel("Sessions", "How long a sign-in lasts.", [
      h("div", { class: "form-grid" },
        field("Sign out after", hours, { hint: "Older sessions end at once." }),
        field("Sign out when idle for", idle, { hint: "The console’s own refresh doesn’t count.", explain: "A browser that shows the console but isn’t used is idle. Ending idle sessions protects a computer left unlocked." })),
      h("p", { class: "muted note-line" }, icon("lock"), h("span", null, "Revealing passwords, downloading backups and every admin change ask for the password again after 15 minutes.")),
    ], "Save", () => save({ sessionHours: Number(hours.value), idleMinutes: Number(idle.value) }));

    const allow = rulesEditor(s.consoleAllowlist, { example: "203.0.113.7 or 203.0.113.0/24" });
    const proxies = h("input", { type: "text", value: s.trustedProxies.join(", "), placeholder: "172.17.0.1", spellcheck: "false", autocomplete: "off" });
    const you = view.you?.ip ? `You connect from ${view.you.ip}${view.you.remote ? `, through ${view.you.remote}` : ""}.` : "";
    const access = formPanel("Console access", "Who may open OpenRDS.", [
      h("div", null, h("span", { class: "field-label" }, "Allowed addresses ",
        help("Empty lets in anyone who reaches the console. The server itself is always let in, so the command line keeps working.", "About allowed addresses")),
      allow.el, you && h("p", { class: "hint" }, you)),
      field("Trusted proxies", proxies, { optional: true, hint: "Separate with commas.",
        explain: "Only with a reverse proxy in front of OpenRDS. Name its address so visitors show by their own, and HTTPS through it counts as secure." }),
      alertBox("Through an SSH tunnel, everyone shows as the server’s own Docker address.", "info"),
    ], "Save", () => save({ consoleAllowlist: allow.value(), trustedProxies: proxies.value.split(/[\s,]+/).filter(Boolean) }));

    const keep = select(choices(KEEP, s.auditRetentionDays, n => `${n} days`), s.auditRetentionDays);
    const audit = formPanel("Audit log", "Every sign-in, change and password reveal, with who and from where.", [
      field("Keep entries for", keep, { hint: "Older months are deleted." }),
    ], "Save", () => save({ auditRetentionDays: Number(keep.value) }));

    el.replaceChildren(head, facts, h("div", { class: "tab-grid" }, passwords, sessions), h("div", { class: "tab-grid" }, access, audit));
  }

  api("security").then(render, (err) => el.replaceChildren(head, empty("error", "Could not read the settings", err.message)));
  return { el, title: "Security", nav: "security", crumbs: [["Settings"], ["Security"]] };
}
