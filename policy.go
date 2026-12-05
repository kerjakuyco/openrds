package main

// Console-wide security rules an administrator sets under Settings →
// Security: passwords, sessions, who may reach the console, which reverse
// proxies to believe, and how long the audit log is kept. They live in
// security.json in the control volume; without it the defaults apply.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

type securitySettings struct {
	PasswordMinLength  int            `json:"passwordMinLength"`
	BlockGuessable     bool           `json:"blockGuessablePasswords"`
	SessionHours       int            `json:"sessionHours"`
	IdleMinutes        int            `json:"idleMinutes"` // 0: sessions don't end for inactivity
	ConsoleAllowlist   []firewallRule `json:"consoleAllowlist"`
	TrustedProxies     []string       `json:"trustedProxies"`
	AuditRetentionDays int            `json:"auditRetentionDays"`
	RequireTwoFactor   string         `json:"requireTwoFactor"` // off, admins or everyone
}

func defaultSecurity() securitySettings {
	return securitySettings{PasswordMinLength: 10, BlockGuessable: true, SessionHours: 12, AuditRetentionDays: 365,
		ConsoleAllowlist: []firewallRule{}, TrustedProxies: []string{}, RequireTwoFactor: "off"}
}

const (
	minPasswordLength = 10
	maxPasswordLength = 128
	maxProxies        = 20
)

type securityState struct {
	mu       sync.Mutex
	loaded   bool
	settings securitySettings
	allow    []netip.Prefix // the console allowlist, parsed
	proxies  []netip.Prefix // trusted reverse proxies, parsed
}

// The settings in force. Fields missing from the file keep their defaults.
func (m *manager) security() securitySettings {
	m.sec.mu.Lock()
	defer m.sec.mu.Unlock()
	m.loadSecurity()
	return m.sec.settings.clone()
}

// Callers hold sec.mu.
func (m *manager) loadSecurity() {
	if m.sec.loaded {
		return
	}
	s := defaultSecurity()
	err := readJSON(filepath.Join(m.dir, "security.json"), &s)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("reading security.json, using the default security settings: %v", err)
		s = defaultSecurity()
	} else if clean, err := checkSecurity(s); err != nil {
		log.Printf("security.json: %v; using the default security settings", err)
		s = defaultSecurity()
	} else {
		s = clean
	}
	m.sec.settings, m.sec.loaded = s, true
	m.sec.allow, m.sec.proxies = prefixes(s.ConsoleAllowlist), parsePrefixes(s.TrustedProxies)
}

func (s securitySettings) clone() securitySettings {
	s.ConsoleAllowlist = slices.Clone(s.ConsoleAllowlist)
	s.TrustedProxies = slices.Clone(s.TrustedProxies)
	return s
}

// Validate settings and put them in canonical form.
func checkSecurity(s securitySettings) (securitySettings, error) {
	switch {
	case s.PasswordMinLength < minPasswordLength || s.PasswordMinLength > 64:
		return s, fail(400, "Require passwords of 10 to 64 characters.")
	case s.SessionHours < 1 || s.SessionHours > 168:
		return s, fail(400, "Keep sessions for 1 to 168 hours (a week).")
	case s.IdleMinutes != 0 && (s.IdleMinutes < 5 || s.IdleMinutes > 1440):
		return s, fail(400, "End idle sessions after 5 to 1,440 minutes, or 0 for never.")
	case s.IdleMinutes > s.SessionHours*60:
		return s, fail(400, "The idle limit can't be longer than the session.")
	case s.AuditRetentionDays < 30 || s.AuditRetentionDays > 3650:
		return s, fail(400, "Keep the audit log for 30 to 3,650 days.")
	}
	switch s.RequireTwoFactor {
	case "":
		s.RequireTwoFactor = "off"
	case "off", "admins", "everyone":
	default:
		return s, fail(400, "Require two-factor sign-in for no one (off), administrators (admins) or everyone.")
	}
	rules, err := normalizeFirewall(s.ConsoleAllowlist)
	if err != nil {
		return s, err
	}
	s.ConsoleAllowlist = rules
	if s.ConsoleAllowlist == nil {
		s.ConsoleAllowlist = []firewallRule{}
	}
	if len(s.TrustedProxies) > maxProxies {
		return s, fail(400, fmt.Sprintf("Trust at most %d proxies.", maxProxies))
	}
	proxies := []string{}
	for _, text := range s.TrustedProxies {
		p, err := parseSource(text)
		if err != nil {
			return s, fail(400, fmt.Sprintf("%q is not an IP address or range.", text))
		}
		if !slices.Contains(proxies, p.String()) {
			proxies = append(proxies, p.String())
		}
	}
	s.TrustedProxies = proxies
	return s, nil
}

func prefixes(rules []firewallRule) []netip.Prefix {
	var out []netip.Prefix
	for _, r := range rules {
		if p, err := parseSource(r.CIDR); err == nil {
			out = append(out, p)
		}
	}
	return out
}

func parsePrefixes(list []string) []netip.Prefix {
	var out []netip.Prefix
	for _, text := range list {
		if p, err := parseSource(text); err == nil {
			out = append(out, p)
		}
	}
	return out
}

func inAny(a netip.Addr, list []netip.Prefix) bool {
	return a.IsValid() && slices.ContainsFunc(list, func(p netip.Prefix) bool { return p.Contains(a) })
}

func (m *manager) saveSecurity(s securitySettings) (securitySettings, error) {
	s, err := checkSecurity(s)
	if err != nil {
		return s, err
	}
	m.sec.mu.Lock()
	defer m.sec.mu.Unlock()
	if err := writeJSON(filepath.Join(m.dir, "security.json"), s); err != nil {
		return s, err
	}
	m.sec.settings, m.sec.loaded = s, true
	m.sec.allow, m.sec.proxies = prefixes(s.ConsoleAllowlist), parsePrefixes(s.TrustedProxies)
	return s.clone(), nil
}

// ---------- who is asking

// What the console knows about where a request came from.
type requestInfo struct {
	IP     string `json:"ip"`               // the client, after trusted proxies
	Remote string `json:"remote,omitempty"` // the address that connected, when it differs
	Agent  string `json:"userAgent,omitempty"`
	Secure bool   `json:"-"` // HTTPS, directly or through a trusted proxy
	addr   netip.Addr
}

type requestInfoKey struct{}

func withRequestInfo(ctx context.Context, info requestInfo) context.Context {
	return context.WithValue(ctx, requestInfoKey{}, info)
}

func requestInfoFrom(ctx context.Context) requestInfo {
	info, _ := ctx.Value(requestInfoKey{}).(requestInfo)
	return info
}

// The connecting address, or with trusted reverse proxies in front, the
// address they forwarded for: the right-most hop that no trusted proxy added.
func clientAddr(r *http.Request, trusted []netip.Prefix) (client, remote netip.Addr) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	remote, _ = netip.ParseAddr(host)
	remote = remote.Unmap()
	client = remote
	if !inAny(remote, trusted) {
		return client, remote
	}
	var hops []string
	for _, v := range r.Header.Values("X-Forwarded-For") {
		for _, part := range strings.Split(v, ",") {
			hops = append(hops, strings.TrimSpace(part))
		}
	}
	for i := len(hops) - 1; i >= 0; i-- {
		hop, err := netip.ParseAddr(hops[i])
		if err != nil {
			break
		}
		client = hop.Unmap()
		if !inAny(client, trusted) {
			break
		}
	}
	return client, remote
}

// A user agent fit for a log: printable and at most 200 characters.
func cleanAgent(ua string) string {
	ua = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, ua)
	if utf8.RuneCountInString(ua) > 200 {
		ua = string([]rune(ua)[:200])
	}
	return ua
}

func (m *manager) inspect(r *http.Request) requestInfo {
	m.sec.mu.Lock()
	m.loadSecurity()
	proxies := m.sec.proxies
	m.sec.mu.Unlock()
	client, remote := clientAddr(r, proxies)
	info := requestInfo{Agent: cleanAgent(r.UserAgent()), addr: client}
	if client.IsValid() {
		info.IP = client.String()
	}
	if remote != client && remote.IsValid() {
		info.Remote = remote.String()
	}
	info.Secure = r.TLS != nil || (inAny(remote, proxies) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"))
	return info
}

// The console allowlist: empty lets everyone in. The server itself, as the
// command line and health checks, is always let in.
func (m *manager) consoleAllows(a netip.Addr) bool {
	if a.IsLoopback() {
		return true
	}
	m.sec.mu.Lock()
	defer m.sec.mu.Unlock()
	m.loadSecurity()
	return len(m.sec.allow) == 0 || inAny(a, m.sec.allow)
}

// ---------- passwords

type passwordPolicy struct {
	min            int
	blockGuessable bool
}

func (s securitySettings) passwords() passwordPolicy {
	return passwordPolicy{max(s.PasswordMinLength, minPasswordLength), s.BlockGuessable}
}

var basicPasswords = passwordPolicy{min: minPasswordLength}

func (p passwordPolicy) check(password, username, name string) error {
	switch n := utf8.RuneCountInString(password); {
	case n < p.min:
		return fail(400, fmt.Sprintf("Use a password of at least %d characters.", p.min))
	case n > maxPasswordLength:
		return fail(400, fmt.Sprintf("Use a password of at most %d characters.", maxPasswordLength))
	case strings.EqualFold(password, username):
		return fail(400, "Choose a password that is not your username.")
	}
	if p.blockGuessable && guessable(password, username, name) {
		return fail(400, "That password is easy to guess. Avoid common words, your name, and repeated or sequential characters.")
	}
	return nil
}

// Words people build passwords from, after removing digits and symbols at
// either end and reading 0 as o, @ as a and so on.
var commonWords = func() map[string]bool {
	set := map[string]bool{}
	for _, w := range strings.Fields(`password passwd pass qwerty qwertz azerty qwertyuiop asdf asdfgh asdfghjkl
		zxcvbnm qazwsx abc abcd abcdef abcdefgh abcdefghij letmein welcome admin administrator root toor login
		master secret changeme default guest test testing user superuser openrds database postgres postgresql
		mysql valkey redis iloveyou monkey dragon football baseball soccer hockey superman batman trustno sunshine
		shadow princess starwars whatever hello freedom michael jessica charlie mustang access flower computer
		internet server summer winter spring autumn january february march april june july august september
		october november december monday friday sunday company office secure security private cloud system
		manager operator viewer temp temporary`) {
		set[w] = true
	}
	return set
}()

var leetLetters = strings.NewReplacer("0", "o", "1", "i", "3", "e", "4", "a", "5", "s", "7", "t", "8", "b", "9", "g", "@", "a", "$", "s", "!", "i")

// Whether a password is built from a common word, a name, a pattern or too
// few different characters.
func guessable(password string, names ...string) bool {
	lower := strings.ToLower(password)
	distinct := map[rune]bool{}
	for _, r := range lower {
		distinct[r] = true
	}
	if len(distinct) < 4 || sequential(lower) {
		return true
	}
	// "P@ssw0rd2024!" becomes "password".
	core := strings.TrimFunc(strings.NewReplacer("@", "a", "$", "s").Replace(lower), func(r rune) bool { return !unicode.IsLetter(r) })
	letters := lettersOf(leetLetters.Replace(core))
	if letters == "" {
		return true // digits and symbols only
	}
	unit := repeatedUnit(letters)
	if len([]rune(unit)) <= 2 || commonWords[unit] || commonWords[letters] {
		return true
	}
	for _, name := range names {
		for _, part := range append(strings.Fields(strings.ToLower(name)), strings.ToLower(name)) {
			if n := lettersOf(part); len([]rune(n)) >= 3 && (letters == n || unit == n) {
				return true
			}
		}
	}
	return false
}

func lettersOf(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) {
			return r
		}
		return -1
	}, s)
}

// "adminadmin" is "admin" twice.
func repeatedUnit(s string) string {
	r := []rune(s)
	for size := 1; size <= len(r)/2; size++ {
		if len(r)%size != 0 {
			continue
		}
		unit, ok := string(r[:size]), true
		for i := size; i < len(r) && ok; i += size {
			ok = string(r[i:i+size]) == unit
		}
		if ok {
			return unit
		}
	}
	return s
}

// A run along the alphabet, the digits or a keyboard row, either way.
func sequential(s string) bool {
	plain := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return -1
	}, s)
	if len(plain) < 6 || len(plain) < len(s)-2 {
		return false
	}
	for _, run := range []string{"abcdefghijklmnopqrstuvwxyz", "01234567890", "qwertyuiop", "asdfghjkl", "zxcvbnm", "1qaz2wsx3edc4rfv"} {
		if strings.Contains(run, plain) || strings.Contains(reverse(run), plain) {
			return true
		}
	}
	return false
}

func reverse(s string) string {
	r := []rune(s)
	slices.Reverse(r)
	return string(r)
}

// ---------- routes

// What changed, in words, for the audit log and the security alert.
func describeSecurity(before, after securitySettings) string {
	var parts []string
	minutes := func(n int) string {
		if n == 0 {
			return "never"
		}
		return fmt.Sprintf("%d minutes", n)
	}
	list := func(n int, one, many string) string {
		if n == 0 {
			return "none"
		}
		if n == 1 {
			return "1 " + one
		}
		return fmt.Sprintf("%d %s", n, many)
	}
	if before.PasswordMinLength != after.PasswordMinLength {
		parts = append(parts, fmt.Sprintf("Password length: %d → %d", before.PasswordMinLength, after.PasswordMinLength))
	}
	if before.BlockGuessable != after.BlockGuessable {
		parts = append(parts, map[bool]string{true: "Easy-to-guess passwords blocked", false: "Easy-to-guess passwords allowed"}[after.BlockGuessable])
	}
	if before.SessionHours != after.SessionHours {
		parts = append(parts, fmt.Sprintf("Session length: %d → %d hours", before.SessionHours, after.SessionHours))
	}
	if before.IdleMinutes != after.IdleMinutes {
		parts = append(parts, "Idle sign-out: "+minutes(before.IdleMinutes)+" → "+minutes(after.IdleMinutes))
	}
	if !slices.Equal(before.ConsoleAllowlist, after.ConsoleAllowlist) {
		parts = append(parts, "Console allowlist: "+list(len(after.ConsoleAllowlist), "range", "ranges"))
	}
	if !slices.Equal(before.TrustedProxies, after.TrustedProxies) {
		parts = append(parts, "Trusted proxies: "+list(len(after.TrustedProxies), "range", "ranges"))
	}
	if before.AuditRetentionDays != after.AuditRetentionDays {
		parts = append(parts, fmt.Sprintf("Audit log kept: %d → %d days", before.AuditRetentionDays, after.AuditRetentionDays))
	}
	if before.RequireTwoFactor != after.RequireTwoFactor {
		parts = append(parts, "Two-factor sign-in: "+twoFactorRule(before.RequireTwoFactor)+" → "+twoFactorRule(after.RequireTwoFactor))
	}
	return strings.Join(parts, " · ")
}

func twoFactorRule(v string) string {
	switch v {
	case "admins":
		return "required for administrators"
	case "everyone":
		return "required for everyone"
	}
	return "optional"
}

func securityRoutes(add func(string, int, endpoint), m *manager, a auth) {
	add("GET /api/security", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		s := m.security()
		sessions, people := a.sessions.count(s)
		sendJSON(w, 200, map[string]any{"settings": s, "defaults": defaultSecurity(), "you": requestInfoFrom(r.Context()),
			"sessions": sessions, "signedIn": people, "twoFactor": a.accounts.twoFactorCounts()})
		return nil
	})
	add("PUT /api/security", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		var s securitySettings
		if err := decode(w, r, &s); err != nil {
			return err
		}
		clean, err := checkSecurity(s)
		if err != nil {
			return err
		}
		// The address this request comes from, as the new settings will see it,
		// must stay allowed: otherwise it is the last request it makes.
		you, _ := clientAddr(r, parsePrefixes(clean.TrustedProxies))
		if allow := prefixes(clean.ConsoleAllowlist); len(allow) > 0 && !you.IsLoopback() && !inAny(you, allow) {
			return fail(409, fmt.Sprintf("Your own address, %s, isn’t on the allowlist. Add it first, or you’d lock yourself out.", you))
		}
		// Likewise, whoever requires a second step has one.
		if actor, _ := identityFrom(r.Context()); !actor.Token && !actor.TwoFactor && clean.requiresTwoFactor(actor.Role) {
			return fail(409, "Turn on two-factor sign-in for your own account first, under Account.")
		}
		before := m.security()
		saved, err := m.saveSecurity(clean)
		if err != nil {
			return err
		}
		if detail := describeSecurity(before, saved); detail != "" {
			noteAudit(r.Context(), "", detail)
			m.securityAlert("", "Security settings changed", detail+". Changed by "+actorFrom(r.Context())+".")
		}
		sendJSON(w, 200, saved)
		return nil
	})
}
