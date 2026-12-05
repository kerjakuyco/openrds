package main

import (
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func accountOf(r *http.Request) (identity, error) {
	id, _ := identityFrom(r.Context())
	if id.Token {
		return id, fail(409, "You are signed in with the API key, which has no account. Sign in with an account to change its settings.")
	}
	return id, nil
}

func describeChange(before, after user) string {
	var parts []string
	if before.Role != after.Role {
		parts = append(parts, "Role: "+before.Role+" → "+after.Role)
	}
	if before.Disabled != after.Disabled {
		parts = append(parts, map[bool]string{true: "Disabled", false: "Enabled"}[after.Disabled])
	}
	if before.Name != after.Name {
		parts = append(parts, "Display name: "+after.Name)
	}
	if before.Scope != nil && after.Scope == nil {
		parts = append(parts, "Access: all databases")
	}
	return strings.Join(parts, " · ")
}

// A username someone typed, fit for the audit log.
func typedName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToLower(strings.TrimSpace(s)))
	if utf8.RuneCountInString(s) > 64 {
		s = string([]rune(s)[:64]) + "…"
	}
	return s
}

func orUnknown(address string) string {
	if address == "" {
		return "an unknown address"
	}
	return address
}

// The signed-in identity, and until when a sensitive action needs no password.
type sessionReply struct {
	identity
	ConfirmedUntil    *time.Time `json:"confirmedUntil,omitempty"`
	PasswordMinLength int        `json:"passwordMinLength"` // for the hint beside a new password
}

// What the routes before sign-in share.
type signInFlow struct {
	m *manager
	a auth
}

// The audit entries of routes that run before anyone is signed in.
func (f signInFlow) record(r *http.Request, who *identity, action, target, result, detail string) {
	ctx := r.Context()
	if who != nil {
		ctx = withIdentity(ctx, *who)
	}
	f.m.audit.add(auditFrom(ctx, action, target, result, detail))
}

// A new sign-in in this browser ends the session it had.
func (f signInFlow) signIn(w http.ResponseWriter, r *http.Request, u *user) error {
	if old, err := f.a.identify(r); err == nil && old.Session != "" {
		f.a.sessions.end(old.Session)
	}
	return f.a.startSession(w, r, u)
}

// code: the failure that locked the username was a wrong two-factor code
// after the right password.
func (f signInFlow) lockAlert(username, address string, code bool) {
	detail := fmt.Sprintf("%d wrong passwords in a row, the last from %s. OpenRDS refuses this username for a while.", lockoutAfter, orUnknown(address))
	if code {
		detail = fmt.Sprintf("%d failed sign-ins in a row, the last with the right password but a wrong two-factor code, from %s. "+
			"Someone there knows the password: change it. OpenRDS refuses this username for a while.", lockoutAfter, orUnknown(address))
	}
	f.m.securityAlert("lock\x00"+username, "Sign-ins locked for "+username, detail)
}

// The answer to the right password when the account has two-factor sign-in
// on: the browser sends the token back with the code.
func (f signInFlow) askCode(w http.ResponseWriter, u user) {
	sendJSON(w, 200, map[string]any{"twoFactor": true, "challenge": f.a.accounts.challenge(u), "username": u.Username, "name": u.Name})
}

// Sign-in, first-run setup, invitations, sessions and account management.
func accountRoutes(mux *http.ServeMux, add func(string, int, endpoint), m *manager, a auth) {
	flow := signInFlow{m, a}
	record, signIn := flow.record, flow.signIn

	// Public: what the sign-in page needs before anyone is signed in.
	mux.Handle("GET /api/status", endpoint(func(w http.ResponseWriter, r *http.Request) error {
		sendJSON(w, 200, struct {
			Setup     bool `json:"setup"`
			SetupCode bool `json:"setupCode,omitempty"` // the first page asks for the installer's setup code
		}{!a.accounts.any(), a.accounts.needsSetupCode()})
		return nil
	}))
	// Whoever opens the console first creates the administrator account. A
	// console that listens only on the VPS is opened by someone with access
	// to it; a public one also asks for the setup code the installer printed.
	mux.Handle("POST /api/setup", endpoint(func(w http.ResponseWriter, r *http.Request) error {
		var body struct {
			Username  string `json:"username"`
			Name      string `json:"name"`
			Password  string `json:"password"`
			SetupCode string `json:"setupCode"`
		}
		if err := decode(w, r, &body); err != nil {
			return err
		}
		// Whoever signed in with the API key runs the console already.
		if id, err := a.identify(r); err != nil || !id.Token {
			if err := a.accounts.checkSetupCode(body.SetupCode, requestInfoFrom(r.Context()).IP); err != nil {
				record(r, nil, "Create administrator account", typedName(body.Username), resultOf(errorStatus(err)), describe(err))
				return err
			}
		}
		u, err := a.accounts.setup(body.Username, body.Name, body.Password)
		if err != nil {
			record(r, nil, "Create administrator account", typedName(body.Username), resultOf(errorStatus(err)), describe(err))
			return err
		}
		a.accounts.setupCodeUsed()
		id := a.person(u)
		m.noteUser(withIdentity(r.Context(), id), u.Username, "Create administrator account", "")
		record(r, &id, "Create administrator account", u.Username, "success", "")
		if err := signIn(w, r, &u); err != nil {
			return err
		}
		sendJSON(w, 201, id)
		return nil
	}))
	mux.Handle("POST /api/session", endpoint(func(w http.ResponseWriter, r *http.Request) error {
		info := requestInfoFrom(r.Context())
		if r.Header.Get("Authorization") != "" {
			if !a.bearer(r) {
				m.audit.addLimited("key\x00"+info.IP, auditFrom(r.Context(), "Sign in with the API key", "", "denied", "The key was not accepted."))
				if value, _ := bearerOf(r); strings.HasPrefix(value, tokenPrefix) {
					return fail(401, "API tokens are for scripts. Sign in to the console with your account.")
				}
				return fail(401, "The admin token was not accepted.")
			}
			key := tokenIdentity
			record(r, &key, "Sign in with the API key", "", "success", "")
			if err := signIn(w, r, nil); err != nil {
				return err
			}
			a.tokens.keyUsed(info.IP, "browser")
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		var body struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := decode(w, r, &body); err != nil {
			return err
		}
		u, outcome, err := a.accounts.login(body.Username, body.Password, info.IP)
		if err != nil {
			name := typedName(body.Username)
			if errorStatus(err) == 429 { // refused before the password was checked; once a minute is enough
				m.audit.addLimited("locked\x00"+info.IP+"\x00"+name, auditFrom(r.Context(), "Sign in", name, "denied", outcome.reason))
			} else {
				record(r, nil, "Sign in", name, "failure", outcome.reason)
			}
			if outcome.locked {
				flow.lockAlert(name, info.IP, false)
			}
			return err
		}
		if u.TwoFactor != nil {
			flow.askCode(w, u)
			return nil
		}
		id := a.person(u)
		record(r, &id, "Sign in", u.Username, "success", "")
		if err := signIn(w, r, &u); err != nil {
			return err
		}
		sendJSON(w, 200, id)
		return nil
	}))
	mux.Handle("GET /api/invites/{secret}", endpoint(func(w http.ResponseWriter, r *http.Request) error {
		u, err := a.accounts.inviteInfo(r.PathValue("secret"))
		if err == nil {
			sendJSON(w, 200, map[string]any{"username": u.Username, "name": u.Name, "role": u.Role, "reset": u.Invite.Reset,
				"passwordMinLength": a.accounts.policy().min})
		}
		return err
	}))
	mux.Handle("POST /api/invites/{secret}", endpoint(func(w http.ResponseWriter, r *http.Request) error {
		var body struct {
			Password string `json:"password"`
		}
		if err := decode(w, r, &body); err != nil {
			return err
		}
		action := "Accept invitation"
		if before, err := a.accounts.inviteInfo(r.PathValue("secret")); err == nil && before.Invite.Reset {
			action = "Set a new password"
		}
		u, err := a.accounts.redeem(r.PathValue("secret"), body.Password)
		if err != nil {
			if errorStatus(err) == 404 {
				ip := requestInfoFrom(r.Context()).IP
				m.audit.addLimited("link\x00"+ip, auditFrom(r.Context(), "Use an invitation or reset link", "", "denied", describe(err)))
			}
			return err
		}
		id := a.person(u)
		m.noteUser(withIdentity(r.Context(), id), u.Username, "Set account password", "")
		record(r, &id, action, u.Username, "success", "")
		if u.TwoFactor != nil { // a reset link alone doesn't pass the second step
			flow.askCode(w, u)
			return nil
		}
		if err := signIn(w, r, &u); err != nil {
			return err
		}
		sendJSON(w, 200, id)
		return nil
	}))

	add("GET /api/session", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, _ := identityFrom(r.Context())
		reply := sessionReply{identity: id, PasswordMinLength: a.accounts.policy().min}
		if ss, ok := a.sessions.get(id.Session); ok {
			until := ss.Confirmed.Add(confirmWindow)
			reply.ConfirmedUntil = &until
		}
		sendJSON(w, 200, reply)
		return nil
	})
	add("DELETE /api/session", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, _ := identityFrom(r.Context())
		if err := a.endSession(w, r, id); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	// Enter the password again before a sensitive action. A browser signed in
	// with the API key enters the key.
	add("POST /api/session/confirm", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, _ := identityFrom(r.Context())
		if id.Session == "" {
			return fail(409, "Scripts don’t confirm with a password: the API key is enough.")
		}
		var body struct {
			Password string `json:"password"`
		}
		if err := decode(w, r, &body); err != nil {
			return err
		}
		info := requestInfoFrom(r.Context())
		if id.Token {
			if !a.key.matches(body.Password) {
				return fail(403, "The API key is not correct.")
			}
		} else if outcome, err := a.accounts.verify(id.ID, body.Password, info.IP); err != nil {
			if outcome.locked {
				flow.lockAlert(id.Username, info.IP, false)
			}
			return err
		}
		if err := a.sessions.confirm(id.Session, true); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})

	add("GET /api/users", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		sendJSON(w, 200, a.accounts.views())
		return nil
	})
	add("POST /api/users", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		var body struct {
			Username string `json:"username"`
			Name     string `json:"name"`
			Role     string `json:"role"`
		}
		if err := decode(w, r, &body); err != nil {
			return err
		}
		u, secret, err := a.accounts.create(body.Username, body.Name, body.Role)
		if err != nil {
			return err
		}
		m.noteUser(r.Context(), u.Username, "Invite user", "Role: "+u.Role)
		noteAudit(r.Context(), u.Username, "Role: "+u.Role)
		if u.Role == "admin" {
			m.securityAlert("", "New administrator invited: "+u.Username, "Invited by "+actorFrom(r.Context())+".")
		}
		sendJSON(w, 201, map[string]any{"user": u.view(), "secret": secret})
		return nil
	})
	add("GET /api/users/{id}", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		u, ok := a.accounts.find(r.PathValue("id"))
		if !ok {
			return fail(404, "Account not found.")
		}
		sendJSON(w, 200, u.view())
		return nil
	})
	add("PATCH /api/users/{id}", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		var c accountChange
		if err := decode(w, r, &c); err != nil {
			return err
		}
		actor, _ := identityFrom(r.Context())
		before, after, err := a.accounts.update(actor, r.PathValue("id"), c)
		if err != nil {
			return err
		}
		detail := describeChange(before, after)
		noteAudit(r.Context(), after.Username, detail)
		if detail != "" {
			m.noteUser(r.Context(), after.Username, "Update user", detail)
		}
		if after.Disabled && !before.Disabled {
			a.sessions.endAccount(after.ID, "", after.Epoch)
		}
		if after.Role == "admin" && before.Role != "admin" {
			m.securityAlert("", after.Username+" is now an administrator", "Changed by "+actorFrom(r.Context())+".")
		}
		sendJSON(w, 200, after.view())
		return nil
	})
	add("POST /api/users/{id}/reset", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		actor, _ := identityFrom(r.Context())
		u, secret, err := a.accounts.reset(actor, r.PathValue("id"))
		if err != nil {
			return err
		}
		a.sessions.endAccount(u.ID, "", u.Epoch)
		m.noteUser(r.Context(), u.Username, "Reset password", "Signed out; a new link was issued")
		noteAudit(r.Context(), u.Username, "")
		sendJSON(w, 200, map[string]any{"user": u.view(), "secret": secret})
		return nil
	})
	add("DELETE /api/users/{id}", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		actor, _ := identityFrom(r.Context())
		u, err := a.accounts.remove(actor, r.PathValue("id"))
		if err != nil {
			return err
		}
		a.sessions.endAccount(u.ID, "", -1)
		a.tokens.removeAccount(u.ID)
		m.noteUser(r.Context(), u.Username, "Delete user", "")
		noteAudit(r.Context(), u.Username, "")
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	add("GET /api/users/{id}/sessions", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		u, ok := a.accounts.find(r.PathValue("id"))
		if !ok {
			return fail(404, "Account not found.")
		}
		me, _ := identityFrom(r.Context())
		rules := a.rules()
		sendJSON(w, 200, a.sessions.views(a.sessions.forAccount(u.ID, rules), me.Session, rules))
		return nil
	})
	add("DELETE /api/users/{id}/sessions/{session}", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		u, ok := a.accounts.find(r.PathValue("id"))
		ss, found := a.sessions.get(r.PathValue("session"))
		if !ok || !found || ss.UserID != u.ID {
			return fail(404, "Session not found.")
		}
		noteAudit(r.Context(), u.Username, "From "+orUnknown(ss.IP)+", "+deviceOf(ss.Agent))
		if err := a.sessions.end(ss.ID); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	add("POST /api/users/{id}/signout", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		actor, _ := identityFrom(r.Context())
		u, err := a.accounts.signOut(actor, r.PathValue("id"))
		if err != nil {
			return err
		}
		n, err := a.sessions.endAccount(u.ID, "", u.Epoch)
		if err != nil {
			return err
		}
		noteAudit(r.Context(), u.Username, fmt.Sprintf("%d sessions ended", n))
		m.noteUser(r.Context(), u.Username, "Sign out everywhere", "")
		w.WriteHeader(http.StatusNoContent)
		return nil
	})

	add("PATCH /api/account", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, err := accountOf(r)
		if err != nil {
			return err
		}
		var body struct {
			Name string `json:"name"`
		}
		if err := decode(w, r, &body); err != nil {
			return err
		}
		u, err := a.accounts.rename(id.ID, body.Name)
		if err == nil {
			noteAudit(r.Context(), u.Username, "Display name: "+u.Name)
			sendJSON(w, 200, a.person(u))
		}
		return err
	})
	add("POST /api/account/password", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, err := accountOf(r)
		if err != nil {
			return err
		}
		var body struct {
			Current  string `json:"current"`
			Password string `json:"password"`
		}
		if err := decode(w, r, &body); err != nil {
			return err
		}
		info := requestInfoFrom(r.Context())
		u, outcome, err := a.accounts.changePassword(id.ID, body.Current, body.Password, info.IP)
		if outcome.locked {
			flow.lockAlert(id.Username, info.IP, false)
		}
		if err != nil {
			return err
		}
		noteAudit(r.Context(), u.Username, "")
		m.noteUser(r.Context(), u.Username, "Change password", "Other sessions were signed out")
		if _, err := a.sessions.endAccount(u.ID, id.Session, u.Epoch); err != nil { // this browser stays signed in
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	add("POST /api/account/signout", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, err := accountOf(r)
		if err != nil {
			return err
		}
		u, err := a.accounts.bump(id.ID, "")
		if err != nil {
			return err
		}
		n, err := a.sessions.endAccount(u.ID, id.Session, u.Epoch)
		if err != nil {
			return err
		}
		noteAudit(r.Context(), u.Username, fmt.Sprintf("%d sessions ended", n))
		m.noteUser(r.Context(), u.Username, "Sign out other sessions", "")
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	add("GET /api/account/sessions", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, err := accountOf(r)
		if err != nil {
			return err
		}
		rules := a.rules()
		sendJSON(w, 200, a.sessions.views(a.sessions.forAccount(id.ID, rules), id.Session, rules))
		return nil
	})
	add("DELETE /api/account/sessions/{id}", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		me, err := accountOf(r)
		if err != nil {
			return err
		}
		ss, ok := a.sessions.get(r.PathValue("id"))
		if !ok || ss.UserID != me.ID {
			return fail(404, "Session not found.")
		}
		if ss.ID == me.Session {
			return fail(409, "To end this session, sign out.")
		}
		noteAudit(r.Context(), me.Username, "From "+orUnknown(ss.IP)+", "+deviceOf(ss.Agent))
		if err := a.sessions.end(ss.ID); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	twoFactorRoutes(mux, add, m, a, flow)
	tokenRoutes(add, m, a)
	scopeRoutes(add, m, a)
}
