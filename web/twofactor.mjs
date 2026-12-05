// Two-factor sign-in: a code from an authenticator app after the password,
// and ten recovery codes for a lost phone. The setup, the recovery codes
// dialog and the account page's panel; the sign-in's second step is in
// auth.mjs.
import { h, s, icon, api, modal, panel, toast, alertBox, nextId, btn, when, plural, copyText, codeBlock, keyValues } from "./lib.mjs";

// The QR code an authenticator app scans: dark on white in either theme,
// with the quiet zone scanners need around it.
export function qrImage(qr, label) {
  const n = qr.size + 8;
  return s("svg", { class: "qr", viewBox: `-4 -4 ${n} ${n}`, role: "img", "aria-label": label, "shape-rendering": "crispEdges" },
    s("rect", { x: -4, y: -4, width: n, height: n, fill: "#fff" }),
    s("path", { d: qr.path, fill: "#111" }));
}

// Six digits from the app. The sixth submits the form.
export function codeInput() {
  const input = h("input", { type: "text", class: "code-input", id: nextId("code"), inputmode: "numeric", autocomplete: "one-time-code",
    maxlength: "7", spellcheck: "false", placeholder: "123456", required: true });
  input.addEventListener("input", () => {
    if (/^\d{6}$/.test(input.value.replace(/\s/g, ""))) input.form?.requestSubmit();
  });
  return input;
}

function download(name, lines) {
  const a = h("a", { href: URL.createObjectURL(new Blob([lines.join("\n")], { type: "text/plain" })), download: name });
  document.body.append(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(a.href), 1000);
}

// New recovery codes, shown this once. The dialog stays until the person
// says they kept them. fresh: two-factor sign-in was just turned on.
export function showRecoveryCodes(codes, { username = "", fresh = false, done } = {}) {
  const saved = h("input", { type: "checkbox", id: nextId("saved") });
  const copy = btn([icon("copy"), "Copy"], async () => {
    toast(await copyText(codes.join("\n")) ? "Recovery codes copied." : "Couldn’t copy. Select the codes instead.", "success");
  }, "small");
  const file = btn([icon("download"), "Download"], () => download(`openrds-recovery-codes${username ? `-${username}` : ""}.txt`, [
    "OpenRDS recovery codes", `${username ? `For ${username}, created` : "Created"} ${new Date().toISOString().slice(0, 16).replace("T", " ")} UTC`, "",
    ...codes, "", "Each code signs you in once, instead of a code from your authenticator app.",
    "Keep them away from your phone, for example in a password manager.", ""]), "small");
  const dlg = modal({
    title: "Save your recovery codes", kicker: "Two-factor sign-in", confirm: "Done", cancel: "", dismissible: false,
    body: h("div", { class: "key-reveal" },
      fresh ? h("p", { class: "tf-done" }, icon("ok"), "Two-factor sign-in is on. One last step:") : null,
      alertBox("Without your phone, each code signs you in once. OpenRDS shows them only now.", "warn"),
      h("ol", { class: "recovery-codes", "aria-label": "Recovery codes" }, codes.map(c => h("li", null, h("code", null, c)))),
      h("div", { class: "row" }, copy, file),
      h("label", { class: "check", for: saved.id }, saved, h("span", null, h("strong", null, "I saved my recovery codes"),
        h("small", null, "Somewhere other than my phone, such as a password manager.")))),
    run: async () => { done?.(); },
  });
  const ok = dlg.querySelector("button[type=submit]");
  ok.disabled = true;
  saved.addEventListener("change", () => { ok.disabled = !saved.checked; });
}

// Scan, then type the first code. setup is what POST account/two-factor
// returned; confirm() turns it on with the typed code.
export function setupSteps(setup) {
  const code = codeInput();
  const manual = h("details", { class: "disclosure" }, h("summary", null, "Can’t scan it?"),
    h("p", null, "On the phone with the app? Open the key in it directly:"),
    h("a", { class: "btn small", href: setup.uri }, icon("link"), "Open in authenticator app"),
    h("p", null, "Or add an account in the app and type this key. Choose time-based if it asks."),
    codeBlock(setup.secret, { label: "Copy key", caption: setup.account }));
  const body = h("div", { class: "tf-setup" },
    h("div", { class: "tf-scan" }, qrImage(setup.qr, `QR code to add ${setup.account} to an authenticator app`)),
    h("ol", { class: "tf-steps" },
      h("li", null, h("strong", null, "Scan the QR code with your authenticator app"),
        h("small", null, "Google Authenticator, Microsoft Authenticator, 1Password, Bitwarden, or any app for time-based codes."), manual),
      h("li", null, h("label", { for: code.id }, h("strong", null, "Enter the 6-digit code it shows")), code,
        h("small", null, "A new one every 30 seconds."))));
  const confirm = () => api("account/two-factor/confirm", { method: "POST", body: { code: code.value } });
  return { body, code, confirm };
}

// From the account page: a dialog for the steps, then the recovery codes.
export async function setUpTwoFactor(me, onDone) {
  let setup;
  try { setup = await api("account/two-factor", { method: "POST" }); }
  catch (err) { if (err.code !== "cancelled") toast(err.message, "error"); return; }
  const steps = setupSteps(setup);
  modal({
    title: "Set up two-factor sign-in", kicker: "Account", confirm: "Turn on", wide: true, body: steps.body,
    run: async () => {
      let res;
      try { res = await steps.confirm(); }
      catch (err) { steps.code.select(); throw err; }
      showRecoveryCodes(res.recoveryCodes, { username: me.username, fresh: true, done: () => {
        toast(res.signedOut ? `Two-factor sign-in is on. ${plural(res.signedOut, "other session")} signed out.` : "Two-factor sign-in is on.", "success");
        onDone?.(res.identity);
      } });
    },
  });
  steps.code.focus();
}

// The account page's panel: off with a way to set it up, or on with the
// recovery codes left.
export function twoFactorPanel(me, { onIdentity }) {
  const body = h("div", { class: "tf-panel" }, h("p", { class: "muted" }, "Loading…"));
  const el = panel("Two-factor sign-in", { description: "A code from your phone after the password." }, body);
  const show = (...children) => body.replaceChildren(...children.filter(Boolean));
  // A new identity redraws the whole account page, this panel included.
  const changed = (identity) => identity ? onIdentity(identity) : load();
  async function load() {
    let st;
    try { st = await api("account/two-factor"); }
    catch (err) { body.replaceChildren(alertBox(err.message, "error")); return; }
    if (!st.enabled) {
      show(
        h("span", { class: "status neutral" }, icon("stopped"), "Off"),
        h("p", { class: "muted" }, "With an authenticator app on your phone, a stolen password alone can’t open OpenRDS."),
        st.required ? alertBox("Your administrator requires it.", "warn") : null,
        h("div", { class: "row" }, btn([icon("shield"), "Set up"], () => setUpTwoFactor(me, changed), "primary")));
      return;
    }
    const left = st.recoveryCodes;
    show(
      keyValues([
        ["Status", h("span", { class: "status good" }, icon("ok"), "On")],
        ["Since", when(st.since)],
        ["Recovery codes", `${left} of 10 left`],
      ], "stacked"),
      left <= 3 ? alertBox(left ? `Only ${plural(left, "recovery code")} left. Create new ones.` : "No recovery codes left. Create new ones.", "warn") : null,
      h("div", { class: "row" },
        btn([icon("refresh"), "New recovery codes"], () => modal({
          title: "Create new recovery codes?", kicker: "Two-factor sign-in", confirm: "Create new codes",
          body: h("p", { class: "muted" }, "Your current codes stop working, used or not."),
          run: async () => {
            const res = await api("account/two-factor/recovery-codes", { method: "POST" });
            showRecoveryCodes(res.recoveryCodes, { username: me.username, done: load });
          },
        }), "small"),
        st.required ? null : btn("Turn off", () => modal({
          title: "Turn off two-factor sign-in?", kicker: "Account", confirm: "Turn off", tone: "danger",
          body: h("p", { class: "muted" }, "You’ll sign in with your password alone, and your recovery codes stop working."),
          run: async () => {
            await api("account/two-factor", { method: "DELETE" });
            toast("Two-factor sign-in is off.", "success");
            changed({ ...me, twoFactor: false });
          },
        }), "small ghost")),
      st.required ? h("p", { class: "hint" }, "Required for your role, so it stays on. Lost your phone and codes? Ask an admin to reset it.") : null);
  }
  load();
  return el;
}
