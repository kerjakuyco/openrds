package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeACME is a small ACME server, as strict as Let's Encrypt about what the
// client signs: every request must carry a fresh nonce, the right URL, and a
// signature by the account's key.
type fakeACME struct {
	t      *testing.T
	srv    *httptest.Server
	ca     *x509.Certificate
	caKey  *ecdsa.PrivateKey
	mu     sync.Mutex
	nonces map[string]bool
	keys   map[string]*ecdsa.PublicKey // by account URL
	orders map[string]*fakeOrder
	fetch  func(token string) (string, error) // reads the challenge file, as Let's Encrypt does
	fail   string                             // when set, every check fails with this
	// Counts, for the tests.
	accounts, issued int
	staleNonce       bool // answer the next order with badNonce
}

type fakeOrder struct {
	domain, status, token, authzStatus string
	key                                *ecdsa.PublicKey
	cert                               []byte
	problem                            *acmeProblem
}

func newFakeACME(t *testing.T) *fakeACME {
	f := &fakeACME{t: t, nonces: map[string]bool{}, keys: map[string]*ecdsa.PublicKey{}, orders: map[string]*fakeOrder{}}
	f.caKey, _ = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Fake R1", Organization: []string{"Fake Encrypt"}},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign}
	der, _ := x509.CreateCertificate(rand.Reader, tpl, tpl, &f.caKey.PublicKey, f.caKey)
	f.ca, _ = x509.ParseCertificate(der)
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeACME) url(path string) string { return f.srv.URL + path }

func (f *fakeACME) nonce(w http.ResponseWriter) {
	n := randomHex(8)
	f.nonces[n] = true
	w.Header().Set("Replay-Nonce", n)
}

func (f *fakeACME) problem(w http.ResponseWriter, status int, kind, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"type": "urn:ietf:params:acme:error:" + kind, "detail": detail, "status": status})
}

// verify checks a request's JWS and returns its payload and account.
func (f *fakeACME) verify(r *http.Request, w http.ResponseWriter, newAccount bool) ([]byte, string, *ecdsa.PublicKey, bool) {
	var jws struct{ Protected, Payload, Signature string }
	if r.Header.Get("Content-Type") != "application/jose+json" || json.NewDecoder(r.Body).Decode(&jws) != nil {
		f.problem(w, 400, "malformed", "not a JWS")
		return nil, "", nil, false
	}
	head, _ := base64.RawURLEncoding.DecodeString(jws.Protected)
	var p struct {
		Alg, Nonce, URL, Kid string
		JWK                  *struct{ Crv, Kty, X, Y string }
	}
	if json.Unmarshal(head, &p) != nil || p.Alg != "ES256" {
		f.problem(w, 400, "badSignatureAlgorithm", "use ES256")
		return nil, "", nil, false
	}
	if !f.nonces[p.Nonce] {
		f.problem(w, 400, "badNonce", "stale nonce")
		return nil, "", nil, false
	}
	delete(f.nonces, p.Nonce)
	if p.URL != f.url(r.URL.Path) {
		f.problem(w, 401, "unauthorized", "the url in the JWS is "+p.URL)
		return nil, "", nil, false
	}
	var key *ecdsa.PublicKey
	switch {
	case newAccount && p.JWK != nil && p.Kid == "":
		x, _ := base64.RawURLEncoding.DecodeString(p.JWK.X)
		y, _ := base64.RawURLEncoding.DecodeString(p.JWK.Y)
		var err error
		if key, err = ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...)); err != nil || p.JWK.Crv != "P-256" || p.JWK.Kty != "EC" {
			f.problem(w, 400, "badPublicKey", "bad key")
			return nil, "", nil, false
		}
	case !newAccount && p.JWK == nil && f.keys[p.Kid] != nil:
		key = f.keys[p.Kid]
	default:
		f.problem(w, 401, "accountDoesNotExist", "sign with the account's key id")
		return nil, "", nil, false
	}
	sig, _ := base64.RawURLEncoding.DecodeString(jws.Signature)
	digest := sha256.Sum256([]byte(jws.Protected + "." + jws.Payload))
	if len(sig) != 64 || !ecdsa.Verify(key, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		f.problem(w, 401, "unauthorized", "bad signature")
		return nil, "", nil, false
	}
	payload, _ := base64.RawURLEncoding.DecodeString(jws.Payload)
	return payload, p.Kid, key, true
}

func (f *fakeACME) orderJSON(id string, o *fakeOrder) map[string]any {
	out := map[string]any{"status": o.status, "authorizations": []string{f.url("/authz/" + id)}, "finalize": f.url("/finalize/" + id)}
	if o.cert != nil {
		out["certificate"] = f.url("/cert/" + id)
	}
	if o.problem != nil {
		out["error"] = o.problem
	}
	return out
}

func (f *fakeACME) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nonce(w)
	path := r.URL.Path
	kind, id, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if r.Method == http.MethodGet && path == "/dir" {
		json.NewEncoder(w).Encode(map[string]string{"newNonce": f.url("/nonce"), "newAccount": f.url("/account"), "newOrder": f.url("/order")})
		return
	}
	if r.Method == http.MethodHead && path == "/nonce" {
		return
	}
	if r.Method != http.MethodPost {
		f.problem(w, 405, "malformed", "use POST")
		return
	}
	payload, kid, key, ok := f.verify(r, w, path == "/account")
	if !ok {
		return
	}
	switch kind {
	case "account":
		var body struct{ TermsOfServiceAgreed bool }
		if json.Unmarshal(payload, &body) != nil || !body.TermsOfServiceAgreed {
			f.problem(w, 400, "malformed", "agree to the terms")
			return
		}
		f.accounts++
		url := f.url(fmt.Sprintf("/acct/%d", f.accounts))
		f.keys[url] = key
		w.Header().Set("Location", url)
		w.WriteHeader(201)
		io.WriteString(w, `{"status":"valid"}`)
	case "order":
		if f.staleNonce {
			f.staleNonce = false
			f.problem(w, 400, "badNonce", "try again")
			return
		}
		var body struct {
			Identifiers []struct{ Type, Value string }
		}
		if json.Unmarshal(payload, &body) != nil || len(body.Identifiers) != 1 || body.Identifiers[0].Type != "dns" {
			f.problem(w, 400, "malformed", "one dns identifier")
			return
		}
		id := fmt.Sprint(len(f.orders) + 1)
		f.orders[id] = &fakeOrder{domain: body.Identifiers[0].Value, status: "pending", token: randomHex(16), authzStatus: "pending", key: f.keys[kid]}
		w.Header().Set("Location", f.url("/orders/"+id))
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(f.orderJSON(id, f.orders[id]))
	case "authz", "chall", "finalize", "orders", "cert":
		o := f.orders[id]
		if o == nil || f.keys[kid] != o.key {
			f.problem(w, 404, "malformed", "no such order")
			return
		}
		switch kind {
		case "authz":
			if len(payload) != 0 {
				f.problem(w, 400, "malformed", "reads are POST-as-GET")
				return
			}
			challenge := map[string]any{"type": "http-01", "url": f.url("/chall/" + id), "token": o.token, "status": o.authzStatus}
			if o.problem != nil {
				challenge["error"] = o.problem
			}
			json.NewEncoder(w).Encode(map[string]any{"status": o.authzStatus, "identifier": map[string]string{"type": "dns", "value": o.domain},
				"challenges": []any{map[string]string{"type": "dns-01", "url": f.url("/dns/" + id), "token": "x"}, challenge}})
		case "chall":
			if string(payload) != "{}" {
				f.problem(w, 400, "malformed", "respond with {}")
				return
			}
			thumb, _ := acmeThumbprintOf(o.key)
			got, err := f.fetch(o.token)
			switch {
			case f.fail != "":
				o.authzStatus, o.status, o.problem = "invalid", "invalid", &acmeProblem{Type: "urn:ietf:params:acme:error:connection", Detail: f.fail}
			case err != nil || got != o.token+"."+thumb:
				o.authzStatus, o.status, o.problem = "invalid", "invalid", &acmeProblem{Type: "urn:ietf:params:acme:error:unauthorized", Detail: fmt.Sprintf("wrong file: %q %v", got, err)}
			default:
				o.authzStatus, o.status = "valid", "ready"
			}
			json.NewEncoder(w).Encode(map[string]string{"type": "http-01", "status": "processing"})
		case "finalize":
			var body struct{ CSR string }
			der, _ := base64.RawURLEncoding.DecodeString(func() string { json.Unmarshal(payload, &body); return body.CSR }())
			csr, err := x509.ParseCertificateRequest(der)
			if o.status != "ready" || err != nil || csr.CheckSignature() != nil || len(csr.DNSNames) != 1 || csr.DNSNames[0] != o.domain {
				f.problem(w, 403, "orderNotReady", "not ready, or a CSR for other names")
				return
			}
			tpl := &x509.Certificate{SerialNumber: big.NewInt(int64(100 + f.issued)), Subject: pkix.Name{CommonName: o.domain}, DNSNames: csr.DNSNames,
				NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(90 * 24 * time.Hour),
				KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
			leaf, _ := x509.CreateCertificate(rand.Reader, tpl, f.ca, csr.PublicKey, f.caKey)
			f.issued++
			o.cert = append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leaf}), pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.ca.Raw})...)
			o.status = "processing" // the client polls until it is valid
			json.NewEncoder(w).Encode(f.orderJSON(id, o))
		case "orders":
			if o.status == "processing" {
				o.status = "valid"
			}
			json.NewEncoder(w).Encode(f.orderJSON(id, o))
		case "cert":
			w.Header().Set("Content-Type", "application/pem-certificate-chain")
			w.Write(o.cert)
		}
	default:
		f.problem(w, 404, "malformed", "no such resource")
	}
}

func acmeThumbprintOf(pub *ecdsa.PublicKey) (string, error) {
	point, err := pub.Bytes()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(`{"crv":"P-256","kty":"EC","x":"` + b64(point[1:33]) + `","y":"` + b64(point[33:65]) + `"}`))
	return b64(sum[:]), nil
}

// A place for challenge files, as the console's port 80 serves them.
type challengeFiles struct {
	mu    sync.Mutex
	files map[string]string
}

func (c *challengeFiles) publish(token, content string) func() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.files == nil {
		c.files = map[string]string{}
	}
	c.files[token] = content
	return func() {
		c.mu.Lock()
		delete(c.files, token)
		c.mu.Unlock()
	}
}

func (c *challengeFiles) read(token string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	content, ok := c.files[token]
	if !ok {
		return "", errors.New("404")
	}
	return content, nil
}

func TestACMEObtainsACertificate(t *testing.T) {
	f := newFakeACME(t)
	var files challengeFiles
	f.fetch = files.read
	key, _, _ := newKey()
	c := &acmeClient{directory: f.url("/dir"), http: f.srv.Client(), key: key, poll: time.Millisecond}
	f.staleNonce = true // the client must retry with the nonce that comes with the error
	chain, keyPEM, err := c.obtain(t.Context(), "db.example.com", files.publish)
	if err != nil {
		t.Fatal(err)
	}
	cert, _, err := parseKeyPair(chain, keyPEM)
	if err != nil || cert.CheckSignatureFrom(f.ca) != nil || cert.VerifyHostname("db.example.com") != nil {
		t.Fatalf("certificate: %v", err)
	}
	if strings.Count(string(chain), "BEGIN CERTIFICATE") != 2 {
		t.Error("the chain lost its intermediate")
	}
	if len(files.files) != 0 {
		t.Error("the challenge file stayed")
	}
	// The next certificate reuses the account.
	if _, _, err := c.obtain(t.Context(), "db.example.com", files.publish); err != nil || f.accounts != 1 || f.issued != 2 {
		t.Fatalf("renewal: accounts %d, issued %d, %v", f.accounts, f.issued, err)
	}
}

func TestACMEExplainsAFailedCheck(t *testing.T) {
	f := newFakeACME(t)
	var files challengeFiles
	f.fetch = files.read
	f.fail = "198.51.100.1: Fetching http://db.example.com/.well-known/acme-challenge/x: Connection refused"
	key, _, _ := newKey()
	c := &acmeClient{directory: f.url("/dir"), http: f.srv.Client(), key: key, poll: time.Millisecond}
	_, _, err := c.obtain(t.Context(), "db.example.com", files.publish)
	if err == nil || !strings.Contains(err.Error(), "Connection refused") || !strings.Contains(err.Error(), "couldn’t check db.example.com") {
		t.Fatalf("error: %v", err)
	}
	if f.issued != 0 {
		t.Error("issued anyway")
	}
}
