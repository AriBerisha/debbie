package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"debbie/internal/prompt"
)

// WriteFile creates a file or replaces its content.
type WriteFile struct{}

func (WriteFile) Name() string        { return "write_file" }
func (WriteFile) Kind() Kind          { return Edit }
func (WriteFile) Description() string { return prompt.Tool("write_file") }

func (WriteFile) Params() []Param {
	return []Param{
		pathParam,
		{Name: "content", Type: "string", Required: true, Description: "The complete content of the file."},
	}
}

func (WriteFile) Prepare(_ context.Context, env *Env, args Args) (*Call, error) {
	abs, inside, err := env.Workspace.ResolveForWrite(args.String("path"))
	if err != nil {
		return nil, err
	}
	shown := env.Workspace.Rel(abs)
	content := args.String("content")

	var before []byte // nil when the file is new
	var f textFile    // the file as it is: its line endings and BOM stay
	if fi, err := os.Stat(abs); err == nil {
		if fi.IsDir() {
			return nil, fmt.Errorf("%s is a directory", shown)
		}
		if f, before, err = readText(abs, shown); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := env.Files.checkContent(abs, shown, before); err != nil {
		return nil, err
	}
	text := decodeText([]byte(content)).text
	after := f.encode(text)

	call := &Call{Kind: Edit, File: shown, SessionKey: "edit:" + trackKey(abs)}
	if !inside {
		outsideWrite(call, abs)
	}
	if before == nil {
		call.Summary = fmt.Sprintf("write_file %s (new, %s)", shown, Lines(countLines(text)))
		call.Preview = UnifiedDiff("/dev/null", shown, "", text)
	} else {
		diff := UnifiedDiff(shown, shown, f.text, text)
		added, removed := DiffStats(diff)
		call.Summary = fmt.Sprintf("write_file %s (+%d -%d)", shown, added, removed)
		call.Preview = diff
	}
	call.Run = func(ctx context.Context) (Result, error) {
		if err := env.commitChange(ctx, abs, shown, before, after); err != nil {
			return Result{}, err
		}
		if before == nil {
			return Result{Output: fmt.Sprintf("Created %s (%s).", shown, Lines(countLines(text))), Display: "created"}, nil
		}
		return Result{Output: fmt.Sprintf("Wrote %s (%s).", shown, Lines(countLines(text))), Display: "written"}, nil
	}
	return call, nil
}

// Serialize just the check and write, never time spent waiting for an
// approval. The terminal, Cozy sessions and their tasks share this lock.
func (env *Env) commitChange(ctx context.Context, abs, shown string, before, after []byte) error {
	w := env.Workspace
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if target, _, err := w.ResolveForWrite(abs); err != nil || target != abs {
		return fmt.Errorf("%s changed in the meantime; check the path again", shown)
	}
	if err := unchangedSince(abs, shown, before); err != nil {
		return err
	}
	if err := writeFile(abs, after); err != nil {
		return err
	}
	env.Files.Record(abs, after)
	return nil
}

// unchangedSince checks, just before writing, that the file still holds
// what it held when the change was prepared (nil: it didn't exist), in case
// it changed while the user looked at the approval prompt.
func unchangedSince(abs, shown string, before []byte) error {
	if fi, err := os.Lstat(abs); err == nil && (!fi.Mode().IsRegular() || fi.Size() > maxFileSize) {
		return fmt.Errorf("%s changed in the meantime; check the file again", shown)
	}
	now, err := os.ReadFile(abs)
	switch {
	case before == nil && errors.Is(err, fs.ErrNotExist):
		return nil
	case before == nil && err == nil:
		return fmt.Errorf("%s was created by someone else in the meantime; read it before writing", shown)
	case err != nil:
		return fmt.Errorf("%s changed in the meantime: %w", shown, err)
	case !bytes.Equal(now, before):
		return fmt.Errorf("%s changed in the meantime; read it again", shown)
	}
	return nil
}
