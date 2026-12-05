package main

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// The API key in the control volume, which scripts send as a bearer token
// and the built-in commands use. It has the Admin role.
func adminToken(dir string) (string, error) {
	path := filepath.Join(dir, "admin-token")
	b, err := os.ReadFile(path)
	if err == nil {
		token := strings.TrimSpace(string(b))
		if len(token) != 64 {
			return "", fmt.Errorf("invalid admin token in %s", path)
		}
		return token, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	token := randomHex(32)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	_, err = fmt.Fprintln(f, token)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return "", err
	}
	return token, closeErr
}

type auth struct {
	key      *apiKey     // the shared API key in admin-token
	tokens   *tokenStore // personal API tokens; handler opens them when nil
	accounts *accounts
	sessions *sessionStore
	settings func() securitySettings // the console's security settings; the defaults when nil
}

func (a auth) rules() securitySettings {
	if a.settings == nil {
		return defaultSecurity()
	}
	return a.settings()
}

// The bearer token a request sends, if any.
func bearerOf(r *http.Request) (string, bool) {
	return strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// bearer reports whether a request sends the shared API key.
func (a auth) bearer(r *http.Request) bool {
	value, ok := bearerOf(r)
	return ok && a.key.matches(value)
}

var (
	errSignIn      = fail(401, "Sign in to continue.")
	errNotAccepted = fail(401, "The API key or token was not accepted.")
	errTokenGone   = fail(401, "This API token isn’t valid. It was revoked, or replaced by a new secret, or it is mistyped.")
)

// identify returns who made the request: the API key, a personal API token,
// or the account of a session that still lasts. When a token's owner is
// known but the token no longer works, the identity names the owner, for
// the audit log.
func (a auth) identify(r *http.Request) (identity, error) {
	info := requestInfoFrom(r.Context())
	value, sent := bearerOf(r)
	if sent && a.key.matches(value) {
		id, from := tokenIdentity, "script"
		if r.Header.Get("X-OpenRDS-Client") == "command-line" {
			id.Client, from = "command line", "command line"
		}
		a.tokens.keyUsed(info.IP, from)
		return id, nil
	}
	if sent && strings.HasPrefix(value, tokenPrefix) {
		return a.personalToken(value, info.IP)
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		if r.Header.Get("Authorization") != "" {
			return identity{}, errNotAccepted
		}
		return identity{}, errSignIn
	}
	rules := a.rules()
	ss, ok := a.sessions.lookup(c.Value, rules)
	if !ok {
		return identity{}, errSignIn
	}
	if ss.Key {
		// A new API key ends the browser sessions the old one started.
		if subtle.ConstantTimeCompare([]byte(ss.KeyID), []byte(keyID(a.key.get()))) != 1 {
			a.sessions.end(ss.ID)
			return identity{}, errSignIn
		}
		id := tokenIdentity
		id.Session = ss.ID
		a.tokens.keyUsed(info.IP, "browser")
		return id, nil
	}
	// Disabling an account, resetting it or changing its password raises its
	// epoch, which ends the sessions it had.
	u, ok := a.accounts.find(ss.UserID)
	if !ok || !u.active() || u.Epoch != ss.Epoch {
		a.sessions.end(ss.ID)
		return identity{}, errSignIn
	}
	id := identityOf(u)
	id.Session = ss.ID
	id.MustEnroll = u.TwoFactor == nil && rules.requiresTwoFactor(u.Role)
	return id, nil
}

// personalToken returns who a personal API token acts as: its owner, with
// the token's role or the owner's, whichever is lower.
func (a auth) personalToken(value, ip string) (identity, error) {
	t, works := a.tokens.lookup(value, ip)
	if t.ID == "" {
		return identity{}, errTokenGone
	}
	u, ok := a.accounts.find(t.UserID)
	if !ok {
		return identity{}, errTokenGone
	}
	id := identityOf(u)
	if roleLevels[t.Role] < roleLevels[u.Role] {
		id.Role = t.Role
	}
	id.TokenID, id.TokenName = t.ID, t.Name
	switch {
	case !works:
		return id, fail(401, fmt.Sprintf("The API token “%s” expired on %s. Its owner can make a new secret for it in the console, under Account.",
			t.Name, t.Expires.Format("2 Jan 2006")))
	case u.Disabled:
		return id, fail(401, "The account this API token belongs to is disabled.")
	case !u.active():
		return id, fail(401, "The account this API token belongs to is waiting for a new password. The token works again once it is set.")
	}
	id.MustEnroll = u.TwoFactor == nil && a.rules().requiresTwoFactor(u.Role)
	return id, nil
}

// startSession signs the browser in as an account, or as the API key when u is nil.
func (a auth) startSession(w http.ResponseWriter, r *http.Request, u *user) error {
	info := requestInfoFrom(r.Context())
	rules := a.rules()
	userID, key, epoch := "", keyID(a.key.get()), 0
	if u != nil {
		userID, key, epoch = u.ID, "", u.Epoch
	}
	value, _, err := a.sessions.start(userID, key, epoch, info, rules)
	if err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: value, Path: "/api/", HttpOnly: true, Secure: info.Secure,
		SameSite: http.SameSiteStrictMode, MaxAge: rules.SessionHours * 3600})
	return nil
}

func (a auth) endSession(w http.ResponseWriter, r *http.Request, id identity) error {
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Path: "/api/", HttpOnly: true, Secure: requestInfoFrom(r.Context()).Secure,
		SameSite: http.SameSiteStrictMode, MaxAge: -1})
	if id.Session == "" {
		return nil
	}
	return a.sessions.end(id.Session)
}

var roleNames = map[int]string{roleViewer: "Viewer", roleOperator: "Operator", roleAdmin: "Admin"}

// Reveals and changes that a signed-in person confirms with their password
// when they last entered it more than confirmWindow ago. Every change an
// administrator makes is one too.
var sensitiveRoutes = map[string]bool{
	"GET /api/instances/{name}/connection":             true,
	"POST /api/instances/{name}/password":              true,
	"POST /api/instances/{name}/users":                 true,
	"POST /api/instances/{name}/users/{user}/password": true,
	"DELETE /api/instances/{name}/users/{user}":        true,
	"DELETE /api/instances/{name}":                     true,
	"GET /api/backups/{id}/download":                   true,
	"DELETE /api/backups/{id}":                         true,
	"DELETE /api/storage/backups/{id}":                 true,
	"GET /api/audit/export":                            true,
	"POST /api/account/two-factor":                     true,
	"DELETE /api/account/two-factor":                   true,
	"POST /api/account/two-factor/recovery-codes":      true,
	"POST /api/account/tokens":                         true,
	"POST /api/account/tokens/{id}/regenerate":         true,
}

func sensitive(pattern string, level int) bool {
	method, _, _ := strings.Cut(pattern, " ")
	return sensitiveRoutes[pattern] || level == roleAdmin && method != http.MethodGet && method != http.MethodHead
}

var errConfirm = &problem{status: 403, code: "confirm", text: "Enter your password again to continue."}

var errEnrollToken = &problem{status: 403, code: "enroll", text: "Your administrator requires two-factor sign-in. Set it up in the console; your API tokens work again after that."}

// guard admits a request only if its identity has at least the given role,
// and on a sensitive route, only from a person who entered their password
// recently. Scripts with the API key or a token are not asked. A session
// that must set up two-factor sign-in first can do only that, and a token
// of an account that must, nothing.
func (a auth) guard(pattern string, level int, next http.Handler) http.Handler {
	careful := sensitive(pattern, level)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := identityFrom(r.Context())
		if id.TokenID != "" && tokenRefused(pattern) {
			sendError(w, errTokenAccount)
			return
		}
		if id.MustEnroll && !enrollRoutes[pattern] {
			skipAudit(r.Context()) // the console's refreshes would fill the log
			if id.TokenID != "" {
				sendError(w, errEnrollToken)
			} else {
				sendError(w, errEnroll)
			}
			return
		}
		if id.level() < level {
			sendError(w, fail(403, fmt.Sprintf("This needs the %s role. Ask an administrator for access.", roleNames[level])))
			return
		}
		if careful && id.Session != "" {
			if !a.sessions.confirmed(id.Session) {
				skipAudit(r.Context())
				sendError(w, errConfirm)
				return
			}
			a.sessions.confirm(id.Session, false) // each sensitive action keeps the window open
		}
		next.ServeHTTP(w, r)
	})
}
