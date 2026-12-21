package tools

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"debbie/internal/config"
)

// SharedFiles is the read-only, filtered view used for /rc browsing,
// thumbnails, downloads and attachments. It never calls a tool or asks
// for an outside-workspace exception. Root enforces containment on open,
// including if the directory tree changes after it was listed.
type SharedFiles struct {
	root       *os.Root
	workspace  *Workspace
	dir        string // relative to the original root, so parent ignore rules still apply
	configPath string
	redactor   *config.Redactor
}

func (w *Workspace) Share(configPath string, redactor *config.Redactor) (*SharedFiles, error) {
	root, err := os.OpenRoot(w.root)
	if err != nil {
		return nil, err
	}
	return &SharedFiles{root: root, workspace: w, configPath: configPath, redactor: redactor}, nil
}

func (s *SharedFiles) Close() error { return s.root.Close() }

// Project selects a visible directory below the original project. Sessions
// borrow the original handle, which is closed only by the listener owner.
// Validate before joining so that ".." can't be normalized into a sibling.
func (s *SharedFiles) Project(dir string) (*Workspace, *SharedFiles, error) {
	if dir == "" {
		dir = "."
	}
	if s.dir != "" {
		return nil, nil, ErrUnavailable
	}
	fi, _, err := s.check(dir, true)
	if err != nil {
		return nil, nil, err
	}
	abs, inside, err := s.workspace.Resolve(dir)
	if err != nil || !inside || s.workspace.Rel(abs) != dir {
		return nil, nil, ErrUnavailable
	}
	if dir != "." {
		info, err := os.Stat(abs)
		if err != nil || !os.SameFile(fi, info) {
			return nil, nil, ErrUnavailable
		}
	}
	w := *s.workspace
	w.root, w.confined = abs, true
	view := *s
	view.dir = dir
	return &w, &view, nil
}

func (s *SharedFiles) qualify(rel string) (string, error) {
	if !fs.ValidPath(rel) || strings.ContainsAny(rel, "\\:") {
		return "", ErrUnavailable
	}
	return path.Join(s.dir, rel), nil
}

const (
	MaxSharedSize    = 16 << 20
	maxSharedPixels  = 16 << 20
	maxSharedEntries = 500
)

var (
	ErrUnavailable = errors.New("file not available for remote access")
	ErrSharedSize  = errors.New("file exceeds the remote size limit")
)

type SharedEntry struct {
	Name string `json:"name"`
	Dir  bool   `json:"dir,omitempty"`
	Size int64  `json:"size"`
}

type SharedDirectory struct {
	Entries   []SharedEntry `json:"entries"`
	Truncated bool          `json:"truncated"`
}

func (s *SharedFiles) hidden(name string) bool {
	if name == "" || name[0] == '.' || !utf8.ValidString(name) || strings.ContainsAny(name, "\\:/") ||
		strings.TrimSpace(name) != name || checkPathSyntax(name) != nil ||
		strings.IndexFunc(name, unicode.IsControl) != -1 || s.redactor.Contains([]byte(name)) {
		return true
	}
	lower := strings.ToLower(name)
	switch lower {
	case "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", "credentials", "credentials.json", "secrets.json", "node_modules", "__pycache__":
		return true
	}
	switch path.Ext(lower) {
	case ".key", ".pem", ".p12", ".pfx", ".jks", ".keystore", ".kdbx", ".env":
		return true
	}
	return false
}

// Load only small, regular ignore files, through the same rooted handle.
// An oversized ignore file must not make ignored files available.
func (s *SharedFiles) rules(dir string) ([]ignoreRule, error) {
	name := path.Join(dir, ".gitignore")
	fi, err := s.root.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 1<<20 {
		return nil, ErrUnavailable
	}
	f, err := s.root.Open(name)
	if err != nil {
		return nil, ErrUnavailable
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return nil, ErrUnavailable
	}
	return parseIgnore(data, dir), nil
}

// check validates every component even for a direct request that never
// listed the directory. No links, junctions, dotfiles or special files.
func (s *SharedFiles) check(rel string, dir bool) (fs.FileInfo, []ignoreRule, error) {
	if len(rel) > 4096 || !fs.ValidPath(rel) || strings.Count(rel, "/") > 100 {
		return nil, nil, ErrUnavailable
	}
	var rules []ignoreRule
	var fi fs.FileInfo
	base := ""
	if rel != "." {
		for _, part := range strings.Split(rel, "/") {
			if s.hidden(part) {
				return nil, nil, ErrUnavailable
			}
			newRules, err := s.rules(base)
			if err != nil {
				return nil, nil, err
			}
			rules = append(rules, newRules...)
			base = path.Join(base, part)
			fi, err = s.root.Lstat(base)
			if err != nil || (!fi.IsDir() && !fi.Mode().IsRegular()) ||
				ignored(rules, base, fi.IsDir(), s.workspace.fold) {
				return nil, nil, ErrUnavailable
			}
		}
		// Resolve Windows short names as well as the path as written.
		if s.workspace.fold {
			abs, inside, err := s.workspace.Resolve(rel)
			if err != nil || !inside || !strings.EqualFold(s.workspace.Rel(abs), rel) {
				return nil, nil, ErrUnavailable
			}
		}
		if fi.IsDir() != dir || s.private(fi) {
			return nil, nil, ErrUnavailable
		}
	} else if !dir {
		return nil, nil, ErrUnavailable
	}
	if dir {
		last, err := s.rules(base)
		if err != nil {
			return nil, nil, err
		}
		rules = append(rules, last...)
	}
	return fi, rules, nil
}

func (s *SharedFiles) private(info fs.FileInfo) bool {
	if s.configPath == "" {
		return false
	}
	file, err := os.Stat(s.configPath)
	return err == nil && os.SameFile(info, file)
}

func (s *SharedFiles) List(ctx context.Context, dir, filter string) (SharedDirectory, error) {
	return s.list(ctx, dir, filter, false)
}

// Folders is the project picker. Skip files before applying the page
// limit so a directory full of files cannot hide a selectable subfolder.
func (s *SharedFiles) Folders(ctx context.Context, dir, filter string) (SharedDirectory, error) {
	return s.list(ctx, dir, filter, true)
}

func (s *SharedFiles) list(ctx context.Context, dir, filter string, foldersOnly bool) (SharedDirectory, error) {
	var listing SharedDirectory
	if dir == "" {
		dir = "."
	}
	dir, err := s.qualify(dir)
	if err != nil {
		return listing, err
	}
	_, rules, err := s.check(dir, true)
	if err != nil {
		return listing, err
	}
	f, err := s.root.Open(dir)
	if err != nil {
		return listing, ErrUnavailable
	}
	defer f.Close()
	filter = strings.ToLower(filter)
	var private fs.FileInfo
	if s.configPath != "" {
		private, _ = os.Stat(s.configPath)
	}
	for count := 0; count < maxWalkEntries; count += 128 {
		if ctx.Err() != nil {
			return listing, ctx.Err()
		}
		batch, err := f.ReadDir(128)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return listing, ErrUnavailable
		}
		for _, d := range batch {
			if foldersOnly && !d.IsDir() || !strings.Contains(strings.ToLower(d.Name()), filter) || s.hidden(d.Name()) ||
				ignored(rules, path.Join(dir, d.Name()), d.IsDir(), s.workspace.fold) {
				continue
			}
			info, err := d.Info()
			if err != nil || !info.IsDir() && !info.Mode().IsRegular() || private != nil && os.SameFile(info, private) {
				continue
			}
			if len(listing.Entries) >= maxSharedEntries {
				listing.Truncated = true
				break
			}
			listing.Entries = append(listing.Entries, SharedEntry{Name: d.Name(), Dir: d.IsDir(), Size: info.Size()})
		}
		if listing.Truncated {
			break
		}
	}
	slices.SortFunc(listing.Entries, func(a, b SharedEntry) int {
		if a.Dir != b.Dir {
			if a.Dir {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return listing, nil
}

// Read returns a checked file as bytes. No archive expansion, text/html,
// executable MIME types, or unbounded reads. Thumbnails decode just the
// first frame. WebP is size-checked and scaled by the browser.
func (s *SharedFiles) Read(rel string, thumb bool) ([]byte, string, error) {
	if thumb {
		return s.read(rel, 192)
	}
	return s.read(rel, 0)
}

// Cover uses a larger but still bounded thumbnail in the transcript.
func (s *SharedFiles) Cover(rel string) ([]byte, string, error) { return s.read(rel, 864) }

func (s *SharedFiles) read(rel string, edgeLimit int) ([]byte, string, error) {
	rel, err := s.qualify(rel)
	if err != nil {
		return nil, "", err
	}
	info, _, err := s.check(rel, false)
	if err != nil {
		return nil, "", err
	}
	if info.Size() > MaxSharedSize {
		return nil, "", ErrSharedSize
	}
	f, err := s.root.Open(filepath.FromSlash(rel))
	if err != nil {
		return nil, "", ErrUnavailable
	}
	defer f.Close()
	if actual, err := f.Stat(); err != nil || !actual.Mode().IsRegular() || !os.SameFile(info, actual) {
		return nil, "", ErrUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxSharedSize+1))
	if err != nil || len(data) > MaxSharedSize || s.redactor.Contains(data) {
		return nil, "", ErrUnavailable
	}
	media := imageType(data)
	if media == "" {
		if edgeLimit > 0 {
			return nil, "", ErrUnavailable
		}
		if !isBinary(data) && utf8.Valid(data) {
			return data, "text/plain; charset=utf-8", nil
		}
		return data, "application/octet-stream", nil
	}
	if media == "image/webp" {
		if _, _, err := checkWebP(data); err != nil {
			return nil, "", ErrUnavailable
		}
		return data, media, nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > maxSharedPixels/cfg.Height {
		return nil, "", ErrUnavailable
	}
	if edgeLimit == 0 {
		return data, media, nil
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", ErrUnavailable
	}
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	if edge := max(w, h); edge > edgeLimit {
		w, h = max(1, w*edgeLimit/edge), max(1, h*edgeLimit/edge)
	}
	var out bytes.Buffer
	if jpeg.Encode(&out, scaleImage(src, w, h), &jpeg.Options{Quality: 82}) != nil { // over white, also at its own size
		return nil, "", ErrUnavailable
	}
	return out.Bytes(), "image/jpeg", nil
}

func (s *SharedFiles) Attach(rel string) (Attachment, error) {
	data, media, err := s.Read(rel, false)
	if err != nil {
		return Attachment{}, err
	}
	if strings.HasPrefix(media, "image/") {
		return Attachment{Path: rel, Text: "[Image in the workspace. Call read_file on it if you can see images.]"}, nil
	}
	if !strings.HasPrefix(media, "text/plain") {
		return Attachment{}, ErrUnavailable
	}
	return textAttachment(rel, decodeText(data).text), nil
}
