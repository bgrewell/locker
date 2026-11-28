// Package safeexec resolves the helper programs lockerd runs (getent, id, loginctl, dbus-send) to absolute paths
// in a fixed set of system directories, so neither the daemon's environment nor the current directory can
// change which binary runs.
package safeexec

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Dirs are the directories Lookup searches, in order.
var Dirs = []string{"/usr/bin", "/bin", "/usr/sbin", "/sbin"}

// Path is the PATH value given to helper programs, built from Dirs.
const Path = "/usr/bin:/bin:/usr/sbin:/sbin"

// ErrNotFound is returned (wrapped) when no executable of the given name is in the searched directories.
var ErrNotFound = errors.New("executable not found")

// Lookup returns the absolute path of the executable name in Dirs. See LookIn.
func Lookup(name string) (string, error) {
	return LookIn(Dirs, name)
}

// LookIn returns the absolute path of the first regular, executable file called name in dirs. An absolute name is
// returned unchanged if it is such a file. A relative name containing a slash, an empty name and relative
// directories are rejected.
func LookIn(dirs []string, name string) (string, error) {
	if name == "" || (strings.Contains(name, "/") && !filepath.IsAbs(name)) {
		return "", fmt.Errorf("invalid program name %q", name)
	}
	if filepath.IsAbs(name) {
		if err := checkExecutable(name); err != nil {
			return "", err
		}
		return name, nil
	}
	for _, dir := range dirs {
		if !filepath.IsAbs(dir) {
			continue
		}
		path := filepath.Join(dir, name)
		if checkExecutable(path) == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("%w: %s in %s", ErrNotFound, name, strings.Join(dirs, ":"))
}

// checkExecutable returns an error unless path is a regular file with an execute bit set.
func checkExecutable(path string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("%s: %w", path, fs.ErrPermission)
	}
	return nil
}
