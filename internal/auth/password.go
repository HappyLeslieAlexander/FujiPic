// Package auth implements password hashing and API token primitives.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"fujipic/internal/admission"

	"golang.org/x/crypto/argon2"
)

// Argon2id parameters. 64 MiB / 3 iterations is a reasonable 2026 default
// for a single-instance service with modest login volume.
const (
	argonMemory      = 64 * 1024
	argonIterations  = 3
	argonParallelism = 2
	argonKeyLen      = 32
	argonSaltLen     = 16
)

var ErrInvalidHash = errors.New("invalid password hash")
var ErrBusy = errors.New("password service busy")

// Shared by every hashing path, including dummy login, admin and CLI operations.
// Keep one computation (bounded memory), with four short-lived FIFO waiters.
var passwordGate = admission.New(4)

func acquirePassword(ctx context.Context) error {
	wait, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if err := passwordGate.Acquire(wait); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrBusy
	}
	return nil
}

// Password length limits are expressed in characters, matching the web UI
// and browser minlength/maxlength validation. Measuring bytes would let a
// short non-ASCII password pass the advertised ten-character minimum.
const (
	MinPasswordChars = 10
	MaxPasswordChars = 200
)

// ValidPasswordLength reports whether password contains between
// MinPasswordChars and MaxPasswordChars Unicode code points.
func ValidPasswordLength(password string) bool {
	if len(password) > MaxPasswordChars*utf8.UTFMax {
		return false
	}
	n := utf8.RuneCountInString(password)
	return n >= MinPasswordChars && n <= MaxPasswordChars
}

// PasswordExceedsMaxLength reports whether password exceeds MaxPasswordChars
// Unicode code points (or its maximum possible UTF-8 byte length).
func PasswordExceedsMaxLength(password string) bool {
	return len(password) > MaxPasswordChars*utf8.UTFMax || utf8.RuneCountInString(password) > MaxPasswordChars
}

// HashPassword returns a PHC-formatted Argon2id hash.
func HashPassword(password string) (string, error) {
	return HashPasswordContext(context.Background(), password)
}

func HashPasswordContext(ctx context.Context, password string) (string, error) {
	if err := acquirePassword(ctx); err != nil {
		return "", err
	}
	defer passwordGate.Release()
	return hashPassword(password)
}

func hashPassword(password string) (string, error) {
	salt := make([]byte, argonSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(password), salt, argonIterations, argonMemory, argonParallelism, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, argonMemory, argonIterations, argonParallelism,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(key)), nil
}

// VerifyPassword checks password against a PHC-formatted Argon2id hash.
func VerifyPassword(password, encoded string) (bool, error) {
	return VerifyPasswordContext(context.Background(), password, encoded)
}

func VerifyPasswordContext(ctx context.Context, password, encoded string) (bool, error) {
	if err := acquirePassword(ctx); err != nil {
		return false, err
	}
	defer passwordGate.Release()
	return verifyPassword(password, encoded)
}

func verifyPassword(password, encoded string) (bool, error) {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false, ErrInvalidHash
	}
	vStr, ok := strings.CutPrefix(parts[2], "v=")
	if !ok {
		return false, ErrInvalidHash
	}
	version, err := strconv.Atoi(vStr)
	if err != nil || version != argon2.Version || parts[2] != fmt.Sprintf("v=%d", version) {
		return false, ErrInvalidHash
	}
	paramParts := strings.Split(parts[3], ",")
	if len(paramParts) != 3 {
		return false, ErrInvalidHash
	}
	mStr, okM := strings.CutPrefix(paramParts[0], "m=")
	tStr, okT := strings.CutPrefix(paramParts[1], "t=")
	pStr, okP := strings.CutPrefix(paramParts[2], "p=")
	if !okM || !okT || !okP {
		return false, ErrInvalidHash
	}
	mVal, errM := strconv.ParseUint(mStr, 10, 32)
	tVal, errT := strconv.ParseUint(tStr, 10, 32)
	pVal, errP := strconv.ParseUint(pStr, 10, 8)
	if errM != nil || errT != nil || errP != nil {
		return false, ErrInvalidHash
	}
	memory := uint32(mVal)
	iterations := uint32(tVal)
	parallelism := uint8(pVal)
	if parts[3] != fmt.Sprintf("m=%d,t=%d,p=%d", memory, iterations, parallelism) {
		return false, ErrInvalidHash
	}
	// Reject degenerate or absurd parameters. Without these checks a
	// corrupted hash with an empty digest would verify any password, and a
	// huge memory/iteration value would turn login into a DoS primitive.
	if memory < 8 || memory > 256*1024 || iterations < 1 || iterations > 6 ||
		parallelism < 1 || parallelism > 16 {
		return false, ErrInvalidHash
	}
	salt, err := base64.RawStdEncoding.Strict().DecodeString(parts[4])
	if err != nil || base64.RawStdEncoding.EncodeToString(salt) != parts[4] {
		return false, ErrInvalidHash
	}
	want, err := base64.RawStdEncoding.Strict().DecodeString(parts[5])
	if err != nil || base64.RawStdEncoding.EncodeToString(want) != parts[5] {
		return false, ErrInvalidHash
	}
	if len(salt) < 8 || len(salt) > 64 || len(want) < 16 || len(want) > 64 {
		return false, ErrInvalidHash
	}
	got := argon2.IDKey([]byte(password), salt, iterations, memory, parallelism, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// dummyHashOnce lazily creates the dummy PHC hash used to keep login timing
// similar when the email is unknown. Callers must hold passwordGate before
// invoking dummyHashOnce so ErrBusy/context.Canceled cannot poison it.
var dummyHashOnce = sync.OnceValues(func() (string, error) {
	return hashPassword("fujipic-dummy-password-not-used")
})

// DummyVerify burns approximately the same CPU as a real verification.
func DummyVerify(password string) error {
	return DummyVerifyContext(context.Background(), password)
}

func DummyVerifyContext(ctx context.Context, password string) error {
	if err := acquirePassword(ctx); err != nil {
		return err
	}
	defer passwordGate.Release()
	encoded, err := dummyHashOnce()
	if err != nil {
		return err
	}
	_, err = verifyPassword(password, encoded)
	return err
}

// HasScope reports whether a comma-separated scope list contains scope.
func HasScope(scopes, scope string) bool {
	for _, s := range strings.Split(scopes, ",") {
		if strings.TrimSpace(s) == scope {
			return true
		}
	}
	return false
}
