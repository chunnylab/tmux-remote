package tmuxremote

import (
	"crypto/hmac"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"strings"
	"sync"
	"time"
)

const (
	unlockUsage    = "ใช้แบบนี้: /unlock <รหัส 6 หลักจาก authenticator>"
	unlockWrong    = "รหัสไม่ถูกต้อง"
	unlockNoSecret = "ยังไม่ได้ตั้งค่า TOTP_SECRET ใน .env"
)

const (
	totpStep     = 30 * time.Second
	totpMaxWrong = 5
	totpLockFor  = 10 * time.Minute
)

// unlockState gates /say into panes that are not agent programs (a plain shell
// above all). The code is a TOTP value from the user's authenticator app, so a
// stolen Telegram account alone cannot unlock.
type unlockState struct {
	mu     sync.Mutex
	secret []byte

	until       time.Time // typing into non-agent panes is allowed until this instant
	wrong       int       // consecutive wrong codes
	lockedUntil time.Time // further attempts are refused until this instant
}

// authorize reports whether /say may type into a pane that runs prog.
func (u *unlockState) authorize(prog string, agents map[string]bool, now time.Time) (via string, ok bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if agents[prog] {
		return "agent", true
	}
	if now.Before(u.until) {
		return "unlock", true
	}
	return "", false
}

// tryUnlock consumes one authenticator code and returns the reply for Telegram.
func (u *unlockState) tryUnlock(code string, now time.Time, minutes int) string {
	code = strings.TrimSpace(code)
	u.mu.Lock()
	defer u.mu.Unlock()
	switch {
	case len(u.secret) == 0:
		return unlockNoSecret
	case len(code) != 6 || strings.Trim(code, "0123456789") != "":
		return unlockUsage
	case now.Before(u.lockedUntil):
		return fmt.Sprintf("พิมพ์รหัสผิดหลายครั้ง ลองใหม่ได้ใน %d นาที", int(totpLockFor.Minutes()))
	}
	// Accept the neighbouring steps so a phone with a slightly slow clock still works.
	for step := -1; step <= 1; step++ {
		want := totp(u.secret, now.Add(time.Duration(step)*totpStep))
		if subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			u.until = now.Add(time.Duration(minutes) * time.Minute)
			u.wrong = 0
			return unlockOK
		}
	}
	if u.wrong++; u.wrong >= totpMaxWrong {
		u.lockedUntil = now.Add(totpLockFor)
		u.wrong = 0
	}
	return unlockWrong
}

func (u *unlockState) lock() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.until = time.Time{}
}

const unlockOK = "ปลดล็อกแล้ว พิมพ์ลง terminal ได้ตามเวลาที่ตั้งไว้"

// totp returns the 6-digit RFC 6238 code (SHA1, 30 second steps) for secret at t.
func totp(secret []byte, t time.Time) string {
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(t.Unix()/int64(totpStep/time.Second)))
	mac := hmac.New(sha1.New, secret)
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	code := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", code%1e6)
}

// parseTOTPSecret decodes the Base32 key from .env, ignoring spaces and padding.
func parseTOTPSecret(v string) ([]byte, error) {
	if strings.TrimSpace(v) == "" {
		return nil, nil
	}
	v = strings.NewReplacer(" ", "", "-", "").Replace(strings.ToUpper(strings.TrimSpace(v)))
	v = strings.TrimRight(v, "=")
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(v)
	if err != nil {
		return nil, fmt.Errorf("TOTP_SECRET ไม่ใช่ Base32 ที่อ่านได้: %w", err)
	}
	if len(key) < 10 {
		return nil, fmt.Errorf("TOTP_SECRET สั้นเกินไป (ต้องยาวอย่างน้อย 16 ตัวอักษร)")
	}
	return key, nil
}
