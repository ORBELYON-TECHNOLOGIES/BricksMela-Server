// Package secure holds the cryptography: password hashing (Argon2id),
// field encryption (AES-256-GCM, SEC-08), keyed lookup hashes, random tokens,
// one-time codes and TOTP. No secret ever leaves this package in plain form
// except to the caller that asked for it.
package secure

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" // #nosec G505 -- RFC 6238 TOTP is defined over HMAC-SHA1; authenticator apps require it
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"runtime"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

// Passwords

// Argon2id parameters of AUTH-02: 64 MiB, 3 iterations, parallelism 2.
const (
	argonMemory  = 64 * 1024
	argonTime    = 3
	argonThreads = 2
	argonKeyLen  = 32
	argonSaltLen = 16
)

// argonSlots bounds the Argon2id computations running at once. Each takes
// 64 MiB for about a tenth of a second: without a bound, a burst of sign-ins
// or sign-ups from many addresses (which the per-address limits do not stop)
// would take memory without limit until the process is killed. Callers past
// the bound wait their turn, for at most argonMaxWait and only while their
// request is still alive.
var argonSlots = make(chan struct{}, max(2, runtime.GOMAXPROCS(0)))

// argonMaxWait is the longest a caller waits for a slot. A queue longer than
// this is a flood: answering "busy, try again" keeps the wait, and the
// goroutines parked in it, bounded.
var argonMaxWait = 5 * time.Second

// ErrBusy means every slot stayed taken for argonMaxWait. Nothing was
// computed and nothing is wrong with the password: the caller should be told
// to try again shortly.
var ErrBusy = errors.New("secure: password hashing is at capacity")

// argonMaxMemory is the most memory (in KiB) a stored hash may ask for: 16
// times today's setting leaves room to raise it, and a corrupt or planted
// hash cannot make one check take gigabytes.
const argonMaxMemory = 16 * argonMemory

// argonKey waits for a slot and computes the key. It gives up with ctx's
// error when the request ends first (a client that went away must not hold a
// place in the queue), and with ErrBusy after argonMaxWait.
func argonKey(ctx context.Context, password, salt []byte, passes, memory uint32, threads uint8, keyLen uint32) ([]byte, error) {
	wait := time.NewTimer(argonMaxWait)
	defer wait.Stop()
	select {
	case argonSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-wait.C:
		return nil, ErrBusy
	}
	defer func() { <-argonSlots }()
	return argon2.IDKey(password, salt, passes, memory, threads, keyLen), nil
}

// HashPassword returns a PHC-format Argon2id hash. The error is ErrBusy or
// ctx's when no slot came free in time.
func HashPassword(ctx context.Context, password string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key, err := argonKey(ctx, []byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		b64.EncodeToString(salt), b64.EncodeToString(key)), nil
}

var b64 = base64.RawStdEncoding

// dummyHash keeps the time of a sign-in with an unknown email equal to one
// with a wrong password, so timing does not reveal which emails exist.
var dummyHash, _ = HashPassword(context.Background(), "bricksmela-timing-equaliser")

// CheckPassword reports whether password matches hash. An empty hash still
// spends the same time and returns false. The error is ErrBusy or ctx's when
// no slot came free in time: the password was not checked, which is not the
// same as a wrong password and must not be counted as a failed attempt.
func CheckPassword(ctx context.Context, hash, password string) (bool, error) {
	if hash == "" {
		hash = dummyHash
		password += "\x00"
	}
	parts := strings.Split(hash, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false, nil
	}
	var m, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil || m == 0 || t == 0 || p == 0 ||
		m > argonMaxMemory || t > 16*argonTime {
		return false, nil
	}
	salt, saltErr := b64.DecodeString(parts[4])
	want, wantErr := b64.DecodeString(parts[5])
	if saltErr != nil || wantErr != nil || len(want) == 0 || len(want) > 1024 {
		return false, nil
	}
	got, err := argonKey(ctx, []byte(password), salt, t, m, p, uint32(len(want))) // #nosec G115 -- 1 to 1024 checked above
	if err != nil {
		return false, err
	}
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// Field encryption

// Cipher encrypts small fields (phone numbers, TOTP secrets) with
// AES-256-GCM. The key lives outside the database (SEC-08).
type Cipher struct {
	aead  cipher.AEAD
	index []byte
}

const cipherVersion byte = 1

// NewCipher builds a Cipher from a 32-byte encryption key and a separate
// 32-byte key for lookup hashes.
func NewCipher(fieldKey, indexKey []byte) (*Cipher, error) {
	if len(fieldKey) != 32 || len(indexKey) != 32 {
		return nil, errors.New("secure: keys must be 32 bytes")
	}
	block, err := aes.NewCipher(fieldKey)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Cipher{aead: aead, index: append([]byte(nil), indexKey...)}, nil
}

// Seal encrypts plain, binding it to context (for example "phone:<user id>")
// so a value copied to another row does not decrypt.
func (c *Cipher) Seal(plain, context string) []byte {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic("secure: no randomness: " + err.Error())
	}
	out := make([]byte, 0, 1+len(nonce)+len(plain)+c.aead.Overhead())
	out = append(out, cipherVersion)
	out = append(out, nonce...)
	return c.aead.Seal(out, nonce, []byte(plain), []byte(context))
}

// Open decrypts a value made by Seal with the same context.
func (c *Cipher) Open(sealed []byte, context string) (string, error) {
	n := c.aead.NonceSize()
	if len(sealed) < 1+n+c.aead.Overhead() || sealed[0] != cipherVersion {
		return "", errors.New("secure: bad sealed value")
	}
	plain, err := c.aead.Open(nil, sealed[1:1+n], sealed[1+n:], []byte(context))
	if err != nil {
		return "", errors.New("secure: cannot open sealed value")
	}
	return string(plain), nil
}

// Index is a keyed hash for finding an encrypted value (for example a banned
// number) without decrypting every row.
func (c *Cipher) Index(kind, value string) []byte {
	m := hmac.New(sha256.New, c.index)
	m.Write([]byte(kind))
	m.Write([]byte{0})
	m.Write([]byte(value))
	return m.Sum(nil)
}

// Tokens and codes

// Token returns n random bytes as unpadded base64url (refresh tokens are 32
// bytes = 256 bits, AUTH-05).
func Token(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("secure: no randomness: " + err.Error())
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// TokenHash is how tokens are stored: only their SHA-256.
func TokenHash(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// Code returns a uniformly random numeric code of the given length.
func Code(digits int) string {
	max := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(digits)), nil)
	n, err := rand.Int(rand.Reader, max)
	if err != nil {
		panic("secure: no randomness: " + err.Error())
	}
	return fmt.Sprintf("%0*d", digits, n)
}

// CodeHash binds a one-time code to what it is for, so a code for one
// purpose or address is useless for another.
func (c *Cipher) CodeHash(purpose, target, code string) []byte {
	return c.Index("otp:"+purpose+":"+target, code)
}

// Equal compares secrets in constant time.
func Equal(a, b []byte) bool { return subtle.ConstantTimeCompare(a, b) == 1 }

// TOTP (RFC 6238)

// NewTOTPSecret returns a random 160-bit secret in base32, for authenticator apps.
func NewTOTPSecret() string {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		panic("secure: no randomness: " + err.Error())
	}
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
}

// TOTPStep is the 30-second time step of t.
func TOTPStep(t time.Time) int64 { return t.Unix() / 30 }

// CheckTOTP verifies a 6-digit code within one step of now and returns the
// matched step, so the caller can refuse a code that was already used.
func CheckTOTP(secret, code string, now time.Time) (int64, bool) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.TrimSpace(secret)))
	if err != nil || len(code) != 6 {
		return 0, false
	}
	step := TOTPStep(now)
	for _, s := range []int64{step, step - 1, step + 1} {
		if subtle.ConstantTimeCompare([]byte(totpAt(key, s)), []byte(code)) == 1 {
			return s, true
		}
	}
	return 0, false
}

func totpAt(key []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(max(step, 0))) // #nosec G115 -- time steps since 1970 are never negative
	m := hmac.New(sha1.New, key)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := (binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff) % 1_000_000
	return fmt.Sprintf("%06d", v)
}

// TOTP is the code for secret at time t (for enrolment checks and tests).
func TOTP(secret string, t time.Time) string {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(strings.TrimSpace(secret)))
	if err != nil {
		return ""
	}
	return totpAt(key, TOTPStep(t))
}
