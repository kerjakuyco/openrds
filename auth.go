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
	token    string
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

func (a auth) bearer(r *http.Request) bool {
	value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	return ok && subtle.ConstantTimeCompare([]byte(value), []byte(a.token)) == 1
}

// identify returns who made the request: the API key, or the account of a
// session that still lasts.
func (a auth) identify(r *http.Request) (identity, bool) {
	if a.bearer(r) {
		id := tokenIdentity
		if r.Header.Get("X-OpenRDS-Client") == "command-line" {
			id.Client = "command line"
		}
		return id, true
	}
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return identity{}, false
	}
	rules := a.rules()
	ss, ok := a.sessions.lookup(c.Value, rules)
	if !ok {
		return identity{}, false
	}
	if ss.Key {
		// A new API key ends the browser sessions the old one started.
		if subtle.ConstantTimeCompare([]byte(ss.KeyID), []byte(keyID(a.token))) != 1 {
			a.sessions.end(ss.ID)
			return identity{}, false
		}
		id := tokenIdentity
		id.Session = ss.ID
		return id, true
	}
	// Disabling an account, resetting it or changing its password raises its
	// epoch, which ends the sessions it had.
	u, ok := a.accounts.find(ss.UserID)
	if !ok || !u.active() || u.Epoch != ss.Epoch {
		a.sessions.end(ss.ID)
		return identity{}, false
	}
	id := identityOf(u)
	id.Session = ss.ID
	id.MustEnroll = u.TwoFactor == nil && rules.requiresTwoFactor(u.Role)
	return id, true
}

// startSession signs the browser in as an account, or as the API key when u is nil.
func (a auth) startSession(w http.ResponseWriter, r *http.Request, u *user) error {
	info := requestInfoFrom(r.Context())
	rules := a.rules()
	userID, key, epoch := "", keyID(a.token), 0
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
}

func sensitive(pattern string, level int) bool {
	method, _, _ := strings.Cut(pattern, " ")
	return sensitiveRoutes[pattern] || level == roleAdmin && method != http.MethodGet && method != http.MethodHead
}

var errConfirm = &problem{status: 403, code: "confirm", text: "Enter your password again to continue."}

// guard admits a request only if its identity has at least the given role,
// and on a sensitive route, only from a person who entered their password
// recently. Scripts with the API key are not asked. A session that must set
// up two-factor sign-in first can do only that.
func (a auth) guard(pattern string, level int, next http.Handler) http.Handler {
	careful := sensitive(pattern, level)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, _ := identityFrom(r.Context())
		if id.MustEnroll && !enrollRoutes[pattern] {
			skipAudit(r.Context()) // the console's refreshes would fill the log
			sendError(w, errEnroll)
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
