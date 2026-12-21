package config

import (
	"encoding/base32"
	"errors"
	"net/url"
	"strconv"
	"strings"
)

// RemoteControl has no "enabled" setting. Only an interactive /rc can open
// a listener, and nothing here starts a program. Listen, Port and PublicURL
// are what the user chose the last time, which /rc shows again for them to
// confirm; the terminal writes them, so nobody has to.
type RemoteControl struct {
	Theme string `json:"theme,omitempty"`
	// Listen names the network interfaces ticked the last time, beside this
	// computer itself; ListenAll alone stands for every interface.
	Listen []string `json:"listen,omitempty"`
	// Port is the port of the last start, asked for again so that a tunnel
	// or proxy the user points at it keeps working.
	Port int `json:"port,omitempty"`
	// PublicURL is an HTTPS address of the user's own that leads to the
	// port, set with /rc url: pairing links are made for it.
	PublicURL string `json:"public_url,omitempty"`
	OTPSecret string `json:"otp_secret,omitempty"`
}

// ListenAll in RemoteControl.Listen stands for every interface.
const ListenAll = "*"

// RemoteOrigin allows just the root of a dedicated HTTPS origin. Fragments
// belong to pairing, and paths, credentials and queries aren't addresses.
func RemoteOrigin(raw string) (string, error) {
	bad := errors.New("use an HTTPS origin without credentials, path, query or fragment")
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.EscapedPath() != "" && u.EscapedPath() != "/" ||
		strings.ContainsAny(raw, "?#%") || strings.HasSuffix(u.Host, ":") {
		return "", bad
	}
	for _, c := range u.Host {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || strings.ContainsRune(".-:[]", c)) {
			return "", bad
		}
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", bad
		}
		if n == 443 {
			u.Host = strings.TrimSuffix(u.Host, ":"+port)
		}
	}
	return "https://" + strings.ToLower(u.Host), nil
}

func (rc RemoteControl) validate(v *validator) {
	switch rc.Theme {
	case "", "cozy", "dark", "plain":
	default:
		v.errorf("rc.theme", "choose cozy, dark or plain")
	}
	for _, name := range rc.Listen {
		if strings.TrimSpace(name) == "" || len(name) > 256 || strings.ContainsAny(name, "\x00\r\n") {
			v.errorf("rc.listen", "name network interfaces, or %q alone for all of them", ListenAll)
			break
		}
	}
	if rc.Port < 0 || rc.Port > 65535 {
		v.errorf("rc.port", "must be a port, 1 to 65535")
	}
	if rc.PublicURL != "" {
		if _, err := RemoteOrigin(rc.PublicURL); err != nil {
			v.errorf("rc.public_url", "%s", err)
		}
	}
	if rc.OTPSecret != "" {
		b, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(rc.OTPSecret)
		if err != nil || len(b) != 20 || len(rc.OTPSecret) != 32 {
			v.errorf("rc.otp_secret", "invalid authenticator key")
		}
	}
}
