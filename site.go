package main

// The console's address on the internet and its HTTPS, under Settings →
// Domain and HTTPS. The console answers at the server's own address with
// the built-in certificate, which browsers warn about once. Give it a domain
// and it gets a certificate from Let's Encrypt, which browsers trust, and
// renews it a month before it expires. public.go makes the console public;
// acme.go speaks to Let's Encrypt.

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// What site.json keeps: the domain, and the last failed attempt at its
// certificate, so the page can explain it after a restart.
type siteSettings struct {
	Domain    string     `json:"domain,omitempty"`
	ChangedBy string     `json:"changedBy,omitempty"`
	Changed   *time.Time `json:"changed,omitempty"`
	Error     string     `json:"error,omitempty"`
	Tried     *time.Time `json:"tried,omitempty"`
	Failures  int        `json:"failures,omitempty"`
}

type siteState struct {
	mu         sync.Mutex
	loaded     bool
	settings   siteSettings
	cert       *tls.Certificate // the domain's, from Let's Encrypt
	leaf       *x509.Certificate
	working    bool               // asking Let's Encrypt now
	cancel     context.CancelFunc // stops that when the domain changes
	retry      time.Time          // after a failure, the next attempt
	challenges map[string]string  // token → file content, while Let's Encrypt checks
	wake       chan struct{}
	resolve    func(ctx context.Context, host string) ([]netip.Addr, error)
	now        func() time.Time

	builtinMu    sync.Mutex // the built-in certificate, for the server's address and the domain
	builtin      *tls.Certificate
	builtinLeaf  *x509.Certificate
	builtinRetry time.Time
}

func (m *manager) sitePath() string { return filepath.Join(m.dir, "site.json") }

func (m *manager) siteNow() time.Time {
	if m.site.now != nil {
		return m.site.now()
	}
	return time.Now()
}

// The console serves HTTPS itself, and port 80 reaches it, which Let's
// Encrypt needs to check a domain.
func servesHTTPS() bool { return os.Getenv("OPENRDS_HTTPS_LISTEN") != "" }
func servesHTTP() bool  { return os.Getenv("OPENRDS_HTTP_LISTEN") != "" }

// After failures, the next attempt waits an hour, doubling up to a day:
// Let's Encrypt allows only a few failed checks an hour.
func siteBackoff(failures int) time.Duration {
	return min(time.Hour<<min(max(failures-1, 0), 5), 24*time.Hour)
}

// Callers hold site.mu.
func (m *manager) loadSite() {
	s := &m.site
	if s.loaded {
		return
	}
	s.loaded = true
	if err := readJSON(m.sitePath(), &s.settings); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("reading the console's domain: %v", err)
	}
	if s.settings.Domain != "" {
		certPEM, err1 := os.ReadFile(m.tlsPath("site.crt"))
		keyPEM, err2 := os.ReadFile(m.tlsPath("site.key"))
		if err1 == nil && err2 == nil {
			if pair, err := tls.X509KeyPair(certPEM, keyPEM); err == nil && pair.Leaf != nil && pair.Leaf.VerifyHostname(s.settings.Domain) == nil {
				s.cert, s.leaf = &pair, pair.Leaf
			}
		}
	}
	if s.settings.Failures > 0 && s.settings.Tried != nil {
		s.retry = s.settings.Tried.Add(siteBackoff(s.settings.Failures))
	}
}

// The console's own server's public address when none is set by hand: the
// domain, else the address the installer found. Empty on a private console.
func (m *manager) consoleAddress() string {
	site, ok := publicSite()
	if !ok {
		return ""
	}
	m.site.mu.Lock()
	defer m.site.mu.Unlock()
	m.loadSite()
	return cmp.Or(m.site.settings.Domain, site.Hostname())
}

// Where people open the console now: the domain once its certificate is
// here, else the server's own address.
func (m *manager) siteURL() string {
	site, ok := publicSite()
	if !ok {
		return publicURL()
	}
	m.site.mu.Lock()
	defer m.site.mu.Unlock()
	m.loadSite()
	if d := m.site.settings.Domain; d != "" && m.site.cert != nil {
		if port := site.Port(); port != "" {
			d = net.JoinHostPort(d, port)
		}
		return site.Scheme + "://" + d
	}
	return site.Scheme + "://" + site.Host
}

// ---------- certificates

// The console's names on the internet: the server's address, and the domain.
// The built-in certificate covers both, so the domain opens with a warning
// until Let's Encrypt's certificate arrives, and so do the certificates of
// the databases on this server, so apps can verify them at either name.
func (m *manager) consoleHosts() []string {
	var hosts []string
	if site, ok := publicSite(); ok {
		hosts = append(hosts, site.Hostname())
	}
	m.site.mu.Lock()
	m.loadSite()
	if d := m.site.settings.Domain; d != "" && !slices.Contains(hosts, d) {
		hosts = append(hosts, d)
	}
	m.site.mu.Unlock()
	return hosts
}

func sameHosts(a, b []string) bool {
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func (m *manager) builtinCertificate(now time.Time) (*tls.Certificate, *x509.Certificate, error) {
	hosts := m.consoleHosts()
	s := &m.site
	s.builtinMu.Lock()
	defer s.builtinMu.Unlock()
	if s.builtin != nil && (now.Before(s.builtinRetry) || sameHosts(certHosts(s.builtinLeaf), hosts) && s.builtinLeaf.NotAfter.Sub(now) > consoleRenewBefore) {
		return s.builtin, s.builtinLeaf, nil
	}
	pair, leaf, err := m.consoleCertificate(hosts, now)
	if err != nil {
		if s.builtin == nil {
			return nil, nil, err
		}
		log.Printf("renewing the console's built-in certificate: %v", err)
		s.builtinRetry = now.Add(time.Hour)
		return s.builtin, s.builtinLeaf, nil
	}
	s.builtin, s.builtinLeaf = &pair, leaf
	return s.builtin, s.builtinLeaf, nil
}

// The HTTPS server's certificate: Let's Encrypt's for the domain, the
// built-in one for anything else, such as the IP address.
func (m *manager) siteCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	now := m.siteNow()
	if hello != nil && hello.ServerName != "" {
		m.site.mu.Lock()
		m.loadSite()
		cert, leaf, domain := m.site.cert, m.site.leaf, m.site.settings.Domain
		m.site.mu.Unlock()
		if cert != nil && strings.EqualFold(hello.ServerName, domain) && now.Before(leaf.NotAfter) {
			return cert, nil
		}
	}
	cert, _, err := m.builtinCertificate(now)
	return cert, err
}

// ---------- port 80

// The files Let's Encrypt checks, and for everything else a redirect to
// HTTPS. Only the path comes from the request, so nobody can point the
// redirect elsewhere.
func (m *manager) siteHTTP() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token, ok := strings.CutPrefix(r.URL.Path, "/.well-known/acme-challenge/"); ok {
			m.site.mu.Lock()
			content, found := m.site.challenges[token]
			m.site.mu.Unlock()
			if !found || token == "" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			io.WriteString(w, content)
			return
		}
		target := m.siteURL() + "/" + strings.TrimLeft(r.URL.EscapedPath(), "/")
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	})
}

// Serve a challenge file until the returned function takes it away.
func (m *manager) publishChallenge(token, content string) func() {
	m.site.mu.Lock()
	if m.site.challenges == nil {
		m.site.challenges = make(map[string]string)
	}
	m.site.challenges[token] = content
	m.site.mu.Unlock()
	return func() {
		m.site.mu.Lock()
		delete(m.site.challenges, token)
		m.site.mu.Unlock()
	}
}

// ---------- getting and renewing the domain's certificate

func (m *manager) wakeSite() {
	select {
	case m.site.wake <- struct{}{}:
	default: // a turn is coming anyway
	}
}

// watchSite gets the domain's certificate and renews it a month before it
// expires.
func (m *manager) watchSite(ctx context.Context) {
	if !servesHTTPS() || !servesHTTP() {
		return
	}
	for {
		wait := m.siteTurn(ctx)
		select {
		case <-ctx.Done():
			return
		case <-m.site.wake:
		case <-time.After(wait):
		}
	}
}

// One turn: ask Let's Encrypt when the domain needs a certificate, and say
// how long to wait for the next turn.
func (m *manager) siteTurn(ctx context.Context) time.Duration {
	now := m.siteNow()
	s := &m.site
	s.mu.Lock()
	m.loadSite()
	domain := s.settings.Domain
	if domain == "" {
		s.mu.Unlock()
		return 12 * time.Hour
	}
	if s.cert != nil {
		if due := s.leaf.NotAfter.Add(-consoleRenewBefore); now.Before(due) {
			s.mu.Unlock()
			return min(due.Sub(now), 12*time.Hour)
		}
	}
	if now.Before(s.retry) {
		s.mu.Unlock()
		return s.retry.Sub(now)
	}
	attempt, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	s.working, s.cancel = true, cancel
	renewing := s.cert != nil
	s.mu.Unlock()

	pair, err := m.obtainSite(attempt, domain)

	s.mu.Lock()
	s.working, s.cancel = false, nil
	if s.settings.Domain != domain { // changed meanwhile: this answer is for the old one
		s.mu.Unlock()
		return 0
	}
	stamp := m.siteNow().UTC()
	next := s.settings
	if err == nil {
		s.cert, s.leaf = pair, pair.Leaf
		next.Error, next.Tried, next.Failures = "", nil, 0
		s.retry = time.Time{}
	} else {
		if errors.Is(attempt.Err(), context.Canceled) && ctx.Err() != nil {
			s.mu.Unlock()
			return 0 // shutting down
		}
		next.Error, next.Tried, next.Failures = err.Error(), &stamp, next.Failures+1
		s.retry = stamp.Add(siteBackoff(next.Failures))
		log.Printf("getting a certificate for %s: %v", domain, err)
	}
	if werr := writeJSON(m.sitePath(), next); werr != nil {
		log.Printf("saving the console's domain: %v", werr)
	}
	s.settings = next
	retry, leaf := s.retry, s.leaf
	s.mu.Unlock()
	if err != nil && renewing {
		m.securityAlert("site", "Certificate renewal failed for "+domain,
			fmt.Sprintf("%v. OpenRDS tries again at %s; the current certificate is valid until %s.", err,
				retry.Format("2006-01-02 15:04 UTC"), leaf.NotAfter.UTC().Format("2006-01-02")))
	}
	return 0
}

// obtainSite asks Let's Encrypt for the domain's certificate and keeps it in
// the control volume.
func (m *manager) obtainSite(ctx context.Context, domain string) (*tls.Certificate, error) {
	c, err := m.acmeClient()
	if err != nil {
		return nil, err
	}
	chain, keyPEM, err := c.obtain(ctx, domain, m.publishChallenge)
	if c.kid != "" {
		if err := m.keepACMEAccount(c); err != nil {
			log.Printf("saving the Let's Encrypt account: %v", err)
		}
	}
	if err != nil {
		return nil, err
	}
	if err := writeFile(m.tlsPath("site.key"), keyPEM); err != nil {
		return nil, err
	}
	if err := writeFile(m.tlsPath("site.crt"), chain); err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair(chain, keyPEM)
	if err != nil {
		return nil, err
	}
	return &pair, nil
}

// ---------- changing the domain

// A domain as people type or paste it: https://DB.Example.com/ becomes
// db.example.com. Empty means none.
func cleanDomain(typed string) (string, error) {
	d := strings.ToLower(strings.TrimSpace(typed))
	d = strings.TrimPrefix(strings.TrimPrefix(d, "https://"), "http://")
	if i := strings.IndexAny(d, "/?#"); i >= 0 {
		d = d[:i]
	}
	d = strings.TrimSuffix(d, ".")
	if d == "" {
		return "", nil
	}
	if _, err := netip.ParseAddr(strings.Trim(d, "[]")); err == nil {
		return "", fail(400, "Enter a domain name, such as db.example.com. The console opens at its IP address already.")
	}
	if strings.Contains(d, ":") {
		return "", fail(400, "Leave out the port, such as db.example.com.")
	}
	labels := strings.Split(d, ".")
	if len(labels) < 2 {
		return "", fail(400, "Enter the whole domain, such as db.example.com.")
	}
	bad := fail(400, "That isn’t a domain name. Use letters, digits, dashes and dots, such as db.example.com.")
	if len(d) > 253 {
		return "", bad
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' ||
			strings.ContainsFunc(label, func(r rune) bool { return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' }) {
			return "", bad
		}
	}
	if strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return "", bad
	}
	return d, nil
}

// The domain must point at this server, or Let's Encrypt's check fails and
// counts against its limits.
func (m *manager) checkDomainDNS(ctx context.Context, domain string, server netip.Addr) error {
	resolve := m.site.resolve
	if resolve == nil {
		resolve = func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	found, err := resolve(ctx, domain)
	if dnsErr := (*net.DNSError)(nil); errors.As(err, &dnsErr) && dnsErr.IsNotFound || err == nil && len(found) == 0 {
		return fail(409, fmt.Sprintf("%s has no address yet. Add an A record that points at %s, wait a few minutes, then try again.", domain, orUnknown(addrText(server))))
	}
	if err != nil {
		return fail(409, fmt.Sprintf("Couldn’t look up %s: %v", domain, err))
	}
	if !server.IsValid() {
		return nil // the console's address is a name, so there is nothing to compare
	}
	var shown []string
	for _, a := range found {
		if a.Unmap() == server {
			return nil
		}
		shown = append(shown, a.Unmap().String())
	}
	return fail(409, fmt.Sprintf("%s points at %s, not at this server (%s). Change its A record, wait a few minutes, then try again.",
		domain, strings.Join(shown, ", "), server))
}

func addrText(a netip.Addr) string {
	if a.IsValid() {
		return a.String()
	}
	return ""
}

func (m *manager) setSiteDomain(ctx context.Context, typed string) error {
	site, public := publicSite()
	if !public || !servesHTTPS() {
		return fail(409, "The console isn’t open to the internet. Run the installer again with OPENRDS_PUBLIC=1 first.")
	}
	domain, err := cleanDomain(typed)
	if err != nil {
		return err
	}
	server, _ := netip.ParseAddr(site.Hostname())
	// Databases on this server use the domain as its public address unless
	// one is set by hand, and a replica may depend on it.
	if local, _ := m.server(localServer); local.PublicAuto {
		all, err := m.records()
		if err != nil {
			return err
		}
		if rep, ok := replicaOverAddress(all, localServer, false, true); ok && cmp.Or(domain, site.Hostname()) != local.PublicAddress {
			return fail(409, fmt.Sprintf("Read replica %s replicates from %s over this server’s public address, %s. Promote or delete it before changing the domain.", rep.Name, rep.ReplicaOf, local.PublicAddress))
		}
	}
	if domain != "" {
		if !servesHTTP() {
			return fail(409, "Let’s Encrypt checks the domain on port 80, which another program on this server uses. Free port 80, then run the installer again.")
		}
		if err := m.checkDomainDNS(ctx, domain, server.Unmap()); err != nil {
			return err
		}
	}
	s := &m.site
	s.mu.Lock()
	m.loadSite()
	before := s.settings.Domain
	if domain == before {
		s.mu.Unlock()
		return nil
	}
	if s.cancel != nil {
		s.cancel() // an attempt for the old domain
	}
	now := m.siteNow().UTC()
	next := siteSettings{Domain: domain, ChangedBy: actorFrom(ctx), Changed: &now}
	if err := writeJSON(m.sitePath(), next); err != nil {
		s.mu.Unlock()
		return err
	}
	s.settings, s.cert, s.leaf, s.retry = next, nil, nil, time.Time{}
	s.mu.Unlock()
	for _, name := range []string{"site.crt", "site.key"} {
		if err := os.Remove(m.tlsPath(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			log.Printf("removing the old domain's certificate: %v", err)
		}
	}
	m.wakeSite()
	detail := "Domain " + domain
	switch {
	case domain == "":
		detail = "Removed the domain " + before
	case before != "":
		detail = fmt.Sprintf("Domain %s, was %s", domain, before)
	}
	noteAudit(ctx, cmp.Or(domain, before), detail)
	m.securityAlert("", "Console domain changed", detail+". Changed by "+actorFrom(ctx)+".")
	return nil
}

// Try again now, after a failure.
func (m *manager) retrySite() error {
	m.site.mu.Lock()
	m.loadSite()
	domain := m.site.settings.Domain
	if domain != "" {
		m.site.retry = time.Time{}
	}
	m.site.mu.Unlock()
	if domain == "" {
		return fail(409, "Add a domain first.")
	}
	m.wakeSite()
	return nil
}

// ---------- the page

type certView struct {
	Issuer   string    `json:"issuer"`
	NotAfter time.Time `json:"notAfter"`
	Names    []string  `json:"names"`
}

func describeCert(c *x509.Certificate) *certView {
	issuer := c.Issuer.CommonName
	if len(c.Issuer.Organization) > 0 {
		issuer = c.Issuer.Organization[0]
	}
	return &certView{Issuer: issuer, NotAfter: c.NotAfter.UTC(), Names: certHosts(c)}
}

type siteView struct {
	Public      bool       `json:"public"`            // open to the internet
	HTTPS       bool       `json:"https"`             // the console serves HTTPS itself
	HTTP        bool       `json:"http"`              // port 80 reaches the console, which Let's Encrypt needs
	URL         string     `json:"url"`               // where people open the console now
	Address     string     `json:"address,omitempty"` // the server's own address
	IP          string     `json:"ip,omitempty"`      // what a domain's A record points at
	Domain      string     `json:"domain,omitempty"`
	Certificate *certView  `json:"certificate,omitempty"` // the domain's, from Let's Encrypt
	BuiltIn     *certView  `json:"builtIn,omitempty"`
	Working     bool       `json:"working,omitempty"` // asking Let's Encrypt now
	Error       string     `json:"error,omitempty"`   // why the last attempt failed
	Tried       *time.Time `json:"tried,omitempty"`
	NextTry     *time.Time `json:"nextTry,omitempty"`
}

func (m *manager) siteView() siteView {
	site, public := publicSite()
	v := siteView{Public: public, HTTPS: public && servesHTTPS(), HTTP: servesHTTP(), URL: m.siteURL()}
	if !public {
		return v
	}
	v.Address = site.Scheme + "://" + site.Host
	if ip, err := netip.ParseAddr(site.Hostname()); err == nil {
		v.IP = ip.Unmap().String()
	}
	s := &m.site
	s.mu.Lock()
	m.loadSite()
	v.Domain, v.Working, v.Error, v.Tried = s.settings.Domain, s.working, s.settings.Error, s.settings.Tried
	if v.Error != "" && !s.retry.IsZero() {
		next := s.retry.UTC()
		v.NextTry = &next
	}
	if s.leaf != nil {
		v.Certificate = describeCert(s.leaf)
	}
	s.mu.Unlock()
	if v.HTTPS {
		if _, leaf, err := m.builtinCertificate(m.siteNow()); err == nil {
			v.BuiltIn = describeCert(leaf)
		}
	}
	return v
}

func siteRoutes(add func(string, int, endpoint), m *manager) {
	add("GET /api/site", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		sendJSON(w, 200, m.siteView())
		return nil
	})
	add("PUT /api/site", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		var body struct {
			Domain string `json:"domain"`
		}
		if err := decode(w, r, &body); err != nil {
			return err
		}
		if err := m.setSiteDomain(r.Context(), body.Domain); err != nil {
			return err
		}
		sendJSON(w, 200, m.siteView())
		return nil
	})
	add("POST /api/site/retry", roleAdmin, func(w http.ResponseWriter, r *http.Request) error {
		if err := m.retrySite(); err != nil {
			return err
		}
		sendJSON(w, 202, m.siteView())
		return nil
	})
}
