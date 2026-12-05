package main

// Two-factor sign-in: after the password, a code from an authenticator app,
// or one of ten recovery codes when the phone is lost. People turn it on from
// their account page. Administrators can require it, for administrators or
// for everyone, and reset it for someone who lost both phone and codes.

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"slices"
	"time"
)

const (
	challengeLifetime = 5 * time.Minute  // to enter the code after the password
	challengeAttempts = 5                // wrong codes before the password is asked again
	enrollLifetime    = 15 * time.Minute // to scan the QR code and enter the first code
	maxChallenges     = 10000
	fewRecoveryCodes  = 3 // the account page warns at this many left
)

// An account's authenticator, kept in users.json. The control volume holds
// the API key too, so it is guarded as a whole.
type twoFactor struct {
	Secret   string    `json:"secret"` // the TOTP key, base 32
	Since    time.Time `json:"since"`
	LastStep int64     `json:"lastStep,omitempty"` // the newest time step used: each code works once
	Recovery []string  `json:"recoveryCodes"`      // SHA-256 of each unused recovery code
}

// A sign-in waiting for its code. Kept in memory: after a restart the
// password is asked again.
type signInChallenge struct {
	userID   string
	epoch    int
	expires  time.Time
	attempts int
}

// A new key waiting for the first code from the app.
type enrollment struct {
	secret  string
	expires time.Time
}

var errSignInAgain = &problem{status: 401, code: "signin", text: "This sign-in expired. Enter your password again."}

// After the right password: a token the browser sends back with the code.
func (a *accounts) challenge(u user) string {
	token := randomHex(32)
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, c := range a.challenges {
		if !now.Before(c.expires) {
			delete(a.challenges, k)
		}
	}
	if len(a.challenges) >= maxChallenges {
		clear(a.challenges) // only right passwords start one; bound memory all the same
	}
	a.challenges[hashSecret(token)] = &signInChallenge{userID: u.ID, epoch: u.Epoch, expires: now.Add(challengeLifetime)}
	return token
}

// secondStep finishes a sign-in with a code from the app or a recovery code,
// which then stops working. Wrong codes count toward the same lockout as
// wrong passwords. On a wrong code it returns the account, for the audit log.
func (a *accounts) secondStep(token, code, recovery, address string) (user, loginOutcome, error) {
	now := a.now()
	key := hashSecret(token)
	a.mu.Lock()
	defer a.mu.Unlock()
	c := a.challenges[key]
	if c == nil || !now.Before(c.expires) {
		delete(a.challenges, key)
		return user{}, loginOutcome{reason: "Sign-in expired"}, errSignInAgain
	}
	i := a.index(c.userID)
	if i < 0 || !a.list[i].active() || a.list[i].Epoch != c.epoch || a.list[i].TwoFactor == nil {
		delete(a.challenges, key)
		return user{}, loginOutcome{reason: "Account changed"}, errSignInAgain
	}
	u := a.list[i]
	if reason, err := a.lockedOut(u.Username, address, now); err != nil {
		return u, loginOutcome{reason: reason}, err
	}
	tf := *u.TwoFactor
	var outcome loginOutcome
	ok := false
	if recovery != "" {
		hash := recoveryHash(u.ID, normalizeRecovery(recovery))
		used := -1
		for j, stored := range tf.Recovery {
			if subtle.ConstantTimeCompare([]byte(hash), []byte(stored)) == 1 {
				used = j
			}
		}
		if used >= 0 {
			tf.Recovery = slices.Delete(slices.Clone(tf.Recovery), used, used+1)
			ok, outcome.recovery = true, true
		}
		outcome.left = len(tf.Recovery)
	} else if step, match := matchTOTP(tf.Secret, code, now, tf.LastStep); match {
		tf.LastStep, ok = step, true
	}
	if !ok {
		wrong := "That code isn’t right. Enter the newest code from your app."
		outcome.reason = "Wrong authenticator code"
		if recovery != "" {
			wrong, outcome.reason = "That recovery code isn’t right, or it was used already.", "Wrong recovery code"
		}
		outcome.locked = a.failed(u.Username, address, now)
		if c.attempts++; c.attempts >= challengeAttempts {
			delete(a.challenges, key)
			return u, outcome, &problem{status: 401, code: "signin", text: "Too many wrong codes. Enter your password again."}
		}
		return u, outcome, fail(401, wrong)
	}
	delete(a.challenges, key)
	delete(a.fails, u.Username)
	stamp := now.UTC()
	err := a.change(func(list []user) ([]user, error) {
		list[i].TwoFactor, list[i].LastLogin = &tf, &stamp
		return list, nil
	})
	return a.list[i], outcome, err
}

// startEnrollment makes a new key for an account. It is kept in memory until
// the first code from the app confirms it.
func (a *accounts) startEnrollment(id string) (string, time.Time, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.index(id)
	if i < 0 {
		return "", time.Time{}, fail(404, "Account not found.")
	}
	if a.list[i].TwoFactor != nil {
		return "", time.Time{}, fail(409, "Two-factor sign-in is already on. To move to another app, turn it off first.")
	}
	e := enrollment{secret: newTOTPSecret(), expires: a.now().Add(enrollLifetime)}
	a.enrolling[id] = e
	return e.secret, e.expires, nil
}

// confirmEnrollment turns two-factor sign-in on once a code from the app
// matches, and returns the recovery codes, shown this once. It raises the
// account's epoch: the sessions signed in with only the password end.
func (a *accounts) confirmEnrollment(id, code string) (user, []string, error) {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.index(id)
	if i < 0 {
		return user{}, nil, fail(404, "Account not found.")
	}
	if a.list[i].TwoFactor != nil {
		return user{}, nil, fail(409, "Two-factor sign-in is already on.")
	}
	e, ok := a.enrolling[id]
	if !ok || !now.Before(e.expires) {
		delete(a.enrolling, id)
		return user{}, nil, fail(409, "The setup timed out. Start again.")
	}
	step, match := matchTOTP(e.secret, code, now, 0)
	if !match {
		return user{}, nil, fail(400, "That code doesn’t match. Enter the newest code, and check that your phone sets its clock automatically.")
	}
	codes, hashes := newRecoveryCodes(id)
	err := a.change(func(list []user) ([]user, error) {
		list[i].TwoFactor = &twoFactor{Secret: e.secret, Since: now.UTC(), LastStep: step, Recovery: hashes}
		list[i].Epoch++
		return list, nil
	})
	if err != nil {
		return user{}, nil, err
	}
	delete(a.enrolling, id)
	return a.list[i], codes, nil
}

// turnOffTwoFactor removes the authenticator and the recovery codes: the
// account signs in with its password alone until it sets them up again.
func (a *accounts) turnOffTwoFactor(id string) (user, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.index(id)
	if i < 0 {
		return user{}, fail(404, "Account not found.")
	}
	if a.list[i].TwoFactor == nil {
		return a.list[i], fail(409, "Two-factor sign-in is already off.")
	}
	err := a.change(func(list []user) ([]user, error) {
		list[i].TwoFactor = nil
		return list, nil
	})
	return a.list[i], err
}

// New recovery codes replace the old ones, used or not.
func (a *accounts) newRecovery(id string) ([]string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.index(id)
	if i < 0 {
		return nil, fail(404, "Account not found.")
	}
	if a.list[i].TwoFactor == nil {
		return nil, fail(409, "Turn on two-factor sign-in first.")
	}
	codes, hashes := newRecoveryCodes(id)
	tf := *a.list[i].TwoFactor
	tf.Recovery = hashes
	return codes, a.change(func(list []user) ([]user, error) {
		list[i].TwoFactor = &tf
		return list, nil
	})
}

// Active accounts, and how many of them sign in with two factors.
type twoFactorCount struct {
	People   int `json:"people"`
	On       int `json:"on"`
	Admins   int `json:"admins"`
	AdminsOn int `json:"adminsOn"`
}

func (a *accounts) twoFactorCounts() twoFactorCount {
	a.mu.Lock()
	defer a.mu.Unlock()
	var c twoFactorCount
	for _, u := range a.list {
		if !u.active() {
			continue
		}
		on := u.TwoFactor != nil
		c.People++
		c.On += b2n(on)
		if u.Role == "admin" {
			c.Admins++
			c.AdminsOn += b2n(on)
		}
	}
	return c
}

func b2n(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Whether the security settings ask this role for a second step.
func (s securitySettings) requiresTwoFactor(role string) bool {
	switch s.RequireTwoFactor {
	case "everyone":
		return true
	case "admins":
		return role == "admin"
	}
	return false
}

// The identity of a signed-in account, with what the settings ask of it.
func (a auth) person(u user) identity {
	id := identityOf(u)
	id.MustEnroll = u.TwoFactor == nil && a.rules().requiresTwoFactor(u.Role)
	return id
}

var errEnroll = &problem{status: 403, code: "enroll", text: "Set up two-factor sign-in to continue. Your administrator requires it."}

// All a session can do while it must set up a second step first.
var enrollRoutes = map[string]bool{
	"GET /api/session":                     true,
	"DELETE /api/session":                  true,
	"POST /api/session/confirm":            true,
	"GET /api/account/two-factor":          true,
	"POST /api/account/two-factor":         true,
	"POST /api/account/two-factor/confirm": true,
}

// ---------- routes

// An account's two-factor state, for its page.
type twoFactorView struct {
	Enabled       bool       `json:"enabled"`
	Since         *time.Time `json:"since,omitempty"`
	RecoveryCodes int        `json:"recoveryCodes"` // unused ones left
	Required      bool       `json:"required"`      // the security settings ask for it
}

func twoFactorRoutes(mux *http.ServeMux, add func(string, int, endpoint), m *manager, a auth, flow signInFlow) {
	// The second step of a sign-in.
	mux.Handle("POST /api/session/two-factor", endpoint(func(w http.ResponseWriter, r *http.Request) error {
		info := requestInfoFrom(r.Context())
		var body struct {
			Challenge    string `json:"challenge"`
			Code         string `json:"code"`
			RecoveryCode string `json:"recoveryCode"`
		}
		if err := decode(w, r, &body); err != nil {
			return err
		}
		u, outcome, err := a.accounts.secondStep(body.Challenge, body.Code, body.RecoveryCode, info.IP)
		if err != nil {
			if u.Username != "" {
				if errorStatus(err) == 429 {
					m.audit.addLimited("locked\x00"+info.IP+"\x00"+u.Username, auditFrom(r.Context(), "Sign in", u.Username, "denied", outcome.reason))
				} else {
					flow.record(r, nil, "Sign in", u.Username, "failure", outcome.reason)
				}
			}
			if outcome.locked {
				flow.lockAlert(u.Username, info.IP, true)
			}
			return err
		}
		id := a.person(u)
		detail := "With a code from the authenticator app"
		if outcome.recovery {
			detail = fmt.Sprintf("With a recovery code, %d left", outcome.left)
			m.securityAlert("", u.Username+" signed in with a recovery code",
				fmt.Sprintf("From %s. %d recovery codes left. If %s didn’t, reset their password and two-factor sign-in.", orUnknown(info.IP), outcome.left, u.Username))
		}
		flow.record(r, &id, "Sign in", u.Username, "success", detail)
		if err := flow.signIn(w, r, &u); err != nil {
			return err
		}
		sendJSON(w, 200, id)
		return nil
	}))

	add("GET /api/account/two-factor", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, err := accountOf(r)
		if err != nil {
			return err
		}
		u, ok := a.accounts.find(id.ID)
		if !ok {
			return fail(404, "Account not found.")
		}
		view := twoFactorView{Required: a.rules().requiresTwoFactor(u.Role)}
		if tf := u.TwoFactor; tf != nil {
			since := tf.Since
			view.Enabled, view.Since, view.RecoveryCodes = true, &since, len(tf.Recovery)
		}
		sendJSON(w, 200, view)
		return nil
	})
	// A new key, as a QR code and as text, for the app to add.
	add("POST /api/account/two-factor", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, err := accountOf(r)
		if err != nil {
			return err
		}
		secret, expires, err := a.accounts.startEnrollment(id.ID)
		if err != nil {
			return err
		}
		account := id.Username
		if info, ok := m.freshInfo(localServer); ok && info.Name != "" {
			account += "@" + info.Name // apps list it as OpenRDS (ada@vps-1)
		}
		uri := totpURI(secret, account)
		img, err := qrFor(uri)
		if err != nil {
			return err
		}
		sendJSON(w, 200, map[string]any{"secret": groupSecret(secret), "uri": uri, "qr": img, "account": account, "expiresAt": expires.UTC()})
		return nil
	})
	add("POST /api/account/two-factor/confirm", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, err := accountOf(r)
		if err != nil {
			return err
		}
		var body struct {
			Code string `json:"code"`
		}
		if err := decode(w, r, &body); err != nil {
			return err
		}
		u, codes, err := a.accounts.confirmEnrollment(id.ID, body.Code)
		if err != nil {
			return err
		}
		n, err := a.sessions.endAccount(u.ID, id.Session, u.Epoch) // this browser stays signed in
		if err != nil {
			return err
		}
		detail := "No other sessions"
		if n > 0 {
			detail = fmt.Sprintf("%d other sessions signed out", n)
		}
		noteAudit(r.Context(), u.Username, detail)
		m.noteUser(r.Context(), u.Username, "Turn on two-factor sign-in", detail)
		sendJSON(w, 200, map[string]any{"recoveryCodes": codes, "identity": a.person(u), "signedOut": n})
		return nil
	})
	add("DELETE /api/account/two-factor", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, err := accountOf(r)
		if err != nil {
			return err
		}
		if rules := a.rules(); rules.requiresTwoFactor(id.Role) {
			who := map[string]string{"admins": "administrators", "everyone": "everyone"}[rules.RequireTwoFactor]
			return fail(409, "Two-factor sign-in is required for "+who+", so it stays on. To move to another app, ask an administrator to reset it.")
		}
		u, err := a.accounts.turnOffTwoFactor(id.ID)
		if err != nil {
			return err
		}
		ip := requestInfoFrom(r.Context()).IP
		noteAudit(r.Context(), u.Username, "")
		m.noteUser(r.Context(), u.Username, "Turn off two-factor sign-in", "")
		m.securityAlert("", "Two-factor sign-in turned off for "+u.Username, "Turned off from "+orUnknown(ip)+". "+u.Username+" now signs in with a password alone.")
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	add("POST /api/account/two-factor/recovery-codes", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, err := accountOf(r)
		if err != nil {
			return err
		}
		codes, err := a.accounts.newRecovery(id.ID)
		if err != nil {
			return err
		}
		noteAudit(r.Context(), id.Username, "The old codes stopped working")
		sendJSON(w, 200, map[string]any{"recoveryCodes": codes})
		return nil
	})
	// For someone who lost both their phone and their recovery codes.
	add("DELETE /api/users/{id}/two-factor", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		actor, _ := identityFrom(r.Context())
		if !actor.Token && actor.ID == r.PathValue("id") {
			return fail(409, "Turn yours off from your account page.")
		}
		u, err := a.accounts.turnOffTwoFactor(r.PathValue("id"))
		if err != nil {
			return err
		}
		next := "They sign in with their password alone and can set it up again."
		if a.rules().requiresTwoFactor(u.Role) {
			next = "They set it up again when they next sign in."
		}
		noteAudit(r.Context(), u.Username, "")
		m.noteUser(r.Context(), u.Username, "Reset two-factor sign-in", "")
		m.securityAlert("", "Two-factor sign-in reset for "+u.Username, "Reset by "+actorFrom(r.Context())+". "+next)
		sendJSON(w, 200, u.view())
		return nil
	})
}
