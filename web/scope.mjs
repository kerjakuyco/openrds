// Scoped access: an operator or viewer limited to some databases, by tag,
// server or name. A database is in reach when any rule matches. The words
// for a scope, the check the server also makes, and the panel and editor on
// a person's page.
import { h, icon, api, btn, modal, panel, alertBox, toast, nextId, plural } from "./lib.mjs";
import { state, sync } from "./store.mjs";

export const scoped = (s) => Boolean(s && (s.tags?.length || s.servers?.length || s.names?.length));

const serverName = (id) => (state.servers || []).find(s => s.id === id)?.name || (id === "local" ? "this server" : id);

// The rule the server applies too.
export function reaches(s, d) {
  if (!scoped(s)) return true;
  return (s.tags || []).some(t => Object.hasOwn(d.tags || {}, t.key) && d.tags[t.key] === t.value)
    || (s.servers || []).some(id => (d.server || "local") === id)
    || (s.names || []).some(n => n.endsWith("*") ? d.name.startsWith(n.slice(0, -1)) : d.name === n);
}

// "tagged env=staging, on ams-1 or named staging-*"
export function scopeText(s) {
  const parts = [];
  if (s?.tags?.length) parts.push(`tagged ${s.tags.map(t => `${t.key}=${t.value}`).join(" or ")}`);
  if (s?.servers?.length) parts.push(`on ${s.servers.map(serverName).join(" or ")}`);
  if (s?.names?.length) parts.push(`named ${s.names.join(" or ")}`);
  return parts.length > 1 ? `${parts.slice(0, -1).join(", ")} or ${parts.at(-1)}` : parts[0] || "";
}

function ruleChips(s) {
  return h("div", { class: "scope-chips" },
    (s.tags || []).map(t => h("span", { class: "scope-chip" }, icon("tag"), `${t.key}=${t.value}`)),
    (s.servers || []).map(id => h("span", { class: "scope-chip" }, icon("host"), serverName(id))),
    (s.names || []).map(n => h("span", { class: "scope-chip" }, icon("db"), n)));
}

const reachOf = (s) => (state.instances || []).filter(d => reaches(s, d));
const reachLine = (s) => {
  const all = state.instances || [], hits = reachOf(s);
  return `${hits.length} of ${plural(all.length, "database")} now${hits.length ? `: ${hits.slice(0, 5).map(d => d.name).join(", ")}${hits.length > 5 ? "…" : ""}` : ""}.`;
};

// A person's page: what they reach, and a way to change it.
export function scopePanel(u, reload) {
  const admin = u.role === "admin", s = u.scope;
  const actions = admin ? [] : [btn([icon("edit"), "Change"], () => editScope(u, reload), "small")];
  return panel("Database access", { description: "Which databases they can see and change.", actions },
    admin ? h("p", { class: "muted" }, "Admins reach every database. Make them an operator or viewer to limit it.")
      : scoped(s) ? h("div", { class: "stack-gap scope-body" },
        h("p", null, h("strong", null, "Only databases "), scopeText(s), "."), ruleChips(s),
        h("p", { class: "muted" }, `Reaches ${reachLine(s)}`),
        h("p", { class: "hint" }, "Other databases, their backups and their events are hidden from them."))
        : h("p", { class: "muted" }, "All databases."));
}

function editScope(u, reload) {
  const s = u.scope || {};
  const name = nextId("scope");
  const radio = (value, label, detail) => {
    const input = h("input", { type: "radio", name, value, checked: (value === "some") === scoped(s), id: nextId("scope-mode") });
    return { input, el: h("label", { class: "card-choice", for: input.id }, input, h("span", { class: "card-body" }, h("strong", null, label), h("small", null, detail))) };
  };
  const all = radio("all", "All databases", "Everything their role allows.");
  const some = radio("some", "Only some databases", "Those with a tag, on a server or with a name.");

  // Tags, with the keys and values databases use offered as you type.
  const known = state.instances || [];
  const keys = h("datalist", { id: nextId("tag-keys") }, [...new Set(known.flatMap(d => Object.keys(d.tags || {})))].sort().map(k => h("option", { value: k })));
  const values = h("datalist", { id: nextId("tag-values") }, [...new Set(known.flatMap(d => Object.values(d.tags || {})))].sort().map(v => h("option", { value: v })));
  const rows = h("div", { class: "tag-rows" });
  const addTag = (key = "", value = "") => {
    const k = h("input", { type: "text", value: key, maxlength: "128", list: keys.id, "aria-label": "Tag key", placeholder: "env", spellcheck: "false", autocomplete: "off" });
    const v = h("input", { type: "text", value, maxlength: "256", list: values.id, "aria-label": "Tag value", placeholder: "staging", spellcheck: "false", autocomplete: "off" });
    const row = h("div", { class: "tag-row" }, k, v, h("button", { type: "button", class: "icon-btn ghost", "aria-label": "Remove tag", onclick: () => { row.remove(); preview(); } }, icon("trash")));
    k.addEventListener("input", preview); v.addEventListener("input", preview);
    rows.append(row);
  };
  (s.tags || []).forEach(t => addTag(t.key, t.value));
  if (!s.tags?.length) addTag();
  const servers = (state.servers || []).map(sv => {
    const input = h("input", { type: "checkbox", value: sv.id, checked: (s.servers || []).includes(sv.id), id: nextId("scope-server") });
    input.addEventListener("change", preview);
    return { input, el: h("label", { class: "check", for: input.id }, input, h("span", null, h("strong", null, sv.name), h("small", null, plural(sv.databases?.length || 0, "database")))) };
  });
  const names = h("input", { type: "text", id: nextId("scope-names"), value: (s.names || []).join(", "), placeholder: "staging-*, reports", spellcheck: "false", autocomplete: "off" });
  names.addEventListener("input", preview);

  const read = () => !some.input.checked ? {} : {
    tags: [...rows.children].map(r => [...r.querySelectorAll("input")].map(i => i.value.trim())).filter(([k]) => k).map(([key, value]) => ({ key, value })),
    servers: servers.filter(x => x.input.checked).map(x => x.input.value),
    names: names.value.split(/[\s,]+/).filter(Boolean),
  };
  const rules = h("div", { class: "scope-rules" },
    h("p", { class: "field-label" }, "Databases tagged"), rows, btn([icon("plus"), "Add tag"], () => { addTag(); rows.lastElementChild.querySelector("input").focus(); }, "small"),
    servers.length > 1 ? [h("p", { class: "field-label" }, "Or on these servers"), h("div", { class: "scope-servers" }, servers.map(x => x.el))] : null,
    h("label", { class: "field-label", for: names.id }, "Or named"), names,
    h("p", { class: "hint" }, "Exact names, or the start of one followed by *. Separate with commas."),
    keys, values);
  const result = h("div", { class: "scope-preview", role: "status" });
  function preview() {
    rules.hidden = !some.input.checked;
    const next = read();
    result.replaceChildren(!some.input.checked ? alertBox("They reach every database their role allows.", "info")
      : scoped(next) ? alertBox(`Reaches ${reachLine(next)}`, reachOf(next).length ? "info" : "warn")
        : alertBox("Add a tag, a server or a name.", "warn"));
  }
  [all, some].forEach(x => x.input.addEventListener("change", preview));
  preview();
  modal({
    title: `Database access for ${u.name}`, kicker: "Users", confirm: "Save", wide: true,
    body: [
      h("div", { class: "cards cols-2", role: "radiogroup", "aria-label": "Access" }, all.el, some.el),
      rules, result,
      h("p", { class: "hint" }, "New databases they create must fit too: the form adds the tag for them."),
    ],
    run: async () => {
      const next = read();
      if (some.input.checked && !scoped(next)) throw new Error("Add a tag, a server or a name, or choose all databases.");
      await api(`users/${u.id}/scope`, { method: "PUT", body: next });
      toast(scoped(next) ? `${u.name} now reaches only databases ${scopeText(next)}.` : `${u.name} reaches every database.`, "success");
      await sync();
      await reload();
    },
  });
}
