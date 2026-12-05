// Restore drills: a backup restored into a temporary database that nothing
// can reach, checked and deleted. Weekly in the maintenance window, or when
// someone asks.
import { h, icon, modal, api, when, ago } from "./lib.mjs";
import { track } from "./store.mjs";

// A drill's outcome, for tables and settings rows.
export function drillChip(r) {
  if (!r) return null;
  const title = `${r.ok ? "Tested" : "Failed"} ${when(r.at)}: ${r.detail}`;
  return r.ok ? h("span", { class: "status good", title }, icon("ok"), "Verified")
    : h("span", { class: "status critical", title }, icon("error"), "Failed");
}

// "Opened with 3 tables, 1.2 MiB" reads on after a backup's name.
const opened = (r) => `${r.detail.charAt(0).toLowerCase()}${r.detail.slice(1)}`;

// The Settings tab's value: the schedule and how the latest drill went.
export function drillSummary(d) {
  const r = d.lastDrill;
  return h("span", { class: "stack" },
    h("span", null, d.restoreDrills ? "Weekly, in the maintenance window" : "Off"),
    r ? h("small", { class: "drill-line" }, drillChip(r), h("span", { class: "muted" }, ` ${ago(r.at)} · ${r.detail}`))
      : h("small", { class: "muted" }, d.latestBackupAt ? "Not tested yet." : "Waiting for a first backup."));
}

function confirmDrill({ kicker, intro, path, label, what, weekly = false, onDone }) {
  modal({
    title: "Test restore?", kicker, confirm: "Test restore",
    body: [
      h("p", null, intro),
      h("ul", { class: "plain-list" },
        h("li", null, h("strong", null, "Out of reach. "), "The temporary database has no port and at most 1 CPU. Nothing connects to it."),
        h("li", null, h("strong", null, "As long as a restore. "), "Usually a few minutes, longer for big backups."),
        weekly ? h("li", null, h("strong", null, "Counts for the week. "), "The weekly drill skips this database for six days.") : null),
    ],
    run: async () => {
      track(label, api(path, { method: "POST" }), { success: (r) => `${what} ${opened(r)}.`, onDone });
    },
  });
}

// Test the newest backup of a database.
export function testRestore(d, onDone) {
  confirmDrill({
    kicker: d.name, path: `instances/${d.name}/drill`, label: `Test restore of ${d.name}`, what: `The newest backup of ${d.name}`, weekly: d.restoreDrills, onDone,
    intro: `OpenRDS restores the newest backup of ${d.name} into a temporary database, checks that it opens, then deletes it. ${d.name} keeps running.`,
  });
}

// Test one backup, also of a database that is gone.
export function testBackup(b, onDone) {
  confirmDrill({
    kicker: b.name, path: `backups/${b.id}/drill`, label: `Test restore of ${b.name}`, what: `The ${when(b.createdAt)} backup of ${b.name}`, onDone,
    intro: `OpenRDS restores the ${when(b.createdAt)} backup into a temporary database, checks that it opens, then deletes it.`,
  });
}
