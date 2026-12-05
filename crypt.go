package main

// Encryption of the copies OpenRDS keeps in backup storage. A copy opens
// with nothing but its recovery key: no passphrase to guess, no key server.
//
// Each object is a stream of AES-256-GCM chunks under a key derived with
// HKDF from the recovery key and a salt of the object's own:
//
//	header  "ORDSENC1" | key ID (8 bytes) | salt (16 bytes)
//	chunks  64 KiB of data, each sealed with a 16-byte tag. The last one
//	        may be shorter, and its nonce marks it last, so a copy that was
//	        cut off fails to open instead of restoring part of a database.
//
// A chunk's nonce is its number and its additional data the header, so
// chunks cannot be reordered, dropped or moved to another object.

import (
	"bufio"
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	sealMagic  = "ORDSENC1"
	sealHeader = 32
	sealChunk  = 64 << 10
	sealTag    = 16
)

var (
	errSealDamaged = errors.New("the copy is damaged or was changed: it does not decrypt")
	errSealCut     = errors.New("the copy is cut off")
)

// The key a copy names, which this server does not have.
type missingKeyError struct{ id string }

func (e *missingKeyError) Error() string {
	return fmt.Sprintf("the copy is encrypted with key %s, which this server does not have", shortKeyID(e.id))
}

// "3f9a 21c0", how people compare a key with the one they saved.
func shortKeyID(id string) string {
	if len(id) < 8 {
		return id
	}
	return id[:4] + " " + id[4:8]
}

func backupKeyID(key []byte) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("openrds backup key id"))
	return hex.EncodeToString(mac.Sum(nil)[:8])
}

func chunkCipher(key, salt []byte) (cipher.AEAD, error) {
	derived, err := hkdf.Key(sha256.New, key, salt, "openrds backup copy", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(derived)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func chunkNonce(n int64, last bool) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce, uint64(n))
	if last {
		nonce[11] = 1
	}
	return nonce
}

func sealChunks(size int64) int64 { return max(1, (size+sealChunk-1)/sealChunk) }

// The size of the encrypted copy of size bytes of data.
func sealedSize(size int64) int64 { return sealHeader + size + sealTag*sealChunks(size) }

// The size of the data in an encrypted copy of sealed bytes.
func openedSize(sealed int64) int64 {
	body := sealed - sealHeader
	if body < sealTag {
		return 0
	}
	return body - sealTag*((body+sealChunk+sealTag-1)/(sealChunk+sealTag))
}

// An encrypted view of a file for uploads. It reads and seeks like the
// encrypted copy, and gives the same bytes each time, so an upload can hash
// it first and send it after, or send it again.
type sealer struct {
	src    io.ReaderAt
	size   int64
	header []byte
	aead   cipher.AEAD
	pos    int64
	chunk  int64 // the chunk sealed in buf, or -1
	buf    []byte
	plain  []byte
}

func newSealer(src io.ReaderAt, size int64, k backupKey) (*sealer, error) {
	id, err := hex.DecodeString(k.ID)
	if err != nil || len(id) != 8 {
		return nil, errors.New("the backup key is not valid")
	}
	header := make([]byte, sealHeader)
	copy(header, sealMagic)
	copy(header[8:], id)
	if _, err := rand.Read(header[16:]); err != nil {
		return nil, err
	}
	aead, err := chunkCipher(k.Key, header[16:])
	if err != nil {
		return nil, err
	}
	return &sealer{src: src, size: size, header: header, aead: aead, chunk: -1, plain: make([]byte, sealChunk)}, nil
}

func (s *sealer) Size() int64 { return sealedSize(s.size) }

func (s *sealer) Read(p []byte) (int, error) {
	if s.pos >= s.Size() {
		return 0, io.EOF
	}
	if s.pos < sealHeader {
		n := copy(p, s.header[s.pos:])
		s.pos += int64(n)
		return n, nil
	}
	const sealed = sealChunk + sealTag
	n := (s.pos - sealHeader) / sealed
	if n != s.chunk {
		start := n * sealChunk
		plain := s.plain[:min(sealChunk, s.size-start)]
		if read, err := s.src.ReadAt(plain, start); read < len(plain) {
			if err == nil || errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF // the file shrank while it was copied
			}
			return 0, err
		}
		s.buf = s.aead.Seal(s.buf[:0], chunkNonce(n, n == sealChunks(s.size)-1), plain, s.header)
		s.chunk = n
	}
	c := copy(p, s.buf[s.pos-sealHeader-n*sealed:])
	s.pos += int64(c)
	return c, nil
}

func (s *sealer) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += s.pos
	case io.SeekEnd:
		offset += s.Size()
	default:
		return 0, errors.New("seek: invalid whence")
	}
	if offset < 0 {
		return 0, errors.New("seek: negative position")
	}
	s.pos = offset
	return offset, nil
}

// Whether data starts like an encrypted copy.
func isSealed(start []byte) bool { return bytes.HasPrefix(start, []byte(sealMagic)) }

type opener struct {
	src    *bufio.Reader
	header []byte
	aead   cipher.AEAD
	n      int64
	buf    []byte
	plain  []byte
	done   bool
}

// Open an encrypted copy with the key its header names. A missing key is a
// *missingKeyError, so a person can be asked for its recovery key.
func openSealed(r io.Reader, keyFor func(id string) []byte) (io.Reader, error) {
	src := bufio.NewReaderSize(r, sealChunk+sealTag+1)
	header := make([]byte, sealHeader)
	if _, err := io.ReadFull(src, header); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, errSealCut
		}
		return nil, err
	}
	if !isSealed(header) {
		return nil, errors.New("the copy is not encrypted the way OpenRDS encrypts copies")
	}
	id := hex.EncodeToString(header[8:16])
	key := keyFor(id)
	if key == nil {
		return nil, &missingKeyError{id}
	}
	aead, err := chunkCipher(key, header[16:])
	if err != nil {
		return nil, err
	}
	return &opener{src: src, header: header, aead: aead, buf: make([]byte, sealChunk+sealTag)}, nil
}

func (o *opener) Read(p []byte) (int, error) {
	for len(o.plain) == 0 {
		if o.done {
			return 0, io.EOF
		}
		if err := o.next(); err != nil {
			return 0, err
		}
	}
	n := copy(p, o.plain)
	o.plain = o.plain[n:]
	return n, nil
}

func (o *opener) next() error {
	n, err := io.ReadFull(o.src, o.buf)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return err
	}
	if n < sealTag {
		return errSealCut // the stream ended before its last chunk
	}
	last := n < len(o.buf)
	if !last {
		if _, err := o.src.Peek(1); errors.Is(err, io.EOF) {
			last = true
		} else if err != nil {
			return err
		}
	}
	plain, err := o.aead.Open(o.buf[:0], chunkNonce(o.n, last), o.buf[:n], o.header)
	if err != nil {
		return errSealDamaged
	}
	o.n++
	o.plain, o.done = plain, last
	return nil
}

// ---------- recovery keys

// Recovery keys read like ORK1-ABCDE-…: the key and a 2-byte checksum in
// base32, which has no 0, 1, 8 or 9 to mistake for letters.
var recoveryText = base32.StdEncoding.WithPadding(base32.NoPadding)

var errRecoveryKey = fail(400, "That isn’t a recovery key: it starts with ORK1- and has 11 groups of letters and digits. Paste it as you saved it.")

func recoveryKey(key []byte) string {
	sum := sha256.Sum256(key)
	text := recoveryText.EncodeToString(append(slices.Clone(key), sum[:2]...))
	var b strings.Builder
	b.WriteString("ORK1")
	for i := 0; i < len(text); i += 5 {
		b.WriteByte('-')
		b.WriteString(text[i:min(i+5, len(text))])
	}
	return b.String()
}

func parseRecoveryKey(s string) ([]byte, error) {
	s = strings.ToUpper(strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == '-' {
			return -1
		}
		return r
	}, s))
	s, ok := strings.CutPrefix(s, "ORK1")
	if !ok {
		return nil, errRecoveryKey
	}
	s = strings.NewReplacer("0", "O", "1", "I", "8", "B").Replace(s)
	raw, err := recoveryText.DecodeString(s)
	if err != nil || len(raw) != 34 {
		return nil, errRecoveryKey
	}
	key := raw[:32]
	if sum := sha256.Sum256(key); !bytes.Equal(sum[:2], raw[32:]) {
		return nil, fail(400, "That recovery key has a typo: its checksum doesn’t match. Paste it again as you saved it.")
	}
	return key, nil
}

// ---------- the keyring

// A key that seals or opens copies. Keys stay after encryption is turned
// off or the key is replaced, so this server can still open older copies.
type backupKey struct {
	ID      string    `json:"id"`
	Key     []byte    `json:"key"`
	Created time.Time `json:"createdAt"`
	Pasted  bool      `json:"pasted,omitempty"` // entered as a recovery key rather than made here
}

type keyring struct {
	Active string      `json:"active,omitempty"` // the key new copies are sealed with; empty: not encrypted
	Keys   []backupKey `json:"keys,omitempty"`
}

type keyState struct {
	mu sync.Mutex
}

// Kept apart from the storage settings, so disconnecting storage, which
// forgets its credentials, keeps the keys that open the copies.
func (m *manager) keyringPath() string { return filepath.Join(m.dir, "backup-keys.json") }

func (m *manager) readKeyring() (keyring, error) {
	m.keys.mu.Lock()
	defer m.keys.mu.Unlock()
	return m.loadKeyring()
}

func (m *manager) loadKeyring() (keyring, error) {
	var k keyring
	if err := readJSON(m.keyringPath(), &k); err != nil && !errors.Is(err, os.ErrNotExist) {
		return k, err
	}
	return k, nil
}

func (m *manager) changeKeyring(change func(*keyring) error) error {
	m.keys.mu.Lock()
	defer m.keys.mu.Unlock()
	k, err := m.loadKeyring()
	if err != nil {
		return err
	}
	if err := change(&k); err != nil {
		return err
	}
	return writeJSON(m.keyringPath(), k)
}

func (k keyring) find(id string) *backupKey {
	for i := range k.Keys {
		if k.Keys[i].ID == id {
			return &k.Keys[i]
		}
	}
	return nil
}

// The key new copies are sealed with, or nil when encryption is off.
func (m *manager) sealingKey() (*backupKey, error) {
	k, err := m.readKeyring()
	if err != nil || k.Active == "" {
		return nil, err
	}
	key := k.find(k.Active)
	if key == nil {
		return nil, errors.New("the backup encryption key is missing from backup-keys.json")
	}
	return key, nil
}

func (m *manager) keyFor(id string) []byte {
	k, err := m.readKeyring()
	if err != nil {
		return nil
	}
	if key := k.find(id); key != nil {
		return key.Key
	}
	return nil
}

// Add a key someone pasted as a recovery key, so copies it sealed open.
// A server that encrypts nothing yet, such as a new one taking over from a
// lost server, seals its copies with it from then on: otherwise the copies
// it imports would go back to storage unencrypted. activated says so.
func (m *manager) learnKey(key []byte) (activated bool, err error) {
	id := backupKeyID(key)
	err = m.changeKeyring(func(k *keyring) error {
		if k.find(id) == nil {
			k.Keys = append(k.Keys, backupKey{ID: id, Key: key, Created: time.Now().UTC(), Pasted: true})
		}
		if k.Active == "" {
			k.Active, activated = id, true
		}
		return nil
	})
	return activated, err
}

// Open what came from storage: encrypted copies with their key, others as
// they are. size is the object's size, or -1; the result's is the data's.
func (m *manager) openStored(body io.ReadCloser, size int64) (io.ReadCloser, int64, error) {
	peek := bufio.NewReaderSize(body, sealHeader)
	start, err := peek.Peek(len(sealMagic))
	if err != nil && !errors.Is(err, io.EOF) {
		body.Close()
		return nil, 0, err
	}
	if !isSealed(start) {
		return struct {
			io.Reader
			io.Closer
		}{peek, body}, size, nil
	}
	opened, err := openSealed(peek, m.keyFor)
	if err != nil {
		body.Close()
		return nil, 0, err
	}
	if size >= 0 {
		size = openedSize(size)
	}
	return struct {
		io.Reader
		io.Closer
	}{opened, body}, size, nil
}
