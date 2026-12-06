// Settings → Security: rules for passwords and sessions, who may reach the
// console, and how long the audit log keeps entries. Administrators only.
import { h, icon, api, panel, empty, plural } from "./lib.mjs";
import { can } from "./store.mjs";
import { rulesEditor } from "./security.mjs";
import { apiKeyPanel } from "./tokens.mjs";
import { settingsHead, row, rows, value, switchInput, selectInput, saveBar } from "./settings-kit.mjs";

const LENGTHS = [10, 12, 14, 16, 20].map(n => [n, `${n} characters`]);
const HOURS = [[1, "1 hour"], [4, "4 hours"], [8, "8 hours"], [12, "12 hours"], [24, "1 day"], [72, "3 days"], [168, "1 week"]];
const IDLE = [[0, "Never"], [15, "15 minutes"], [30, "30 minutes"], [60, "1 hour"], [120, "2 hours"], [240, "4 hours"], [480, "8 hours"]];
const KEEP = [[90, "90 days"], [180, "180 days"], [365, "1 year"], [730, "2 years"], [1095, "3 years"], [1825, "5 years"]];
const REQUIRE = [["off", "No one"], ["admins", "Admins"], ["everyone", "Everyone"]];

// The choices, plus the current value when the API set another.
const choices = (options, value, label) => options.some(([v]) => v === value) ? options
  : [...options, [value, label(value)]].sort((a, b) => a[0] - b[0]);

export function securityView() {
  const page = { title: "Security", nav: "security", crumbs: [["Security"]] };
  const admin = can("admin");
  const head = settingsHead("Security", "Sign-in rules and who can open the console.",
    admin ? h("a", { class: "btn", href: "#/settings/audit" }, icon("list"), "Audit log") : null);
  if (!admin) {
    return { ...page, el: h("div", { class: "stack-gap" }, head, panel("Security", {}, empty("key", "Admins only", "Ask an admin to change these settings."))) };
  }
  const el = h("div", { class: "stack-gap" }, head, panel("Security", {}, empty("shield", "Loading…", "")));

  // One form for every rule: the settings are saved whole.
  function render(view) {
    const s = view.settings, tf = view.twoFactor;

    const minLength = selectInput(choices(LENGTHS, s.passwordMinLength, n => `${n} characters`), s.passwordMinLength);
    const guessable = switchInput(s.blockGuessablePasswords);
    const require = selectInput(REQUIRE, s.requireTwoFactor || "off");
    const signIn = panel("Sign-in", { description: "For new passwords and every sign-in." }, rows(
      row("Minimum password length", minLength),
      row("Block easy passwords", guessable, { hint: "Common words, names, repeats and sequences." }),
      row("Require two-factor sign-in", require, {
        hint: tf ? `${tf.on} of ${plural(tf.people, "person", "people")} use it${tf.admins ? `, ${tf.adminsOn} of ${plural(tf.admins, "admin")}` : ""}.` : "",
        explain: "People turn it on under Account. Anyone it applies to sets it up at their next click." }),
    ));

    const hours = selectInput(choices(HOURS, s.sessionHours, n => `${n} hours`), s.sessionHours);
    const idle = selectInput(choices(IDLE, s.idleMinutes, n => `${n} minutes`), s.idleMinutes);
    const sessions = panel("Sessions", { description: `${plural(view.signedIn, "person", "people")} signed in now, ${plural(view.sessions, "session")}.` }, rows(
      row("Sign out after", hours, { hint: "Longer sessions end at once." }),
      row("Sign out when idle", idle, { hint: "Pages that refresh by themselves don’t count.", explain: "Protects a computer left unlocked." }),
      row("Confirm the password", value("After 15 minutes", "muted"), { hint: "Before sensitive actions, such as deleting a database." }),
    ));

    const allow = rulesEditor(s.consoleAllowlist, { example: "203.0.113.7 or 203.0.113.0/24" });
    const proxies = h("input", { type: "text", value: s.trustedProxies.join(", "), placeholder: "172.17.0.1", spellcheck: "false", autocomplete: "off" });
    const you = view.you?.ip ? ` You connect from ${view.you.ip}${view.you.remote ? `, through ${view.you.remote}` : ""}.` : "";
    const access = panel("Console access", { description: "Who can open OpenRDS." }, rows(
      row("Allowed addresses", allow.el, { wide: true, hint: `Empty allows anyone.${you}`,
        explain: "The server itself is always allowed, so the command line works. Through an SSH tunnel, everyone shows as one Docker address." }),
      row("Trusted proxies", proxies, { optional: true, hint: "Only behind a reverse proxy. Separate with commas.",
        explain: "Visitors then show by their real address." }),
    ));

    const keep = selectInput(choices(KEEP, s.auditRetentionDays, n => `${n} days`), s.auditRetentionDays);
    const audit = panel("Audit log", { description: "Who did what, and from where." }, rows(
      row("Keep entries for", keep, { hint: "Older entries are deleted." }),
    ));

    const form = h("form", { class: "settings-form", novalidate: true }, signIn, sessions, access, audit);
    saveBar(form, {
      reset: load,
      save: async () => {
        const settings = await api("security", { method: "PUT", body: { ...s,
          passwordMinLength: Number(minLength.value), blockGuessablePasswords: guessable.checked, requireTwoFactor: require.value,
          sessionHours: Number(hours.value), idleMinutes: Number(idle.value),
          consoleAllowlist: allow.value(), trustedProxies: proxies.value.split(/[\s,]+/).filter(Boolean),
          auditRetentionDays: Number(keep.value) } });
        Object.assign(s, settings);
      },
    });
    el.replaceChildren(head, form, apiKeyPanel());
  }

  function load() {
    return api("security").then(render, (err) => el.replaceChildren(head, panel("Security", {}, empty("error", "Could not load settings", err.message))));
  }
  load();
  return { ...page, el };
}
