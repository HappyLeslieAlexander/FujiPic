package auth

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"fujipic/internal/id"
)

func TestPasswordHashAndVerify(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$argon2id$") {
		t.Fatalf("hash format = %q", hash)
	}
	ok, err := VerifyPassword("correct horse battery staple", hash)
	if err != nil || !ok {
		t.Fatalf("verify = %v, %v", ok, err)
	}
	ok, err = VerifyPassword("wrong password", hash)
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Fatal("wrong password verified")
	}
	if _, err := VerifyPassword("x", "not-a-hash"); err == nil {
		t.Fatal("malformed hash accepted")
	}
}

func TestVerifyPasswordRejectsMalformedHashes(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(hash, "$")
	if len(parts) != 6 {
		t.Fatalf("unexpected hash format: %q", hash)
	}
	// An empty digest would otherwise make ConstantTimeCompare(empty, empty)
	// succeed for every password.
	mutations := map[string]string{
		"empty digest":    strings.Join(append(parts[:5:5], ""), "$"),
		"empty salt":      strings.Join([]string{parts[0], parts[1], parts[2], parts[3], "", parts[5]}, "$"),
		"wrong version":   strings.Replace(hash, "v=19", "v=18", 1),
		"zero memory":     strings.Replace(hash, "m=65536", "m=0", 1),
		"zero iterations": strings.Replace(hash, "t=3", "t=0", 1),
		"zero parallel":   strings.Replace(hash, "p=2", "p=0", 1),
	}
	for name, malformed := range mutations {
		if malformed == hash {
			t.Fatalf("%s mutation did not change the hash", name)
		}
		ok, err := VerifyPassword("correct horse battery staple", malformed)
		if err == nil || ok {
			t.Errorf("%s: VerifyPassword = %v, %v; want ErrInvalidHash", name, ok, err)
		}
	}
}

func TestNewToken(t *testing.T) {
	plain, hash, prefix := NewToken()
	if !strings.HasPrefix(plain, TokenPrefix) {
		t.Fatalf("token prefix = %q", plain)
	}
	if len(plain) < 40 {
		t.Fatalf("token too short: %d", len(plain))
	}
	if hash != id.Hash(plain) {
		t.Fatal("hash mismatch")
	}
	if !strings.HasPrefix(plain, prefix) || len(prefix) != 10 {
		t.Fatalf("display prefix = %q", prefix)
	}
	plain2, hash2, _ := NewToken()
	if plain == plain2 || hash == hash2 {
		t.Fatal("tokens are not unique")
	}
}

func TestNormalizeScopes(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"", "upload", true},
		{"upload", "upload", true},
		{"upload,read", "upload,read", true},
		{"read, upload", "read,upload", true},
		{"admin", "", false},
		{"upload,upload", "", false},
		{",", "", false},
	}
	for _, c := range cases {
		got, ok := NormalizeScopes(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("NormalizeScopes(%q) = %q,%v; want %q,%v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestHasScope(t *testing.T) {
	if !HasScope("upload,read,delete", "read") {
		t.Fatal("read scope not found")
	}
	if HasScope("upload,read", "delete") {
		t.Fatal("delete scope should be absent")
	}
	if HasScope("", "upload") {
		t.Fatal("empty scopes should not match")
	}
}

func TestValidPasswordLengthCountsCharacters(t *testing.T) {
	cases := []struct {
		password string
		want     bool
	}{
		{"123456789", false},
		{"1234567890", true},
		{"密码密码密码", false},    // 6 characters, 18 bytes
		{"密码密码密码密码密码", true}, // 10 characters, 30 bytes
		{strings.Repeat("a", 200), true},
		{strings.Repeat("a", 201), false},
		{strings.Repeat("密", 200), true},
		{strings.Repeat("密", 201), false},
	}
	for _, c := range cases {
		if got := ValidPasswordLength(c.password); got != c.want {
			t.Errorf("ValidPasswordLength(%q) = %v, want %v", c.password, got, c.want)
		}
	}
}

func TestVerifyPasswordStrictPHCParsing(t *testing.T) {
	hash, err := HashPassword("correct horse battery staple")
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(hash, "$")
	if len(parts) != 6 {
		t.Fatalf("unexpected hash format: %q", hash)
	}
	with := func(idx int, val string) string {
		cp := append([]string(nil), parts...)
		cp[idx] = val
		return strings.Join(cp, "$")
	}

	malformedCases := map[string]string{
		"non-empty prefix":         "x" + hash,
		"wrong algorithm":          with(1, "argon2i"),
		"too few parts":            strings.Join(parts[:5], "$"),
		"too many parts":           hash + "$extra",
		"version trailing chars":   with(2, "v=19foo"),
		"version whitespace":       with(2, "v= 19"),
		"version plus sign":        with(2, "v=+19"),
		"version leading zero":     with(2, "v=019"),
		"params extra field":       with(3, "m=65536,t=3,p=2,x=1"),
		"params trailing chars":    with(3, "m=65536,t=3,p=2foo"),
		"params whitespace":        with(3, "m= 65536,t=3,p=2"),
		"params plus sign":         with(3, "m=65536,t=+3,p=2"),
		"params leading zero":      with(3, "m=65536,t=3,p=02"),
		"salt embedded newline":    with(4, parts[4][:4]+"\n"+parts[4][4:]),
		"digest embedded carriage": with(5, parts[5][:4]+"\r"+parts[5][4:]),
		"salt padded":              with(4, parts[4]+"=="),
		// Non-zero trailing pad bits in a 16-byte base64 string (last char altered in unused bits)
		"salt non-canonical bits": func() string {
			last := parts[4][len(parts[4])-1]
			alt := byte('B')
			if last == 'B' {
				alt = 'C'
			}
			return with(4, parts[4][:len(parts[4])-1]+string(alt))
		}(),
	}
	for name, malformed := range malformedCases {
		ok, err := VerifyPassword("correct horse battery staple", malformed)
		if !errors.Is(err, ErrInvalidHash) || ok {
			t.Errorf("%s (%q): VerifyPassword = %v, %v; want false, ErrInvalidHash", name, malformed, ok, err)
		}
	}
}

func TestDummyVerifyLazyInitializationNotPoisoned(t *testing.T) {
	// Canceled context must fail at admission without poisoning dummyHashOnce.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := DummyVerifyContext(ctx, "password123"); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled DummyVerifyContext = %v, want context.Canceled", err)
	}

	// Busy passwordGate must return ErrBusy without poisoning dummyHashOnce.
	if err := passwordGate.Acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	errBusy := DummyVerify("password123")
	passwordGate.Release()
	if !errors.Is(errBusy, ErrBusy) {
		t.Fatalf("busy DummyVerify = %v, want ErrBusy", errBusy)
	}

	// Subsequent DummyVerify must succeed cleanly.
	if err := DummyVerify("password123"); err != nil {
		t.Fatalf("DummyVerify after canceled/busy = %v", err)
	}

	// Concurrent callers of dummyHashOnce and DummyVerify must be race-free.
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			encoded, err := dummyHashOnce()
			if err != nil {
				errs <- err
				return
			}
			if !strings.HasPrefix(encoded, "$argon2id$v=19$") {
				errs <- errors.New("unexpected dummy hash prefix: " + encoded)
			}
		}()
	}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := DummyVerify("password123"); err != nil && !errors.Is(err, ErrBusy) {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent dummy verify failed: %v", err)
	}
}

func TestPasswordExceedsMaxLength(t *testing.T) {
	cases := []struct {
		name     string
		password string
		want     bool
	}{
		{"empty", "", false},
		{"short", "abc", false},
		{"ascii 200", strings.Repeat("a", 200), false},
		{"ascii 201", strings.Repeat("a", 201), true},
		{"cjk 200 (600 bytes)", strings.Repeat("密", 200), false},
		{"cjk 201 (603 bytes)", strings.Repeat("密", 201), true},
		{"emoji 200 (800 bytes)", strings.Repeat("😀", 200), false},
		{"emoji 201 (804 bytes)", strings.Repeat("😀", 201), true},
		{"801 ascii bytes", strings.Repeat("x", 801), true},
	}
	for _, tc := range cases {
		if got := PasswordExceedsMaxLength(tc.password); got != tc.want {
			t.Errorf("%s: PasswordExceedsMaxLength = %v, want %v", tc.name, got, tc.want)
		}
	}
}
