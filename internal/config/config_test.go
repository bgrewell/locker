package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// configDir returns a temporary directory that passes the trust checks regardless of the umask.
func configDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
	return dir
}

func writeConfig(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatalf("Chmod() error = %v", err)
	}
}

func TestLoad(t *testing.T) {
	self := WithTrustedOwners(os.Geteuid())
	custom := &Configuration{
		LockFileLocation: "/run/locker/locker.lock",
		LogLevel:         "debug",
		FailOpen:         true,
		SocketPath:       "/run/lockerd/test.sock",
		BypassUsers:      []string{"root", "ops"},
		BypassGroups:     []string{"wheel"},
	}
	partial := Default()
	partial.LogLevel = "warn"
	noBypass := Default()
	noBypass.BypassGroups = []string{}

	tests := []struct {
		name          string
		content       *string // nil means no file is created
		mode          os.FileMode
		setup         func(t *testing.T, path string)
		opts          []Option
		want          *Configuration
		wantErr       error
		wantErrSubstr string
	}{
		{name: "missing file", opts: []Option{self}, want: Default()},
		{name: "empty file", content: ptr(""), opts: []Option{self}, want: Default()},
		{name: "comments only", content: ptr("# nothing\n"), opts: []Option{self}, want: Default()},
		{
			name: "all keys",
			content: ptr(`lock_file_location: /run/locker/locker.lock
log_level: debug
fail_open: true
socket_path: /run/lockerd/test.sock
bypass_users: [root, ops]
bypass_groups: [wheel]
`),
			opts: []Option{self},
			want: custom,
		},
		{name: "omitted keys keep defaults", content: ptr("log_level: warn\n"), opts: []Option{self}, want: partial},
		{name: "empty list overrides default", content: ptr("bypass_groups: []\n"), opts: []Option{self}, want: noBypass},
		{
			name: "invalid yaml", content: ptr("log_level: [unterminated\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig,
		},
		{
			name: "wrong type", content: ptr("fail_open: maybe\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig,
		},
		{
			name: "unknown key", content: ptr("fail_opne: true\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "fail_opne",
		},
		{
			name: "multiple documents", content: ptr("log_level: info\n---\nfail_open: true\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig,
		},
		{
			name: "relative lock path", content: ptr("lock_file_location: locker.lock\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "lock_file_location",
		},
		{
			name: "unclean lock path", content: ptr("lock_file_location: /var/lib/../tmp/locker.lock\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "lock_file_location",
		},
		{
			name: "root as lock path", content: ptr("lock_file_location: /\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "lock_file_location",
		},
		{
			name: "empty lock path", content: ptr("lock_file_location: \"\"\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "lock_file_location",
		},
		{
			name: "invalid log level", content: ptr("log_level: verbose\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "log_level",
		},
		{
			name: "deprecated grpc address keeps other keys", content: ptr("log_level: warn\ngrpc_address: \"localhost:5128\"\n"),
			opts: []Option{self}, want: partial, wantErr: ErrDeprecatedConfig,
			wantErrSubstr: "line 2: grpc_address is deprecated and ignored",
		},
		{
			name: "deprecated grpc address names replacement", content: ptr("grpc_address: \"\"\n"), opts: []Option{self},
			want: Default(), wantErr: ErrDeprecatedConfig, wantErrSubstr: "set socket_path (default /run/locker/lockerd.sock)",
		},
		{
			name: "deprecated key does not hide invalid values", content: ptr("grpc_address: x\nlog_level: loud\n"),
			opts: []Option{self}, want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "log_level",
		},
		{
			name: "empty socket path", content: ptr("socket_path: \"\"\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "socket_path must not be empty",
		},
		{
			name: "relative socket path", content: ptr("socket_path: run/lockerd.sock\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "socket_path",
		},
		{
			name: "unclean socket path", content: ptr("socket_path: /run/locker/../lockerd.sock\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "clean absolute",
		},
		{
			name: "trailing slash socket path", content: ptr("socket_path: /run/locker/\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "clean absolute",
		},
		{
			name: "root as socket path", content: ptr("socket_path: /\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "socket_path",
		},
		{
			name: "empty bypass user", content: ptr("bypass_users: [root, \"\"]\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "bypass_users",
		},
		{
			name: "empty bypass group", content: ptr("bypass_groups: [\" \"]\n"), opts: []Option{self},
			want: Default(), wantErr: ErrInvalidConfig, wantErrSubstr: "bypass_groups",
		},
		{
			name: "group writable file", content: ptr("fail_open: true\n"), mode: 0o664, opts: []Option{self},
			want: Default(), wantErr: ErrUntrustedConfig,
		},
		{
			name: "world writable file", content: ptr("fail_open: true\n"), mode: 0o646, opts: []Option{self},
			want: Default(), wantErr: ErrUntrustedConfig,
		},
		{
			name: "wrong owner", content: ptr("fail_open: true\n"), opts: []Option{WithTrustedOwners(os.Geteuid() + 1)},
			want: Default(), wantErr: ErrUntrustedConfig, wantErrSubstr: "owned by uid",
		},
		{
			name: "default owner is root only", content: ptr("fail_open: true\n"),
			want: Default(), wantErr: ErrUntrustedConfig,
		},
		{
			name: "oversized file", content: ptr("# " + strings.Repeat("x", MaxConfigSize) + "\n"), opts: []Option{self},
			want: Default(), wantErr: ErrUntrustedConfig,
		},
		{
			name: "symlink",
			setup: func(t *testing.T, path string) {
				target := path + ".real"
				writeConfig(t, target, "fail_open: true\n", 0o644)
				if err := os.Symlink(target, path); err != nil {
					t.Fatalf("Symlink() error = %v", err)
				}
			},
			opts: []Option{self},
			want: Default(), wantErr: ErrUntrustedConfig, wantErrSubstr: "symlink",
		},
		{
			name: "writable directory",
			setup: func(t *testing.T, path string) {
				writeConfig(t, path, "fail_open: true\n", 0o644)
				if err := os.Chmod(filepath.Dir(path), 0o777); err != nil {
					t.Fatalf("Chmod() error = %v", err)
				}
			},
			opts: []Option{self},
			want: Default(), wantErr: ErrUntrustedConfig,
		},
		{
			name: "directory instead of file",
			setup: func(t *testing.T, path string) {
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatalf("Mkdir() error = %v", err)
				}
			},
			opts: []Option{self},
			want: Default(), wantErr: ErrUntrustedConfig,
		},
		{
			name: "nil option ignored", content: ptr("log_level: warn\n"), opts: []Option{nil, self}, want: partial,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "default owner is root only" && os.Geteuid() == 0 {
				t.Skip("a root-owned file is trusted when running as root")
			}
			path := filepath.Join(configDir(t), "config.yaml")
			t.Cleanup(func() { _ = os.Chmod(filepath.Dir(path), 0o755) }) // Lets t.TempDir clean up.
			if tt.content != nil {
				mode := tt.mode
				if mode == 0 {
					mode = 0o644
				}
				writeConfig(t, path, *tt.content, mode)
			}
			if tt.setup != nil {
				tt.setup(t, path)
			}

			got, err := Load(path, tt.opts...)
			if tt.wantErr == nil && err != nil {
				t.Fatalf("Load() error = %v, want nil", err)
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("Load() error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantErrSubstr != "" && !strings.Contains(err.Error(), tt.wantErrSubstr) {
				t.Errorf("Load() error = %q, want it to contain %q", err, tt.wantErrSubstr)
			}
			if got == nil {
				t.Fatal("Load() returned a nil configuration")
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Load() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestLoadUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read files regardless of mode")
	}
	path := filepath.Join(configDir(t), "config.yaml")
	writeConfig(t, path, "fail_open: true\n", 0o000)

	got, err := Load(path, WithTrustedOwners(os.Geteuid()))
	if err == nil {
		t.Fatal("Load() error = nil, want an error")
	}
	if errors.Is(err, ErrInvalidConfig) || errors.Is(err, ErrUntrustedConfig) {
		t.Errorf("Load() error = %v, want a read error", err)
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Errorf("Load() = %+v, want defaults", got)
	}
}

// TestShippedConfigMatchesDefaults keeps config/config.yaml in step with Default.
func TestShippedConfigMatchesDefaults(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "config.yaml"))
	if err != nil {
		t.Fatalf("ReadFile() error = %v", err)
	}
	got, warnings, err := parse(data)
	if err != nil {
		t.Fatalf("parse() error = %v", err)
	}
	if len(warnings) != 0 {
		t.Errorf("shipped config has warnings: %q", warnings)
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Errorf("shipped config = %+v, want Default() = %+v", got, Default())
	}

	// Every key is set explicitly rather than inherited from the defaults, and documented by a comment.
	lines := strings.Split(string(data), "\n")
	for _, key := range []string{"lock_file_location", "log_level", "fail_open", "socket_path", "bypass_users", "bypass_groups"} {
		idx := -1
		for i, line := range lines {
			if strings.HasPrefix(line, key+":") {
				idx = i
				break
			}
		}
		if idx < 0 {
			t.Errorf("shipped config does not set %s", key)
			continue
		}
		if idx == 0 || !strings.HasPrefix(lines[idx-1], "#") {
			t.Errorf("shipped config key %s has no comment above it", key)
		}
	}
}

func TestDefaultIsSecure(t *testing.T) {
	d := Default()
	if d.FailOpen {
		t.Error("Default().FailOpen = true, want false")
	}
	if !reflect.DeepEqual(d.BypassUsers, []string{"root"}) {
		t.Errorf("Default().BypassUsers = %v, want [root]", d.BypassUsers)
	}
	if !reflect.DeepEqual(d.BypassGroups, []string{"sudo", "admin", "wheel"}) {
		t.Errorf("Default().BypassGroups = %v, want [sudo admin wheel]", d.BypassGroups)
	}
	if d.SocketPath != DefaultSocketPath {
		t.Errorf("Default().SocketPath = %q, want %q", d.SocketPath, DefaultSocketPath)
	}
	if d.LockFileLocation != DefaultLockFileLocation {
		t.Errorf("Default().LockFileLocation = %q, want %q", d.LockFileLocation, DefaultLockFileLocation)
	}
	if err := d.Validate(); err != nil {
		t.Errorf("Default().Validate() error = %v", err)
	}
	// Each call returns an independent copy.
	d.BypassUsers[0] = "mallory"
	if Default().BypassUsers[0] != "root" {
		t.Error("Default() shares state between calls")
	}
}

func TestReadConfigurationUsesDefaultPath(t *testing.T) {
	// ReadConfiguration reads the fixed system path; on a test host it is normally absent, which yields defaults.
	if _, err := os.Lstat(DefaultPath); err == nil {
		t.Skipf("%s exists on this host", DefaultPath)
	}
	got, err := ReadConfiguration()
	if err != nil {
		t.Fatalf("ReadConfiguration() error = %v", err)
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Errorf("ReadConfiguration() = %+v, want defaults", got)
	}
}

func ptr(s string) *string { return &s }
