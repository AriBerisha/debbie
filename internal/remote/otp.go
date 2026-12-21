// Package remote serves the optional /rc view of a terminal session.
package remote

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"time"
)

// NewSecret returns a fresh 160-bit authenticator key for local enrollment.
func NewSecret() string {
	var key [20]byte
	rand.Read(key[:])
	return base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(key[:])
}

// EnrollmentURI uses the interoperable defaults of otpauth (SHA-1,
// 6 digits, 30 seconds). Only the terminal displays it.
func EnrollmentURI(secret string) string {
	return "otpauth://totp/debbie:rc?secret=" + secret + "&issuer=debbie"
}

// codeFor implements the time-based moving factor and dynamic truncation
// from RFC 6238 and RFC 4226. SHA-1 is used only as the HMAC in TOTP.
func codeFor(key []byte, step int64) string {
	mac := hmac.New(sha1.New, key)
	mac.Write(binary.BigEndian.AppendUint64(nil, uint64(step)))
	digest := mac.Sum(nil)
	n := binary.BigEndian.Uint32(digest[digest[len(digest)-1]&15:]) & 0x7fffffff
	return fmt.Sprintf("%06d", n%1000000)
}

// VerifyCode allows one time step of clock skew in either direction.
// A successful step cannot be used again.
func VerifyCode(secret, digits string, now time.Time, last int64) (int64, bool) {
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil || len(key) != 20 || len(digits) != 6 {
		return 0, false
	}
	t := now.Unix() / 30
	var match int64
	for step := t - 1; step <= t+1; step++ {
		if subtle.ConstantTimeCompare([]byte(codeFor(key, step)), []byte(digits)) == 1 {
			match = step
		}
	}
	return match, match > last
}
