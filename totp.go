package main

// Codes from an authenticator app (RFC 6238: HMAC-SHA1, 30-second steps,
// 6 digits), the kind Google Authenticator, 1Password, Bitwarden and the
// rest show, and the one-time recovery codes for a lost phone.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	totpPeriod        = 30 // seconds
	totpDigits        = 6
	totpSkew          = 1 // steps either side of now that still count, for a clock a little off
	recoveryCodeCount = 10
	recoveryAlphabet  = "0123456789abcdefghjkmnpqrstvwxyz" // Crockford's base 32: no i, l, o or u to misread
)

var totpEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// A new key: 160 random bits, as RFC 4226 recommends, in the base 32 an
// authenticator app takes when typed in.
func newTOTPSecret() string {
	b := make([]byte, 20)
	rand.Read(b)
	return totpEncoding.EncodeToString(b)
}

// HOTP (RFC 4226): the code for a counter.
func hotp(key []byte, counter uint64, digits int) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	n := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	mod := uint32(1)
	for range digits {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", digits, n%mod)
}

func totpStep(t time.Time) int64 { return t.Unix() / totpPeriod }

// The code an app shows at a time step.
func totpCode(secret string, step int64) string {
	key, err := totpEncoding.DecodeString(secret)
	if err != nil {
		return ""
	}
	return hotp(key, uint64(step), totpDigits)
}

// A typed code without the spaces or dashes some apps show in the middle.
func cleanCode(code string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, strings.TrimSpace(code))
}

// The time step a code belongs to, within the skew around now and newer
// than the last one used: a code works once.
func matchTOTP(secret, code string, now time.Time, last int64) (int64, bool) {
	code = cleanCode(code)
	if len(code) != totpDigits {
		return 0, false
	}
	key, err := totpEncoding.DecodeString(secret)
	if err != nil {
		return 0, false
	}
	step, found := totpStep(now), int64(0)
	for s := step - totpSkew; s <= step+totpSkew; s++ {
		if s > last && found == 0 && subtle.ConstantTimeCompare([]byte(hotp(key, uint64(s), totpDigits)), []byte(code)) == 1 {
			found = s
		}
	}
	return found, found != 0
}

// The link an authenticator app reads from the QR code (Google's Key URI
// format). The account names the server, for people with more than one.
func totpURI(secret, account string) string {
	label := url.PathEscape("OpenRDS:" + account)
	return "otpauth://totp/" + label + "?" + url.Values{"secret": {secret}, "issuer": {"OpenRDS"}}.Encode()
}

// The key in groups of four, for typing into an app that can't scan.
func groupSecret(secret string) string {
	var parts []string
	for len(secret) > 4 {
		parts, secret = append(parts, secret[:4]), secret[4:]
	}
	return strings.Join(append(parts, secret), " ")
}

// Ten codes like "4k7wd-9xq2m", each good for one sign-in; only their hashes
// are kept.
func newRecoveryCodes(userID string) (codes, hashes []string) {
	for range recoveryCodeCount {
		b := make([]byte, 10)
		rand.Read(b)
		for i := range b {
			b[i] = recoveryAlphabet[b[i]&31] // 256 is a multiple of 32: each character equally likely
		}
		code := string(b[:5]) + "-" + string(b[5:])
		codes = append(codes, code)
		hashes = append(hashes, recoveryHash(userID, string(b)))
	}
	return codes, hashes
}

func recoveryHash(userID, code string) string {
	sum := sha256.Sum256([]byte("openrds recovery code\x00" + userID + "\x00" + code))
	return hex.EncodeToString(sum[:])
}

// A recovery code as typed: any case, spaces and dashes anywhere, and i, l
// or o read as the 1 and 0 they look like.
func normalizeRecovery(code string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case ' ', '-':
			return -1
		case 'i', 'l':
			return '1'
		case 'o':
			return '0'
		}
		return r
	}, strings.ToLower(strings.TrimSpace(code)))
}
