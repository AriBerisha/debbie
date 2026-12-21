package tools

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// maxFileSize bounds the files that file tools read whole.
const maxFileSize = 20 << 20

// FileTracker remembers what each file looked like when the model last read
// or wrote it, so an edit can refuse to work from a stale view (SPEC §8.2).
type FileTracker struct {
	mu   sync.Mutex
	seen map[string][sha256.Size]byte
}

func NewFileTracker() *FileTracker { return &FileTracker{seen: map[string][sha256.Size]byte{}} }

func trackKey(path string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(path)
	}
	return path
}

// Record notes that the model has seen data as the content of path.
func (t *FileTracker) Record(path string, data []byte) {
	sum := sha256.Sum256(data)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.seen[trackKey(path)] = sum
}

// checkContent returns an error when data, the bytes the preview was built
// from, isn't what the model last saw as the content of path: concurrent
// changes can keep both the size and the modification time. A file the
// model has never seen passes. So does nil, a file that isn't there: one
// that was deleted or moved since is free to be created again.
func (t *FileTracker) checkContent(path, shown string, data []byte) error {
	if data == nil {
		return nil
	}
	t.mu.Lock()
	sum, ok := t.seen[trackKey(path)]
	t.mu.Unlock()
	if ok && sha256.Sum256(data) != sum {
		return fmt.Errorf("%s has changed since you last read it; read it again before changing it", shown)
	}
	return nil
}

// textFile is a file's text with its encoding details set apart, so it can
// be written back the way it was.
type textFile struct {
	text  string // without a byte order mark, with LF line endings
	bom   bool
	crlf  bool   // every line ends in CRLF
	mixed []bool // in a file with both kinds: whether each line ends in CRLF
}

var utf8BOM = []byte("\xef\xbb\xbf")

func decodeText(data []byte) textFile {
	f := textFile{}
	if bytes.HasPrefix(data, utf8BOM) {
		f.bom, data = true, data[len(utf8BOM):]
	}
	f.text = strings.ReplaceAll(string(data), "\r\n", "\n")
	switch crlf := bytes.Count(data, []byte("\r\n")); crlf {
	case 0:
	case bytes.Count(data, []byte("\n")):
		f.crlf = true
	default:
		for _, line := range bytes.SplitAfter(data, []byte("\n")) {
			f.mixed = append(f.mixed, bytes.HasSuffix(line, []byte("\r\n")))
		}
		// What follows the last newline has no ending yet: one it gets later
		// is as the line's before it.
		f.mixed[len(f.mixed)-1] = f.mixed[len(f.mixed)-2]
	}
	return f
}

// encode turns text, with LF line endings, into file content with the
// file's line endings and byte order mark.
func (f textFile) encode(text string) []byte {
	switch {
	case f.crlf:
		text = strings.ReplaceAll(text, "\n", "\r\n")
	case f.mixed != nil:
		text = f.mixedEndings(text)
	}
	if f.bom {
		return append(append([]byte(nil), utf8BOM...), text...)
	}
	return []byte(text)
}

// mixedEndings gives text the line endings of a file that has both kinds: a
// line that was there keeps its own, and a new one takes that of the line it
// replaces, or of the one before it. So a change touches no other line.
func (f textFile) mixedEndings(text string) string {
	was, _ := splitLines(f.text)
	now, open := splitLines(text)
	var b strings.Builder
	var gone []bool // the endings of the lines a change took away, for those it puts there
	line, written, crlf := 0, 0, f.mixed[0]
	for _, op := range diffLines(was, now) {
		switch op.kind {
		case '-':
			gone = append(gone, f.mixed[line])
			line++
			continue
		case '+':
			if len(gone) > 0 {
				crlf, gone = gone[0], gone[1:]
			}
		default:
			crlf, gone = f.mixed[line], nil
			line++
		}
		b.WriteString(op.text)
		if written++; written == len(now) && open {
			break // the last line has no newline
		}
		if crlf {
			b.WriteByte('\r')
		}
		b.WriteByte('\n')
	}
	return b.String()
}

// specialFile is what a path may be besides a file, a folder or a link: a
// pipe, a socket or a device, which reading may wait on forever.
const specialFile = fs.ModeNamedPipe | fs.ModeSocket | fs.ModeDevice | fs.ModeCharDevice

// isBinary reports whether data looks binary: a NUL byte in its first 8 KB.
func isBinary(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0
}

// readText reads a text file for a tool.
func readText(path, shown string) (textFile, []byte, error) {
	fi, err := os.Stat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return textFile{}, nil, fmt.Errorf("%s does not exist", shown)
	case err != nil:
		return textFile{}, nil, err
	case fi.IsDir():
		return textFile{}, nil, fmt.Errorf("%s is a directory; use list_directory", shown)
	case fi.Mode()&specialFile != 0:
		return textFile{}, nil, fmt.Errorf("%s is not a file but a pipe, a socket or a device", shown)
	case fi.Size() > maxFileSize:
		return textFile{}, nil, fmt.Errorf("%s is too large (%s); search it with grep instead", shown, sizeText(fi.Size()))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return textFile{}, nil, err
	}
	if isBinary(data) {
		return textFile{}, nil, fmt.Errorf("%s is a binary file (%s) and can't be shown as text", shown, sizeText(int64(len(data))))
	}
	return decodeText(data), data, nil
}

// writeFile writes data to path, creating parent directories, and keeps an
// existing file's permissions.
func writeFile(path string, data []byte) error {
	mode := fs.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, mode)
}

func sizeText(n int64) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d bytes", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(n)/1024)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1024*1024))
}

// countLines counts the lines of a text, a last line without a newline
// included.
func countLines(text string) int {
	if text == "" {
		return 0
	}
	n := strings.Count(text, "\n")
	if !strings.HasSuffix(text, "\n") {
		n++
	}
	return n
}
