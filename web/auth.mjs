// The screens before sign-in: first-run setup, sign-in with its second step,
// invitations, and setting up a second step the settings require. Each has a
// short introduction beside the form and checks fields as you type.
import { h, icon, api, setAlert, nextId } from "./lib.mjs";
import { codeInput, setupSteps, showRecoveryCodes } from "./twofactor.mjs";

const USERNAME = /^[a-z0-9][a-z0-9._-]{1,31}$/;
// The shortest password allowed; an invitation says what the settings ask for.
let MIN_PASSWORD = 10;

// ---- introduction beside the form

const POINTS = [
  ["db", "Databases in a minute", "PostgreSQL, MySQL and Valkey."],
  ["history", "Backups built in", "Daily backups, easy restores."],
  ["users", "Made for teams", "A sign-in for everyone."],
];

function intro(mode, info) {
  const copy = {
    setup: ["Welcome", "Your databases, on your server.", "Create your account, then your first database."],
    login: ["Welcome back", "Your databases, on your server.", "Sign in to continue."],
    invite: [info?.reset ? "Password reset" : "You’re invited", info?.reset ? "Set a new password." : "Join your team.",
      info?.reset ? "You’re signed in right after." : "Choose a password to start."],
    enroll: ["One more step", "A code from your phone, too.", "So a stolen password alone can’t open OpenRDS."],
  }[mode];
  const list = { setup: ["Create your account", "Create a database", "Connect your app"], enroll: ["Scan the QR code", "Enter a code", "Save the recovery codes"] }[mode];
  const steps = list ? h("ol", { class: "intro-steps", "aria-label": "Steps" }, list.map((text, i) =>
    h("li", { class: i === 0 ? "current" : null, "aria-current": i === 0 ? "step" : null }, h("span", { class: "dot", "aria-hidden": "true" }, String(i + 1)), text))) : null;
  const copyBlock = h("div", { class: "intro-copy" }, h("p", { class: "kicker" }, copy[0]), h("h2", null, copy[1]), h("p", null, copy[2]));
  if (mode === "enroll") return [copyBlock, steps];
  const points = h("ul", { class: "intro-points" }, POINTS.map(([symbol, title, text]) =>
    h("li", null, h("span", { class: "intro-icon" }, icon(symbol)), h("span", null, h("strong", null, title), h("small", null, text)))));
  return [copyBlock, steps, steps ? h("div", { class: "intro-included" }, h("p", { class: "kicker" }, "Included"), points) : points].filter(Boolean);
}

// ---- fields

// A labelled field with a hint line that turns into a message as you type.
function field(label, input, { hint = "", optional = false } = {}) {
  input.id ||= nextId("auth");
  const message = h("p", { class: "hint", id: `${input.id}-hint` }, hint);
  if (hint) input.setAttribute("aria-describedby", message.id);
  const el = h("div", { class: "field" },
    h("label", { class: "field-label", for: input.id }, label, optional ? h("span", { class: "optional" }, " (optional)") : null), input, message);
  el.input = input;
  el.say = (text = hint, tone = "") => {
    message.textContent = text;
    message.className = `hint${tone ? ` ${tone}` : ""}`;
    input.setAttribute("aria-invalid", String(tone === "error"));
    if (text) input.setAttribute("aria-describedby", message.id);
  };
  return el;
}

function passwordInput(label, autocomplete) {
  const input = h("input", { type: "password", autocomplete, required: true, maxlength: "128", spellcheck: "false" });
  const toggle = h("button", { type: "button", class: "icon-btn ghost reveal", "aria-label": `Show ${label.toLowerCase()}`, "aria-pressed": "false" }, icon("eye"));
  toggle.addEventListener("click", () => {
    const show = input.type === "password";
    input.type = show ? "text" : "password";
    toggle.setAttribute("aria-pressed", String(show));
    toggle.setAttribute("aria-label", `${show ? "Hide" : "Show"} ${label.toLowerCase()}`);
    input.focus();
  });
  return { input, wrap: h("div", { class: "password" }, input, toggle) };
}

function passwordField(label, { autocomplete = "new-password", hint = "" } = {}) {
  const { input, wrap } = passwordInput(label, autocomplete);
  input.id = nextId("pw");
  const caps = h("p", { class: "hint warn", hidden: true }, icon("alert"), " Caps Lock is on.");
  const message = h("p", { class: "hint", id: `${input.id}-hint` }, hint);
  const el = h("div", { class: "field" }, h("label", { class: "field-label", for: input.id }, label), wrap, caps, message);
  const capsCheck = (e) => { caps.hidden = !e.getModifierState?.("CapsLock"); };
  input.addEventListener("keydown", capsCheck);
  input.addEventListener("keyup", capsCheck);
  input.addEventListener("blur", () => { caps.hidden = true; });
  input.setAttribute("aria-describedby", message.id);
  el.input = input;
  el.message = message;
  el.say = (text = hint, tone = "") => {
    message.textContent = text;
    message.className = `hint${tone ? ` ${tone}` : ""}`;
    input.setAttribute("aria-invalid", String(tone === "error"));
  };
  return el;
}

// How hard a password is to guess, from 0 (empty) to 4.
function strength(pw) {
  if (!pw) return 0;
  if (pw.length < MIN_PASSWORD) return 1;
  let score = 2;
  if (pw.length >= 14) score++;
  if ([/[a-z]/, /[A-Z]/, /\d/, /[^A-Za-z0-9]/].filter(r => r.test(pw)).length >= 3 || pw.length >= 20) score++;
  if (/^(.)\1+$/.test(pw) || /^(?:0123456789|1234567890|password|qwerty)/i.test(pw)) score = 1;
  return Math.min(score, 4);
}

// A new password with a strength meter and its rules, checked as you type.
function newPassword(label, usernameOf) {
  const pw = passwordField(label);
  const meter = h("div", { class: "strength", "data-score": "0", "aria-hidden": "true" }, h("i"), h("i"), h("i"), h("i"));
  const word = h("span", { class: "strength-word" });
  const rule = (text) => h("li", null, icon("check"), text);
  const length = rule(`At least ${MIN_PASSWORD} characters`);
  const notName = rule("Not your username");
  pw.message.replaceWith(h("div", { class: "pw-feedback", id: pw.message.id, "aria-live": "polite" },
    h("div", { class: "strength-row" }, meter, word), h("ul", { class: "rules" }, length, notName)));
  const update = () => {
    const v = pw.input.value, score = strength(v);
    meter.dataset.score = String(score);
    word.textContent = v ? ["", "Too weak", "Fair", "Good", "Strong"][score] : "";
    word.className = `strength-word s${score}`;
    length.classList.toggle("met", v.length >= MIN_PASSWORD);
    const name = usernameOf?.() || "";
    notName.classList.toggle("met", Boolean(v) && v.toLowerCase() !== name.toLowerCase());
    if (pw.input.getAttribute("aria-invalid") === "true" && problem() === "") pw.input.setAttribute("aria-invalid", "false");
  };
  const problem = () => {
    const v = pw.input.value;
    if (v.length < MIN_PASSWORD) return `Use at least ${MIN_PASSWORD} characters.`;
    if (usernameOf && v.toLowerCase() === (usernameOf() || "").toLowerCase()) return "Can’t be your username.";
    return "";
  };
  pw.input.addEventListener("input", update);
  pw.update = update;
  pw.problem = problem;
  pw.fail = (text) => { pw.input.setAttribute("aria-invalid", "true"); word.textContent = text; word.className = "strength-word s1"; };
  return pw;
}

// The confirmation, which says as soon as it matches.
function confirmPassword(first) {
  const again = passwordField("Confirm password");
  const update = () => {
    const v = again.input.value;
    if (!v) again.say("");
    else if (v === first.input.value) again.say("Passwords match.", "ok");
    else if (first.input.value.startsWith(v)) again.say("");
    else again.say("Passwords don’t match.", "error");
  };
  again.input.addEventListener("input", update);
  first.input.addEventListener("input", () => { if (again.input.value) update(); });
  again.problem = () => again.input.value === first.input.value ? "" : "Passwords don’t match.";
  return again;
}

// A username from a display name: "Ada Lovelace" becomes "ada".
function suggestUsername(name) {
  const first = name.normalize("NFKD").replace(/[̀-ͯ]/g, "").toLowerCase().trim().split(/\s+/)[0] || "";
  const clean = first.replace(/[^a-z0-9._-]/g, "").replace(/^[._-]+/, "").slice(0, 32);
  return clean.length >= 2 ? clean : "";
}

// ---- forms

function authForm(fields, submitLabel, busyLabel, run, footer = null) {
  const note = h("div", { class: "alert", role: "status", id: "login-note", hidden: true });
  const label = h("span", null, submitLabel);
  const submit = h("button", { type: "submit", class: "btn primary wide" }, label, icon("arrow"));
  const form = h("form", { class: "auth-form", novalidate: true }, note, ...fields, submit, footer);
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    if (submit.disabled) return;
    note.hidden = true;
    submit.disabled = true;
    submit.classList.add("busy");
    label.textContent = busyLabel;
    try { await run(); }
    catch (err) { if (err.message) setAlert(note, err.message, "error"); }
    finally { submit.disabled = false; submit.classList.remove("busy"); label.textContent = submitLabel; }
  });
  return form;
}

// Field problems stop the submit and focus the first one.
function check(problems) {
  const first = problems.find(([, text]) => text);
  for (const [f, text] of problems) if (text) (f.fail || f.say)(text, "error");
  if (first) { first[0].input.focus(); throw new Error(""); }
}

function heading(kicker, title, description = "") {
  return [h("p", { class: "kicker" }, kicker), h("h1", null, title), description ? h("p", { class: "muted lead" }, description) : null].filter(Boolean);
}

const forgotten = () => h("details", { class: "disclosure" }, h("summary", null, "Forgot your password?"),
  h("p", null, "Ask an admin for a reset link. The only admin? Run this on the server:"),
  h("pre", null, "docker compose exec openrds openrds reset-password YOUR_USERNAME"));

// On a console open to the internet, the code the installer printed proves
// you installed it.
const lostCode = () => h("details", { class: "disclosure lost-code" }, h("summary", null, "Lost the setup code?"),
  h("p", null, "Run this on the server:"),
  h("pre", null, "cd ~/openrds && sudo docker compose exec openrds openrds setup-code"));

function setupForm(done, needsCode = false) {
  const codeInput = h("input", { type: "text", autocomplete: "one-time-code", spellcheck: "false", autocapitalize: "characters", maxlength: "20", required: true, placeholder: "K7QF-2MXP-9HDA", class: "setup-code" });
  const code = field("Setup code", codeInput, { hint: "The installer printed it." });
  codeInput.addEventListener("input", () => code.say());
  const nameInput = h("input", { type: "text", autocomplete: "name", maxlength: "64", placeholder: "Ada Lovelace" });
  const userInput = h("input", { type: "text", autocomplete: "username", spellcheck: "false", autocapitalize: "none", maxlength: "32", required: true, placeholder: "ada" });
  const name = field("Your name", nameInput, { hint: "Shown to your team." });
  const usernameHint = "You sign in with this.";
  const username = field("Username", userInput, { hint: usernameHint });
  const userValue = () => userInput.value.trim().toLowerCase();
  const pw = newPassword("Password", userValue);
  const again = confirmPassword(pw);
  let typedUsername = false;
  const userProblem = () => {
    const v = userValue();
    if (!v) return "Choose a username.";
    if (v.length < 2) return "Use at least 2 characters.";
    if (!USERNAME.test(v)) return "Use lowercase letters, digits, dots, dashes or underscores.";
    return "";
  };
  const checkUser = () => {
    const problem = userInput.value ? userProblem() : "";
    if (problem) username.say(problem, "error");
    else if (userInput.value) username.say(`You’ll sign in as ${userValue()}.`, "ok");
    else username.say(usernameHint);
    pw.update();
  };
  nameInput.addEventListener("input", () => {
    if (typedUsername) return;
    userInput.value = suggestUsername(nameInput.value);
    checkUser();
  });
  userInput.addEventListener("input", () => { typedUsername = userInput.value !== ""; checkUser(); });
  userInput.addEventListener("blur", () => { userInput.value = userValue(); });
  const fields = [h("div", { class: "form-grid" }, name, username), pw, again];
  if (needsCode) fields.unshift(code, lostCode());
  return authForm(fields, "Create account and continue", "Creating your account…", async () => {
    check([[code, needsCode && !codeInput.value.trim() ? "Enter the setup code." : ""], [username, userProblem()], [pw, pw.problem()], [again, again.problem()]]);
    const body = { name: nameInput.value.trim(), username: userValue(), password: pw.input.value };
    if (needsCode) body.setupCode = codeInput.value.trim();
    try { done(await api("setup", { method: "POST", body })); }
    catch (err) {
      if (!needsCode || err.status !== 403) throw err;
      code.say(err.message, "error");
      codeInput.focus();
      throw new Error("");
    }
  }, h("p", { class: "auth-note" }, icon("shield"), h("span", null, needsCode
    ? "Only someone with the setup code can do this. Passwords are stored as salted hashes."
    : "Only the first visitor can do this. Passwords are stored as salted hashes.")));
}

function loginForm(target, done) {
  const userInput = h("input", { type: "text", autocomplete: "username", spellcheck: "false", autocapitalize: "none", required: true });
  const username = field("Username", userInput);
  const pw = passwordField("Password", { autocomplete: "current-password" });
  const form = authForm([username, pw], "Sign in", "Signing in…", async () => {
    check([[username, userInput.value.trim() ? "" : "Enter your username."], [pw, pw.input.value ? "" : "Enter your password."]]);
    const reply = await api("session", { method: "POST", body: { username: userInput.value.trim(), password: pw.input.value } });
    if (reply.twoFactor) secondStep(target, reply, done);
    else done(reply);
  }, forgotten());
  form.classList.add("compact"); // no hints to reserve room for
  return form;
}

// After the right password, with two-factor sign-in on: a code from the
// app, or a recovery code.
function secondStep(target, reply, done) {
  let recovery = false;
  const code = codeInput();
  const app = field("Code from your authenticator app", code);
  const typed = h("input", { type: "text", autocomplete: "off", spellcheck: "false", autocapitalize: "none", maxlength: "24", placeholder: "xxxxx-xxxxx" });
  const kept = field("Recovery code", typed);
  kept.hidden = true;
  const back = (message = "") => renderAuth(target, { mode: "login", message, done });
  const lead = (r) => r ? `Signing in as ${reply.username}. Enter one of the recovery codes you saved; each works once.`
    : `Signing in as ${reply.username}. Your authenticator app shows a new code every 30 seconds.`;
  const toggle = h("button", { type: "button", class: "text-btn" }, "Use a recovery code");
  toggle.addEventListener("click", () => {
    recovery = !recovery;
    app.hidden = recovery;
    kept.hidden = !recovery;
    toggle.textContent = recovery ? "Use a code from the app" : "Use a recovery code";
    target.querySelector(".lead").textContent = lead(recovery);
    setAlert(form.querySelector("#login-note"), ""); // the last message was about the other kind of code
    (recovery ? typed : code).focus();
  });
  const form = authForm([app, kept], "Verify", "Checking…", async () => {
    const value = recovery ? typed.value.trim() : code.value.replace(/\s/g, "");
    check([[recovery ? kept : app, value ? "" : recovery ? "Enter one of your recovery codes." : "Enter the 6-digit code."]]);
    try {
      done(await api("session/two-factor", { method: "POST", body: { challenge: reply.challenge, [recovery ? "recoveryCode" : "code"]: value } }));
    } catch (err) {
      if (err.code === "signin") { back(err.message); return; } // the password again
      (recovery ? typed : code).select();
      throw err;
    }
  }, h("div", { class: "tf-foot" }, toggle, h("button", { type: "button", class: "text-btn", onclick: () => back() }, icon("back"), "Back")));
  form.classList.add("compact");
  document.getElementById("auth-intro")?.replaceChildren(...intro("login"));
  target.replaceChildren(...heading("Two-factor sign-in", "Enter your code", lead(false)), form,
    h("details", { class: "disclosure" }, h("summary", null, "Lost your phone?"),
      h("p", null, "Use one of the recovery codes you saved. Without them, ask an admin to reset two-factor sign-in. The only admin? Run this on the server:"),
      h("pre", null, "docker compose exec openrds openrds reset-two-factor YOUR_USERNAME")));
  code.focus();
}

function inviteForm(target, info, secret, done) {
  const pw = newPassword("Choose a password", () => info.username);
  const again = confirmPassword(pw);
  return authForm([pw, again], info.reset ? "Save password" : "Create my account", "Saving…", async () => {
    check([[pw, pw.problem()], [again, again.problem()]]);
    const reply = await api(`invites/${secret}`, { method: "POST", body: { password: pw.input.value } });
    location.hash = "#/";
    if (reply.twoFactor) secondStep(target, reply, done); // a reset link alone doesn't pass it
    else done(reply);
  });
}

// Signed in, but the security settings require a second step this account
// hasn't set up: the setup comes before anything else.
export async function renderEnroll(target, { me, done, signOut }) {
  document.getElementById("auth-intro")?.replaceChildren(...intro("enroll"));
  const out = h("button", { type: "button", class: "text-btn", onclick: signOut }, icon("exit"), "Sign out");
  let setup;
  try { setup = await api("account/two-factor", { method: "POST" }); }
  catch (err) {
    if (err.code === "cancelled") { signOut(); return; }
    target.replaceChildren(...heading("Two-factor sign-in", "The setup didn’t start", err.message),
      h("div", { class: "tf-foot" }, h("button", { type: "button", class: "btn primary", onclick: () => renderEnroll(target, { me, done, signOut }) }, "Try again"), out));
    return;
  }
  const steps = setupSteps(setup);
  // The steps beside the form follow along.
  const step = (n) => document.querySelectorAll("#auth-intro .intro-steps li").forEach((li, i) => {
    li.classList.toggle("current", i === n);
    li.classList.toggle("done", i < n);
    if (i === n) li.setAttribute("aria-current", "step"); else li.removeAttribute("aria-current");
  });
  steps.code.addEventListener("input", () => step(1), { once: true });
  const form = authForm([steps.body], "Turn on and continue", "Checking…", async () => {
    let res;
    try { res = await steps.confirm(); }
    catch (err) { steps.code.select(); throw err; }
    step(2);
    showRecoveryCodes(res.recoveryCodes, { username: me.username, fresh: true, done: () => done(res.identity) });
  }, h("div", { class: "tf-foot" }, out));
  target.replaceChildren(...heading("Required by your administrator", "Set up two-factor sign-in",
    `Signed in as ${me.username}. From now on, OpenRDS asks for a code from your phone after your password.`), form);
  steps.code.focus();
}

// mode: setup, login or invite. done() receives the new identity.
export async function renderAuth(target, { mode, message = "", secret = "", setupCode = false, done }) {
  const aside = document.getElementById("auth-intro");
  let info = null, content;
  if (mode === "invite") {
    try { info = await api(`invites/${secret}`); }
    catch (err) {
      const back = h("button", { type: "button", class: "btn primary wide", onclick: () => { location.hash = "#/"; location.reload(); } }, "Go to sign-in");
      aside?.replaceChildren(...intro("login"));
      target.replaceChildren(...heading("Invitation", "This link doesn’t work", err.message), back);
      return;
    }
    MIN_PASSWORD = info.passwordMinLength || MIN_PASSWORD;
    content = [...heading(info.reset ? "Password reset" : "Invitation", info.reset ? `New password for ${info.name}` : `Welcome, ${info.name}`,
      `Your username is ${info.username}.`), inviteForm(target, info, secret, done)];
  } else if (mode === "setup") {
    content = [...heading("Step 1 of 3", "Create your administrator account", "You can invite your team later."), setupForm(done, setupCode)];
  } else {
    content = [...heading("Sign in", "Open your workspace"), loginForm(target, done)];
  }
  aside?.replaceChildren(...intro(mode, info));
  target.replaceChildren(...content);
  if (message) setAlert(target.querySelector("#login-note"), message, "error");
  target.querySelector("input")?.focus();
}
