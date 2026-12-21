package remote

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// IdleTimeout is how long a paired browser may go without a touch or a
	// key before it locks. Reading and streaming don't count. A browser
	// paired by a link alone then needs a new link from the terminal, so
	// this is long enough to put the phone down and come back to it.
	IdleTimeout  = 15 * time.Minute
	linkLifetime = 5 * time.Minute
	maxAttempts  = 5
)

func newToken() string {
	var b [32]byte
	rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func equalToken(a, b string) bool {
	return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// UseCode claims a time step atomically across debbie processes, including
// restarts. Each marker is empty. Only markers too old for the skew window
// of this key are removed. The authenticator itself lives in the private config.
func UseCode(path, secret, digits string, now time.Time) error {
	step, ok := VerifyCode(secret, digits, now, 0)
	if !ok {
		return errCode
	}
	dir := filepath.Dir(path)
	key := sha256.Sum256([]byte(secret))
	prefix := fmt.Sprintf(".rc-otp-%x-", key[:8])
	name := filepath.Join(dir, prefix+strconv.FormatInt(step, 10))
	if path == "" || os.MkdirAll(dir, 0700) != nil {
		return errSaveCode
	}
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		return errCode
	}
	if err != nil {
		return errSaveCode
	}
	file.Close()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if suffix, ok := strings.CutPrefix(e.Name(), prefix); ok && e.Type().IsRegular() {
			if n, err := strconv.ParseInt(suffix, 10, 64); err == nil && n < now.Unix()/30-1 {
				os.Remove(filepath.Join(dir, e.Name()))
			}
		}
	}
	return nil
}

var (
	errCode     = errors.New("Invalid or already used code. Try a fresh six-digit code.")
	errSaveCode = errors.New("Couldn't record use of the code. Check the config directory permissions.")
	errLink     = errors.New("Link invalid or expired. Open a new link from /rc in your terminal.")
	errLimited  = errors.New("Too many attempts. Wait a minute and try a fresh code.")
)

// Only one device controls a session at a time. A pairing link can be
// exchanged once. An unlock ticket requires another OTP and never grants
// access to a read, a stream or an action by itself.
type access struct {
	mu           sync.Mutex
	secret, path string
	link         string
	linkUntil    time.Time
	unlock       string
	current      *grant
	timer        *time.Timer
	failed       int
	blockedUntil time.Time
	closed       bool
}

type grant struct {
	token   string
	expires time.Time
	done    chan struct{}
}

type login struct {
	Token  string `json:"token,omitempty"`
	Unlock string `json:"unlock,omitempty"`
	OTP    bool   `json:"otp"`
	Idle   int    `json:"idle,omitempty"`
}

func (a *access) issue() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return ""
	}
	a.link = newToken()
	a.linkUntil = time.Now().Add(linkLifetime)
	return a.link
}

func (a *access) pair(ticket, digits string, now time.Time) (login, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current != nil && !now.Before(a.current.expires) {
		a.revoke()
	}
	fromLink := equalToken(a.link, ticket) && now.Before(a.linkUntil)
	if a.closed || !fromLink && !(a.current == nil && equalToken(a.unlock, ticket)) {
		return login{}, errLink
	}
	if a.secret != "" {
		if now.Before(a.blockedUntil) {
			return login{}, errLimited
		}
		if digits == "" {
			return login{OTP: true}, nil
		}
		if err := UseCode(a.path, a.secret, digits, now); err != nil {
			a.failed++
			if a.failed >= maxAttempts {
				a.failed = 0
				a.blockedUntil = now.Add(time.Minute)
				return login{}, errLimited
			}
			return login{}, err
		}
		a.failed = 0
		a.unlock = newToken()
	}
	a.revoke()
	a.link = ""
	a.current = &grant{token: newToken(), expires: now.Add(IdleTimeout), done: make(chan struct{})}
	a.timer = time.AfterFunc(IdleTimeout, a.expire)
	return login{Token: a.current.token, Unlock: a.unlock, OTP: a.secret != "", Idle: int(IdleTimeout / time.Second)}, nil
}

// revoke, with mu held, also wakes every open event stream.
func (a *access) revoke() {
	if a.current != nil {
		a.timer.Stop()
		close(a.current.done)
		a.current = nil
	}
}

func (a *access) expire() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current != nil && !time.Now().Before(a.current.expires) {
		a.revoke()
	}
}

func (a *access) check(token string, touch bool) *grant {
	a.mu.Lock()
	defer a.mu.Unlock()
	g := a.current
	if g == nil || !equalToken(token, g.token) {
		return nil
	}
	now := time.Now()
	if !now.Before(g.expires) {
		a.revoke()
		return nil
	}
	if touch {
		g.expires = now.Add(IdleTimeout)
		a.timer.Reset(IdleTimeout)
	}
	return g
}

func (a *access) lock(g *grant, forget bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if g == a.current {
		a.revoke()
		if forget {
			a.unlock = ""
		}
	}
}

func (a *access) stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.revoke()
	a.link, a.unlock, a.closed = "", "", true
}

func (a *access) status() (paired, link bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if a.current != nil && !now.Before(a.current.expires) {
		a.revoke()
	}
	if !now.Before(a.linkUntil) {
		a.link = ""
	}
	return a.current != nil, a.link != ""
}
