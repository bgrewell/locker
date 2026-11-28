package safeexec

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestLookIn(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	write := func(path string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"), mode); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatalf("Chmod() error = %v", err)
		}
	}
	write(filepath.Join(a, "noexec"), 0o644)
	write(filepath.Join(b, "noexec"), 0o755)
	write(filepath.Join(a, "tool"), 0o755)
	write(filepath.Join(b, "tool"), 0o755)
	if err := os.Mkdir(filepath.Join(a, "dir"), 0o755); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}

	tests := []struct {
		name    string
		dirs    []string
		prog    string
		want    string
		wantErr error
		anyErr  bool
	}{
		{name: "first directory wins", dirs: []string{a, b}, prog: "tool", want: filepath.Join(a, "tool")},
		{name: "non-executable skipped", dirs: []string{a, b}, prog: "noexec", want: filepath.Join(b, "noexec")},
		{name: "directory skipped", dirs: []string{a}, prog: "dir", wantErr: ErrNotFound},
		{name: "missing", dirs: []string{a, b}, prog: "nope", wantErr: ErrNotFound},
		{name: "relative directory ignored", dirs: []string{".", b}, prog: "tool", want: filepath.Join(b, "tool")},
		{name: "absolute name", dirs: nil, prog: filepath.Join(b, "tool"), want: filepath.Join(b, "tool")},
		{name: "absolute non-executable", dirs: nil, prog: filepath.Join(a, "noexec"), anyErr: true},
		{name: "relative path rejected", dirs: []string{a}, prog: "./tool", anyErr: true},
		{name: "empty name", dirs: []string{a}, prog: "", anyErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := LookIn(tt.dirs, tt.prog)
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("LookIn() error = %v, want %v", err, tt.wantErr)
				}
			case tt.anyErr:
				if err == nil {
					t.Fatalf("LookIn() = %q, want an error", got)
				}
			case err != nil:
				t.Fatalf("LookIn() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("LookIn() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLookupSystemTool(t *testing.T) {
	got, err := Lookup("sh")
	if err != nil {
		t.Skipf("no sh in the system directories: %v", err)
	}
	if !filepath.IsAbs(got) {
		t.Errorf("Lookup(sh) = %q, want an absolute path", got)
	}
}
