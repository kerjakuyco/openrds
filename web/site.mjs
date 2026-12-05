// Settings → Domain and HTTPS: where people open the console, a domain with
// a certificate from Let's Encrypt, and the built-in certificate for the
// server's address. Administrators only.
import { h, icon, api, panel, alertBox, empty, keyValues, btn, modal, toast, chip, codeBlock, copyText, nextId } from "./lib.mjs";
import { can, sync } from "./store.mjs";

const day = (v) => new Date(v).toLocaleDateString(undefined, { dateStyle: "medium" });
const when = (v) => new Date(v).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" });
const AGREEMENT = "https://letsencrypt.org/repository/";

function copyChip(text) {
  return h("button", { type: "button", class: "endpoint", title: `Copy ${text}`, "aria-label": `Copy ${text}`,
    onclick: async () => { const ok = await copyText(text); toast(ok ? `Copied ${text}.` : "Copy failed.", ok ? "success" : "warn"); } },
  h("span", null, text), icon("copy"));
}

const link = (url) => h("a", { href: url, target: "_blank", rel: "noopener" }, url);

export function siteView() {
  const page = { title: "Domain and HTTPS", nav: "settings", crumbs: [["Domain and HTTPS"]] };
  const head = h("div", { class: "page-head" }, h("div", null, h("h1", null, "Domain and HTTPS"),
    h("p", { class: "muted" }, "Where people open this console, and its certificate.")));
  if (!can("admin")) {
    return { ...page, el: h("div", { class: "stack-gap" }, head, panel("Domain", {}, empty("key", "Admins only", "Ask an admin to change the domain."))) };
  }
  const body = h("div", { class: "stack-gap" }, panel("Address", {}, empty("spinner", "Loading…", "")));
  const el = h("div", { class: "stack-gap" }, head, body);
  let view = null, timer = 0, closed = false, watchUntil = 0;

  // Let's Encrypt usually answers within a minute: the page watches meanwhile.
  const waiting = () => view?.domain && !view.certificate && !view.error;
  function schedule() {
    clearTimeout(timer);
    if (!closed && (view?.working || (waiting() && Date.now() < watchUntil))) timer = setTimeout(load, 2000);
  }

  async function load() {
    try { view = await api("site", { background: true }); }
    catch (err) {
      if (!view) body.replaceChildren(panel("Address", {}, empty("alert", "Couldn’t load the address", err.message)));
      else toast(err.message, "error");
      return;
    }
    if (closed) return;
    render();
    schedule();
  }

  async function save(domain) {
    view = await api("site", { method: "PUT", body: { domain } });
    watchUntil = Date.now() + 3 * 60000;
    render();
    schedule();
    sync(); // databases' public address may follow the domain
  }

  function domainInput(value = "") {
    return h("input", { type: "text", value, placeholder: "db.example.com", spellcheck: "false", autocapitalize: "none", autocomplete: "off", id: nextId("domain"), "aria-label": "Domain" });
  }

  function changeDomain() {
    const input = domainInput(view.domain);
    modal({
      title: "Change domain", kicker: "Domain and HTTPS", confirm: "Change domain",
      body: [h("label", { class: "field-label", for: input.id }, "New domain"), input,
        h("p", { class: "hint" }, `Point it at ${view.ip || "this server"} first.`)],
      run: () => save(input.value.trim()),
    });
    input.select();
  }

  function removeDomain() {
    modal({
      title: `Remove ${view.domain}?`, kicker: "Domain and HTTPS", confirm: "Remove domain", tone: "danger",
      body: [h("p", null, `The console goes back to ${view.address} and its built-in certificate.`)],
      run: async () => { await save(""); toast("Domain removed.", "success"); },
    });
  }

  function retry() {
    return btn([icon("refresh"), h("span", null, "Try now")], async (b) => {
      b.disabled = true;
      try {
        view = await api("site/retry", { method: "POST" });
        watchUntil = Date.now() + 3 * 60000;
        render();
        schedule();
      } catch (err) { toast(err.message, "error"); b.disabled = false; }
    }, "small");
  }

  function addressPanel() {
    const trusted = Boolean(view.certificate && view.url.includes(view.domain));
    return panel("Address", {}, keyValues([
      ["Open at", link(view.url)],
      ["Certificate", trusted ? chip("Trusted · Let’s Encrypt", "good") : chip("Built-in · browsers warn once", "warn")],
      trusted ? ["Also at", link(view.address)] : null,
    ].filter(Boolean)));
  }

  function addForm() {
    const input = domainInput();
    const add = h("button", { type: "submit", class: "btn primary", disabled: !view.http }, icon("plus"), h("span", null, "Add domain"));
    const form = h("form", { class: "domain-form", novalidate: true }, input, add);
    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      if (!input.value.trim()) { input.focus(); return; }
      add.disabled = true;
      try { await save(input.value.trim()); }
      catch (err) { toast(err.message, "error"); input.focus(); }
      finally { add.disabled = !view.http; }
    });
    input.disabled = !view.http;
    return h("div", { class: "stack-gap" },
      h("p", null, "Give the console a name and a certificate browsers trust. OpenRDS gets it from Let’s Encrypt for free, and renews it by itself."),
      h("ol", { class: "domain-steps" },
        h("li", null, "At your domain provider, add an ", h("strong", null, "A record"), " that points at ", view.ip ? copyChip(view.ip) : "this server’s IP address", "."),
        h("li", null, "Wait a few minutes, then add the domain here.")),
      view.http ? null : alertBox("Another program on this server uses port 80, which Let’s Encrypt needs to check a domain. Free port 80, then run the installer again.", "warn"),
      form,
      h("p", { class: "hint" }, "Adding a domain means you accept Let’s Encrypt’s ", h("a", { href: AGREEMENT, target: "_blank", rel: "noopener" }, "Subscriber Agreement"), "."));
  }

  function certificateState() {
    if (view.working || waiting()) {
      return h("span", { class: "status pending" }, icon("spinner", "icon spin"), view.certificate ? "Renewing…" : "Getting a certificate from Let’s Encrypt…");
    }
    if (view.certificate) return h("span", null, `Valid until ${day(view.certificate.notAfter)} · renews by itself`);
    return h("span", { class: "status critical" }, icon("error"), "No certificate yet");
  }

  function domainPanel() {
    if (!view.domain) return panel("Domain", {}, addForm());
    const failed = view.error && !view.working ? alertBox(h("span", null,
      h("strong", null, view.certificate ? "The last renewal didn’t work. " : "Let’s Encrypt didn’t give a certificate. "), view.error), "error",
    h("ul", { class: "domain-checks" },
      h("li", null, `${view.domain} must point at ${view.ip || "this server"}. With Cloudflare, turn its proxy off for this record.`),
      h("li", null, "Your provider’s firewall must allow ports 80 and 443.")),
    h("div", { class: "row tight" }, view.nextTry ? h("span", { class: "muted" }, `Tries again ${when(view.nextTry)}.`) : null, retry())) : null;
    return panel("Domain", {
      actions: [btn([icon("edit"), h("span", null, "Change")], changeDomain, "small ghost"), btn([icon("trash"), h("span", null, "Remove")], removeDomain, "small ghost")],
    }, keyValues([["Domain", copyChip(view.domain)], ["Certificate", certificateState()]], "cols-2"), failed,
    h("p", { class: "muted note-line" }, icon("info"), h("span", null, "Databases on this server use the domain as their public address, unless you set another under Servers. Their certificates name it from their next restart.")));
  }

  function builtinPanel() {
    const b = view.builtIn;
    if (!b) return null;
    return panel("Built-in certificate", { description: `For ${view.address}${view.domain && !view.certificate ? ` and for ${view.domain} until its own certificate arrives` : ""}.` },
      h("p", { class: "muted" }, "Browsers warn about it once, because they don’t know your installation’s own authority. To stop the warning on your computer, trust its CA certificate."),
      keyValues([["Valid until", `${day(b.notAfter)} · renews by itself`], ["Covers", b.names.join(", ")]], "cols-2"),
      h("div", { class: "row tight" }, h("a", { class: "btn small", href: "/api/tls/ca.pem", download: "openrds-ca.pem" }, icon("download"), "CA certificate")));
  }

  function render() {
    if (!view.public) {
      body.replaceChildren(panel("Address", {},
        h("p", null, "The console opens only on this server. You reach it through an SSH tunnel."),
        h("p", { class: "muted" }, "To open it from your browser at https:// and the server’s address, run this on the server:"),
        codeBlock("cd ~/openrds && OPENRDS_PUBLIC=1 sh install.sh")));
      return;
    }
    if (!view.https) {
      body.replaceChildren(panel("Address", {}, keyValues([["Open at", link(view.url)]]),
        h("p", { class: "muted" }, "A proxy you run serves the console’s HTTPS, so its certificate is managed there.")));
      return;
    }
    body.replaceChildren(...[addressPanel(), domainPanel(), builtinPanel()].filter(Boolean));
  }

  load();
  return { ...page, el, destroy() { closed = true; clearTimeout(timer); } };
}
