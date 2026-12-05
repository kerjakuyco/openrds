package main

// Sign-in sessions, kept on the server. A browser holds a random secret in an
// HTTP-only cookie; the console keeps only its hash, with when and from where
// the session started and was last used. So people can see and end their
// sessions, idle ones end on time, and a new API key signs out only the
// browsers that signed in with the old one.

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	sessionCookie      = "openrds_session"
	confirmWindow      = 15 * time.Minute // how long entering the password again covers sensitive actions
	maxAccountSessions = 30
	sessionFlushEvery  = time.Minute
)

type consoleSession struct {
	ID        string    `json:"id"`
	Hash      string    `json:"hash"` // SHA-256 of the cookie secret; the secret itself is never stored
	UserID    string    `json:"userId,omitempty"`
	Key       bool      `json:"key,omitempty"`   // signed in with the API key
	KeyID     string    `json:"keyId,omitempty"` // which key: a new one ends the session
	Epoch     int       `json:"epoch"`           // the account's epoch at sign-in: raising it ends the session
	Created   time.Time `json:"createdAt"`
	Seen      time.Time `json:"lastSeenAt"`   // any request
	Active    time.Time `json:"lastActiveAt"` // a request a person made, not a background refresh
	Confirmed time.Time `json:"confirmedAt"`  // the password was entered, or a sensitive action ran
	IP        string    `json:"ip,omitempty"`
	Agent     string    `json:"userAgent,omitempty"`
}

type sessionStore struct {
	mu    sync.Mutex
	path  string
	byID  map[string]*consoleSession
	dirty bool // last-seen times not yet written
	now   func() time.Time
}

// A damaged sessions file signs everyone out rather than stopping the console.
func openSessions(path string) *sessionStore {
	s := &sessionStore{path: path, byID: map[string]*consoleSession{}, now: time.Now}
	var list []consoleSession
	if err := readJSON(path, &list); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("reading sessions, everyone signs in again: %v", err)
	}
	for _, ss := range list {
		s.byID[ss.ID] = &ss
	}
	return s
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// When a session ends: its lifetime, or sooner when idle.
func (s *sessionStore) ends(ss *consoleSession, rules securitySettings) time.Time {
	end := ss.Created.Add(time.Duration(rules.SessionHours) * time.Hour)
	if rules.IdleMinutes > 0 {
		if idle := ss.Active.Add(time.Duration(rules.IdleMinutes) * time.Minute); idle.Before(end) {
			end = idle
		}
	}
	return end
}

// Callers hold mu.
func (s *sessionStore) prune(rules securitySettings, now time.Time) {
	for id, ss := range s.byID {
		if !now.Before(s.ends(ss, rules)) {
			delete(s.byID, id)
			s.dirty = true
		}
	}
}

// Callers hold mu.
func (s *sessionStore) saveLocked() error {
	list := make([]consoleSession, 0, len(s.byID))
	for _, ss := range s.byID {
		list = append(list, *ss)
	}
	slices.SortFunc(list, func(a, b consoleSession) int { return a.Created.Compare(b.Created) })
	if err := writeJSON(s.path, list); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

// A fingerprint of the API key, which a session started with it keeps.
func keyID(token string) string {
	return hashSecret("openrds api key\x00" + token)[:16]
}

// Start a session for an account, or for the API key (keyID set, userID
// empty), and return the cookie value. Signing in counts as entering the
// password.
func (s *sessionStore) start(userID, key string, epoch int, info requestInfo, rules securitySettings) (string, consoleSession, error) {
	secret := randomHex(32)
	now := s.now().UTC()
	ss := &consoleSession{ID: randomHex(8), Hash: hashSecret(secret), UserID: userID, Key: userID == "", KeyID: key, Epoch: epoch,
		Created: now, Seen: now, Active: now, Confirmed: now, IP: info.IP, Agent: info.Agent}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(rules, now)
	var mine []*consoleSession
	for _, other := range s.byID {
		if other.UserID == userID {
			mine = append(mine, other)
		}
	}
	if len(mine) >= maxAccountSessions {
		slices.SortFunc(mine, func(a, b *consoleSession) int { return a.Seen.Compare(b.Seen) })
		for _, old := range mine[:len(mine)-maxAccountSessions+1] {
			delete(s.byID, old.ID)
		}
	}
	s.byID[ss.ID] = ss
	return ss.ID + "." + secret, *ss, s.saveLocked()
}

// The session a cookie names, while it lasts.
func (s *sessionStore) lookup(value string, rules securitySettings) (consoleSession, bool) {
	id, secret, ok := strings.Cut(value, ".")
	if !ok || len(id) != 16 || len(secret) != 64 {
		return consoleSession{}, false
	}
	hash := hashSecret(secret)
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.byID[id]
	if ss == nil || subtle.ConstantTimeCompare([]byte(hash), []byte(ss.Hash)) != 1 {
		return consoleSession{}, false
	}
	if now := s.now(); !now.Before(s.ends(ss, rules)) {
		delete(s.byID, id)
		s.dirty = true
		return consoleSession{}, false
	}
	return *ss, true
}

func (s *sessionStore) get(id string) (consoleSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss := s.byID[id]; ss != nil {
		return *ss, true
	}
	return consoleSession{}, false
}

// Note a request. Background refreshes keep a session seen, not active, so
// an open but unattended console still ends when idle.
func (s *sessionStore) touch(id string, active bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss := s.byID[id]; ss != nil {
		now := s.now().UTC()
		ss.Seen = now
		if active {
			ss.Active = now
		}
		s.dirty = true
	}
}

// Whether the password was entered, or a sensitive action ran, recently enough.
func (s *sessionStore) confirmed(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.byID[id]
	return ss != nil && s.now().Sub(ss.Confirmed) < confirmWindow
}

// Record that the password was entered again; a sensitive action that runs
// in time also keeps the window open.
func (s *sessionStore) confirm(id string, save bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.byID[id]
	if ss == nil {
		return fail(401, "Sign in to continue.")
	}
	ss.Confirmed = s.now().UTC()
	s.dirty = true
	if save {
		return s.saveLocked()
	}
	return nil
}

func (s *sessionStore) end(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.byID[id]; !ok {
		return nil
	}
	delete(s.byID, id)
	return s.saveLocked()
}

// End every session of an account except one, and move that one to the
// account's new epoch. It returns how many ended.
func (s *sessionStore) endAccount(userID, keep string, epoch int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ended := 0
	for id, ss := range s.byID {
		if ss.UserID != userID || ss.Key {
			continue
		}
		if id == keep {
			ss.Epoch = epoch
			continue
		}
		delete(s.byID, id)
		ended++
	}
	return ended, s.saveLocked()
}

// End the browser sessions signed in with an API key other than current,
// except keep, which moves to the current key. It returns how many ended.
func (s *sessionStore) endKeySessions(current, keep string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ended := 0
	for id, ss := range s.byID {
		if !ss.Key || ss.KeyID == current {
			continue
		}
		if id == keep {
			ss.KeyID = current
			continue
		}
		delete(s.byID, id)
		ended++
	}
	return ended, s.saveLocked()
}

// An account's sessions that still last, most recently used first.
func (s *sessionStore) forAccount(userID string, rules securitySettings) []consoleSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(rules, s.now())
	var out []consoleSession
	for _, ss := range s.byID {
		if ss.UserID == userID && !ss.Key {
			out = append(out, *ss)
		}
	}
	slices.SortFunc(out, func(a, b consoleSession) int { return b.Seen.Compare(a.Seen) })
	return out
}

func (s *sessionStore) count(rules securitySettings) (sessions, accounts int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune(rules, s.now())
	seen := map[string]bool{}
	for _, ss := range s.byID {
		sessions++
		if !ss.Key {
			seen[ss.UserID] = true
		}
	}
	return sessions, len(seen)
}

func (s *sessionStore) flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dirty {
		if err := s.saveLocked(); err != nil {
			log.Printf("saving sessions: %v", err)
		}
	}
}

// Last-seen times are written once a minute, not on every request.
func (s *sessionStore) flushEvery(ctx context.Context, rules func() securitySettings) {
	tick := time.NewTicker(sessionFlushEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			s.flush()
			return
		case <-tick.C:
			s.mu.Lock()
			s.prune(rules(), s.now())
			s.mu.Unlock()
			s.flush()
		}
	}
}

// ---------- the API view

type sessionView struct {
	ID       string    `json:"id"`
	Current  bool      `json:"current"`
	Created  time.Time `json:"createdAt"`
	Seen     time.Time `json:"lastSeenAt"`
	Active   time.Time `json:"lastActiveAt"`
	Expires  time.Time `json:"expiresAt"`
	IP       string    `json:"ip,omitempty"`
	Device   string    `json:"device"` // "Chrome on macOS"
	Agent    string    `json:"userAgent,omitempty"`
	Verified bool      `json:"confirmed"` // within the confirmation window
}

func (s *sessionStore) views(list []consoleSession, current string, rules securitySettings) []sessionView {
	now := s.now()
	out := make([]sessionView, 0, len(list))
	for _, ss := range list {
		out = append(out, sessionView{ID: ss.ID, Current: ss.ID == current, Created: ss.Created, Seen: ss.Seen, Active: ss.Active,
			Expires: s.ends(&ss, rules), IP: ss.IP, Device: deviceOf(ss.Agent), Agent: ss.Agent, Verified: now.Sub(ss.Confirmed) < confirmWindow})
	}
	return out
}

// A short name for the browser and system in a user agent.
func deviceOf(ua string) string {
	if ua == "" {
		return "Unknown device"
	}
	browser := "A browser"
	for _, b := range []struct{ token, name string }{
		{"Edg/", "Edge"}, {"OPR/", "Opera"}, {"Firefox/", "Firefox"}, {"Chrome/", "Chrome"}, {"Safari/", "Safari"},
		{"curl/", "curl"}, {"python-requests", "Python"}, {"Python-urllib", "Python"}, {"Go-http-client", "Go"}, {"HeadlessChrome", "Chrome"},
	} {
		if strings.Contains(ua, b.token) {
			browser = b.name
			break
		}
	}
	system := ""
	for _, o := range []struct{ token, name string }{
		{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"}, {"Mac OS X", "macOS"}, {"Macintosh", "macOS"},
		{"Windows", "Windows"}, {"CrOS", "ChromeOS"}, {"Linux", "Linux"},
	} {
		if strings.Contains(ua, o.token) {
			system = o.name
			break
		}
	}
	if system == "" {
		return browser
	}
	return browser + " on " + system
}
