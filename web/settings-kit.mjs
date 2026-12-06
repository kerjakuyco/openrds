// The shape every settings page shares: a heading with one short line, then
// sections of rows. A row has its name and a short hint on the left and its
// control on the right; on a narrow screen the control goes under the name.
// A page's changes save together from a bar that appears once something
// changed.
import { h, nextId, help, icon, toast } from "./lib.mjs";

export function settingsHead(title, line, ...actions) {
  const shown = actions.filter(Boolean);
  return h("div", { class: "page-head" }, h("div", null, h("h1", null, title), line ? h("p", { class: "muted" }, line) : null),
    shown.length ? h("div", { class: "page-actions" }, shown) : null);
}

const FORM_CONTROL = "input, select, textarea";

// One setting. control is an element or a list of them; a form control gets
// the row's name as its label. wide puts the control under the text, for
// editors such as a list of addresses.
export function row(label, control, { hint = "", explain = "", wide = false, optional = false } = {}) {
  const id = nextId("setting");
  const controls = [control].flat().filter(Boolean);
  const first = controls[0];
  const labelled = first instanceof Element && first.matches(FORM_CONTROL);
  if (labelled && !first.id) first.id = `${id}-control`;
  const name = h(labelled ? "label" : "span", { class: "setting-name", id: `${id}-name`, for: labelled ? first.id : null },
    label, optional ? h("span", { class: "optional" }, " · optional") : null);
  const hintEl = hint ? h("p", { class: "setting-hint", id: `${id}-hint` }, hint) : null;
  if (labelled && hintEl) first.setAttribute("aria-describedby", `${id}-hint`);
  if (!labelled && first instanceof Element && first.matches("[role=group], [role=radiogroup], fieldset") && !first.hasAttribute("aria-label")) {
    first.setAttribute("aria-labelledby", `${id}-name`);
  }
  const inline = controls.length === 1 && first instanceof Element && first.matches("input.switch");
  return h("div", { class: `setting${wide ? " wide" : inline ? " inline" : ""}` },
    h("div", { class: "setting-text" }, h("div", { class: "setting-title" }, name, explain ? help(explain, `About ${label}`) : null), hintEl),
    h("div", { class: "setting-control" }, ...controls));
}

// Rows in a panel, edge to edge with a rule between them.
export const rows = (...items) => h("div", { class: "settings-rows" }, ...items.flat().filter(Boolean));

// A value that isn't edited here, shown where a control would be.
export const value = (text, cls = "") => h("span", { class: `setting-value ${cls}`.trim() }, text);

export function switchInput(checked, label = "") {
  return h("input", { type: "checkbox", class: "switch", role: "switch", checked: Boolean(checked), "aria-label": label || null });
}

export function selectInput(options, current) {
  const el = h("select", null, options.map(([v, label]) => h("option", { value: String(v), selected: String(v) === String(current) }, label)));
  return el;
}

// The bar under a settings form: hidden until a control differs from how the
// page loaded it, then Discard and Save. save() sends the changes and may
// throw; reset() draws the page again from what was saved.
export function saveBar(form, { save, reset, saved = "Saved." }) {
  const state = () => JSON.stringify([...form.querySelectorAll(FORM_CONTROL)].map(e => e.type === "checkbox" || e.type === "radio" ? e.checked : e.value));
  let clean = state(), busy = false;
  const discard = h("button", { type: "button", class: "btn ghost" }, "Discard");
  const submit = h("button", { type: "submit", class: "btn primary" }, icon("check"), h("span", null, "Save changes"));
  const bar = h("div", { class: "save-bar", role: "region", "aria-label": "Unsaved changes", hidden: true },
    h("span", { class: "save-bar-text" }, h("span", { class: "dot", "aria-hidden": "true" }), "Unsaved changes"), h("span", { class: "save-bar-actions" }, discard, submit));
  const check = () => { if (!busy) bar.hidden = state() === clean; };
  form.addEventListener("input", check);
  form.addEventListener("change", check);
  form.addEventListener("click", () => setTimeout(check)); // removing a row from a list is a click
  discard.addEventListener("click", () => reset());
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    if (busy || state() === clean) return;
    busy = true;
    submit.disabled = discard.disabled = true;
    try {
      await save();
      clean = state();
      bar.hidden = true;
      toast(saved, "success");
    } catch (err) {
      toast(err.message, "error");
    } finally {
      busy = false;
      submit.disabled = discard.disabled = false;
      check();
    }
  });
  form.append(bar);
  return bar;
}
