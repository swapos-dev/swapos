package creds

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// DefaultSourceDir is where FileSource keeps accounts when Dir is empty.
const DefaultSourceDir = "/var/lib/swapos/accounts"

// FileSource keeps each account in <Dir>/<account>/ on disk. Directories must
// be owned by the euid with mode 0700, files 0600; symlinks are refused and all
// file operations go through an os.Root on the account directory.
//
// Every Store keeps the previous good copy of a changed file as <file>.prev
// (0600) so a bad write can be rolled back by hand.
type FileSource struct {
	Dir string
}

var _ Source = (*FileSource)(nil)

func (s *FileSource) dir() string {
	if s.Dir == "" {
		return DefaultSourceDir
	}
	return filepath.Clean(s.Dir)
}

// open returns a root on <Dir>/<account>. With create, missing directories are made.
func (s *FileSource) open(account string, create bool) (*os.Root, error) {
	base, err := openBase(s.dir(), create)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	ar, err := openChild(base, s.dir(), account, create)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("creds: account %q: %w", account, fs.ErrNotExist)
	}
	return ar, err
}

// Load implements Source.
func (s *FileSource) Load(ctx context.Context, account string) (Files, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := ValidAccount(account); err != nil {
		return nil, err
	}
	ar, err := s.open(account, false)
	if err != nil {
		return nil, err
	}
	defer ar.Close()
	sweepTmp(ar)
	display := filepath.Join(s.dir(), account)
	out := Files{}
	for _, name := range allNames {
		b, err := readIn(ar, display, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out[name] = b
	}
	if err := checkFiles(out); err != nil {
		return nil, fmt.Errorf("account %q: %w", account, err)
	}
	return out, nil
}

// Store implements Source. Nothing is written unless every file passes the
// allowlist, size and shape checks. Missing directories are created with mode 0700.
func (s *FileSource) Store(ctx context.Context, account string, f Files) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := ValidAccount(account); err != nil {
		return err
	}
	if err := checkFiles(f); err != nil {
		return err
	}
	ar, err := s.open(account, true)
	if err != nil {
		return err
	}
	defer ar.Close()
	display := filepath.Join(s.dir(), account)
	for _, name := range allNames {
		data, ok := f[name]
		if !ok {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// keep the last good copy; an unreadable or invalid current file is not "good"
		if old, err := readIn(ar, display, name); err == nil && validateFile(name, old) == nil && !bytes.Equal(old, data) {
			if err := writeIn(ar, name+prevSuffix, old); err != nil {
				return fmt.Errorf("creds: keep %s/%s%s: %w", account, name, prevSuffix, unwrapPath(err))
			}
		}
		if err := writeIn(ar, name, data); err != nil {
			return fmt.Errorf("creds: store %s/%s: %w", account, name, unwrapPath(err))
		}
	}
	return nil
}

// unwrapPath keeps the syscall error and drops the path (already in the message).
func unwrapPath(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
