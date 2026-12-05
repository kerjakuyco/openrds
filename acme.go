package main

// Certificates from Let's Encrypt for the console's domain, with the ACME
// protocol (RFC 8555) and its HTTP challenge: Let's Encrypt asks for a file
// at http://<domain>/.well-known/acme-challenge/<token>, which the console
// serves on port 80 while it waits. Standard library only.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

const letsEncrypt = "https://acme-v02.api.letsencrypt.org/directory"

// The ACME server: Let's Encrypt unless OPENRDS_ACME_DIRECTORY names another,
// such as its staging server or a test server.
func acmeDirectory() string { return env("OPENRDS_ACME_DIRECTORY", letsEncrypt) }

// OPENRDS_ACME_CA adds a certificate to trust for a test ACME server.
func acmeHTTP() (*http.Client, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if path := os.Getenv("OPENRDS_ACME_CA"); path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(data) {
			return nil, fmt.Errorf("no certificate in %s", path)
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool}
	}
	return &http.Client{Timeout: 30 * time.Second, Transport: transport}, nil
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// An ACME error, as the server explains it.
type acmeProblem struct {
	Type        string `json:"type"`
	Detail      string `json:"detail"`
	Status      int    `json:"status"`
	Subproblems []struct {
		Type   string `json:"type"`
		Detail string `json:"detail"`
	} `json:"subproblems"`
}

func (p *acmeProblem) Error() string {
	detail := p.Detail
	for _, s := range p.Subproblems {
		if s.Detail != "" && !strings.Contains(detail, s.Detail) {
			detail += "; " + s.Detail
		}
	}
	if detail == "" {
		detail = strings.TrimPrefix(p.Type, "urn:ietf:params:acme:error:")
	}
	return detail
}

type acmeOrder struct {
	Status         string       `json:"status"`
	Authorizations []string     `json:"authorizations"`
	Finalize       string       `json:"finalize"`
	Certificate    string       `json:"certificate"`
	Error          *acmeProblem `json:"error"`
}

type acmeChallenge struct {
	Type   string       `json:"type"`
	URL    string       `json:"url"`
	Token  string       `json:"token"`
	Status string       `json:"status"`
	Error  *acmeProblem `json:"error"`
}

type acmeAuthorization struct {
	Status     string                 `json:"status"`
	Identifier struct{ Value string } `json:"identifier"`
	Challenges []acmeChallenge        `json:"challenges"`
}

// acmeClient speaks to one ACME server with one account key.
type acmeClient struct {
	directory string
	http      *http.Client
	key       *ecdsa.PrivateKey
	kid       string // the account's URL, once registered
	urls      struct {
		NewNonce   string `json:"newNonce"`
		NewAccount string `json:"newAccount"`
		NewOrder   string `json:"newOrder"`
	}
	nonce string
	poll  time.Duration // between checks while the server works; tests shorten it
}

// The account key as a JSON Web Key: P-256, with its point's coordinates.
func acmeJWK(key *ecdsa.PrivateKey) (map[string]string, error) {
	point, err := key.PublicKey.Bytes() // 0x04, then X and Y
	if err != nil {
		return nil, err
	}
	return map[string]string{"crv": "P-256", "kty": "EC", "x": b64(point[1:33]), "y": b64(point[33:65])}, nil
}

// The key's thumbprint (RFC 7638): what the challenge file proves.
func acmeThumbprint(key *ecdsa.PrivateKey) (string, error) {
	jwk, err := acmeJWK(key)
	if err != nil {
		return "", err
	}
	// The members in lexicographic order, without spaces.
	sum := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"` + jwk["x"] + `","y":"` + jwk["y"] + `"}`))
	return b64(sum[:]), nil
}

func (c *acmeClient) start(ctx context.Context) error {
	if c.urls.NewOrder != "" {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.directory, nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("Couldn’t reach Let’s Encrypt: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Let’s Encrypt answered %s", resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&c.urls); err != nil || c.urls.NewNonce == "" || c.urls.NewAccount == "" || c.urls.NewOrder == "" {
		return errors.New("Let’s Encrypt sent a directory OpenRDS doesn’t understand")
	}
	return nil
}

func (c *acmeClient) newNonce(ctx context.Context) (string, error) {
	if n := c.nonce; n != "" {
		c.nonce = ""
		return n, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.urls.NewNonce, nil)
	if err != nil {
		return "", err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	if n := resp.Header.Get("Replay-Nonce"); n != "" {
		return n, nil
	}
	return "", errors.New("Let’s Encrypt sent no nonce")
}

// post sends a signed request. A nil payload is a POST-as-GET, which reads.
// The reply's body goes into out: a *[]byte takes it as it is, anything else
// is decoded from JSON.
func (c *acmeClient) post(ctx context.Context, url string, payload any, out any) (http.Header, error) {
	for attempt := 0; ; attempt++ {
		nonce, err := c.newNonce(ctx)
		if err != nil {
			return nil, err
		}
		protected := map[string]any{"alg": "ES256", "nonce": nonce, "url": url}
		if c.kid == "" {
			if protected["jwk"], err = acmeJWK(c.key); err != nil {
				return nil, err
			}
		} else {
			protected["kid"] = c.kid
		}
		head, err := json.Marshal(protected)
		if err != nil {
			return nil, err
		}
		body := ""
		if payload != nil {
			data, err := json.Marshal(payload)
			if err != nil {
				return nil, err
			}
			body = b64(data)
		}
		signed := b64(head) + "." + body
		digest := sha256.Sum256([]byte(signed))
		r, s, err := ecdsa.Sign(rand.Reader, c.key, digest[:])
		if err != nil {
			return nil, err
		}
		jws, _ := json.Marshal(map[string]string{"protected": b64(head), "payload": body,
			"signature": b64(append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...))})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(jws))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/jose+json")
		req.Header.Set("Accept", "application/json, application/pem-certificate-chain")
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, fmt.Errorf("Couldn’t reach Let’s Encrypt: %w", err)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if n := resp.Header.Get("Replay-Nonce"); n != "" {
			c.nonce = n
		}
		if err != nil {
			return nil, err
		}
		if resp.StatusCode >= 400 {
			p := &acmeProblem{Status: resp.StatusCode}
			if json.Unmarshal(data, p) != nil || p.Type == "" {
				p.Detail = fmt.Sprintf("Let’s Encrypt answered %s", resp.Status)
			}
			if p.Type == "urn:ietf:params:acme:error:badNonce" && attempt < 3 {
				continue // a stale nonce: the next one comes with the error
			}
			return resp.Header, p
		}
		switch dst := out.(type) {
		case nil:
		case *[]byte:
			*dst = data
		default:
			if err := json.Unmarshal(data, dst); err != nil {
				return nil, fmt.Errorf("Let’s Encrypt sent a reply OpenRDS doesn’t understand: %w", err)
			}
		}
		return resp.Header, nil
	}
}

// register finds or creates the account for the key, agreeing to the
// server's terms.
func (c *acmeClient) register(ctx context.Context) error {
	if c.kid != "" {
		return nil
	}
	header, err := c.post(ctx, c.urls.NewAccount, map[string]any{"termsOfServiceAgreed": true}, nil)
	if err != nil {
		return fmt.Errorf("Let’s Encrypt didn’t open an account: %w", err)
	}
	if c.kid = header.Get("Location"); c.kid == "" {
		return errors.New("Let’s Encrypt opened an account without an address")
	}
	return nil
}

// wait reads a URL until its status is no longer pending or processing.
func (c *acmeClient) wait(ctx context.Context, url string, out any, status func() string) error {
	for {
		header, err := c.post(ctx, url, nil, out)
		if err != nil {
			return err
		}
		if s := status(); s != "pending" && s != "processing" {
			return nil
		}
		pause := c.poll
		if seconds, err := strconv.Atoi(header.Get("Retry-After")); err == nil {
			pause = min(max(time.Duration(seconds)*time.Second, c.poll), 10*time.Second)
		}
		select {
		case <-ctx.Done():
			return errors.New("Let’s Encrypt took too long. Try again in a few minutes.")
		case <-time.After(pause):
		}
	}
}

// obtain gets a certificate for domain. publish puts a challenge file where
// Let's Encrypt reads it, and returns a function that takes it away again.
func (c *acmeClient) obtain(ctx context.Context, domain string, publish func(token, content string) func()) (chain, keyPEM []byte, err error) {
	if err := c.start(ctx); err != nil {
		return nil, nil, err
	}
	if err := c.register(ctx); err != nil {
		return nil, nil, err
	}
	thumb, err := acmeThumbprint(c.key)
	if err != nil {
		return nil, nil, err
	}
	var order acmeOrder
	header, err := c.post(ctx, c.urls.NewOrder, map[string]any{"identifiers": []map[string]string{{"type": "dns", "value": domain}}}, &order)
	if err != nil {
		return nil, nil, fmt.Errorf("Let’s Encrypt refused the order: %w", err)
	}
	orderURL := header.Get("Location")
	if orderURL == "" {
		return nil, nil, errors.New("Let’s Encrypt sent an order without an address")
	}
	for _, url := range order.Authorizations {
		var authz acmeAuthorization
		if _, err := c.post(ctx, url, nil, &authz); err != nil {
			return nil, nil, err
		}
		if authz.Status == "valid" {
			continue // checked recently: Let's Encrypt remembers for a while
		}
		i := slices.IndexFunc(authz.Challenges, func(ch acmeChallenge) bool { return ch.Type == "http-01" })
		if i < 0 {
			return nil, nil, errors.New("Let’s Encrypt didn’t offer the HTTP check")
		}
		ch := authz.Challenges[i]
		unpublish := publish(ch.Token, ch.Token+"."+thumb)
		_, err := c.post(ctx, ch.URL, struct{}{}, nil) // ready: come and check
		if err == nil {
			err = c.wait(ctx, url, &authz, func() string { return authz.Status })
		}
		unpublish()
		if err != nil {
			return nil, nil, err
		}
		if authz.Status != "valid" {
			for _, ch := range authz.Challenges {
				if ch.Error != nil {
					return nil, nil, fmt.Errorf("Let’s Encrypt couldn’t check %s: %w", domain, ch.Error)
				}
			}
			return nil, nil, fmt.Errorf("Let’s Encrypt couldn’t check %s", domain)
		}
	}
	key, keyPEM, err := newKey()
	if err != nil {
		return nil, nil, err
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{DNSNames: []string{domain}}, key)
	if err != nil {
		return nil, nil, err
	}
	if _, err := c.post(ctx, order.Finalize, map[string]string{"csr": b64(csr)}, &order); err != nil {
		return nil, nil, fmt.Errorf("Let’s Encrypt didn’t issue the certificate: %w", err)
	}
	if err := c.wait(ctx, orderURL, &order, func() string { return order.Status }); err != nil {
		return nil, nil, err
	}
	if order.Status != "valid" || order.Certificate == "" {
		if order.Error != nil {
			return nil, nil, fmt.Errorf("Let’s Encrypt didn’t issue the certificate: %w", order.Error)
		}
		return nil, nil, fmt.Errorf("Let’s Encrypt didn’t issue the certificate (the order is %s)", order.Status)
	}
	if _, err := c.post(ctx, order.Certificate, nil, &chain); err != nil {
		return nil, nil, err
	}
	pair, err := tls.X509KeyPair(chain, keyPEM)
	if err != nil {
		return nil, nil, fmt.Errorf("Let’s Encrypt sent a certificate OpenRDS can’t use: %w", err)
	}
	if leaf, err := x509.ParseCertificate(pair.Certificate[0]); err != nil || leaf.VerifyHostname(domain) != nil {
		return nil, nil, fmt.Errorf("Let’s Encrypt sent a certificate for another name")
	}
	return chain, keyPEM, nil
}

// The ACME account key and its address, kept in the control volume.
type acmeAccount struct {
	Directory string `json:"directory"`
	URL       string `json:"url"`
}

func (m *manager) acmeClient() (*acmeClient, error) {
	client, err := acmeHTTP()
	if err != nil {
		return nil, err
	}
	c := &acmeClient{directory: acmeDirectory(), http: client, poll: 2 * time.Second}
	keyPath, accountPath := m.tlsPath("acme-account.key"), m.tlsPath("acme-account.json")
	if data, err := os.ReadFile(keyPath); err == nil {
		block, _ := pem.Decode(data)
		if block == nil {
			return nil, errors.New("the Let’s Encrypt account key is damaged")
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		key, ok := parsed.(*ecdsa.PrivateKey)
		if err != nil || !ok {
			return nil, errors.New("the Let’s Encrypt account key is damaged")
		}
		c.key = key
	} else if errors.Is(err, os.ErrNotExist) {
		key, keyPEM, err := newKey()
		if err != nil {
			return nil, err
		}
		if err := writeFile(keyPath, keyPEM); err != nil {
			return nil, err
		}
		c.key = key
	} else {
		return nil, err
	}
	var account acmeAccount
	if readJSON(accountPath, &account) == nil && account.Directory == c.directory {
		c.kid = account.URL
	}
	return c, nil
}

// Keep the account's address after it was registered, so the next renewal
// skips that step.
func (m *manager) keepACMEAccount(c *acmeClient) error {
	return writeJSON(m.tlsPath("acme-account.json"), acmeAccount{Directory: c.directory, URL: c.kid})
}
