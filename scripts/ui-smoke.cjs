// Run against an installed test workspace with playwright-core on NODE_PATH.
const assert = require("node:assert/strict");
const { execFileSync } = require("node:child_process");
const { randomBytes, createHmac } = require("node:crypto");
const { readFileSync } = require("node:fs");
const { createServer } = require("node:net");
const path = require("node:path");
const { chromium } = require("playwright-core");

const compose = (...args) => execFileSync("docker", ["compose", ...args], { encoding: "utf8" }).trim();
const base = `http://${compose("port", "openrds", "8080")}`;
const token = compose("exec", "-T", "openrds", "openrds", "api-key");
const name = `ui-${randomBytes(5).toString("hex")}`;
const admin = { username: `ci-${randomBytes(4).toString("hex")}`, password: randomBytes(12).toString("hex") };
const viewer = { username: `${admin.username}-v`, password: randomBytes(12).toString("hex") };
const second = { username: `${admin.username}-2`, password: randomBytes(12).toString("hex") };
// An S3-compatible gateway for backup storage, on the control plane's network.
const gateway = { name: `ui-s3-${randomBytes(4).toString("hex")}`, secret: randomBytes(16).toString("hex"), bucket: "openrds-ui" };
async function api(resource, method = "GET", body) { // authenticated with the API key
  const res = await fetch(`${base}/api/${resource}`, { method, headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" }, body: body && JSON.stringify(body) });
  assert.ok(res.ok, `${method} ${resource} returned ${res.status}`);
  return res.status === 204 ? null : res.json();
}
// Delete for the cleanup, after any operation still running on it, such as
// the base backup a database takes by itself after an upgrade.
async function remove(resource) {
  for (let tries = 1; ; tries++) {
    const res = await fetch(`${base}/api/${resource}`, { method: "DELETE", headers: { Authorization: `Bearer ${token}` } });
    if (res.ok || res.status !== 409 || tries === 60) return assert.ok(res.ok, `DELETE ${resource} returned ${res.status}`);
    await new Promise(resolve => setTimeout(resolve, 2000));
  }
}
// The code an authenticator app shows (RFC 6238), steps ahead of now.
function totp(secret, ahead = 0) {
  let bits = 0, value = 0;
  const key = [];
  for (const c of secret.replace(/\s/g, "")) {
    value = (value << 5) | "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567".indexOf(c);
    bits += 5;
    if (bits >= 8) { key.push((value >>> (bits - 8)) & 255); bits -= 8; }
  }
  const msg = Buffer.alloc(8);
  msg.writeBigUInt64BE(BigInt(Math.floor(Date.now() / 30000) + ahead));
  const mac = createHmac("sha1", Buffer.from(key)).update(msg).digest();
  return String((mac.readUInt32BE(mac[19] & 15) & 0x7fffffff) % 1000000).padStart(6, "0");
}
async function freePort() {
  const s = createServer();
  await new Promise((resolve, reject) => s.once("error", reject).listen(0, "127.0.0.1", resolve));
  const port = s.address().port;
  await new Promise(resolve => s.close(resolve));
  return port;
}
async function run() {
  const browser = await chromium.launch({ channel: process.env.BROWSER_CHANNEL || "chrome" });
  try {
    const page = await browser.newPage({ viewport: { width: 1440, height: 960 } });
    const errors = [];
    // Sensitive actions ask for the password again after 15 minutes without one.
    await page.addLocatorHandler(page.getByRole("dialog", { name: /Confirm it.s you/ }), async (dialog) => {
      await dialog.getByLabel("Password", { exact: true }).fill(admin.password);
      await dialog.getByRole("button", { name: "Continue" }).click();
      await dialog.waitFor({ state: "hidden" });
    });
    page.on("pageerror", err => errors.push(err.message));
    // A fresh install asks for the administrator account straight away. If
    // accounts already exist, sign in through an invite made with the API key.
    await page.goto(base);
    const setup = page.getByRole("heading", { name: "Create your administrator account" });
    const signIn = page.getByRole("heading", { name: "Open your workspace" });
    await setup.or(signIn).waitFor();
    assert.equal(await page.getByLabel("Admin token").count(), 0, "setup must not ask for a token");
    if (await setup.isVisible()) {
      await page.getByLabel("Your name").fill("CI Administrator");
      await page.getByLabel("Username", { exact: true }).fill(admin.username);
      await page.getByLabel("Password", { exact: true }).fill(admin.password);
      await page.getByLabel("Confirm password", { exact: true }).fill(admin.password);
      await page.getByRole("button", { name: "Create account and continue" }).click();
    } else {
      const invite = await api("users", "POST", { username: admin.username, name: "CI Administrator", role: "admin" });
      await page.goto(`${base}/#/invite/${invite.secret}`);
      await page.getByLabel("Choose a password", { exact: true }).fill(admin.password);
      await page.getByLabel("Confirm password", { exact: true }).fill(admin.password);
      await page.getByRole("button", { name: "Create my account" }).click();
    }
    await page.locator(".dash-hero h1").waitFor();
    // A new server offers its engines; with databases, the next step instead.
    const firstRun = page.getByRole("heading", { name: "Create your first database" });
    await firstRun.or(page.getByLabel("Next step")).first().waitFor();

    // Create through the wizard, starting from the dashboard's engine picker when it is there.
    if (await firstRun.isVisible()) {
      await page.getByRole("button", { name: /^PostgreSQL/ }).click();
    } else {
      await page.locator('nav#nav [data-nav="databases"]').click();
      await page.locator("#new-db").click();
    }
    await page.getByRole("heading", { name: "Create database", level: 1 }).waitFor();
    const next = page.getByRole("button", { name: "Next", exact: true });
    // Step 1, engine and name: Next waits for a valid name.
    await next.click();
    await page.locator(".field-error").filter({ hasText: "lowercase letters" }).first().waitFor();
    await page.getByLabel("DB instance identifier").fill(name);
    await page.getByText("Dev and test", { exact: true }).click();
    await next.click();
    // Step 2, size.
    await page.getByText("Custom", { exact: true }).click();
    await page.getByLabel("CPU limit (vCPU)").fill("0.5");
    await page.getByLabel("Memory limit (MiB)").fill("256");
    const quotas = (await api("host")).volumeQuota.state === "supported";
    const disk = page.getByRole("spinbutton", { name: /^Data volume limit \(GiB\)/ });
    await disk.fill(quotas ? "2" : "");
    await next.click();
    // Step 3, access and backups.
    await page.getByLabel("Host port", { exact: true }).fill(String(await freePort()));
    assert.ok(await page.getByRole("switch", { name: /^Apply engine patches automatically/ }).isChecked(), "new databases take engine patches");
    assert.ok(await page.getByRole("switch", { name: /^Test the latest backup every week/ }).isChecked(), "new databases get restore drills");
    await next.click();
    // Step 4: the review, with Edit back to a step, and the optional settings.
    const reviewCard = page.locator(".review-card");
    await reviewCard.getByText("Sundays 04:00–04:30 UTC · patches applied automatically").waitFor();
    await reviewCard.getByText("Weekly, in the maintenance window").waitFor();
    await reviewCard.getByText("0.5 vCPU · 256 MiB").waitFor();
    await reviewCard.locator(".review-group", { hasText: "Size" }).getByRole("button", { name: /^Edit/ }).click();
    await page.locator(".create-steps [aria-current=step]").filter({ hasText: "Size" }).waitFor();
    await page.locator(".create-steps button").filter({ hasText: "Review" }).click();
    await reviewCard.waitFor();
    await page.getByLabel("Parameter to add").selectOption("max_connections");
    await page.getByRole("button", { name: "Add parameter" }).click();
    await page.getByLabel("max_connections value").fill("120");
    await page.getByRole("button", { name: "Add tag" }).click();
    await page.getByLabel("Tag key").fill("env");
    await page.getByLabel("Tag value").fill("ci");
    await page.getByRole("button", { name: "Create database" }).click();
    await page.waitForURL(new RegExp(`#/databases/${name}$`), { timeout: 60000 });
    await page.locator("h1 .status").filter({ hasText: "Running" }).waitFor({ timeout: 360000 });
    await page.getByText("0.5 vCPU · 256 MiB").first().waitFor();
    // The overview shows health at a glance; connection strings are one tab away.
    await page.getByRole("heading", { name: "Recent events" }).waitFor();
    await page.locator(".tile").first().waitFor();
    await page.getByRole("tab", { name: "Connect", exact: true }).click();

    // Connection guide: one string to copy; show the password, then open the code examples.
    const conn = page.locator(".conn-string pre");
    await conn.filter({ hasText: "openrds:••••••••@" }).waitFor();
    await page.getByRole("button", { name: "Show password" }).click();
    const uri = await conn.filter({ hasText: /openrds:[a-f0-9]{48}@/ }).innerText();
    assert.ok(/^postgresql:\/\/openrds:[a-f0-9]{48}@127\.0\.0\.1:\d+\/app$/.test(uri), `Expected a loopback URI with the password, got ${uri}`);
    await page.getByText("Code examples and options").click();
    await page.getByLabel("Language or tool").selectOption("node");
    await page.locator("pre").filter({ hasText: "new pg.Pool" }).waitFor();

    // Connection pooling: turned on in place, with its own connection string.
    await page.getByRole("button", { name: "Turn on pooling" }).click();
    await page.getByRole("dialog").getByText("Each transaction borrows", { exact: false }).waitFor();
    await page.getByRole("dialog").getByRole("button", { name: "Turn on" }).click();
    await page.getByText("Through the connection pooler").waitFor({ timeout: 60000 });
    await page.locator("code").filter({ hasText: `openrds-${name}-pooler:6432` }).waitFor();

    // Database users: create a read-only user and see its password once,
    // change the owner password, then delete the user.
    await page.getByRole("tab", { name: "Users", exact: true }).click();
    await page.getByRole("button", { name: "Create user" }).click();
    let dialog = page.getByRole("dialog");
    await dialog.getByLabel("Username").fill("reporting");
    await dialog.getByText("Read only", { exact: true }).click();
    await dialog.getByRole("button", { name: "Create user" }).click();
    dialog = page.getByRole("dialog").filter({ hasText: "reporting is ready" });
    await dialog.locator("pre").filter({ hasText: /^[a-f0-9]{48}$/ }).waitFor();
    await dialog.getByRole("button", { name: "Done" }).click();
    const reporting = page.locator("tbody tr").filter({ hasText: "reporting" });
    await reporting.filter({ hasText: "Read only" }).waitFor();
    await page.locator("tbody tr").filter({ hasText: "Owner" }).getByRole("button", { name: "Actions" }).click();
    await page.getByRole("menuitem", { name: "Change password" }).click();
    await page.getByRole("dialog").getByRole("button", { name: "Change password" }).click();
    await page.getByRole("dialog").filter({ hasText: "New password for openrds" }).getByRole("button", { name: "Done" }).click();
    await reporting.getByRole("button", { name: "Actions" }).click();
    await page.getByRole("menuitem", { name: "Delete user" }).click();
    dialog = page.getByRole("dialog");
    await dialog.getByPlaceholder("reporting").fill("reporting");
    await dialog.getByRole("button", { name: "Delete user" }).click();
    await reporting.waitFor({ state: "detached" });

    // Network access: open a public port for one address, then close it.
    await page.getByRole("tab", { name: "Connect", exact: true }).click();
    const network = page.locator("section.panel").filter({ has: page.getByRole("heading", { name: "Connectivity & security" }) });
    // Its own row: a server with a private address also shows "Private access: Off".
    const publicRow = network.locator("dl > div").filter({ has: page.getByText("Public access", { exact: true }) });
    await publicRow.getByText("Off", { exact: true }).waitFor();
    await network.getByRole("button", { name: "Edit network" }).click();
    dialog = page.getByRole("dialog");
    await dialog.getByRole("switch", { name: /Public access/ }).check();
    const publicPort = await freePort();
    await dialog.getByLabel("Public port").fill(String(publicPort));
    await dialog.getByRole("button", { name: "Add source" }).click();
    await dialog.getByPlaceholder("203.0.113.7 or 203.0.113.0/24").fill("203.0.113.7");
    await dialog.getByRole("button", { name: "Save network access" }).click();
    await network.getByText(`On · port ${publicPort}`).waitFor({ timeout: 60000 });
    await page.locator(".conn-string pre").filter({ hasText: `:${publicPort}/app` }).waitFor(); // the internet string appears
    const firewall = page.locator("section.panel").filter({ has: page.getByRole("heading", { name: /^Firewall rules/ }) });
    await firewall.getByRole("cell", { name: "203.0.113.7/32" }).waitFor();
    await page.getByText("TLS is not required", { exact: false }).waitFor();
    await network.getByRole("button", { name: "Edit network" }).click();
    await page.getByRole("dialog").getByRole("switch", { name: /Public access/ }).uncheck();
    await page.getByRole("dialog").getByRole("button", { name: "Save network access" }).click();
    await publicRow.getByText("Off", { exact: true }).waitFor({ timeout: 60000 });
    assert.ok(await page.getByRole("link", { name: "CA certificate" }).getAttribute("href") === "/api/tls/ca.pem");

    // Read replica: created from the Overview, followed, then promoted.
    await page.getByRole("tab", { name: "Overview", exact: true }).click();
    const replicaPanel = page.locator("section.panel").filter({ has: page.getByRole("heading", { name: /^Read replicas/ }) });
    await replicaPanel.getByText("No read replicas").waitFor();
    await replicaPanel.getByRole("button", { name: "Create read replica" }).click();
    dialog = page.getByRole("dialog");
    const replicaName = `${name}-replica`;
    await dialog.getByLabel("Replica DB identifier").fill(replicaName);
    await dialog.getByLabel("Host port").fill(String(await freePort()));
    await dialog.getByRole("button", { name: "Create replica" }).click();
    await page.waitForURL(new RegExp(`#/databases/${replicaName}$`), { timeout: 360000 });
    await page.locator(".kicker").filter({ hasText: `Read replica of ${name}` }).waitFor();
    const replication = page.locator("section.panel").filter({ has: page.getByRole("heading", { name: "Replication", exact: true }) });
    await replication.getByText("Replicating").waitFor({ timeout: 60000 });
    await page.getByRole("tab", { name: "Users", exact: true }).click();
    await page.getByText("A read replica has the users and passwords of its source", { exact: false }).waitFor();
    assert.ok(await page.getByRole("button", { name: "Create user" }).isDisabled(), "users are managed on the source");
    await page.getByRole("tab", { name: "Monitoring" }).click();
    await page.getByRole("heading", { name: "Replica lag" }).waitFor();
    await page.locator(".page-actions").getByRole("button", { name: "Actions" }).click();
    await page.getByRole("menuitem", { name: "Promote to standalone" }).click();
    dialog = page.getByRole("dialog");
    await dialog.getByPlaceholder(replicaName).fill(replicaName);
    await dialog.getByRole("button", { name: "Promote" }).click();
    await page.getByText(`${replicaName} is now a standalone database.`).waitFor({ timeout: 120000 });
    await page.locator(".kicker").filter({ hasText: "Read replica" }).waitFor({ state: "detached" });
    await api(`instances/${replicaName}`, "DELETE");
    await page.goto(`${base}/#/databases/${name}/overview`);
    await replicaPanel.getByText("No read replicas").waitFor({ timeout: 30000 });

    // Monitoring renders the container's four charts, the engine's four, the data
    // volume's when it has a size, and their table view.
    await page.getByRole("tab", { name: "Monitoring" }).click();
    await page.getByRole("heading", { name: "CPU utilization" }).waitFor();
    await page.getByRole("heading", { name: "Buffer cache hit ratio" }).waitFor();
    await page.getByRole("heading", { name: "Longest running statement" }).waitFor();
    assert.equal(await page.locator("figure.chart").count(), quotas ? 9 : 8);
    await page.getByRole("button", { name: "Table" }).first().click();
    await page.locator(".chart-table").first().waitFor();

    // Performance: what runs now and the statements that take the most time.
    await page.getByRole("tab", { name: "Performance" }).click();
    await page.getByRole("heading", { name: "Running now" }).waitFor();
    await page.getByRole("heading", { name: "Top statements" }).waitFor();
    await page.locator("table").filter({ hasText: "Total time" }).or(page.getByText("No statements yet")).first().waitFor({ timeout: 30000 });

    // Logs, configuration and storage
    await page.getByRole("tab", { name: "Logs", exact: true }).click();
    await page.locator("pre.logs").filter({ hasText: "ready to accept connections" }).waitFor();
    await page.getByRole("tab", { name: "Settings", exact: true }).click();
    const row = page.locator("tr").filter({ hasText: "max_connections" });
    await row.getByText("120", { exact: true }).waitFor();
    await row.getByText("Applied").waitFor();
    await page.getByRole("button", { name: "Measure usage" }).click();
    await page.getByRole("status").filter({ hasText: quotas ? "used of 2 GiB" : "used · uncapped" }).waitFor();
    // Settings change in place, one at a time.
    const backupsRow = page.locator(".set-row").filter({ hasText: "Automated backups" });
    await backupsRow.getByRole("button", { name: "Change" }).click();
    await page.getByRole("dialog").getByLabel("Keep automated backups for").selectOption("3");
    await page.getByRole("dialog").getByLabel("Frequency", { exact: true }).selectOption("6");
    await page.getByRole("dialog").getByText("Keeps about 12 backups", { exact: false }).waitFor();
    await page.getByRole("dialog").getByRole("button", { name: "Save backups" }).click();
    await backupsRow.getByText("3 days", { exact: false }).waitFor({ timeout: 30000 });
    await backupsRow.getByText("Every 6 hours from", { exact: false }).waitFor();
    // The build it runs, and a maintenance window of its own for engine patches.
    await page.locator(".set-row").filter({ hasText: "Engine build" }).getByText(/^PostgreSQL 18\.\d+/).waitFor();
    const upkeepRow = page.locator(".set-row").filter({ hasText: /^Maintenance/ });
    await upkeepRow.getByText("Patches apply automatically.").waitFor();
    await upkeepRow.getByRole("button", { name: "Change" }).click();
    const upkeep = page.getByRole("dialog");
    await upkeep.getByLabel("Maintenance day", { exact: true }).selectOption("1");
    await upkeep.getByLabel("Start", { exact: true }).selectOption(String(23 * 60 + 30));
    await upkeep.getByLabel("Length", { exact: true }).selectOption("60");
    await upkeep.getByRole("switch", { name: /^Apply engine patches automatically/ }).uncheck();
    assert.ok(await upkeep.getByRole("switch", { name: /^Test the latest backup every week/ }).isChecked(), "restore drills stay on");
    await upkeep.getByRole("button", { name: "Save maintenance" }).click();
    await upkeepRow.getByText("Tuesday 23:30 – Wednesday 00:30 UTC").waitFor({ timeout: 30000 });
    await upkeepRow.getByText("You apply patches.").waitFor();
    const drillRow = page.locator(".set-row").filter({ hasText: /^Restore drills/ });
    await drillRow.getByText("Weekly, in the maintenance window").waitFor();
    // Point-in-time recovery: archiving starts with a restart, then the first base backup opens the window.
    const pitrRow = page.locator(".set-row").filter({ hasText: "Point-in-time recovery" });
    await pitrRow.getByRole("switch").check();
    await page.getByRole("dialog").getByRole("button", { name: "Turn on" }).click();
    await pitrRow.getByText("On", { exact: true }).waitFor({ timeout: 120000 });

    // Snapshot from the maintenance tab
    await page.getByRole("tab", { name: "Backups", exact: true }).click();
    await page.getByRole("button", { name: "Restore to point in time" }).click({ timeout: 180000 });
    await page.getByRole("dialog").getByText("Any second from", { exact: false }).waitFor();
    await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click();
    await page.getByRole("button", { name: "Take snapshot" }).click();
    await page.getByText(`Snapshot of ${name} saved`, { exact: false }).waitFor({ timeout: 120000 });
    // A restore drill opens the newest backup in a database of its own, then marks it verified.
    await page.getByRole("button", { name: "Test restore" }).click();
    await page.getByRole("dialog").getByRole("button", { name: "Test restore" }).click();
    await page.getByText(`The newest backup of ${name} opened with`, { exact: false }).waitFor({ timeout: 300000 });
    await page.locator('td[data-label="Restore test"]').getByText("Verified").first().waitFor({ timeout: 30000 });

    // Modify with a deferred apply, then reboot to apply it.
    await page.getByRole("link", { name: "Modify" }).first().click();
    await page.getByRole("heading", { name: `Modify ${name}` }).waitFor();
    await page.getByText("Small", { exact: true }).click();
    await page.getByRole("button", { name: "Continue" }).click();
    const review = page.getByRole("dialog");
    await review.getByRole("heading", { name: "Summary of modifications" }).waitFor();
    await review.getByRole("row").filter({ hasText: "CPU limit" }).waitFor();
    await review.getByRole("button", { name: "Modify database" }).click();
    await page.waitForURL(new RegExp(`#/databases/${name}$`));
    await page.getByText("Changes apply at the next restart", { exact: false }).waitFor({ timeout: 30000 });
    await page.getByRole("button", { name: "Actions" }).click();
    await page.getByRole("menuitem", { name: "Reboot" }).click();
    await page.getByRole("dialog").getByRole("button", { name: "Reboot database" }).click();
    await page.getByText(`${name} rebooted.`, { exact: false }).waitFor({ timeout: 300000 });
    await page.getByText("Changes apply at the next restart", { exact: false }).waitFor({ state: "detached", timeout: 30000 });
    await page.getByText("1 vCPU · 1 GiB").first().waitFor();

    // Inventory search
    await page.locator('nav#nav [data-nav="databases"]').click();
    await page.getByRole("heading", { name: "Databases", level: 1 }).waitFor();
    // Selecting a row previews it beside the list, with quick actions.
    await page.locator(`#fleet-list tr[data-name="${name}"] td.c-status`).click();
    const preview = page.getByRole("complementary", { name: `${name} preview` });
    await preview.getByRole("link", { name: "Open" }).waitFor();
    await preview.locator(".trend").first().waitFor();
    await page.keyboard.press("Escape");
    await preview.waitFor({ state: "detached" });
    await page.keyboard.press("/");
    assert.equal(await page.evaluate(() => document.activeElement.id), "search");
    await page.locator("#search").fill("env=ci");
    await page.getByRole("link", { name: `Open ${name}` }).waitFor();
    assert.equal(await page.locator("#fleet-list tbody tr").count(), 1);
    // Bulk actions: tick rows, then tag them or take snapshots from the bar.
    const tick = page.getByLabel(`Select ${name}`, { exact: true });
    const bulk = page.getByRole("region", { name: "Selected databases" });
    await tick.check();
    await bulk.getByText("1 selected").waitFor();
    await bulk.getByRole("button", { name: "Tags" }).click();
    await page.getByRole("menuitem", { name: "Add tag…" }).click();
    let tagging = page.getByRole("dialog", { name: "Tag 1 database" });
    await tagging.getByLabel("Key", { exact: true }).fill("team");
    await tagging.getByLabel("Value", { exact: true }).fill("ui");
    await tagging.getByText("Adds team=ui to 1 database.").waitFor();
    await tagging.getByRole("button", { name: "Add tag" }).click();
    let progress = page.getByRole("dialog", { name: "Tagging 1 database team=ui" });
    await progress.getByText("All done.").waitFor({ timeout: 60000 });
    await progress.locator(".modal-foot").getByRole("button", { name: "Close" }).click();
    assert.equal((await api("instances")).find(d => d.name === name).tags.team, "ui");
    await bulk.waitFor({ state: "detached" }); // the selection clears once it starts
    const snapshots = (await api(`backups?name=${name}&kind=manual&limit=100`)).total;
    await tick.check();
    await bulk.getByRole("button", { name: /^Snapshot/ }).click();
    await page.getByRole("dialog", { name: "Take 1 snapshot?" }).getByRole("button", { name: "Take 1 snapshot" }).click();
    progress = page.getByRole("dialog", { name: "Taking 1 snapshot" });
    await progress.getByText("All done.").waitFor({ timeout: 180000 });
    await progress.locator(".modal-foot").getByRole("button", { name: "Close" }).click();
    assert.equal((await api(`backups?name=${name}&kind=manual&limit=100`)).total, snapshots + 1);

    // Jump to: Ctrl+K finds a database by part of its name.
    await page.keyboard.press("Control+K");
    const jump = page.getByRole("dialog", { name: "Jump to" });
    await jump.getByRole("combobox").fill(name.slice(0, 8));
    await jump.getByRole("option", { name: new RegExp(name) }).waitFor();
    await page.keyboard.press("Enter");
    await page.waitForURL(new RegExp(`#/databases/${name}$`));
    // Settings is one sidebar link; its sections have their own menu, and old addresses still work.
    await page.locator('nav#nav [data-nav="settings"]').click();
    await page.waitForURL(/#\/settings\/backup-storage$/);
    const settingsMenu = page.getByRole("navigation", { name: "Settings" });
    for (const section of ["Backup storage", "Alarms", "Notifications", "Users", "Security", "Audit log", "Updates", "Account"]) {
      await settingsMenu.getByRole("link", { name: section, exact: true }).waitFor();
    }
    assert.equal(await page.locator('nav#nav [data-nav="settings"]').getAttribute("aria-current"), "page");
    await page.goto(`${base}/#/audit`);
    await page.waitForURL(/#\/settings\/audit$/);

    // Servers: the console's own, and how to add another.
    await page.locator('nav#nav [data-nav="servers"]').click();
    await page.getByRole("heading", { name: "Servers", exact: true }).waitFor();
    const thisServer = page.getByRole("article", { name: "This server" });
    await thisServer.getByText("Online", { exact: true }).waitFor();
    await thisServer.getByText(name, { exact: true }).waitFor();
    await page.getByText("Why add servers?").waitFor();
    await page.locator("#add-server").click();
    const wizard = page.getByRole("dialog");
    await wizard.getByText("usermod -aG docker openrds", { exact: false }).waitFor();
    await wizard.getByRole("button", { name: "Next" }).click();
    await wizard.getByLabel("SSH address").waitFor();
    await wizard.getByRole("button", { name: "Back" }).click();
    await wizard.getByRole("button", { name: "Cancel" }).click();
    // Disks: the card leads to the server's disks, with the system disk and how to add more.
    await thisServer.getByRole("link", { name: /^(Add disks|Disks)$/ }).click();
    await page.waitForURL(/#\/servers\/local\/disks$/);
    await page.getByRole("heading", { name: "Disks", exact: true }).waitFor();
    const systemDisk = page.getByRole("article", { name: "System disk" });
    await systemDisk.getByText("Ready", { exact: true }).waitFor();
    await systemDisk.getByRole("link", { name, exact: true }).waitFor();
    await page.getByRole("heading", { name: /^Found on this server/ }).waitFor();
    await page.getByRole("heading", { name: "Add more storage" }).waitFor();

    // Backups: one page; schedules are a tab, one row per database, changed in place.
    await page.locator('nav#nav [data-nav="backups"]').click();
    await page.getByRole("tab", { name: "Schedules" }).click();
    await page.waitForURL(/#\/backups\/schedules$/);
    const schedule = page.locator(".sched-row").filter({ hasText: name });
    await schedule.getByText("Kept 3 days", { exact: false }).waitFor();
    await schedule.getByText("Every 6 hours from", { exact: false }).waitFor();
    await schedule.getByRole("button", { name: "Change" }).click();
    await page.getByRole("dialog").getByRole("heading", { name: "Automated backups" }).waitFor();
    await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click();

    // Backup storage: providers fill in their usual settings.
    await page.locator('nav#nav [data-nav="settings"]').click();
    await settingsMenu.getByRole("link", { name: "Backup storage", exact: true }).click();
    await page.getByRole("heading", { name: "Connect storage" }).waitFor();
    await page.getByText("Cloudflare R2", { exact: true }).click();
    assert.equal(await page.getByLabel("Region", { exact: true }).inputValue(), "auto");
    assert.ok((await page.getByLabel("Endpoint URL").inputValue()).includes("r2.cloudflarestorage.com"));
    // Encryption: turned on with a new key, whose recovery key shows once and
    // must be kept before the dialog closes; then turned off again.
    const control = compose("ps", "-q", "openrds");
    const controlNet = execFileSync("docker", ["inspect", "-f", "{{range $k, $v := .NetworkSettings.Networks}}{{$k}} {{end}}", control], { encoding: "utf8" }).trim().split(" ")[0];
    execFileSync("docker", ["run", "-d", "--name", gateway.name, "--network", controlNet, "-e", "ROOT_ACCESS_KEY=ui-access", "-e", "ROOT_SECRET_KEY",
      "versity/versitygw:latest", "posix", "/tmp"], { env: { ...process.env, ROOT_SECRET_KEY: gateway.secret } });
    execFileSync("docker", ["exec", gateway.name, "mkdir", "-p", `/tmp/${gateway.bucket}`]);
    for (let i = 0; ; i++) { // the gateway takes a moment to listen
      try {
        await api("storage", "PUT", { provider: "other", endpoint: `http://${gateway.name}:7070`, region: "us-east-1", bucket: gateway.bucket, prefix: "ui/",
          accessKeyId: "ui-access", secretAccessKey: gateway.secret, pathStyle: true });
        break;
      } catch (err) { if (i > 30) throw err; await new Promise(resolve => setTimeout(resolve, 1000)); }
    }
    await page.reload();
    const encryption = page.locator("section.panel").filter({ has: page.getByRole("heading", { name: "Encryption" }) });
    await encryption.getByText("Off. Copies are stored as they are", { exact: false }).waitFor();
    await encryption.getByRole("button", { name: "Turn on encryption" }).click();
    await page.getByRole("dialog").getByRole("button", { name: "Turn on encryption" }).click();
    const reveal = page.getByRole("dialog", { name: "Save your recovery key" });
    const shown = (await reveal.locator(".key-reveal pre").textContent()).trim();
    assert.match(shown, /^ORK1(-[A-Z2-7]{5}){11}$/);
    assert.equal(await reveal.getByRole("button", { name: "Close" }).count(), 0, "the key dialog closes only once the key is kept");
    assert.ok(await reveal.getByRole("button", { name: "Done" }).isDisabled());
    const [keyFile] = await Promise.all([page.waitForEvent("download"), reveal.getByRole("button", { name: "Download as a file" }).click()]);
    assert.match(keyFile.suggestedFilename(), /^openrds-recovery-key-[0-9a-f]{8}\.txt$/);
    assert.ok(readFileSync(await keyFile.path(), "utf8").includes(shown), "the file holds the recovery key");
    await reveal.getByLabel(/I saved the recovery key/).check();
    await reveal.getByRole("button", { name: "Done" }).click();
    await encryption.getByText("Encrypted, AES-256").waitFor({ timeout: 30000 });
    await encryption.getByRole("button", { name: "Turn off" }).click();
    await page.getByRole("dialog").getByRole("button", { name: "Turn off" }).click();
    await encryption.getByText("Off. Copies are stored as they are", { exact: false }).waitFor({ timeout: 30000 });
    await api("storage", "DELETE");

    // Alarms: the recommended set watches every database; add one for this
    // database, turn it off, then delete it.
    await settingsMenu.getByRole("link", { name: "Alarms", exact: true }).click();
    await page.getByRole("heading", { name: "Alarms", level: 1 }).waitFor();
    const alarms = page.locator("section.panel").filter({ has: page.getByRole("heading", { name: /^Alarms/ }) });
    const alarmCell = (title) => alarms.locator('td[data-label="Alarm"]').filter({ hasText: title });
    await alarmCell("CPU above 90%").waitFor();
    await alarmCell("Data volume above 85% full").waitFor();
    await page.getByRole("button", { name: "Add alarm" }).first().click();
    const alarm = page.getByRole("dialog");
    await alarm.getByLabel("Metric").selectOption("connections");
    await alarm.getByLabel("Threshold").fill("95");
    await alarm.getByLabel("Severity").selectOption("critical");
    await alarm.getByText("Chosen databases", { exact: true }).click();
    await alarm.getByRole("button", { name: "Add alarm" }).click();
    await alarm.getByText("Choose at least one database.").waitFor();
    await alarm.getByText(name, { exact: true }).click();
    await alarm.getByRole("button", { name: "Add alarm" }).click();
    await alarm.waitFor({ state: "hidden" });
    const added = alarms.getByRole("row").filter({ hasText: "Connections above 95% of the maximum" }).filter({ has: page.getByRole("link", { name, exact: true }) });
    await added.getByRole("link", { name, exact: true }).waitFor();
    await added.getByText("Critical", { exact: true }).waitFor();
    await added.getByRole("switch").click();
    await added.getByText("Off", { exact: true }).waitFor();
    await added.getByRole("button", { name: /More actions for/ }).click();
    await page.getByRole("menuitem", { name: "Delete" }).click();
    await page.getByRole("dialog").getByRole("button", { name: "Delete" }).click();
    await added.waitFor({ state: "detached" });

    // Notifications: a channel whose test message cannot arrive is not saved.
    await settingsMenu.getByRole("link", { name: "Notifications", exact: true }).click();
    await page.getByRole("heading", { name: "Notifications", level: 1 }).waitFor();
    await page.getByRole("button", { name: "Add channel" }).first().click();
    const channel = page.getByRole("dialog");
    await channel.getByText("Webhook", { exact: true }).click();
    await channel.getByLabel("Name", { exact: true }).fill("ci hook");
    await channel.getByLabel("Webhook URL").fill(`http://127.0.0.1:${await freePort()}/hook`);
    assert.ok(await channel.getByRole("checkbox", { name: /^Alarms/ }).isChecked(), "new channels receive alarms");
    assert.ok(await channel.getByRole("checkbox", { name: /^Maintenance/ }).isChecked(), "new channels hear about engine patches");
    await channel.getByRole("button", { name: "Send test and add" }).click();
    await channel.getByText("The test message did not arrive", { exact: false }).waitFor();
    await channel.getByRole("button", { name: "Cancel" }).click();
    await page.getByText("No channels yet").waitFor();

    // Security settings save together from the bar a change brings up; the audit log records the change and checks out.
    await settingsMenu.getByRole("link", { name: "Security", exact: true }).click();
    await page.getByRole("heading", { name: "Security", level: 1 }).waitFor();
    const saveBar = page.getByRole("region", { name: "Unsaved changes" });
    assert.equal(await saveBar.isVisible(), false, "the save bar waits for a change");
    const sessionRules = page.locator("section.panel").filter({ has: page.getByRole("heading", { name: "Sessions", exact: true }) });
    const idle = sessionRules.getByLabel("Sign out when idle", { exact: true });
    await idle.selectOption("120");
    await saveBar.getByRole("button", { name: "Discard" }).waitFor();
    await saveBar.getByRole("button", { name: "Save changes" }).click();
    await page.getByText("Saved.", { exact: true }).first().waitFor();
    await saveBar.waitFor({ state: "hidden" });
    await idle.selectOption("0");
    await Promise.all([page.waitForResponse(r => r.url().endsWith("/api/security") && r.request().method() === "PUT" && r.ok()),
      saveBar.getByRole("button", { name: "Save changes" }).click()]);
    await settingsMenu.getByRole("link", { name: "Audit log", exact: true }).click();
    await page.getByRole("heading", { name: "Audit log", level: 1 }).waitFor();
    await page.getByRole("cell", { name: /Change security settings/ }).first().waitFor();
    await page.getByRole("button", { name: "Check integrity" }).click();
    await page.getByRole("dialog").getByRole("heading", { name: "The log is intact" }).waitFor();
    await page.getByRole("dialog").getByRole("button", { name: "Done" }).click();
    // Updates show the version this install was built from, and check by themselves.
    await settingsMenu.getByRole("link", { name: "Updates", exact: true }).click();
    await page.getByRole("heading", { name: "Updates", level: 1 }).waitFor();
    const thisVersion = page.locator("section.panel").filter({ has: page.getByRole("heading", { name: "This version" }) });
    await thisVersion.getByText(/^(v\d+\.\d+\.\d+( \+ \d+ · [0-9a-f]{7})?|[0-9a-f]{7})( · .+)?$/).waitFor(); // v0.2.0, v0.2.0 + 3 · 1a2b3c4, or 1a2b3c4
    await page.getByRole("button", { name: "Check now" }).click();
    await thisVersion.getByText(/just now|min ago/).waitFor({ timeout: 120000 });
    // Engine patches list the images databases run. No check here: it downloads them.
    const enginePatches = page.locator("section.panel").filter({ has: page.getByRole("heading", { name: /^Engine patches/ }) });
    await enginePatches.getByRole("button", { name: "Check for patches" }).waitFor();
    const image = enginePatches.getByRole("row").filter({ has: page.locator("code", { hasText: "postgres:18-alpine" }) });
    await image.getByRole("link", { name, exact: true }).waitFor();
    // Getting started ticks itself off: the database made above is done, and the page leads on or says all is set.
    await page.goto(`${base}/#/getting-started`);
    await page.getByRole("heading", { name: "Getting started", level: 1 }).waitFor();
    const startSteps = page.getByRole("region", { name: "Your steps" });
    await startSteps.locator("li.done").filter({ hasText: "Create a database" }).waitFor();
    await startSteps.getByText("Next step", { exact: true }).or(startSteps.getByRole("heading", { name: "You’re all set" })).waitFor();
    await page.getByRole("button", { name: "Hide from sidebar" }).click();
    await page.locator("#nav-start").waitFor({ state: "hidden" }); // a hidden checklist leaves the sidebar
    await page.getByRole("button", { name: "Show in sidebar" }).click();
    await page.getByRole("button", { name: "Hide from sidebar" }).waitFor();
    await page.goto(`${base}/#/settings/account`);
    await page.getByText("This browser", { exact: true }).waitFor();

    // Restore form is prefilled from the snapshot.
    await page.locator('nav#nav [data-nav="backups"]').click();
    await page.getByRole("tab", { name: "Snapshots" }).click();
    await page.waitForURL(/#\/backups\/snapshots$/);
    await page.locator(".panel-head h2").filter({ hasText: "Snapshots" }).waitFor();
    const snapshot = page.locator("tbody tr").filter({ hasText: name });
    await snapshot.first().waitFor({ timeout: 60000 });
    await snapshot.first().getByRole("link", { name: /Restore the/ }).click(); // bulk actions took a second one
    await page.getByRole("heading", { name: "Restore snapshot" }).waitFor();
    assert.equal(await page.getByLabel("DB instance identifier").inputValue(), `${name}-restore`);
    assert.equal(await disk.inputValue(), quotas ? "2" : "");
    assert.equal(await page.getByLabel("max_connections value").inputValue(), "120");
    await page.getByRole("link", { name: "Cancel" }).click();

    // Engine upgrade in place: the same database moves to the latest version.
    await page.goto(`${base}/#/databases/${name}/configuration`);
    const versionRow = page.locator(".set-row").filter({ hasText: "Engine version" });
    await versionRow.getByRole("button", { name: "Upgrade" }).click();
    const upgrade = page.getByRole("dialog");
    await upgrade.getByText("Same endpoint.", { exact: false }).waitFor();
    await upgrade.getByRole("textbox").fill(name);
    await upgrade.getByRole("button", { name: "Upgrade" }).click();
    await page.getByText(`${name} now runs PostgreSQL`, { exact: false }).waitFor({ timeout: 300000 });

    await page.locator('nav#nav [data-nav="events"]').click();
    await page.locator("#result-filter").selectOption("completed");
    await page.locator("#search").fill("Create snapshot"); // on the first page, however much happened since
    await page.locator("#activity-list tr").filter({ hasText: name }).filter({ hasText: "Create snapshot" }).first().waitFor();

    const account = page.locator("#account button").first();
    await account.click();
    await page.getByRole("menuitemradio", { name: "Dark" }).click();
    assert.equal(await page.evaluate(() => document.documentElement.dataset.theme), "dark");
    await account.click();
    await page.getByRole("menuitemradio", { name: "Match system" }).click();

    // Invite a viewer, accept the link in another browser, and check what a viewer can do.
    await page.locator('nav#nav [data-nav="settings"]').click();
    await settingsMenu.getByRole("link", { name: "Users", exact: true }).click();
    await page.getByRole("button", { name: "Invite user" }).click();
    const invite = page.getByRole("dialog");
    await invite.getByLabel("Name", { exact: true }).fill("CI Viewer");
    await invite.getByLabel("Username").fill(viewer.username);
    await invite.getByText("Viewer", { exact: true }).click();
    await invite.getByRole("button", { name: "Create invite link" }).click();
    const link = await page.getByRole("dialog").locator("pre").filter({ hasText: "/#/invite/" }).innerText();
    await page.getByRole("dialog").getByRole("button", { name: "Done" }).click();
    const other = await browser.newContext({ viewport: { width: 1280, height: 900 } });
    const guest = await other.newPage();
    guest.on("pageerror", err => errors.push(`viewer: ${err.message}`));
    await guest.goto(link);
    await guest.getByRole("heading", { name: "Welcome, CI Viewer" }).waitFor();
    await guest.getByLabel("Choose a password", { exact: true }).fill(viewer.password);
    await guest.getByLabel("Confirm password", { exact: true }).fill(viewer.password);
    await guest.getByRole("button", { name: "Create my account" }).click();
    await guest.locator(".dash-hero h1").waitFor();
    assert.equal(await guest.locator("#nav-create").isVisible(), false, "viewers cannot create databases");
    await guest.locator('nav#nav [data-nav="settings"]').click();
    await guest.getByRole("heading", { name: "Backup storage", level: 1 }).waitFor();
    assert.equal(await guest.getByRole("navigation", { name: "Settings" }).getByRole("link", { name: "Users", exact: true }).count(), 0, "viewers cannot manage users");
    await guest.goto(`${base}/#/databases/${name}/connectivity`);
    await guest.getByText("Read only").first().waitFor();
    await guest.getByText("Viewers can’t see passwords", { exact: false }).waitFor();
    await other.close();
    await page.getByRole("cell", { name: /CI Viewer/ }).first().waitFor();
    assert.ok(await page.locator(".table-wrap").first().evaluate(w => w.scrollWidth <= w.clientWidth), "the users table fits beside the settings menu");
    // One page per person: limit the viewer to databases tagged env=ci.
    await page.getByRole("link", { name: "CI Viewer" }).click();
    await page.getByRole("heading", { name: "CI Viewer", level: 1 }).waitFor();
    for (const heading of ["Account", "Two-factor sign-in", "Database access", "Sessions", "API tokens", "Recent activity"]) {
      await page.getByRole("heading", { name: heading, exact: true }).first().waitFor();
    }
    const access = page.locator("section.panel").filter({ has: page.getByRole("heading", { name: "Database access" }) });
    await access.getByText("All databases.").waitFor();
    await access.getByRole("button", { name: "Change" }).click();
    const scope = page.getByRole("dialog", { name: "Database access for CI Viewer" });
    await scope.locator("label.card-choice").filter({ hasText: "Only some databases" }).click();
    await scope.getByLabel("Tag key").first().fill("env");
    await scope.getByLabel("Tag value").first().fill("ci");
    await scope.locator(".scope-preview").filter({ hasText: name }).waitFor();
    await scope.getByRole("button", { name: "Save" }).click();
    await access.getByText("Only databases tagged env=ci.", { exact: false }).waitFor();
    const activity = page.locator("section.panel").filter({ has: page.getByRole("heading", { name: "Recent activity" }) });
    await activity.getByRole("button", { name: "About the account" }).click();
    await activity.getByText("Change user’s access").waitFor();
    const scoped = await browser.newContext({ viewport: { width: 1280, height: 900 } });
    const limited = await scoped.newPage();
    limited.on("pageerror", err => errors.push(`scoped viewer: ${err.message}`));
    await limited.goto(base);
    await limited.getByLabel("Username", { exact: true }).fill(viewer.username);
    await limited.getByLabel("Password", { exact: true }).fill(viewer.password);
    await limited.getByRole("button", { name: /Sign in/ }).click();
    await limited.locator(".dash-hero h1").waitFor();
    await limited.goto(`${base}/#/databases`);
    await limited.locator(".scope-note").filter({ hasText: "tagged env=ci" }).waitFor();
    await limited.getByRole("link", { name: `Open ${name}` }).waitFor();
    const everything = await api("instances");
    for (const listed of await limited.locator("#fleet-list tr[data-name]").evaluateAll(rows => rows.map(r => r.dataset.name))) {
      assert.equal(everything.find(d => d.name === listed)?.tags?.env, "ci", `${listed} is outside the viewer's access`);
    }
    await scoped.close();
    await settingsMenu.getByRole("link", { name: "Users", exact: true }).click();
    await page.locator("tr").filter({ hasText: "CI Viewer" }).getByText("Some databases").waitFor();

    // Personal API tokens: made on the account page, shown once, used by a script, revoked.
    await settingsMenu.getByRole("link", { name: "Account", exact: true }).click();
    const tokens = page.locator("section.panel").filter({ has: page.getByRole("heading", { name: "API tokens" }) });
    await tokens.getByRole("button", { name: "New token" }).first().click();
    const making = page.getByRole("dialog", { name: "New API token" });
    await making.getByLabel("Name", { exact: true }).fill("CI script");
    await making.locator("label.card-choice").filter({ hasText: "Viewer" }).click();
    await making.getByRole("button", { name: "Create token" }).click();
    const once = page.getByRole("dialog", { name: "Copy your new token" });
    const personal = (await once.locator(".key-reveal pre").first().textContent()).trim();
    assert.match(personal, /^ordt_/);
    await once.getByRole("button", { name: "Done" }).click();
    const byToken = await fetch(`${base}/api/session`, { headers: { Authorization: `Bearer ${personal}` } });
    assert.equal(byToken.status, 200);
    assert.equal((await byToken.json()).tokenName, "CI script");
    await tokens.getByRole("button", { name: "Actions for CI script" }).click();
    await page.getByRole("menuitem", { name: "Revoke…" }).click();
    await page.getByRole("dialog", { name: "Revoke “CI script”?" }).getByRole("button", { name: "Revoke" }).click();
    await tokens.getByText("CI script").waitFor({ state: "detached" });
    assert.equal((await fetch(`${base}/api/instances`, { headers: { Authorization: `Bearer ${personal}` } })).status, 401);
    await settingsMenu.getByRole("link", { name: "Security", exact: true }).click();
    const keyPanel = page.locator("section.panel").filter({ has: page.getByRole("heading", { name: "API key" }) });
    await keyPanel.getByText(token.slice(-4)).first().waitFor();
    await keyPanel.getByRole("button", { name: "Rotate key" }).click();
    await page.getByRole("dialog", { name: "Rotate the API key?" }).getByRole("button", { name: "Cancel" }).click(); // this run keeps using the key

    // Two-factor sign-in: set up from the account page, then a code after the password.
    await settingsMenu.getByRole("link", { name: "Account", exact: true }).click();
    const twoFactor = page.locator(".setting").filter({ has: page.getByText("Two-factor sign-in", { exact: true }) });
    await twoFactor.getByRole("button", { name: "Set up" }).click();
    const enroll = page.getByRole("dialog", { name: "Set up two-factor sign-in" });
    const secret = (await enroll.locator(".tf-setup pre").textContent()).trim();
    assert.match(await enroll.getByRole("link", { name: "Open in authenticator app", includeHidden: true }).getAttribute("href"), /^otpauth:\/\/totp\/OpenRDS:/);
    await enroll.getByLabel("Enter the 6-digit code it shows").fill(totp(secret));
    const codes = page.getByRole("dialog", { name: "Save your recovery codes" });
    await codes.getByText("Two-factor sign-in is on.", { exact: false }).waitFor();
    assert.equal(await codes.locator(".recovery-codes li").count(), 10);
    assert.ok(await codes.getByRole("button", { name: "Done" }).isDisabled(), "the codes stay until saved");
    await codes.getByLabel("I saved my recovery codes").check();
    await codes.getByRole("button", { name: "Done" }).click();
    await twoFactor.getByText("10 of 10 left").waitFor();
    await page.locator("#account button").first().click();
    await page.getByRole("menuitem", { name: "Sign out" }).click();
    await page.getByLabel("Username", { exact: true }).fill(admin.username);
    await page.getByLabel("Password", { exact: true }).fill(admin.password);
    await page.getByRole("button", { name: /Sign in/ }).click();
    await page.getByRole("heading", { name: "Enter your code" }).waitFor();
    await page.getByLabel("Code from your authenticator app").fill(totp(secret, 1));
    await twoFactor.getByText("10 of 10 left").waitFor(); // back where the session ended
    // Required for administrators: one without it sets it up before anything else.
    const invited = await api("users", "POST", { username: second.username, name: "CI Second Admin", role: "admin" });
    await page.goto(`${base}/#/settings/security`);
    const requirement = page.getByLabel("Require two-factor sign-in", { exact: true });
    await requirement.selectOption("admins");
    await Promise.all([page.waitForResponse(r => r.url().endsWith("/api/security") && r.request().method() === "PUT" && r.ok()),
      page.getByRole("button", { name: "Save changes" }).click()]);
    const third = await browser.newContext({ viewport: { width: 1280, height: 900 } });
    const newcomer = await third.newPage();
    newcomer.on("pageerror", err => errors.push(`second admin: ${err.message}`));
    await newcomer.goto(`${base}/#/invite/${invited.secret}`);
    await newcomer.getByLabel("Choose a password", { exact: true }).fill(second.password);
    await newcomer.getByLabel("Confirm password", { exact: true }).fill(second.password);
    await newcomer.getByRole("button", { name: "Create my account" }).click();
    await newcomer.getByRole("heading", { name: "Set up two-factor sign-in" }).waitFor();
    await newcomer.getByLabel("Enter the 6-digit code it shows").fill(totp((await newcomer.locator(".tf-setup pre").textContent()).trim()));
    await newcomer.getByLabel("I saved my recovery codes").check();
    await newcomer.getByRole("button", { name: "Done" }).click();
    await newcomer.locator(".dash-hero h1").waitFor();
    await third.close();
    await requirement.selectOption("off");
    await Promise.all([page.waitForResponse(r => r.url().endsWith("/api/security") && r.request().method() === "PUT" && r.ok()),
      page.getByRole("button", { name: "Save changes" }).click()]);

    for (const width of [1440, 390, 320]) {
      await page.setViewportSize({ width, height: 900 });
      for (const hash of ["#/", "#/databases", `#/databases/${name}`]) {
        await page.goto(`${base}/${hash}`);
        await page.getByText(name, { exact: true }).first().waitFor();
        assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `horizontal overflow at ${width}px on ${hash}`);
      }
      await page.goto(`${base}/#/settings/security`);
      await page.getByRole("heading", { name: "Security", level: 1 }).waitFor();
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `horizontal overflow at ${width}px in settings`);
      await page.goto(`${base}/#/databases/new`);
      await page.getByRole("heading", { name: "Create database", level: 1 }).waitFor();
      assert.ok(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), `horizontal overflow at ${width}px in the create wizard`);
      if (width === 390) {
        // The wizard's Back and Next stay at the bottom of the screen.
        assert.equal(await page.locator(".wizard-nav").evaluate(el => getComputedStyle(el).position), "fixed");
        // Cards: tick boxes wait for Select, then a tap ticks a card rather than opening it.
        await page.goto(`${base}/#/databases`);
        const card = page.locator("tr.fleet-row", { hasText: name }).first();
        await card.waitFor();
        assert.ok(!(await card.locator("td.c-pick").isVisible()), "tick boxes wait for Select on phones");
        await page.getByRole("button", { name: "Select", exact: true }).click();
        await card.locator(".db-link").click();
        await page.locator(".bulk-bar").getByText("1 selected").waitFor();
        assert.ok(page.url().endsWith("#/databases"), "a tap in select mode ticks the card");
        await page.getByRole("button", { name: "Done", exact: true }).click();
        await page.locator(".bulk-bar").waitFor({ state: "detached" });
        // A database: further down, the tabs stay under the top bar, with its name and Connect above them.
        await page.goto(`${base}/#/databases/${name}`);
        await page.locator("#tab-panel").waitFor();
        await page.evaluate(() => scrollTo(0, 600));
        await page.locator(".db-sticky.stuck .db-mini").getByText(name, { exact: true }).waitFor();
      }
      if (process.env.OPENRDS_SCREENSHOTS && width !== 320) {
        await page.screenshot({ path: path.join(process.env.OPENRDS_SCREENSHOTS, `openrds-${width}.png`), fullPage: true });
      }
    }
    await page.setViewportSize({ width: 1440, height: 900 });
    await page.locator("#account button").first().click();
    await page.getByRole("menuitem", { name: "Sign out" }).click();
    await page.getByRole("heading", { name: "Open your workspace" }).waitFor();
    assert.deepEqual(errors, []);
    console.log("Browser: first-run setup, the create wizard with parameters and tags, overview, maintenance window and engine patches, restore drill, backup encryption and its recovery key, connectivity guide, connection pooling, database users and passwords, network access, read replica and promotion, backup storage, jump to, settings menu, backups tabs, servers, notifications, security settings and their save bar, audit log, updates, getting started, sessions, monitoring, performance, logs, configuration, point-in-time recovery, snapshot, deferred modify and reboot, search and preview, restore form, engine upgrade, events, themes, bulk tags and snapshots, invite and viewer role, a person's page and scoped access, personal API tokens, two-factor sign-in and its requirement, phone cards with select mode, sticky tabs and the wizard's bottom bar, and sign out passed.");
  } finally {
    await browser.close();
    if ((await api("storage")).bucket === gateway.bucket) await api("storage", "DELETE");
    try { execFileSync("docker", ["rm", "-f", gateway.name], { stdio: "ignore" }); } catch { /* never started */ }
    try { compose("exec", "-T", "openrds", "rm", "-f", "/var/lib/openrds/backup-keys.json"); } catch { /* no keys */ }
    for (const rule of (await api("alarms")).rules) if ((rule.databases || []).includes(name)) await api(`alarms/${rule.id}`, "DELETE");
    for (const db of await api("instances")) if (db.name === name) await remove(`instances/${name}`);
    for (const b of await api("backups")) if (b.name === name) await api(`backups/${b.id}`, "DELETE");
    const rules = (await api("security")).settings;
    if (rules.requireTwoFactor !== "off") await api("security", "PUT", { ...rules, requireTwoFactor: "off" });
    for (const u of await api("users")) if ([admin.username, viewer.username, second.username].includes(u.username)) await api(`users/${u.id}`, "DELETE");
  }
}
run().catch(err => { console.error(err); process.exitCode = 1; });
