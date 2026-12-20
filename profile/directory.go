package profile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Only the caller whose Mkdir succeeded owns the empty leaf on failure.
// Existing profile content remains owned by the earlier session.
type profileDirectory struct {
	path     string
	identity os.FileInfo
	created  bool
}

func prepareProfileDirectory(base, path string) (profileDirectory, error) {
	rel, err := filepath.Rel(base, path)
	if err != nil || !filepath.IsLocal(rel) || rel == "." || filepath.Clean(path) != path {
		return profileDirectory{}, fmt.Errorf("profile data directory outside profile root")
	}
	if err := os.MkdirAll(base, 0700); err != nil {
		return profileDirectory{}, err
	}
	parent := base
	var leaf profileDirectory
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		parent = filepath.Join(parent, part)
		err := os.Mkdir(parent, 0700)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return profileDirectory{}, err
		}
		info, statErr := os.Lstat(parent)
		if statErr != nil {
			return profileDirectory{}, statErr
		}
		if !info.IsDir() {
			return profileDirectory{}, fmt.Errorf("profile directory must not be a link or file: %s", parent)
		}
		leaf = profileDirectory{path: parent, identity: info, created: err == nil}
	}
	return leaf, nil
}

func (dir profileDirectory) removeOwned(recursive bool) error {
	if !dir.created {
		return nil
	}
	current, err := os.Lstat(dir.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !current.IsDir() || !os.SameFile(dir.identity, current) {
		return errors.New("profile directory replaced, refusing cleanup")
	}
	if recursive {
		return os.RemoveAll(dir.path)
	}
	if err := syscall.Rmdir(dir.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("profile data directory rollback: %w", err)
	}
	return nil
}
