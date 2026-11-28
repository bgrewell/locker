package lock

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestReadTrustedFile(t *testing.T) {
	const content = "key: value\n"
	otherUID := os.Geteuid() + 1

	tests := []struct {
		name          string
		setup         func(t *testing.T, path string)
		maxSize       int64
		opts          []TrustOption
		want          string
		wantNotExist  bool
		wantUntrusted bool
		wantTooLarge  bool
	}{
		{
			name:  "trusted file",
			setup: func(t *testing.T, path string) { writeFile(t, path, content, 0o644) },
			want:  content,
		},
		{
			name:         "missing file",
			setup:        func(*testing.T, string) {},
			wantNotExist: true,
		},
		{
			name: "symlink",
			setup: func(t *testing.T, path string) {
				writeFile(t, path+".real", content, 0o644)
				if err := os.Symlink(path+".real", path); err != nil {
					t.Fatalf("Symlink() error = %v", err)
				}
			},
			wantUntrusted: true,
		},
		{
			name: "fifo",
			setup: func(t *testing.T, path string) {
				if err := syscall.Mkfifo(path, 0o644); err != nil {
					t.Fatalf("Mkfifo() error = %v", err)
				}
			},
			wantUntrusted: true,
		},
		{
			name:          "wrong owner",
			setup:         func(t *testing.T, path string) { writeFile(t, path, content, 0o644) },
			opts:          []TrustOption{WithTrustedOwners(otherUID)},
			wantUntrusted: true,
		},
		{
			name:          "group writable file",
			setup:         func(t *testing.T, path string) { writeFile(t, path, content, 0o664) },
			wantUntrusted: true,
		},
		{
			name: "world writable directory",
			setup: func(t *testing.T, path string) {
				writeFile(t, path, content, 0o644)
				chmod(t, filepath.Dir(path), 0o777)
			},
			wantUntrusted: true,
		},
		{
			name:    "exactly max size",
			setup:   func(t *testing.T, path string) { writeFile(t, path, content, 0o644) },
			maxSize: int64(len(content)),
			want:    content,
		},
		{
			name:         "oversize",
			setup:        func(t *testing.T, path string) { writeFile(t, path, content, 0o644) },
			maxSize:      int64(len(content)) - 1,
			wantTooLarge: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(lockDir(t), "config.yaml")
			tt.setup(t, path)
			t.Cleanup(func() { _ = os.Chmod(filepath.Dir(path), 0o755) }) // Lets t.TempDir clean up.
			maxSize := tt.maxSize
			if maxSize == 0 {
				maxSize = 1024
			}

			var (
				data []byte
				err  error
			)
			withTimeout(t, func() { data, err = ReadTrustedFile(path, maxSize, tt.opts...) })

			wantErr := tt.wantNotExist || tt.wantUntrusted || tt.wantTooLarge
			if (err != nil) != wantErr {
				t.Fatalf("ReadTrustedFile() error = %v, wantErr %v", err, wantErr)
			}
			if got := errors.Is(err, os.ErrNotExist); got != tt.wantNotExist {
				t.Errorf("errors.Is(err, ErrNotExist) = %v, want %v (err = %v)", got, tt.wantNotExist, err)
			}
			if got := errors.Is(err, ErrUntrustedFile); got != tt.wantUntrusted {
				t.Errorf("errors.Is(err, ErrUntrustedFile) = %v, want %v (err = %v)", got, tt.wantUntrusted, err)
			}
			if got := errors.Is(err, ErrFileTooLarge); got != tt.wantTooLarge {
				t.Errorf("errors.Is(err, ErrFileTooLarge) = %v, want %v (err = %v)", got, tt.wantTooLarge, err)
			}
			if string(data) != tt.want {
				t.Errorf("ReadTrustedFile() = %q, want %q", data, tt.want)
			}
		})
	}
}
