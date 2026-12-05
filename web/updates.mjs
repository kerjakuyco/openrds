// Settings → Updates: the version that runs, newer ones on the branch it
// follows, and updating from here. Administrators only.
import { h, icon, api, panel, alertBox, empty, keyValues, plural, ago, btn, modal, toast } from "./lib.mjs";
import { can } from "./store.mjs";
import { enginePatchesPanel } from "./patches.mjs";

const STEPS = [["download", "Download"], ["build", "Build"], ["restart", "Restart"]];
const HOUR = 3600000, DAY = 24 * HOUR;
const day = (v) => new Date(v).toLocaleDateString(undefined, { dateStyle: "medium" });
const short = (rev = "") => rev.slice(0, 7);

function versionLabel(v) {
  if (!v?.revision) return "Unknown";
  return v.time ? `${v.short} · ${day(v.time)}` : v.short;
}

export function updatesView() {
  const page = { title: "Updates", nav: "updates", crumbs: [["Updates"]] };
  const head = h("div", { class: "page-head" }, h("div", null, h("h1", null, "Updates"),
    h("p", { class: "muted" }, "New versions of OpenRDS, installed from here, and patches for your database engines.")));
  if (!can("admin")) {
    return { ...page, el: h("div", { class: "stack-gap" }, head, panel("Updates", {}, empty("key", "Admins only", "Ask an admin to update OpenRDS."))) };
  }
  const check = btn([icon("refresh"), h("span", null, "Check now")], () => load(true));
  head.append(h("div", { class: "page-actions" }, check));
  const body = h("div", { class: "stack-gap" }, panel("This version", {}, empty("spinner", "Loading…", "")));
  const patches = enginePatchesPanel();
  const el = h("div", { class: "stack-gap" }, head, body, patches.el);
  let info = null, timer = 0, closed = false, lost = false, checking = false, logOpen = false, autoChecked = false;
  let startedOn = null; // the version this page came with; another one means the update finished

  const details = (text) => text ? h("details", { class: "disclosure", open: logOpen, ontoggle: (e) => { logOpen = e.target.open; } },
    h("summary", null, "Details"), h("pre", { class: "logs" }, text)) : null;

  function steps(run) {
    const at = run.step === "rollback" ? 2 : Math.max(0, STEPS.findIndex(([key]) => key === run.step));
    return h("ol", { class: "move-steps" }, STEPS.map(([, label], i) => h("li", { class: i < at ? "done" : i === at ? "current" : "" },
      i < at ? icon("check") : i === at ? icon("spinner", "icon spin") : h("span", { class: "move-dot" }), label)));
  }

  function progress(run) {
    const note = lost ? "OpenRDS is restarting. This page reconnects by itself."
      : run.step === "rollback" ? "The new version didn’t start. Going back to the old one…"
        : run.step === "build" ? "Building takes a few minutes. Databases keep running."
          : "Databases keep running.";
    return panel(`Updating to ${short(run.to)}`, { description: run.by ? `Started by ${run.by} ${ago(run.startedAt)}.` : "" },
      steps(run), h("p", { class: "muted note-line" }, icon("info"), h("span", null, note)), details(run.log));
  }

  // How the last update ended, for an hour after a success and a week after a failure.
  function outcome(run) {
    const age = Date.now() - Date.parse(run.finishedAt || run.startedAt);
    if (run.state === "done" && age < HOUR) {
      return alertBox(`Updated to ${short(run.to)} ${ago(run.finishedAt)}${run.by ? ` by ${run.by}` : ""}.`, "success");
    }
    if (run.state === "failed" && age < 7 * DAY) {
      return alertBox(h("span", null, h("strong", null, "The last update didn’t finish. "), run.error), "error", details(run.log));
    }
    return null;
  }

  function confirmUpdate(v) {
    modal({
      title: "Update OpenRDS?",
      body: [h("p", null, `${v.version.short || "This version"} → ${v.latest.short}: ${plural(v.behind, "change")}.`),
        h("p", { class: "muted" }, "Databases keep running. The console restarts near the end, and this page reconnects. You stay signed in.")],
      confirm: "Update now",
      run: async () => {
        info = await api("update", { method: "POST", body: { revision: v.latest.revision } });
        render();
        schedule();
      },
    });
  }

  function newVersion(v) {
    const list = h("ul", { class: "timeline" }, v.changes.map(c => h("li", null,
      h("span", { class: "muted" }, c.time ? day(c.time) : ""),
      h("div", null, h("strong", null, c.subject || c.short), h("small", { class: "muted" }, c.short)))));
    const older = v.behind > v.changes.length ? h("p", { class: "muted" }, `And ${plural(v.behind - v.changes.length, "older change")}.`) : null;
    const foot = v.available
      ? h("div", { class: "row update-foot" },
        h("p", { class: "muted note-line" }, icon("info"), h("span", null, "Databases keep running. The console restarts, which takes a minute or two.")),
        btn([icon("download"), h("span", null, "Update now")], () => confirmUpdate(v), "primary"))
      : alertBox(v.reason || "Updating from here isn’t possible right now.", "info");
    return panel("New version", { counter: v.behind, description: v.latest ? `${v.latest.short} · ${day(v.latest.time)}` : "" }, list, older, foot);
  }

  function render() {
    const v = info, run = v.run, running = run?.state === "running";
    const upToDate = v.checkedAt && !v.behind && !v.checkError && !running;
    const parts = [running ? null : run && outcome(run), panel("This version", {}, keyValues([
      ["Version", versionLabel(v.version)],
      ["Latest change", v.version.subject || "—"],
      ["Follows", v.branch || "—"],
      ["Last checked", checking ? "Checking…" : v.checkedAt ? ago(v.checkedAt) : "Not yet"],
    ], "cols-4"),
    v.checkError ? alertBox(v.checkError, "warn") : null,
    upToDate ? h("div", { class: "all-good" }, icon("ok"), h("div", null, h("strong", null, "You have the latest version."),
      h("p", { class: "muted" }, "OpenRDS checks for new ones by itself."))) : null)];
    if (running) parts.push(progress(run));
    else {
      if (v.behind > 0) parts.push(newVersion(v));
      else if (v.reason && v.checkedAt) parts.push(alertBox(v.reason, "info"));
    }
    check.disabled = checking || running;
    body.replaceChildren(...parts.filter(Boolean));
  }

  function schedule() {
    clearTimeout(timer);
    if (!closed && (info?.run?.state === "running" || lost)) timer = setTimeout(() => load(), 2000);
  }

  async function load(checkNow = false) {
    if (checkNow) {
      checking = true;
      if (info) render();
    }
    try {
      const next = await api(`update${checkNow ? "?check=1" : ""}`, { background: !checkNow });
      if (closed) return;
      startedOn ??= next.version.revision;
      if (next.version.revision !== startedOn) {
        // A new console answered: its pages may have changed too.
        toast(`Updated to ${next.version.short}.`, "success");
        setTimeout(() => location.reload(), 1500);
      }
      lost = false;
      info = next;
    } catch (err) {
      if (closed) return;
      if (info?.run?.state === "running" && (err.status === 0 || err.status >= 500)) lost = true; // the console restarts
      else if (!info) {
        body.replaceChildren(panel("This version", {}, empty("alert", "Couldn’t load updates", err.message)));
        return;
      } else toast(err.message, "error");
    } finally {
      if (checkNow) checking = false;
    }
    if (closed) return;
    render();
    schedule();
    if (!info.checkedAt && !autoChecked && !checkNow) {
      autoChecked = true;
      load(true);
    }
  }
  load();
  return { ...page, el, destroy() { closed = true; clearTimeout(timer); patches.destroy(); } };
}
