package tmuxremote

import (
	"testing"
	"time"
)

func TestTOTPKnownAnswer(t *testing.T) {
	// Secret and expected codes from RFC 6238 appendix B (SHA1, 30 second steps).
	secret := []byte("12345678901234567890")
	for unix, want := range map[int64]string{59: "287082", 1111111109: "081804"} {
		if got := totp(secret, time.Unix(unix, 0).UTC()); got != want {
			t.Fatalf("t=%d: got %s, want %s", unix, got, want)
		}
	}
}

func TestUnlockState(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	u := &unlockState{secret: []byte("12345678901234567890")}
	agents := map[string]bool{"claude": true}

	if _, ok := u.authorize("bash", agents, now); ok {
		t.Fatal("a shell must stay locked")
	}
	if _, ok := u.authorize("claude", agents, now); !ok {
		t.Fatal("an agent program never needs an unlock")
	}
	for _, bad := range []string{"", "12345", "abcdef", "1234567"} {
		if reply := u.tryUnlock(bad, now, 10); reply != unlockUsage {
			t.Fatalf("code %q: got %q", bad, reply)
		}
	}

	for i := 0; i < 4; i++ {
		code := wrongCode(u.secret, now)
		if reply := u.tryUnlock(code, now, 10); reply != unlockWrong {
			t.Fatalf("attempt %d: got %q", i+1, reply)
		}
		if _, ok := u.authorize("bash", agents, now); ok {
			t.Fatal("a wrong code must not unlock")
		}
	}
	// The fifth wrong code locks out further attempts, even with the right code.
	if reply := u.tryUnlock(wrongCode(u.secret, now), now, 10); reply != unlockWrong {
		t.Fatalf("fifth wrong code: got %q", reply)
	}
	right := totp(u.secret, now)
	if reply := u.tryUnlock(right, now, 10); reply == "" || reply == unlockOK {
		t.Fatalf("locked out account must refuse the right code, got %q", reply)
	}
	if _, ok := u.authorize("bash", agents, now.Add(9*time.Minute)); ok {
		t.Fatal("lockout must hold for 10 minutes")
	}

	afterLockout := now.Add(10 * time.Minute)
	if reply := u.tryUnlock(totp(u.secret, afterLockout.Add(-45*time.Second)), afterLockout, 10); reply != unlockOK {
		t.Fatalf("a code from the previous step must be accepted, got %q", reply)
	}
	if _, ok := u.authorize("bash", agents, afterLockout.Add(9*time.Minute)); !ok {
		t.Fatal("shell must be unlocked for 10 minutes")
	}
	if _, ok := u.authorize("bash", agents, afterLockout.Add(10*time.Minute)); ok {
		t.Fatal("unlock must expire")
	}

	u.tryUnlock(totp(u.secret, afterLockout), afterLockout, 10)
	u.lock()
	if _, ok := u.authorize("bash", agents, afterLockout.Add(time.Minute)); ok {
		t.Fatal("/lock must relock at once")
	}
}

func TestUnlockWithoutSecret(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	u := &unlockState{}
	if reply := u.tryUnlock("123456", now, 10); reply != unlockNoSecret {
		t.Fatalf("got %q", reply)
	}
}

// wrongCode returns a well-formed code that is not valid for secret at now.
func wrongCode(secret []byte, now time.Time) string {
	code := totp(secret, now)
	if code[0] == '0' {
		return "1" + code[1:]
	}
	return "0" + code[1:]
}

func TestParseTOTPSecret(t *testing.T) {
	// Base32 of "12345678901234567890".
	const key = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"
	if got, err := parseTOTPSecret(""); err != nil || got != nil {
		t.Fatalf("empty secret must disable /unlock, got %v %v", got, err)
	}
	for _, form := range []string{key, key + "=", "gezd gnbv gy3t qojq gezd gnbv gy3t qojq"} {
		if got, err := parseTOTPSecret(form); err != nil || string(got) != "12345678901234567890" {
			t.Fatalf("%q: got %d bytes, err %v", form, len(got), err)
		}
	}
	// Padding is optional and the length need not be a multiple of 8.
	if got, err := parseTOTPSecret(key[:26]); err != nil || len(got) != 16 {
		t.Fatalf("unpadded key: got %d bytes, err %v", len(got), err)
	}
	for _, bad := range []string{"not base32!!", "GEZDGNBV"} {
		if _, err := parseTOTPSecret(bad); err == nil {
			t.Fatalf("%q: want error", bad)
		}
	}
}
