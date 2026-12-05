package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"regexp"
	"strings"
	"testing"
)

func sealKey(t *testing.T) backupKey {
	t.Helper()
	key := make([]byte, 32)
	rand.Read(key)
	return backupKey{ID: backupKeyID(key), Key: key}
}

func seal(t *testing.T, data []byte, k backupKey) []byte {
	t.Helper()
	s, err := newSealer(bytes.NewReader(data), int64(len(data)), k)
	if err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(s)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func unseal(sealed []byte, k backupKey) ([]byte, error) {
	r, err := openSealed(bytes.NewReader(sealed), func(id string) []byte {
		if id == k.ID {
			return k.Key
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return io.ReadAll(r)
}

func TestSealedCopiesOpenWithTheirKeyOnly(t *testing.T) {
	k := sealKey(t)
	for _, size := range []int{0, 1, sealChunk - 1, sealChunk, sealChunk + 1, 3*sealChunk + 5} {
		data := make([]byte, size)
		rand.Read(data)
		sealed := seal(t, data, k)
		if int64(len(sealed)) != sealedSize(int64(size)) || openedSize(int64(len(sealed))) != int64(size) {
			t.Fatalf("%d bytes: sealed %d, expected %d", size, len(sealed), sealedSize(int64(size)))
		}
		if size >= 16 && bytes.Contains(sealed, data[:min(size, 64)]) { // shorter runs turn up in random bytes by chance
			t.Fatalf("%d bytes: the data shows through", size)
		}
		got, err := unseal(sealed, k)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%d bytes: %v", size, err)
		}
		if size <= sealChunk {
			continue
		}
		// What an upload reads twice, or from the middle, is the same.
		s, _ := newSealer(bytes.NewReader(data), int64(size), k)
		first, _ := io.ReadAll(s)
		for _, at := range []int64{0, 7, sealHeader, sealHeader + sealChunk + sealTag + 3, int64(len(first)) - 1} {
			s.Seek(at, io.SeekStart)
			rest, _ := io.ReadAll(s)
			if !bytes.Equal(rest, first[at:]) {
				t.Fatalf("%d bytes: a read from %d differs", size, at)
			}
		}
	}

	data := bytes.Repeat([]byte("orders,42\n"), sealChunk/5) // two chunks
	sealed := seal(t, data, k)
	var missing *missingKeyError
	if _, err := unseal(sealed, sealKey(t)); !errors.As(err, &missing) || missing.id != k.ID {
		t.Fatalf("another key: %v", err)
	}
	other := sealKey(t)
	other.ID = k.ID // a key that claims to be the right one
	damaged := func(name string, b []byte) {
		t.Helper()
		if _, err := unseal(b, other); !errors.Is(err, errSealDamaged) && !errors.Is(err, errSealCut) {
			t.Fatalf("%s with the wrong key: %v", name, err)
		}
		if _, err := unseal(b, k); !errors.Is(err, errSealDamaged) && !errors.Is(err, errSealCut) && name != "intact" {
			t.Fatalf("%s: %v", name, err)
		}
	}
	damaged("intact", sealed)
	flipped := bytes.Clone(sealed)
	flipped[sealHeader+100] ^= 1
	damaged("a changed byte", flipped)
	salted := bytes.Clone(sealed)
	salted[20] ^= 1
	damaged("another salt", salted)
	damaged("the last chunk dropped", sealed[:sealHeader+sealChunk+sealTag])
	damaged("cut off mid-chunk", sealed[:len(sealed)-10])
	damaged("cut off in the header", sealed[:20])
	damaged("data added", append(bytes.Clone(sealed), 'x'))
	swapped := bytes.Clone(sealed)
	first, second := sealHeader, sealHeader+sealChunk+sealTag
	copy(swapped[first:], sealed[second:])
	copy(swapped[first+len(sealed)-second:], sealed[first:second])
	damaged("chunks swapped", swapped)
}

func TestRecoveryKeysSurviveCopyingByHand(t *testing.T) {
	k := sealKey(t)
	text := recoveryKey(k.Key)
	if !regexp.MustCompile(`^ORK1(-[A-Z2-7]{5}){11}$`).MatchString(text) {
		t.Fatalf("format: %s", text)
	}
	for _, typed := range []string{
		text,
		strings.ToLower(text),
		"  " + strings.ReplaceAll(text, "-", " ") + "\n",
		strings.NewReplacer("O", "0", "I", "1", "B", "8").Replace(strings.TrimPrefix(text, "ORK1")), // digits for look-alike letters
	} {
		if !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(typed)), "ORK1") {
			typed = "ORK1" + typed
		}
		key, err := parseRecoveryKey(typed)
		if err != nil || !bytes.Equal(key, k.Key) {
			t.Fatalf("%q: %v", typed, err)
		}
	}
	typo := []byte(text)
	if typo[12] == 'A' {
		typo[12] = 'B'
	} else {
		typo[12] = 'A'
	}
	if _, err := parseRecoveryKey(string(typo)); status(err) != 400 || !strings.Contains(err.Error(), "typo") {
		t.Fatalf("a typo: %v", err)
	}
	for _, wrong := range []string{"", "hunter2", strings.TrimPrefix(text, "ORK1-"), text[:40]} {
		if _, err := parseRecoveryKey(wrong); status(err) != 400 {
			t.Fatalf("%q: %v", wrong, err)
		}
	}
}
