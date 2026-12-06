// Settings: the console's own settings in one place, each section a page
// under #/settings/… with a menu of the sections beside it.
import { h, icon, plural, nextId } from "./lib.mjs";
import { state, can } from "./store.mjs";

const SECTIONS = [
  { key: "storage", path: "backup-storage", label: "Backup storage", icon: "cloud", group: "Workspace", keywords: "s3 offsite copy bucket" },
  { key: "alarms", path: "alarms", label: "Alarms", icon: "bell", group: "Workspace", keywords: "thresholds cpu memory connections lag disk metrics" },
  { key: "notifications", path: "notifications", label: "Notifications", icon: "alert", group: "Workspace", admin: true, keywords: "alerts slack telegram email webhook" },
  { key: "users", path: "users", label: "Users", icon: "users", group: "Access", admin: true, keywords: "invite people roles team" },
  { key: "security", path: "security", label: "Security", icon: "shield", group: "Access", admin: true, keywords: "password session allowlist idle timeout" },
  { key: "audit", path: "audit", label: "Audit log", icon: "list", group: "Access", admin: true, keywords: "sign-in history who export" },
  { key: "domain", path: "domain", label: "Domain and HTTPS", icon: "globe", group: "System", admin: true, keywords: "address url public ip https ssl tls certificate lets encrypt dns" },
  { key: "updates", path: "updates", label: "Updates", icon: "download", group: "System", admin: true, keywords: "version upgrade new release engine patches images" },
  { key: "account", path: "account", label: "Account", icon: "key", group: "You", keywords: "password name profile theme" },
];

// The sections this account may open, in menu order.
export const settingsSections = () => SECTIONS.filter(s => !s.admin || can("admin"));
export const settingsHref = (key) => `#/settings/${SECTIONS.find(s => s.key === key).path}`;

const behind = () => can("admin") ? state.host?.update?.behind || 0 : 0;

// Puts a section's page beside the settings menu.
export function inSettings(key, view) {
  const updates = h("span", { class: "count", hidden: true });
  const groups = [];
  for (const s of settingsSections()) {
    let group = groups.at(-1);
    if (group?.name !== s.group) groups.push(group = { name: s.group, items: [] });
    group.items.push(h("a", { href: settingsHref(s.key), "data-section": s.key, "aria-current": s.key === key ? "page" : null },
      icon(s.icon), h("span", { class: "label" }, s.label), s.key === "updates" ? updates : null));
  }
  const menu = h("nav", { class: "settings-nav", "aria-label": "Settings" }, groups.map(g => {
    const id = nextId("settings-group");
    return h("div", { class: "settings-group", role: "group", "aria-labelledby": id }, h("p", { class: "settings-label", id }, g.name), g.items);
  }));
  const showUpdates = () => {
    const n = behind();
    updates.hidden = !n;
    updates.textContent = n ? String(n) : "";
    const name = state.host?.update?.version;
    updates.title = n ? `${name ? `OpenRDS ${name} is out` : "A new version"}: ${plural(n, "change")} since yours` : "";
  };
  showUpdates();
  return {
    ...view,
    nav: "settings",
    crumbs: [["Settings", "#/settings"], ...(view.crumbs || [])],
    el: h("div", { class: "settings-page" }, h("div", { class: "settings-layout" }, menu, h("div", { class: "settings-main" }, view.el))),
    update(changed) {
      if (changed.has("host")) showUpdates();
      view.update?.(changed);
    },
  };
}
