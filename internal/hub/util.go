package hub

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

const minute = int64(60_000)

// nowMs is the clock in milliseconds (tests move it).
var nowMs = func() int64 { return time.Now().UnixMilli() }

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func randBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func randHex(n int) string { return hex.EncodeToString(randBytes(n)) }

func sha256Sum(b []byte) [32]byte { return sha256.Sum256(b) }

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// AppError is an error meant for the person using the app; Data goes to the browser with it.
type AppError struct {
	Msg  string
	Data map[string]any
}

func (e *AppError) Error() string { return e.Msg }

func appErr(msg string) error { return &AppError{Msg: msg} }

// fatalError marks failures that retrying won't fix (the account must sign in again).
type fatalError struct{ error }

func isFatal(err error) bool {
	var f fatalError
	if errors.As(err, &f) {
		return true
	}
	var o *OAuthError
	return errors.As(err, &o) && o.Fatal
}

// clean drops control characters and trims, at most max characters.
func clean(s string, max int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 {
			return -1
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > max {
		s = string(r[:max])
	}
	return s
}

func truncate(s string, max int) string {
	if r := []rune(s); len(r) > max {
		return string(r[:max])
	}
	return s
}
