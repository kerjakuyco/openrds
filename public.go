package main

// The console on the internet. The installer can open it at https:// and the
// server's address: the console then serves HTTPS itself, with a built-in
// certificate from the installation's own authority, which browsers warn
// about once, and answers plain HTTP on port 80 with a redirect. A domain
// with a certificate from Let's Encrypt comes later, from the console: see
// site.go. Until the first account exists, a setup code that the installer
// prints guards the setup page, so a stranger who finds the address first
// can't claim the console.
//
//	OPENRDS_PUBLIC_URL    the server's address, such as https://203.0.113.10
//	OPENRDS_HTTPS_LISTEN  where the console serves HTTPS, such as :8443
//	OPENRDS_HTTP_LISTEN   where it answers plain HTTP, such as :8081

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	consoleCertLifetime = 397 * 24 * time.Hour // the most browsers accept for a server certificate
	consoleRenewBefore  = 30 * 24 * time.Hour
)

// The console's address on the internet, when it has one: OPENRDS_PUBLIC_URL
// with a host other than this computer.
func publicSite() (*url.URL, bool) {
	u, err := url.Parse(os.Getenv("OPENRDS_PUBLIC_URL"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" {
		return nil, false
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); strings.EqualFold(host, "localhost") || err == nil && ip.IsLoopback() {
		return nil, false
	}
	return u, true
}

// The ports the console holds on its server, which a database's public port
// must not reuse: the one SSH tunnels reach and, when the console is public,
// its HTTPS port and port 80, which sends browsers on to HTTPS.
func consolePorts() []int {
	ports := []int{consolePort()}
	site, ok := publicSite()
	if !ok {
		return ports
	}
	switch port, err := strconv.Atoi(site.Port()); {
	case err == nil:
		ports = append(ports, port)
	case site.Scheme == "https":
		ports = append(ports, 443)
	default:
		ports = append(ports, 80)
	}
	if servesHTTP() {
		ports = append(ports, 80)
	}
	return ports
}

// ---------- the built-in certificate

// The console's own HTTPS certificate for hosts, from the installation's
// authority: reused until a month before it expires, and reissued when the
// hosts or the authority changed.
func (m *manager) consoleCertificate(hosts []string, now time.Time) (tls.Certificate, *x509.Certificate, error) {
	m.tlsMu.Lock()
	defer m.tlsMu.Unlock()
	ca, err := m.loadAuthority()
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	certPath, keyPath := m.tlsPath("console.crt"), m.tlsPath("console.key")
	certPEM, err1 := os.ReadFile(certPath)
	keyPEM, err2 := os.ReadFile(keyPath)
	if err1 == nil && err2 == nil {
		cert, _, err := parseKeyPair(certPEM, keyPEM)
		if err == nil && cert.CheckSignatureFrom(ca.cert) == nil && cert.NotAfter.Sub(now) > consoleRenewBefore && sameHosts(certHosts(cert), hosts) {
			pair, err := tls.X509KeyPair(certPEM, keyPEM)
			return pair, cert, err
		}
	}
	key, keyPEM, err := newKey()
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	tpl := &x509.Certificate{
		SerialNumber: serial(),
		Subject:      pkix.Name{CommonName: "OpenRDS console", Organization: []string{"OpenRDS"}},
		NotBefore:    now.Add(-time.Hour), NotAfter: now.Add(consoleCertLifetime),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	for _, host := range hosts {
		if ip := net.ParseIP(host); ip != nil {
			tpl.IPAddresses = append(tpl.IPAddresses, ip)
		} else {
			tpl.DNSNames = append(tpl.DNSNames, host)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	certPEM = pemBlock("CERTIFICATE", der)
	if err := writeFile(keyPath, keyPEM); err != nil {
		return tls.Certificate{}, nil, err
	}
	if err := writeFile(certPath, certPEM); err != nil {
		return tls.Certificate{}, nil, err
	}
	cert, _ := x509.ParseCertificate(der)
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	return pair, cert, err
}

// Scanners on the internet open connections all day and give up halfway;
// their failed handshakes aren't worth a line in the log.
type handshakeFilter struct{ w io.Writer }

func (f handshakeFilter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("TLS handshake error")) {
		return len(p), nil
	}
	return f.w.Write(p)
}

// The servers besides the one on OPENRDS_LISTEN: HTTPS at the public
// address, and plain HTTP for Let's Encrypt and redirects.
func (m *manager) publicServers(h http.Handler) ([]*http.Server, error) {
	if !servesHTTPS() && !servesHTTP() {
		return nil, nil
	}
	site, ok := publicSite()
	if !ok || site.Scheme != "https" {
		return nil, errors.New("OPENRDS_HTTPS_LISTEN and OPENRDS_HTTP_LISTEN need OPENRDS_PUBLIC_URL: the https:// address of the server")
	}
	quiet := log.New(handshakeFilter{os.Stderr}, "", log.LstdFlags)
	var servers []*http.Server
	if servesHTTPS() {
		if _, err := m.siteCertificate(nil); err != nil {
			return nil, fmt.Errorf("making the console's HTTPS certificate: %w", err)
		}
		servers = append(servers, &http.Server{Addr: os.Getenv("OPENRDS_HTTPS_LISTEN"), Handler: h, ErrorLog: quiet,
			TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: m.siteCertificate},
			ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: time.Minute})
	}
	if servesHTTP() {
		servers = append(servers, &http.Server{Addr: os.Getenv("OPENRDS_HTTP_LISTEN"), Handler: m.siteHTTP(), ErrorLog: quiet,
			ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: time.Minute})
	}
	return servers, nil
}

func serve(s *http.Server) error {
	if s.TLSConfig != nil {
		return s.ListenAndServeTLS("", "")
	}
	return s.ListenAndServe()
}

// ---------- the setup code

const setupAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // no 0, O, 1 or I to mix up

// Twelve characters, 60 bits: guessing them is hopeless, even from many
// addresses.
func newSetupCode() string {
	b := make([]byte, 12)
	rand.Read(b)
	for i := range b {
		b[i] = setupAlphabet[b[i]&31]
	}
	return string(b)
}

// In groups of four, as people read it: K7QF-2MXP-9HDA.
func showSetupCode(code string) string { return code[:4] + "-" + code[4:8] + "-" + code[8:] }

// A typed code as it is kept: capitals, without spaces or dashes.
func cleanSetupCode(typed string) string {
	return strings.Map(func(r rune) rune {
		if r == '-' || unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToUpper(r)
	}, typed)
}

func validSetupCode(code string) bool {
	if len(code) != 12 {
		return false
	}
	for i := range len(code) {
		if strings.IndexByte(setupAlphabet, code[i]) < 0 {
			return false
		}
	}
	return true
}

func setupCodePath(dir string) string { return filepath.Join(dir, "setup-code") }

// prepareSetupCode returns the code the setup page asks for: on a public
// console, before the first account exists. It stays the same across
// restarts, so the code the installer printed keeps working, and goes away
// once it isn't needed.
func prepareSetupCode(dir string, public, haveAccounts bool) (string, error) {
	path := setupCodePath(dir)
	if !public || haveAccounts {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		return "", nil
	}
	data, err := os.ReadFile(path)
	if err == nil {
		if code := cleanSetupCode(string(data)); validSetupCode(code) {
			return code, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	code := newSetupCode()
	return code, writeFile(path, []byte(showSetupCode(code)+"\n"))
}

// From now until the first account exists, the setup page asks for code.
func (a *accounts) requireSetupCode(code, file string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.setupCode, a.setupFile = code, file
}

func (a *accounts) needsSetupCode() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.setupCode != "" && len(a.list) == 0
}

// checkSetupCode compares a typed setup code with the installer's. Wrong
// codes count against the address like wrong passwords.
func (a *accounts) checkSetupCode(typed, address string) error {
	now := a.now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.setupCode == "" || len(a.list) > 0 {
		return nil // nothing to guard: setup refuses once an account exists
	}
	if t := a.addresses[address]; address != "" && t != nil && now.Before(t.until) {
		return fail(429, fmt.Sprintf("Too many failed attempts from your address. Try again in %s.", t.until.Sub(now).Round(time.Second)))
	}
	if strings.TrimSpace(typed) == "" {
		return fail(400, "Enter the setup code. The installer printed it.")
	}
	if subtle.ConstantTimeCompare([]byte(cleanSetupCode(typed)), []byte(a.setupCode)) == 1 {
		return nil
	}
	a.addressFailed(address, now)
	return fail(403, "That setup code isn’t right. Copy it from the installer’s output, or print it again on the server.")
}

// The first account exists: the code is no longer needed.
func (a *accounts) setupCodeUsed() {
	a.mu.Lock()
	file := a.setupFile
	a.setupCode, a.setupFile = "", ""
	a.mu.Unlock()
	if file == "" {
		return
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Printf("removing the used setup code: %v", err)
	}
}
