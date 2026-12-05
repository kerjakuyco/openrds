package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestReedSolomonMatchesTheStandardsExample(t *testing.T) {
	// ISO/IEC 18004 annex I: "01234567" as version 1-M.
	data := []byte{0x10, 0x20, 0x0C, 0x56, 0x61, 0x80, 0xEC, 0x11, 0xEC, 0x11, 0xEC, 0x11, 0xEC, 0x11, 0xEC, 0x11}
	want := []byte{0xA5, 0x24, 0xD4, 0xC1, 0xED, 0x36, 0xC7, 0x87, 0x2C, 0x55}
	if got := rsRemainder(data, rsDivisor(10)); !bytes.Equal(got, want) {
		t.Fatalf("error correction: % X, want % X", got, want)
	}
}

func TestQRFormatAndVersionBits(t *testing.T) {
	for mask, want := range []int{0x5412, 0x5125, 0x5E7C, 0x5B4B, 0x45F9, 0x40CE, 0x4F97, 0x4AA0} {
		if got := qrFormatBits(mask); got != want {
			t.Errorf("format bits for M, mask %d: %#x, want %#x", mask, got, want)
		}
	}
	for version, want := range map[int]int{7: 0x07C94, 8: 0x085BC, 9: 0x09A99, 10: 0x0A4D3} {
		if got := qrVersionBits(version); got != want {
			t.Errorf("version %d bits: %#x, want %#x", version, got, want)
		}
	}
}

// Read a code back the way a scanner does: the format bits, the mask, the
// codewords in their zigzag, the blocks, and the bytes.
func readQR(t *testing.T, q *qrCode) []byte {
	t.Helper()
	format1, format2 := 0, 0
	for i := 0; i <= 5; i++ {
		format1 |= b2n(q.modules[i][8]) << i
	}
	format1 |= b2n(q.modules[7][8])<<6 | b2n(q.modules[8][8])<<7 | b2n(q.modules[8][7])<<8
	for i := 9; i < 15; i++ {
		format1 |= b2n(q.modules[8][14-i]) << i
	}
	for i := range 8 {
		format2 |= b2n(q.modules[8][q.size-1-i]) << i
	}
	for i := 8; i < 15; i++ {
		format2 |= b2n(q.modules[q.size-15+i][8]) << i
	}
	if format1 != format2 || format1 != qrFormatBits(q.mask) {
		t.Fatalf("format bits %#x and %#x, mask %d", format1, format2, q.mask)
	}
	if !q.modules[q.size-8][8] {
		t.Fatal("the dark module")
	}
	// Finders: a dark ring, a light ring, a dark 3×3 core.
	for _, c := range [][2]int{{3, 3}, {q.size - 4, 3}, {3, q.size - 4}} {
		for dy := -3; dy <= 3; dy++ {
			for dx := -3; dx <= 3; dx++ {
				if q.modules[c[1]+dy][c[0]+dx] != (max(abs(dx), abs(dy)) != 2) {
					t.Fatalf("finder at %v", c)
				}
			}
		}
	}
	for i := 8; i < q.size-8; i++ {
		if q.modules[6][i] != (i%2 == 0) || q.modules[i][6] != (i%2 == 0) {
			t.Fatalf("timing pattern at %d", i)
		}
	}
	plain := &qrCode{version: q.version, size: q.size, modules: make([][]bool, q.size), function: q.function}
	for y := range q.size {
		plain.modules[y] = append([]bool(nil), q.modules[y]...)
	}
	plain.applyMask(q.mask)
	var raw []byte
	var cur byte
	n := 0
	for right := q.size - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := range q.size {
			for j := range 2 {
				x, y := right-j, vert
				if (right+1)&2 == 0 {
					y = q.size - 1 - vert
				}
				if q.function[y][x] {
					continue
				}
				cur = cur<<1 | byte(b2n(plain.modules[y][x]))
				if n++; n%8 == 0 {
					raw = append(raw, cur)
					cur = 0
				}
			}
		}
	}
	spec := qrLevelM[q.version]
	var lengths []int
	for _, g := range spec.groups {
		for range g[0] {
			lengths = append(lengths, g[1])
		}
	}
	blocks := make([][]byte, len(lengths))
	k := 0
	for i := range lengths[len(lengths)-1] {
		for b, size := range lengths {
			if i < size {
				blocks[b] = append(blocks[b], raw[k])
				k++
			}
		}
	}
	divisor := rsDivisor(spec.ecc)
	var data []byte
	for b := range blocks {
		ecc := make([]byte, spec.ecc)
		for i := range spec.ecc {
			ecc[i] = raw[k+i*len(blocks)+b]
		}
		if want := rsRemainder(blocks[b], divisor); !bytes.Equal(ecc, want) {
			t.Fatalf("block %d error correction: % X, want % X", b, ecc, want)
		}
		data = append(data, blocks[b]...)
	}
	// Mode, count, bytes.
	bit := func(i int) int { return int(data[i/8]>>(7-i%8)) & 1 }
	read := func(at, n int) int {
		v := 0
		for i := range n {
			v = v<<1 | bit(at+i)
		}
		return v
	}
	if mode := read(0, 4); mode != 0b0100 {
		t.Fatalf("mode %b", mode)
	}
	count := read(4, qrCountBits(q.version))
	out := make([]byte, count)
	for i := range count {
		out[i] = byte(read(4+qrCountBits(q.version)+8*i, 8))
	}
	return out
}

func TestQRCodesReadBack(t *testing.T) {
	for _, text := range []string{
		"A",
		"otpauth://totp/OpenRDS:ada@vps-1?issuer=OpenRDS&secret=JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP",
		totpURI(newTOTPSecret(), "a-very-long-username.for-testing@db-production-frankfurt-01.example.com"),
		strings.Repeat("x", 213),
	} {
		q, err := encodeQR([]byte(text))
		if err != nil {
			t.Fatalf("%q: %v", text, err)
		}
		if got := readQR(t, q); string(got) != text {
			t.Fatalf("read back %q, want %q", got, text)
		}
	}
	if q, _ := encodeQR([]byte("A")); q.version != 1 || q.size != 21 {
		t.Fatalf("a short text fits version 1: %d", q.version)
	}
	if q, _ := encodeQR(bytes.Repeat([]byte("x"), 213)); q.version != 10 {
		t.Fatalf("213 bytes need version 10: %d", q.version)
	}
	if _, err := encodeQR(bytes.Repeat([]byte("x"), 214)); err == nil {
		t.Fatal("214 bytes are too many")
	}
	img, err := qrFor("otpauth://totp/OpenRDS:ada?issuer=OpenRDS&secret=JBSWY3DPEHPK3PXP")
	if err != nil || img.Size < 21 || !strings.HasPrefix(img.Path, "M0 0h7v1h-7z") {
		t.Fatalf("the image starts with the top-left finder: %d %.40s %v", img.Size, img.Path, err)
	}
}

func TestAuthenticatorCodesMatchTheRFCs(t *testing.T) {
	key := []byte("12345678901234567890")
	// RFC 4226 appendix D.
	for counter, want := range []string{"755224", "287082", "359152", "969429", "338314", "254676", "287922", "162583", "399871", "520489"} {
		if got := hotp(key, uint64(counter), 6); got != want {
			t.Errorf("HOTP %d: %s, want %s", counter, got, want)
		}
	}
	// RFC 6238 appendix B, SHA-1.
	for at, want := range map[int64]string{59: "94287082", 1111111109: "07081804", 1111111111: "14050471",
		1234567890: "89005924", 2000000000: "69279037", 20000000000: "65353130"} {
		if got := hotp(key, uint64(at/30), 8); got != want {
			t.Errorf("TOTP at %d: %s, want %s", at, got, want)
		}
	}

	secret := totpEncoding.EncodeToString(key)
	now := time.Unix(1111111111, 0)
	step := totpStep(now)
	code := totpCode(secret, step)
	if code != "050471" {
		t.Fatalf("six digits: %s", code)
	}
	if s, ok := matchTOTP(secret, code[:3]+" "+code[3:], now, 0); !ok || s != step {
		t.Fatal("a code with a space in the middle")
	}
	if s, ok := matchTOTP(secret, totpCode(secret, step-1), now, 0); !ok || s != step-1 {
		t.Fatal("the previous step still counts")
	}
	if s, ok := matchTOTP(secret, totpCode(secret, step+1), now, 0); !ok || s != step+1 {
		t.Fatal("the next step counts, for a clock a little ahead")
	}
	if _, ok := matchTOTP(secret, totpCode(secret, step-2), now, 0); ok {
		t.Fatal("a minute old")
	}
	if _, ok := matchTOTP(secret, code, now, step); ok {
		t.Fatal("a code works once")
	}
	if s, ok := matchTOTP(secret, totpCode(secret, step+1), now, step); !ok || s != step+1 {
		t.Fatal("the next code works after one was used")
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef"} {
		if _, ok := matchTOTP(secret, bad, now, 0); ok {
			t.Fatalf("accepted %q", bad)
		}
	}

	if s := newTOTPSecret(); len(s) != 32 || strings.Trim(s, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" {
		t.Fatalf("a secret is 32 base-32 characters: %q", s)
	}
	if got := groupSecret("JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP"); got != "JBSW Y3DP EHPK 3PXP JBSW Y3DP EHPK 3PXP" {
		t.Fatalf("grouped: %q", got)
	}
	if got := totpURI("JBSWY3DPEHPK3PXP", "ada lovelace@vps 1"); got != "otpauth://totp/OpenRDS:ada%20lovelace@vps%201?issuer=OpenRDS&secret=JBSWY3DPEHPK3PXP" {
		t.Fatalf("uri: %s", got)
	}
}

func TestRecoveryCodes(t *testing.T) {
	codes, hashes := newRecoveryCodes("u1")
	if len(codes) != recoveryCodeCount || len(hashes) != recoveryCodeCount {
		t.Fatalf("%d codes", len(codes))
	}
	seen := map[string]bool{}
	for i, c := range codes {
		if len(c) != 11 || c[5] != '-' || strings.Trim(strings.Replace(c, "-", "", 1), recoveryAlphabet) != "" || seen[c] {
			t.Fatalf("code %q", c)
		}
		seen[c] = true
		if recoveryHash("u1", normalizeRecovery(c)) != hashes[i] || recoveryHash("u2", normalizeRecovery(c)) == hashes[i] {
			t.Fatal("hashes are per account")
		}
	}
	if got := normalizeRecovery(" 4K7WD-9XQ2M "); got != "4k7wd9xq2m" {
		t.Fatalf("normalized: %q", got)
	}
	if got := normalizeRecovery("i0l0o 11"); got != "1010011" {
		t.Fatalf("look-alikes: %q", got)
	}
}
