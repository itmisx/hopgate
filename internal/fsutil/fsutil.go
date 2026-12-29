// Package fsutil writes the program's state files.
package fsutil

import (
	"os"
	"path/filepath"
)

// Allowed is asked before anything is written. It is set at the start if the
// directory is shared with a standby, which may have taken over.
var Allowed = func() error { return nil }

// WritePrivate replaces a file at once, readable by the current user only.
// After a power failure either the old or the new content is there.
func WritePrivate(path string, b []byte) error {
	if err := replace(path, b, true); err != nil {
		return err
	}
	// Makes the renaming itself last. Not every system can do that.
	if d, err := os.Open(filepath.Dir(path)); err == nil {
		_ = d.Sync()
		d.Close()
	}
	return nil
}

// ReplacePrivate is faster, for files that are written often and that the
// program can do without: a power failure may leave them empty.
func ReplacePrivate(path string, b []byte) error { return replace(path, b, false) }

func replace(path string, b []byte, sync bool) error {
	if err := Allowed(); err != nil {
		return err
	}
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil && sync {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err == nil {
		err = Allowed() // the disk may have been slow
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
