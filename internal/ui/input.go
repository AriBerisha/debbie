package ui

import (
	"bufio"
	"io"
	"strings"
	"sync"
	"time"
)

// lineReader reads lines in the background, so the chat can react to
// Ctrl+C while a read is pending. It reads a line only when asked, once
// the prompt is drawn: the Windows console remembers where a read started
// and redraws the line being typed from there, for editing and history.
//
// A read in flight takes every key typed, up to an Enter. Left in flight
// with nobody waiting for its line, it would take the keys meant for
// whatever reads the console next, one key at a time, so the fullscreen UI
// would sit frozen and see neither typing nor Ctrl+C; and its line would
// answer a later question. release ends such a read.
type lineReader struct {
	ask     chan struct{}
	results chan string // closed when the input ends
	// interruptEndsRead is true where Ctrl+C ends a pending read, in the
	// Windows console; elsewhere the read carries on.
	interruptEndsRead bool
	// end ends a read in flight as Enter would, where the console lets the
	// program type keys into its input (Windows); nil elsewhere.
	end func() error

	mu      sync.Mutex
	pending bool // a line was asked for and hasn't been received
	asked   int  // reads asked for
	ended   int  // reads that ended, with a line or without
	drop    bool // the read in flight was released: its line goes nowhere
}

// newLineReader starts reading r. interrupted, if not nil, is asked whether
// an end of input was really a Ctrl+C: on Windows, Ctrl+C ends a pending
// console read as if the input had ended. end, if not nil, ends a read in
// flight as Enter would.
func newLineReader(r io.Reader, interrupted func() bool, end func() error) *lineReader {
	lr := &lineReader{ask: make(chan struct{}, 1), results: make(chan string), interruptEndsRead: interrupted != nil, end: end}
	go func() {
		defer close(lr.results)
		br := bufio.NewReader(r)
		for range lr.ask {
			s, err := br.ReadString('\n')
			lr.mu.Lock()
			lr.ended++
			dropped := lr.drop
			lr.drop = false
			lr.mu.Unlock()
			if dropped {
				if err != nil && err != io.EOF {
					return
				}
				continue // released: what it read is nobody's
			}
			if s != "" {
				lr.results <- strings.TrimRight(s, "\r\n")
				continue
			}
			if err == io.EOF && interrupted != nil && interrupted() {
				continue // the reader asks again once it has redrawn its prompt
			}
			if err != nil {
				return
			}
		}
	}()
	return lr
}

// next asks for a line, unless one is already on its way, and returns the
// channel it arrives on. Whoever receives from it calls received; whoever
// stops waiting for it without a line calls interrupted, or release before
// the console's keys are read one at a time.
func (lr *lineReader) next() <-chan string {
	lr.mu.Lock()
	defer lr.mu.Unlock()
	if !lr.pending {
		lr.pending = true
		if lr.drop && lr.asked > lr.ended {
			lr.drop = false // a released read still in flight: its line answers this question
			return lr.results
		}
		select {
		case lr.ask <- struct{}{}:
			lr.asked++
		default: // already asked
		}
	}
	return lr.results
}

// received notes that the line asked for has arrived.
func (lr *lineReader) received() {
	lr.mu.Lock()
	lr.pending = false
	lr.mu.Unlock()
}

// interrupted notes a Ctrl+C, which ends a pending read in the Windows
// console.
func (lr *lineReader) interrupted() {
	if lr.interruptEndsRead {
		lr.mu.Lock()
		lr.pending = false
		lr.mu.Unlock()
	}
}

// release ends any read that nobody waits for any more, before something
// else reads the console's keys one at a time; its line goes nowhere. A
// read that a Ctrl+C has just ended in the Windows console comes back by
// itself; one still in flight there is ended as Enter would end it.
// Elsewhere it ends once the terminal leaves line mode.
func (lr *lineReader) release() {
	lr.mu.Lock()
	lr.pending = false
	select {
	case <-lr.ask: // asked for, but not begun
		lr.asked--
	default:
	}
	lr.mu.Unlock()
	defer func() {
		select {
		case <-lr.results: // a line typed for a question that is gone
		default:
		}
	}()
	wait := time.Duration(0)
	if lr.interruptEndsRead {
		wait = 300 * time.Millisecond // as long as interrupted() waits for the signal, and then some
	}
	if lr.settle(wait) {
		return
	}
	lr.mu.Lock()
	lr.drop = lr.asked > lr.ended
	inFlight := lr.drop
	lr.mu.Unlock()
	if inFlight && lr.end != nil && lr.end() == nil {
		lr.settle(time.Second)
	}
}

// settle waits up to d for every read asked for to end, and reports
// whether they did.
func (lr *lineReader) settle(d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		lr.mu.Lock()
		idle := lr.asked == lr.ended
		lr.mu.Unlock()
		if idle || !time.Now().Before(deadline) {
			return idle
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// assembler joins input lines into messages. A line ending in a backslash
// continues on the next line, and the lines between two lines of """ form
// one message as they are.
type assembler struct {
	lines []string
	block bool
}

// add takes the next line and returns the message once it is complete.
func (a *assembler) add(line string) (msg string, done bool) {
	isQuotes := strings.TrimSpace(line) == `"""`
	switch {
	case a.block && isQuotes:
		a.block = false
		return a.take(), true
	case a.block:
		a.lines = append(a.lines, line)
		return "", false
	case isQuotes && len(a.lines) == 0:
		a.block = true
		return "", false
	case strings.HasSuffix(line, `\`):
		a.lines = append(a.lines, strings.TrimSuffix(line, `\`))
		return "", false
	}
	a.lines = append(a.lines, line)
	return a.take(), true
}

// continuing reports whether a message has been started but not finished.
func (a *assembler) continuing() bool { return a.block || len(a.lines) > 0 }

func (a *assembler) reset() {
	a.lines, a.block = a.lines[:0], false
}

func (a *assembler) take() string {
	msg := strings.Join(a.lines, "\n")
	a.lines = a.lines[:0]
	return msg
}
