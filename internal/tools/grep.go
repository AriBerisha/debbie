package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"debbie/internal/prompt"
)

const (
	grepMaxMatches   = 200
	grepMaxLineChars = 300
)

// errBinary is a file grep leaves out.
var errBinary = errors.New("a binary file")

// Grep searches file contents with a regular expression.
type Grep struct{}

func (Grep) Name() string        { return "grep" }
func (Grep) Kind() Kind          { return Read }
func (Grep) Description() string { return prompt.Tool("grep") }

func (Grep) Params() []Param {
	return []Param{
		{Name: "pattern", Type: "string", Required: true, Description: "A regular expression (RE2 syntax).",
			Aliases: []string{"regex", "query"}},
		{Name: "path", Type: "string", Description: "A directory or file to search; the workspace root when omitted.",
			Aliases: []string{"dir_path", "directory"}},
		{Name: "include", Type: "string", Description: "Only search paths matching this glob, such as *.go.", Aliases: []string{"glob"}},
		{Name: "exclude", Type: "string", Description: "Skip paths matching this glob."},
		{Name: "case_sensitive", Type: "boolean", Description: "Match letter case exactly; off by default."},
	}
}

func (Grep) Prepare(ctx context.Context, env *Env, args Args) (*Call, error) {
	expr := args.String("pattern")
	if !args.Bool("case_sensitive") {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("invalid regular expression (Go RE2 syntax): %v", err)
	}
	include := strings.ReplaceAll(args.String("include"), `\`, "/")
	exclude := strings.ReplaceAll(args.String("exclude"), `\`, "/")

	p := args.String("path")
	if p == "" {
		p = "."
	}
	abs, inside, err := env.Workspace.Resolve(p)
	if err != nil {
		return nil, err
	}
	shown := env.Workspace.Rel(abs)
	call := &Call{Kind: Read, Summary: fmt.Sprintf("grep %q in %s", args.String("pattern"), shown)}
	if !inside {
		call.Outside, call.SessionKey = []string{abs}, OutsideReadKey
	}
	call.Run = func(ctx context.Context) (Result, error) {
		fi, err := os.Stat(abs)
		if err != nil {
			return Result{}, fmt.Errorf("%s: %w", shown, err)
		}
		fold := env.Workspace.fold
		selected := func(rel string) bool {
			name := lastSegment(rel)
			if include != "" && !matchGlob(include, rel, fold) && !matchGlob(include, name, fold) &&
				!matchGlob("**/"+include, rel, fold) {
				return false
			}
			return exclude == "" || !matchGlob(exclude, rel, fold) && !matchGlob(exclude, name, fold) &&
				!matchGlob("**/"+exclude, rel, fold)
		}
		var out, notes strings.Builder
		matches, files := 0, 0
		r, buf := bufio.NewReaderSize(nil, 64<<10), make([]byte, 64<<10)
		// search reads a file line by line: files too large to load are
		// searched too.
		search := func(fileAbs, rel string) error {
			f, err := os.Open(fileAbs)
			if err != nil {
				return nil
			}
			defer f.Close()
			r.Reset(f)
			if head, _ := r.Peek(8000); isBinary(head) {
				return errBinary
			}
			found := false
			sc := bufio.NewScanner(r)
			sc.Buffer(buf, maxFileSize)
			for n := 1; sc.Scan(); n++ {
				if n%4096 == 0 && ctx.Err() != nil {
					return ctx.Err()
				}
				line := bytes.TrimSuffix(sc.Bytes(), []byte("\r"))
				if !re.Match(line) {
					continue
				}
				if matches++; matches > grepMaxMatches {
					return fs.SkipAll
				}
				if !found {
					found = true
					files++
				}
				fmt.Fprintf(&out, "%s:%d:%s\n", rel, n, Clip(string(line), grepMaxLineChars, " …"))
			}
			if errors.Is(sc.Err(), bufio.ErrTooLong) {
				fmt.Fprintf(&notes, "[%s has a line over %s: it wasn't searched from there on]\n", rel, sizeText(maxFileSize))
			}
			return nil
		}
		switch {
		case fi.Mode()&specialFile != 0:
			return Result{}, fmt.Errorf("%s is not a file but a pipe, a socket or a device", shown)
		case !fi.IsDir():
			if err = search(abs, shown); err == errBinary {
				return Result{}, fmt.Errorf("%s is a binary file, which grep doesn't search", shown)
			}
		default:
			err = searchWalker(env, abs, inside).walk(ctx, abs, func(fileAbs, rel string, d fs.DirEntry) error {
				// A link may lead out of the workspace, which would have to ask;
				// what it leads to inside is searched where it is.
				if d.IsDir() || d.Type()&(fs.ModeSymlink|specialFile) != 0 || !selected(rel) {
					return nil
				}
				if !inside {
					rel = filepath.ToSlash(fileAbs) // a path read_file takes
				}
				if err := search(fileAbs, rel); err != errBinary {
					return err
				}
				return nil
			})
		}
		if err != nil && err != fs.SkipAll && err != errWalkLimit {
			return Result{}, err
		}
		if matches > grepMaxMatches {
			notes.WriteString("[... more matches not shown; narrow the search with path, include or a more specific pattern]\n")
			matches = grepMaxMatches
		}
		notes.WriteString(walkNote(err))
		if matches == 0 {
			return Result{Output: strings.TrimSpace(fmt.Sprintf("No matches for %q in %s.\n%s", args.String("pattern"), shown, notes.String())), Display: "no matches"}, nil
		}
		return Result{Output: out.String() + notes.String(), Display: Count(matches, "match", "matches") + " in " + Count(files, "file", "files")}, nil
	}
	return call, nil
}
