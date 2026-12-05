package main

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	roleViewer = iota + 1
	roleOperator
	roleAdmin
)

var roleLevels = map[string]int{"viewer": roleViewer, "operator": roleOperator, "admin": roleAdmin}

var (
	usernamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,31}$`)
	secretPattern   = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

// PBKDF2-HMAC-SHA256 iterations for new passwords, following OWASP guidance.
// Each hash records its own count, so raising this later keeps old hashes valid.
var passwordIterations = 600_000

const (
	inviteLifetime = 72 * time.Hour
	lockoutAfter   = 5  // failed sign-ins in a row that lock a username
	addressLimit   = 20 // failed sign-ins from one address in addressWindow that lock it out
	addressWindow  = 15 * time.Minute
	usernameRule   = "Use a username of 2–32 lowercase letters, digits, dots, hyphens or underscores, starting with a letter or digit."
	linkInvalid    = "This link is not valid. It may have been used or have expired; ask an administrator for a new one."
)

type invite struct {
	Hash    string    `json:"hash"` // SHA-256 of the link secret; the secret itself is never stored
	Expires time.Time `json:"expiresAt"`
	Reset   bool      `json:"reset,omitempty"`
}

type user struct {
	ID        string     `json:"id"`
	Username  string     `json:"username"`
	Name      string     `json:"name"`
	Role      string     `json:"role"`
	Password  string     `json:"password,omitempty"`
	Epoch     int        `json:"epoch"` // raising it ends every session of the account
	Disabled  bool       `json:"disabled,omitempty"`
	Created   time.Time  `json:"createdAt"`
	LastLogin *time.Time `json:"lastLoginAt,omitempty"`
	Invite    *invite    `json:"invite,omitempty"`
	TwoFactor *twoFactor `json:"twoFactor,omitempty"` // an authenticator app, asked for after the password
	// The databases an operator or viewer may reach; nil for all. Never set
	// for administrators.
	Scope *accessScope `json:"scope,omitempty"`
}

func (u user) active() bool { return !u.Disabled && u.Password != "" }

// The API view of an account: never the password hash or the invite secret.
type userView struct {
	ID            string       `json:"id"`
	Username      string       `json:"username"`
	Name          string       `json:"name"`
	Role          string       `json:"role"`
	Status        string       `json:"status"` // active, invited or disabled
	Created       time.Time    `json:"createdAt"`
	LastLogin     *time.Time   `json:"lastLoginAt,omitempty"`
	InviteExpires *time.Time   `json:"inviteExpiresAt,omitempty"`
	TwoFactor     bool         `json:"twoFactor"`
	Scope         *accessScope `json:"scope,omitempty"`
}

func (u user) view() userView {
	v := userView{ID: u.ID, Username: u.Username, Name: u.Name, Role: u.Role, Status: "active", Created: u.Created, LastLogin: u.LastLogin,
		TwoFactor: u.TwoFactor != nil, Scope: u.Scope}
	switch {
	case u.Disabled:
		v.Status = "disabled"
	case u.Password == "":
		v.Status = "invited"
	}
	if u.Invite != nil && !u.Disabled {
		expires := u.Invite.Expires
		v.InviteExpires = &expires
	}
	return v
}

// Who is making a request: an account, or the API key in the control volume,
// which scripts and the built-in commands use.
type identity struct {
	ID       string `json:"id,omitempty"`
	Username string `json:"username"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	Token    bool   `json:"token"`
	Client   string `json:"-"` // "command line" for the built-in commands
	Session  string `json:"-"` // the browser session, when signed in through one
	// Two-factor sign-in is on, or the security settings require it and it
	// isn't: then the session can only set it up.
	TwoFactor  bool `json:"twoFactor"`
	MustEnroll bool `json:"mustEnroll,omitempty"`
	// A personal API token acting for the account.
	TokenID   string `json:"tokenId,omitempty"`
	TokenName string `json:"tokenName,omitempty"`
	// The databases the account may reach; nil for all.
	Scope *accessScope `json:"scope,omitempty"`
}

var tokenIdentity = identity{Username: "api-key", Name: "API key", Role: "admin", Token: true}

func identityOf(u user) identity {
	id := identity{ID: u.ID, Username: u.Username, Name: u.Name, Role: u.Role, TwoFactor: u.TwoFactor != nil}
	if u.Role != "admin" {
		id.Scope = u.Scope
	}
	return id
}

func (i identity) level() int { return roleLevels[i.Role] }

type identityKey struct{}

func withIdentity(ctx context.Context, i identity) context.Context {
	return context.WithValue(ctx, identityKey{}, i)
}

func identityFrom(ctx context.Context) (identity, bool) {
	i, ok := ctx.Value(identityKey{}).(identity)
	return i, ok
}

// The name recorded in events: an account, the API key, the command line, or the scheduler.
func actorFrom(ctx context.Context) string {
	i, ok := identityFrom(ctx)
	switch {
	case !ok:
		return "system"
	case i.Client != "":
		return i.Client
	case i.Token:
		return "API key"
	default:
		return i.Username
	}
}

func hashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := pbkdf2.Key(sha256.New, password, salt, passwordIterations, 32)
	if err != nil {
		return "", err
	}
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", passwordIterations, b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

func checkPassword(stored, password string) bool {
	parts := strings.Split(stored, "$")
	if len(parts) != 4 || parts[0] != "pbkdf2-sha256" {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter < 1 || iter > 10_000_000 {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[2])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[3])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, iter, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// Unknown usernames are checked against this hash, so they take as long as wrong passwords.
var dummyHash = sync.OnceValue(func() string {
	h, _ := hashPassword(randomHex(16))
	return h
})

func cleanName(name, username string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		name = username
	}
	if utf8.RuneCountInString(name) > 64 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", fail(400, "Use a display name of up to 64 characters.")
	}
	return name, nil
}

func cleanUsername(username string) (string, error) {
	username = strings.ToLower(strings.TrimSpace(username))
	if !usernamePattern.MatchString(username) {
		return "", fail(400, usernameRule)
	}
	return username, nil
}

func newSecret() (secret, hash string) {
	secret = randomHex(32)
	sum := sha256.Sum256([]byte(secret))
	return secret, hex.EncodeToString(sum[:])
}

type throttle struct {
	failures int
	start    time.Time // of the counting window, for addresses
	until    time.Time
}

// Accounts for the console, kept in users.json in the control volume.
type accounts struct {
	mu        sync.Mutex
	path      string
	list      []user
	fails     map[string]*throttle // failed sign-ins in a row, by username
	addresses map[string]*throttle // failed sign-ins, by the address they came from
	now       func() time.Time
	policy    func() passwordPolicy // the rules for new passwords
	// Two-factor sign-in, in memory: sign-ins waiting for their code, by the
	// hash of the browser's token, and keys waiting for their first code, by
	// account.
	challenges map[string]*signInChallenge
	enrolling  map[string]enrollment
	// On a public console before the first account exists: the code the
	// setup page asks for, and its file, removed once it's used. See public.go.
	setupCode, setupFile string
}

func openAccounts(path string) (*accounts, error) {
	a := &accounts{path: path, fails: make(map[string]*throttle), addresses: make(map[string]*throttle), now: time.Now,
		policy: func() passwordPolicy { return basicPasswords }, challenges: make(map[string]*signInChallenge), enrolling: make(map[string]enrollment)}
	err := readJSON(path, &a.list)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	return a, err
}

// change applies fn to a copy of the accounts and keeps the result only once it
// is saved, so memory never disagrees with users.json. Callers hold mu.
func (a *accounts) change(fn func([]user) ([]user, error)) error {
	next, err := fn(slices.Clone(a.list))
	if err != nil {
		return err
	}
	if err := writeJSON(a.path, next); err != nil {
		return err
	}
	a.list = next
	return nil
}

func (a *accounts) index(id string) int {
	return slices.IndexFunc(a.list, func(u user) bool { return u.ID == id })
}

func (a *accounts) byUsername(username string) int {
	return slices.IndexFunc(a.list, func(u user) bool { return u.Username == username })
}

func (a *accounts) any() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.list) > 0
}

func (a *accounts) find(id string) (user, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if i := a.index(id); i >= 0 {
		return a.list[i], true
	}
	return user{}, false
}

func (a *accounts) views() []userView {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]userView, 0, len(a.list))
	for _, u := range a.list {
		out = append(out, u.view())
	}
	return out
}

// The first account is an administrator, created only while no account exists.
func (a *accounts) setup(username, name, password string) (user, error) {
	username, err := cleanUsername(username)
	if err != nil {
		return user{}, err
	}
	if name, err = cleanName(name, username); err != nil {
		return user{}, err
	}
	if err := a.policy().check(password, username, name); err != nil {
		return user{}, err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return user{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.list) > 0 {
		return user{}, fail(409, "OpenRDS already has accounts. Sign in instead.")
	}
	now := a.now().UTC()
	u := user{ID: randomHex(16), Username: username, Name: name, Role: "admin", Password: hash, Created: now, LastLogin: &now}
	return u, a.change(func(list []user) ([]user, error) { return append(list, u), nil })
}

// Why a sign-in failed, for the audit log, and whether it just locked the
// username; for a second step, whether a recovery code was used and how many
// are left.
type loginOutcome struct {
	reason   string
	locked   bool
	recovery bool
	left     int
}

// Callers hold mu.
func (a *accounts) lockedOut(username, address string, now time.Time) (string, error) {
	if t := a.fails[username]; t != nil && now.Before(t.until) {
		return "Locked after repeated failures", fail(429, fmt.Sprintf("Too many failed sign-ins for this account. Try again in %s.", t.until.Sub(now).Round(time.Second)))
	}
	if t := a.addresses[address]; address != "" && t != nil && now.Before(t.until) {
		return "Too many failures from this address", fail(429, fmt.Sprintf("Too many failed sign-ins from your address. Try again in %s.", t.until.Sub(now).Round(time.Second)))
	}
	return "", nil
}

// Count a failure against the username and the address it came from. It
// reports whether the username just became locked. Callers hold mu.
func (a *accounts) failed(username, address string, now time.Time) bool {
	if len(a.fails) > 10000 {
		clear(a.fails) // bound memory under a flood of made-up usernames
	}
	t := a.fails[username]
	if t == nil {
		t = &throttle{}
		a.fails[username] = t
	}
	t.failures++
	if t.failures >= lockoutAfter {
		t.until = now.Add(min(30*time.Second<<min(t.failures-lockoutAfter, 5), 15*time.Minute))
	}
	a.addressFailed(address, now)
	return t.failures == lockoutAfter
}

// Count a failure against the address it came from. Callers hold mu.
func (a *accounts) addressFailed(address string, now time.Time) {
	if address == "" {
		return
	}
	if len(a.addresses) > 10000 {
		clear(a.addresses)
	}
	w := a.addresses[address]
	if w == nil || now.Sub(w.start) >= addressWindow {
		w = &throttle{start: now}
		a.addresses[address] = w
	}
	if w.failures++; w.failures >= addressLimit {
		w.until = now.Add(addressWindow)
	}
}

// Five failures in a row lock a username for 30 seconds, doubling up to 15
// minutes. Unknown usernames are throttled the same way, so they reveal
// nothing. Twenty failures from one address within 15 minutes, whatever the
// usernames, lock that address out for 15 minutes. With two-factor sign-in
// on, the right password isn't the end: the failures count on until the code
// is right too, and only then is the sign-in stamped.
func (a *accounts) login(username, password, address string) (user, loginOutcome, error) {
	key := strings.ToLower(strings.TrimSpace(username))
	now := a.now()
	a.mu.Lock()
	if reason, err := a.lockedOut(key, address, now); err != nil {
		a.mu.Unlock()
		return user{}, loginOutcome{reason: reason}, err
	}
	var u user
	found := a.byUsername(key)
	if found >= 0 {
		u = a.list[found]
	}
	a.mu.Unlock()
	stored := u.Password
	if stored == "" {
		stored = dummyHash()
	}
	right := checkPassword(stored, password)
	a.mu.Lock()
	defer a.mu.Unlock()
	if !right || found < 0 || !u.active() {
		reason := "Wrong password"
		switch {
		case found < 0:
			reason = "No such account"
		case u.Disabled:
			reason = "Account disabled"
		case u.Password == "":
			reason = "Invitation not accepted yet"
		}
		return user{}, loginOutcome{reason: reason, locked: a.failed(key, address, now)}, fail(401, "The username or password is not correct.")
	}
	if u.TwoFactor != nil {
		return u, loginOutcome{}, nil
	}
	delete(a.fails, key)
	i := a.index(u.ID)
	if i < 0 {
		return user{}, loginOutcome{reason: "No such account"}, fail(401, "The username or password is not correct.")
	}
	stamp := now.UTC()
	err := a.change(func(list []user) ([]user, error) {
		list[i].LastLogin = &stamp
		return list, nil
	})
	return a.list[i], loginOutcome{}, err
}

// verify checks a signed-in person's password before a sensitive action,
// under the same lockout as signing in.
func (a *accounts) verify(id, password, address string) (loginOutcome, error) {
	now := a.now()
	a.mu.Lock()
	i := a.index(id)
	if i < 0 {
		a.mu.Unlock()
		return loginOutcome{reason: "No such account"}, fail(401, "Sign in to continue.")
	}
	u := a.list[i]
	if reason, err := a.lockedOut(u.Username, address, now); err != nil {
		a.mu.Unlock()
		return loginOutcome{reason: reason}, err
	}
	a.mu.Unlock()
	right := checkPassword(u.Password, password)
	a.mu.Lock()
	defer a.mu.Unlock()
	if !right {
		return loginOutcome{reason: "Wrong password", locked: a.failed(u.Username, address, now)}, fail(403, "The password is not correct.")
	}
	delete(a.fails, u.Username)
	return loginOutcome{}, nil
}

// Admins create an account with a one-time link; the person picks their own password.
func (a *accounts) create(username, name, role string) (user, string, error) {
	username, err := cleanUsername(username)
	if err != nil {
		return user{}, "", err
	}
	if name, err = cleanName(name, username); err != nil {
		return user{}, "", err
	}
	if _, ok := roleLevels[role]; !ok {
		return user{}, "", fail(400, "Choose the admin, operator or viewer role.")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.byUsername(username) >= 0 {
		return user{}, "", fail(409, "That username is already taken.")
	}
	secret, hash := newSecret()
	now := a.now().UTC()
	u := user{ID: randomHex(16), Username: username, Name: name, Role: role, Created: now,
		Invite: &invite{Hash: hash, Expires: now.Add(inviteLifetime)}}
	return u, secret, a.change(func(list []user) ([]user, error) { return append(list, u), nil })
}

// Callers hold mu.
func (a *accounts) invited(secret string) (int, error) {
	if !secretPattern.MatchString(secret) {
		return -1, fail(404, linkInvalid)
	}
	sum := sha256.Sum256([]byte(secret))
	hash := hex.EncodeToString(sum[:])
	now := a.now()
	for i, u := range a.list {
		if u.Invite != nil && !u.Disabled && subtle.ConstantTimeCompare([]byte(hash), []byte(u.Invite.Hash)) == 1 && now.Before(u.Invite.Expires) {
			return i, nil
		}
	}
	return -1, fail(404, linkInvalid)
}

func (a *accounts) inviteInfo(secret string) (user, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i, err := a.invited(secret)
	if err != nil {
		return user{}, err
	}
	return a.list[i], nil
}

// Set the password from an invite or reset link. The link works once.
func (a *accounts) redeem(secret, password string) (user, error) {
	u, err := a.inviteInfo(secret)
	if err != nil {
		return user{}, err
	}
	if err := a.policy().check(password, u.Username, u.Name); err != nil {
		return user{}, err
	}
	hash, err := hashPassword(password)
	if err != nil {
		return user{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	i, err := a.invited(secret) // still unused while the hash was computed
	if err != nil || a.list[i].ID != u.ID {
		return user{}, fail(404, linkInvalid)
	}
	now := a.now().UTC()
	err = a.change(func(list []user) ([]user, error) {
		list[i].Password, list[i].Invite, list[i].LastLogin = hash, nil, &now
		list[i].Epoch++
		return list, nil
	})
	return a.list[i], err
}

// A user cannot leave OpenRDS without an active administrator. The admin token
// is exempt: it can always sign in and repair accounts. Callers hold mu.
func (a *accounts) keepAdmin(actor identity, i int, next *user) error {
	if actor.Token {
		return nil
	}
	for j, u := range a.list {
		if j == i {
			if next != nil && next.Role == "admin" && next.active() {
				return nil
			}
			continue
		}
		if u.Role == "admin" && u.active() {
			return nil
		}
	}
	return fail(409, "OpenRDS needs at least one active administrator. Make another account an administrator first.")
}

type accountChange struct {
	Name     *string `json:"name"`
	Role     *string `json:"role"`
	Disabled *bool   `json:"disabled"`
}

func (a *accounts) update(actor identity, id string, c accountChange) (before, after user, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.index(id)
	if i < 0 {
		return before, after, fail(404, "Account not found.")
	}
	before = a.list[i]
	next := before
	if c.Name != nil {
		if next.Name, err = cleanName(*c.Name, next.Username); err != nil {
			return before, after, err
		}
	}
	if c.Role != nil {
		if _, ok := roleLevels[*c.Role]; !ok {
			return before, after, fail(400, "Choose the admin, operator or viewer role.")
		}
		next.Role = *c.Role
	}
	if c.Disabled != nil {
		next.Disabled = *c.Disabled
	}
	if !actor.Token && actor.ID == id && (next.Role != before.Role || next.Disabled) {
		return before, after, fail(409, "You cannot change your own role or disable your own account. Ask another administrator.")
	}
	if err := a.keepAdmin(actor, i, &next); err != nil {
		return before, after, err
	}
	if next.Disabled && !before.Disabled {
		next.Epoch++ // end the account's sessions now
	}
	if next.Role == "admin" {
		next.Scope = nil // administrators reach everything
	}
	err = a.change(func(list []user) ([]user, error) {
		list[i] = next
		return list, nil
	})
	return before, next, err
}

// setScope limits an operator or viewer to some databases; nil lifts it.
func (a *accounts) setScope(id string, s *accessScope) (before, after user, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.index(id)
	if i < 0 {
		return before, after, fail(404, "Account not found.")
	}
	before = a.list[i]
	if before.Role == "admin" && s != nil {
		return before, after, fail(409, "Administrators reach every database. Make the account an operator or viewer first.")
	}
	next := before
	next.Scope = s
	err = a.change(func(list []user) ([]user, error) {
		list[i] = next
		return list, nil
	})
	return before, next, err
}

// A reset ends the account's sessions and issues a new one-time link.
func (a *accounts) reset(actor identity, id string) (user, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.index(id)
	if i < 0 {
		return user{}, "", fail(404, "Account not found.")
	}
	if !actor.Token && actor.ID == id {
		return user{}, "", fail(409, "Change your own password from Account settings.")
	}
	next := a.list[i]
	secret, hash := newSecret()
	next.Password, next.Epoch = "", next.Epoch+1
	next.Invite = &invite{Hash: hash, Expires: a.now().UTC().Add(inviteLifetime), Reset: true}
	if err := a.keepAdmin(actor, i, &next); err != nil {
		return user{}, "", err
	}
	return next, secret, a.change(func(list []user) ([]user, error) {
		list[i] = next
		return list, nil
	})
}

func (a *accounts) remove(actor identity, id string) (user, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.index(id)
	if i < 0 {
		return user{}, fail(404, "Account not found.")
	}
	if !actor.Token && actor.ID == id {
		return user{}, fail(409, "You cannot delete your own account.")
	}
	if err := a.keepAdmin(actor, i, nil); err != nil {
		return user{}, err
	}
	gone := a.list[i]
	return gone, a.change(func(list []user) ([]user, error) { return slices.Delete(list, i, i+1), nil })
}

func (a *accounts) rename(id, name string) (user, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.index(id)
	if i < 0 {
		return user{}, fail(404, "Account not found.")
	}
	clean, err := cleanName(name, a.list[i].Username)
	if err != nil {
		return user{}, err
	}
	err = a.change(func(list []user) ([]user, error) {
		list[i].Name = clean
		return list, nil
	})
	return a.list[i], err
}

// A new password, or "sign out everywhere" with an empty one, ends every session
// of the account; the caller then starts a fresh one for the current browser.
// The current password is checked under the sign-in lockout, so a session
// left open can't be used to guess it.
func (a *accounts) changePassword(id, current, next, address string) (user, loginOutcome, error) {
	if outcome, err := a.verify(id, current, address); err != nil {
		if errorStatus(err) == 403 {
			err = fail(403, "The current password is not correct.")
		}
		return user{}, outcome, err
	}
	u, ok := a.find(id)
	if !ok {
		return user{}, loginOutcome{}, fail(404, "Account not found.")
	}
	if err := a.policy().check(next, u.Username, u.Name); err != nil {
		return user{}, loginOutcome{}, err
	}
	hash, err := hashPassword(next)
	if err != nil {
		return user{}, loginOutcome{}, err
	}
	u, err = a.bump(id, hash)
	return u, loginOutcome{}, err
}

// An administrator signs someone out everywhere. Your own sessions are under Account.
func (a *accounts) signOut(actor identity, id string) (user, error) {
	if !actor.Token && actor.ID == id {
		return user{}, fail(409, "Sign yourself out from Account → Sessions.")
	}
	return a.bump(id, "")
}

func (a *accounts) bump(id, hash string) (user, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	i := a.index(id)
	if i < 0 {
		return user{}, fail(404, "Account not found.")
	}
	err := a.change(func(list []user) ([]user, error) {
		if hash != "" {
			list[i].Password = hash
		}
		list[i].Epoch++
		return list, nil
	})
	return a.list[i], err
}
