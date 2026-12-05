package main

// Personal API tokens: a script acts as the person who made the token, with
// a role up to theirs, until the token expires or is revoked. Every token
// expires. Only a hash of each secret is kept. The shared API key stays, for
// the command line and older scripts, and an administrator can rotate it.

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	tokenPrefix      = "ordt_" // so people and secret scanners can tell what a leaked string is
	maxAccountTokens = 20
	defaultTokenDays = 90
	tokenWarnBefore  = 7 * 24 * time.Hour  // a token counts as expiring this long before it ends
	tokenInUse       = 30 * 24 * time.Hour // used this recently, an expiring token is worth an alert
	keepExpired      = 30 * 24 * time.Hour // expired tokens stay listed this long, to make a new secret
	tokenSeenEvery   = time.Minute         // a token's last use is noted at most this often
)

// The lifetimes a token can have, in days.
var tokenLifetimes = []int{7, 30, 90, 365}

type apiToken struct {
	ID       string     `json:"id"`
	UserID   string     `json:"userId"`
	Name     string     `json:"name"`
	Role     string     `json:"role"`
	Hash     string     `json:"hash"` // SHA-256 of the secret; the secret itself is never stored
	Hint     string     `json:"hint"` // the secret's first characters, to tell tokens apart
	Created  time.Time  `json:"createdAt"`
	Issued   time.Time  `json:"issuedAt"` // when the current secret was made
	Expires  time.Time  `json:"expiresAt"`
	LastUsed *time.Time `json:"lastUsedAt,omitempty"`
	LastIP   string     `json:"lastIp,omitempty"`
	Warned   *time.Time `json:"warnedAt,omitempty"` // the alert that it expires soon went out
}

// How long before it ends a token counts as expiring: a week, or a quarter
// of its life for a short one.
func (t apiToken) warnWindow() time.Duration {
	return min(tokenWarnBefore, t.Expires.Sub(t.Issued)/4)
}

// What the console shows of a token.
type tokenView struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Role     string     `json:"role"`
	ActsAs   string     `json:"actsAs,omitempty"` // the owner's role, while it is lower than the token's
	Hint     string     `json:"hint"`
	Created  time.Time  `json:"createdAt"`
	Expires  time.Time  `json:"expiresAt"`
	LastUsed *time.Time `json:"lastUsedAt,omitempty"`
	LastIP   string     `json:"lastIp,omitempty"`
	State    string     `json:"state"` // active, expiring or expired
}

func (t apiToken) view(ownerRole string, now time.Time) tokenView {
	v := tokenView{ID: t.ID, Name: t.Name, Role: t.Role, Hint: t.Hint, Created: t.Created, Expires: t.Expires, LastUsed: t.LastUsed, LastIP: t.LastIP, State: "active"}
	switch {
	case !now.Before(t.Expires):
		v.State = "expired"
	case t.Expires.Sub(now) <= t.warnWindow():
		v.State = "expiring"
	}
	if roleLevels[ownerRole] < roleLevels[t.Role] {
		v.ActsAs = ownerRole
	}
	return v
}

// The shared API key's history. The key itself is in admin-token.
type keyUsage struct {
	Rotated  *time.Time `json:"rotatedAt,omitempty"`
	LastUsed *time.Time `json:"lastUsedAt,omitempty"`
	LastIP   string     `json:"lastIp,omitempty"`
	LastFrom string     `json:"lastFrom,omitempty"` // script, command line or browser
}

type tokenFile struct {
	APIKey keyUsage   `json:"apiKey"`
	Tokens []apiToken `json:"tokens"`
}

type tokenStore struct {
	mu     sync.Mutex
	path   string
	byID   map[string]*apiToken
	byHash map[string]*apiToken
	key    keyUsage
	dirty  bool // last uses not yet written
	now    func() time.Time
}

// A damaged tokens file stops the tokens rather than the console.
func openTokens(path string) *tokenStore {
	s := &tokenStore{path: path, byID: map[string]*apiToken{}, byHash: map[string]*apiToken{}, now: time.Now}
	var f tokenFile
	if err := readJSON(path, &f); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("reading API tokens, they stop working until made again: %v", err)
	}
	s.key = f.APIKey
	for _, t := range f.Tokens {
		s.byID[t.ID], s.byHash[t.Hash] = &t, &t
	}
	return s
}

// Callers hold mu.
func (s *tokenStore) saveLocked() error {
	f := tokenFile{APIKey: s.key, Tokens: make([]apiToken, 0, len(s.byID))}
	for _, t := range s.byID {
		f.Tokens = append(f.Tokens, *t)
	}
	slices.SortFunc(f.Tokens, func(a, b apiToken) int { return a.Created.Compare(b.Created) })
	if err := writeJSON(s.path, f); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

// Callers hold mu.
func (s *tokenStore) drop(t *apiToken) {
	delete(s.byID, t.ID)
	delete(s.byHash, t.Hash)
}

// Callers hold mu. Tokens expired for a month go.
func (s *tokenStore) prune(now time.Time) {
	for _, t := range s.byID {
		if now.After(t.Expires.Add(keepExpired)) {
			s.drop(t)
			s.dirty = true
		}
	}
}

func cleanTokenName(name string) (string, error) {
	name = strings.Join(strings.Fields(name), " ")
	switch {
	case name == "":
		return "", fail(400, "Name the token after what uses it, such as “CI deploys”.")
	case utf8.RuneCountInString(name) > 64:
		return "", fail(400, "Keep the name to 64 characters.")
	case strings.ContainsFunc(name, unicode.IsControl):
		return "", fail(400, "The name can’t contain control characters.")
	}
	return name, nil
}

func tokenLife(days int) (time.Duration, error) {
	if days == 0 {
		days = defaultTokenDays
	}
	if !slices.Contains(tokenLifetimes, days) {
		return 0, fail(400, "Choose 7, 30, 90 or 365 days. Every token expires.")
	}
	return time.Duration(days) * 24 * time.Hour, nil
}

func newTokenSecret() (secret, hash, hint string) {
	secret = tokenPrefix + randomHex(24)
	return secret, hashSecret(secret), secret[:len(tokenPrefix)+4]
}

// create makes a token for an account, with a role up to the account's, and
// returns its secret, shown this once.
func (s *tokenStore) create(u user, name, role string, days int) (string, apiToken, error) {
	name, err := cleanTokenName(name)
	if err != nil {
		return "", apiToken{}, err
	}
	if role == "" {
		role = u.Role
	}
	if roleLevels[role] == 0 {
		return "", apiToken{}, fail(400, "Choose viewer, operator or admin.")
	}
	if roleLevels[role] > roleLevels[u.Role] {
		return "", apiToken{}, fail(403, fmt.Sprintf("A token can’t have a higher role than its owner’s, %s.", roleNames[roleLevels[u.Role]]))
	}
	life, err := tokenLife(days)
	if err != nil {
		return "", apiToken{}, err
	}
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(now)
	n := 0
	for _, t := range s.byID {
		if t.UserID != u.ID {
			continue
		}
		if n++; strings.EqualFold(t.Name, name) {
			return "", apiToken{}, fail(409, "You have a token named “"+t.Name+"” already. Choose another name.")
		}
	}
	if n >= maxAccountTokens {
		return "", apiToken{}, fail(409, fmt.Sprintf("You have %d tokens, the most an account can have. Revoke one you no longer use.", n))
	}
	secret, hash, hint := newTokenSecret()
	t := &apiToken{ID: randomHex(6), UserID: u.ID, Name: name, Role: role, Hash: hash, Hint: hint, Created: now, Issued: now, Expires: now.Add(life)}
	s.byID[t.ID], s.byHash[t.Hash] = t, t
	if err := s.saveLocked(); err != nil {
		s.drop(t)
		return "", apiToken{}, err
	}
	return secret, *t, nil
}

// lookup finds the token a bearer value belongs to, and whether it still
// works; then it notes where it was used. The ID is empty for no token.
func (s *tokenStore) lookup(value, ip string) (apiToken, bool) {
	if !strings.HasPrefix(value, tokenPrefix) {
		return apiToken{}, false
	}
	hash := hashSecret(value)
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.byHash[hash]
	if t == nil {
		return apiToken{}, false
	}
	if !now.Before(t.Expires) {
		return *t, false
	}
	if t.LastUsed == nil || now.Sub(*t.LastUsed) >= tokenSeenEvery || t.LastIP != ip {
		t.LastUsed, t.LastIP = &now, ip
		s.dirty = true
	}
	return *t, true
}

// regenerate gives a token a new secret and a new expiry, keeping its name
// and role; the old secret stops working. Expired tokens can be regenerated
// while they are still listed.
func (s *tokenStore) regenerate(userID, id string, days int) (string, apiToken, error) {
	life, err := tokenLife(days)
	if err != nil {
		return "", apiToken{}, err
	}
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.byID[id]
	if t == nil || t.UserID != userID {
		return "", apiToken{}, fail(404, "Token not found.")
	}
	before := *t
	delete(s.byHash, t.Hash)
	secret, hash, hint := newTokenSecret()
	t.Hash, t.Hint, t.Issued, t.Expires, t.Warned = hash, hint, now, now.Add(life), nil
	s.byHash[hash] = t
	if err := s.saveLocked(); err != nil {
		delete(s.byHash, hash)
		*t = before
		s.byHash[t.Hash] = t
		return "", apiToken{}, err
	}
	return secret, *t, nil
}

// revoke deletes one of an account's tokens: it stops working at once.
func (s *tokenStore) revoke(userID, id string) (apiToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.byID[id]
	if t == nil || t.UserID != userID {
		return apiToken{}, fail(404, "Token not found.")
	}
	s.drop(t)
	if err := s.saveLocked(); err != nil {
		s.byID[t.ID], s.byHash[t.Hash] = t, t
		return apiToken{}, err
	}
	return *t, nil
}

// removeAccount deletes the tokens of a deleted account.
func (s *tokenStore) removeAccount(userID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, t := range s.byID {
		if t.UserID == userID {
			s.drop(t)
			n++
		}
	}
	if n > 0 {
		if err := s.saveLocked(); err != nil {
			log.Printf("saving API tokens: %v", err)
		}
	}
}

// An account's tokens, newest first.
func (s *tokenStore) forAccount(u user) []tokenView {
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	list := []tokenView{}
	for _, t := range s.byID {
		if t.UserID == u.ID {
			list = append(list, t.view(u.Role, now))
		}
	}
	slices.SortFunc(list, func(a, b tokenView) int { return b.Created.Compare(a.Created) })
	return list
}

// How many tokens work now, how many of them have the Admin role, and how
// many accounts have them.
func (s *tokenStore) counts() (tokens, admin, owners int) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	people := map[string]bool{}
	for _, t := range s.byID {
		if now.Before(t.Expires) {
			tokens++
			if t.Role == "admin" {
				admin++
			}
			people[t.UserID] = true
		}
	}
	return tokens, admin, len(people)
}

// The tokens in use that just started to count as expiring, marked so the
// alert goes out once.
func (s *tokenStore) dueWarnings() []apiToken {
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []apiToken
	for _, t := range s.byID {
		left := t.Expires.Sub(now)
		if t.Warned != nil || left <= 0 || left > t.warnWindow() || t.LastUsed == nil || now.Sub(*t.LastUsed) > tokenInUse {
			continue
		}
		at := now
		t.Warned = &at
		s.dirty = true
		due = append(due, *t)
	}
	slices.SortFunc(due, func(a, b apiToken) int { return a.Expires.Compare(b.Expires) })
	return due
}

func (s *tokenStore) keyUsed(ip, from string) {
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	k := &s.key
	if k.LastUsed == nil || now.Sub(*k.LastUsed) >= tokenSeenEvery || k.LastIP != ip || k.LastFrom != from {
		k.LastUsed, k.LastIP, k.LastFrom = &now, ip, from
		s.dirty = true
	}
}

func (s *tokenStore) keyRotated() error {
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.key = keyUsage{Rotated: &now}
	return s.saveLocked()
}

func (s *tokenStore) keyInfo() keyUsage {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.key
}

func (s *tokenStore) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(s.now())
	if s.dirty {
		if err := s.saveLocked(); err != nil {
			log.Printf("saving API tokens: %v", err)
		}
	}
}

// Last uses are written once a minute, not on every request. warn hears of
// each token in use that starts to count as expiring.
func (s *tokenStore) flushEvery(ctx context.Context, warn func(apiToken)) {
	tick := time.NewTicker(sessionFlushEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			s.flush()
			return
		case <-tick.C:
			for _, t := range s.dueWarnings() {
				warn(t)
			}
			s.flush()
		}
	}
}

// A week before a token in use expires, Events shows it under the owner's
// name and the channels that receive security alerts are told.
func (m *manager) tokenExpiring(people *accounts, t apiToken) {
	u, ok := people.find(t.UserID)
	if !ok {
		return
	}
	when := t.Expires.Format("2 Jan 2006 15:04 UTC")
	m.noteUser(context.Background(), u.Username, "API token expiring", fmt.Sprintf("“%s” expires on %s.", t.Name, when))
	used := ""
	if t.LastUsed != nil {
		used = fmt.Sprintf(" It was last used on %s from %s.", t.LastUsed.Format("2 Jan 15:04 UTC"), orUnknown(t.LastIP))
	}
	m.securityAlert("", fmt.Sprintf("API token “%s” of %s expires on %s", t.Name, u.Username, t.Expires.Format("2 Jan")),
		"It expires on "+when+"."+used+" "+u.Username+" can make a new secret for it under Account → API tokens, then update what uses it.")
}

// ---------- the shared API key

// The API key in admin-token, which the built-in commands read each time
// they run. Rotating it replaces the file; the old key stops at once.
type apiKey struct {
	mu    sync.RWMutex
	path  string
	value string
}

func (k *apiKey) get() string {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.value
}

func (k *apiKey) matches(value string) bool {
	key := k.get()
	return key != "" && subtle.ConstantTimeCompare([]byte(value), []byte(key)) == 1
}

// The key's last four characters, for people to tell keys apart.
func (k *apiKey) ending() string {
	key := k.get()
	return key[max(0, len(key)-4):]
}

func (k *apiKey) rotate() (string, error) {
	next := randomHex(32)
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.path != "" {
		if err := writeFile(k.path, []byte(next+"\n")); err != nil {
			return "", err
		}
	}
	k.value = next
	return next, nil
}

// ---------- routes

// What a personal token may not do: anything about the account it belongs
// to, which takes the person in the console. It may list the account's
// tokens, and revoke itself.
func tokenRefused(pattern string) bool {
	switch pattern {
	case "GET /api/account/tokens", "DELETE /api/account/tokens/{id}":
		return false
	}
	return strings.Contains(pattern, " /api/account") || pattern == "POST /api/session/confirm"
}

var errTokenAccount = &problem{status: 403, code: "token", text: "API tokens can’t change the account they belong to. Do that in the console."}

func tokenRoutes(add func(string, int, endpoint), m *manager, a auth) {
	owner := func(r *http.Request) (identity, user, error) {
		id, err := accountOf(r)
		if err != nil {
			return id, user{}, err
		}
		u, ok := a.accounts.find(id.ID)
		if !ok {
			return id, user{}, fail(404, "Account not found.")
		}
		return id, u, nil
	}
	add("GET /api/account/tokens", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		_, u, err := owner(r)
		if err != nil {
			return err
		}
		sendJSON(w, 200, map[string]any{"tokens": a.tokens.forAccount(u), "lifetimes": tokenLifetimes, "defaultDays": defaultTokenDays})
		return nil
	})
	add("POST /api/account/tokens", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, u, err := owner(r)
		if err != nil {
			return err
		}
		var body struct {
			Name string `json:"name"`
			Role string `json:"role"`
			Days int    `json:"days"`
		}
		if err := decode(w, r, &body); err != nil {
			return err
		}
		secret, t, err := a.tokens.create(u, body.Name, body.Role, body.Days)
		if err != nil {
			return err
		}
		detail := fmt.Sprintf("“%s”, %s, expires %s", t.Name, roleNames[roleLevels[t.Role]], t.Expires.Format("2 Jan 2006"))
		noteAudit(r.Context(), id.Username, detail)
		m.noteUser(r.Context(), id.Username, "Create API token", detail)
		if t.Role == "admin" {
			m.securityAlert("", "Admin API token created by "+id.Username, detail+". From "+orUnknown(requestInfoFrom(r.Context()).IP)+".")
		}
		sendJSON(w, 201, map[string]any{"secret": secret, "token": t.view(u.Role, a.tokens.now())})
		return nil
	})
	add("POST /api/account/tokens/{id}/regenerate", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, u, err := owner(r)
		if err != nil {
			return err
		}
		var body struct {
			Days int `json:"days"`
		}
		if err := decode(w, r, &body); err != nil {
			return err
		}
		secret, t, err := a.tokens.regenerate(id.ID, r.PathValue("id"), body.Days)
		if err != nil {
			return err
		}
		detail := fmt.Sprintf("“%s”, expires %s", t.Name, t.Expires.Format("2 Jan 2006"))
		noteAudit(r.Context(), id.Username, detail)
		m.noteUser(r.Context(), id.Username, "Regenerate API token", detail)
		sendJSON(w, 200, map[string]any{"secret": secret, "token": t.view(u.Role, a.tokens.now())})
		return nil
	})
	add("DELETE /api/account/tokens/{id}", roleViewer, func(w http.ResponseWriter, r *http.Request) error {
		id, err := accountOf(r)
		if err != nil {
			return err
		}
		if id.TokenID != "" && id.TokenID != r.PathValue("id") {
			return errTokenAccount // a token revokes only itself
		}
		t, err := a.tokens.revoke(id.ID, r.PathValue("id"))
		if err != nil {
			return err
		}
		noteAudit(r.Context(), id.Username, "“"+t.Name+"”")
		m.noteUser(r.Context(), id.Username, "Revoke API token", "“"+t.Name+"”")
		w.WriteHeader(http.StatusNoContent)
		return nil
	})
	add("GET /api/users/{id}/tokens", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		u, ok := a.accounts.find(r.PathValue("id"))
		if !ok {
			return fail(404, "Account not found.")
		}
		sendJSON(w, 200, a.tokens.forAccount(u))
		return nil
	})
	add("DELETE /api/users/{id}/tokens/{token}", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		u, ok := a.accounts.find(r.PathValue("id"))
		if !ok {
			return fail(404, "Account not found.")
		}
		t, err := a.tokens.revoke(u.ID, r.PathValue("token"))
		if err != nil {
			return err
		}
		noteAudit(r.Context(), u.Username, "“"+t.Name+"”")
		m.noteUser(r.Context(), u.Username, "Revoke API token", "“"+t.Name+"”, by "+actorFrom(r.Context()))
		w.WriteHeader(http.StatusNoContent)
		return nil
	})

	add("GET /api/api-key", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		tokens, admin, owners := a.tokens.counts()
		sendJSON(w, 200, map[string]any{"ending": a.key.ending(), "usage": a.tokens.keyInfo(),
			"tokens": map[string]int{"active": tokens, "admin": admin, "owners": owners}})
		return nil
	})
	add("POST /api/api-key/rotate", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		id, _ := identityFrom(r.Context())
		next, err := a.key.rotate()
		if err != nil {
			return err
		}
		if err := a.tokens.keyRotated(); err != nil {
			log.Printf("saving API key history: %v", err)
		}
		keep := "" // a browser signed in with the old key and rotating it stays signed in
		if id.Token {
			keep = id.Session
		}
		n, err := a.sessions.endKeySessions(keyID(next), keep)
		if err != nil {
			log.Printf("ending API key sessions: %v", err)
		}
		detail := "The old key stopped working"
		if n > 0 {
			detail += fmt.Sprintf("; %d browser sessions signed in with it ended", n)
		}
		noteAudit(r.Context(), "", detail)
		m.securityAlert("", "API key rotated", "Rotated by "+actorFrom(r.Context())+" from "+orUnknown(requestInfoFrom(r.Context()).IP)+
			". Scripts that send the old key stop working until they get the new one.")
		sendJSON(w, 200, map[string]any{"key": next, "ending": a.key.ending()})
		return nil
	})
}
