package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// tempPrefix starts the name of every temporary file PairDB writes. A file
// with this prefix left behind by a crash is never read.
const tempPrefix = ".tmp-"

// IsTemp reports whether a file name is one of PairDB's temporary files.
func IsTemp(name string) bool { return strings.HasPrefix(name, tempPrefix) }

// SyncDir fsyncs a folder, making renames, creations and removals in it
// durable.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("syncing folder %s: %w", dir, err)
	}
	return nil
}

// WriteFile replaces the file at path, inside the store, with data: it
// writes a temporary file in the same folder, fsyncs it, renames it over
// path and fsyncs the folder. Missing parent folders are created durably.
func (s *Store) WriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := s.ensureDir(dir); err != nil {
		return err
	}
	if err := writeTempAndRename(path, data, perm); err != nil {
		return err
	}
	return SyncDir(dir)
}

// writeTempAndRename writes data to a temporary file next to path, fsyncs
// it and renames it over path. The rename is not yet durable: the caller
// syncs the folder.
func writeTempAndRename(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, tempPrefix+"*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			f.Close()
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(perm); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("syncing %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// WriteJSON replaces the JSON document at path, inside the store, with v.
// See WriteFile.
func (s *Store) WriteJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding %s: %w", path, err)
	}
	data = append(data, '\n')
	return s.WriteFile(path, data, 0o644)
}

// ReadJSON decodes the JSON document at path into v. A missing document
// gives an error that satisfies errors.Is(err, fs.ErrNotExist).
func ReadJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, v); err != nil {
		return fmt.Errorf("decoding %s: %w", path, err)
	}
	return nil
}

// RemoveFile removes the file at path, inside the store, and fsyncs its
// folder. A missing file is not an error, but the folder is still fsynced,
// so a retry makes an interrupted removal durable.
func (s *Store) RemoveFile(path string) error {
	if _, err := s.rel(path); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	err := SyncDir(filepath.Dir(path))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
