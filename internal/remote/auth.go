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
	// IdleTimeout is how long a signed-in browser may go without a touch or
	// a key before its session ends and it takes a fresh code. Reading and
	// streaming don't count.
	IdleTimeout = 15 * time.Minute
	idleSeconds = int(IdleTimeout / time.Second)
	maxAttempts = 5
	maxWait     = 15 * time.Minute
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
	errClosed   = errors.New("Remote control is off.")
)

// limitError is how many minutes no code is taken.
type limitError int

func (e limitError) Error() string {
	return fmt.Sprintf("Too many wrong codes. Try again in %d min.", int(e))
}

// limiter slows down guessing: five wrong codes cost a minute, five more
// two, and so on up to maxWait, until a right one. It holds for everyone,
// since a network can hide who asks; so the wait stays short enough for the
// user to sit out what a stranger caused.
type limiter struct {
	failed, rounds int
	until          time.Time
}

func (l *limiter) wait(now time.Time) error {
	if left := l.until.Sub(now); left > 0 {
		return limitError((left + time.Minute - 1) / time.Minute)
	}
	return nil
}

func (l *limiter) wrong(now time.Time, err error) error {
	if l.failed++; l.failed < maxAttempts {
		return err
	}
	pause := min(maxWait, time.Minute<<min(l.rounds, 6))
	l.failed, l.rounds, l.until = 0, l.rounds+1, now.Add(pause)
	return l.wait(now)
}

// Only one browser is signed in at a time. A code from the authenticator
// starts a session, and it takes another once the session is over.
type access struct {
	mu           sync.Mutex
	secret, path string
	current      *grant
	timer        *time.Timer
	limit        limiter
	closed       bool
}

type grant struct {
	token   string
	expires time.Time
	done    chan struct{}
}

type login struct {
	Token string `json:"token"`
	Idle  int    `json:"idle"`
}

func (a *access) signIn(digits string, now time.Time) (login, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return login{}, errClosed
	}
	if err := a.limit.wait(now); err != nil {
		return login{}, err
	}
	if err := UseCode(a.path, a.secret, digits, now); err == errCode {
		return login{}, a.limit.wrong(now, err)
	} else if err != nil {
		return login{}, err
	}
	a.limit = limiter{}
	a.revoke()
	a.current = &grant{token: newToken(), expires: now.Add(IdleTimeout), done: make(chan struct{})}
	a.timer = time.AfterFunc(IdleTimeout, a.expire)
	return login{Token: a.current.token, Idle: idleSeconds}, nil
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

// signOut ends a session, unless another has taken its place.
func (a *access) signOut(g *grant) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if g == a.current {
		a.revoke()
	}
}

func (a *access) stop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.revoke()
	a.closed = true
}

func (a *access) signedIn() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.current != nil && !time.Now().Before(a.current.expires) {
		a.revoke()
	}
	return a.current != nil
}
