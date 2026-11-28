package session

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagerUIDFromCgroup(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		want    uint32
		wantErr error
	}{
		{name: "desktop terminal", data: "0::/user.slice/user-1000.slice/user@1000.service/app.slice/app-gnome-terminal-1234.scope\n", want: 1000},
		{name: "tmux", data: "0::/user.slice/user-1001.slice/user@1001.service/tmux-spawn-5.scope\n", want: 1001},
		{name: "systemd-run --user", data: "0::/user.slice/user-1002.slice/user@1002.service/app.slice/run-u7.service\n", want: 1002},
		{name: "v1 hierarchy", data: "12:cpuset:/\n1:name=systemd:/user.slice/user-1000.slice/user@1000.service/x.scope\n", want: 1000},
		{name: "root's manager", data: "0::/user.slice/user-0.slice/user@0.service/app.slice/x.scope\n", want: 0},
		{name: "session scope", data: "0::/user.slice/user-1000.slice/session-3.scope\n", wantErr: ErrNoSession},
		{name: "system service", data: "0::/system.slice/cron.service\n", wantErr: ErrNoSession},
		{name: "slice without manager", data: "0::/user.slice/user-1000.slice\n", wantErr: ErrNoSession},
		{name: "look-alike", data: "0::/system.slice/user@1000.service.evil\n", wantErr: ErrNoSession},
		{name: "non-numeric uid", data: "0::/user.slice/user@ben.service\n", wantErr: ErrNoSession},
		{name: "uid out of range", data: "0::/user.slice/user@9999999999.service\n", wantErr: ErrMalformedCgroup},
		{name: "conflicting managers", data: "1:name=systemd:/user@1000.service\n0::/user@1001.service\n", wantErr: ErrMalformedCgroup},
		{name: "malformed", data: "garbage\n", wantErr: ErrMalformedCgroup},
		{name: "empty", data: "", wantErr: ErrMalformedCgroup},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ManagerUIDFromCgroup(strings.NewReader(tt.data))
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("ManagerUIDFromCgroup() error = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ManagerUIDFromCgroup() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("ManagerUIDFromCgroup() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestManagerUIDForPID(t *testing.T) {
	proc := t.TempDir()
	if err := os.Mkdir(filepath.Join(proc, "10"), 0o755); err != nil {
		t.Fatalf("Mkdir() error = %v", err)
	}
	data := "0::/user.slice/user-1000.slice/user@1000.service/app.slice/x.scope\n"
	if err := os.WriteFile(filepath.Join(proc, "10", "cgroup"), []byte(data), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	tests := []struct {
		name    string
		pid     int
		want    uint32
		wantErr error
		anyErr  bool
	}{
		{name: "manager", pid: 10, want: 1000},
		{name: "missing process", pid: 11, wantErr: fs.ErrNotExist},
		{name: "invalid pid", pid: 0, anyErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ManagerUIDForPID(proc, tt.pid)
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("ManagerUIDForPID() error = %v, want %v", err, tt.wantErr)
				}
			case tt.anyErr:
				if err == nil {
					t.Fatal("ManagerUIDForPID() error = nil, want an error")
				}
			case err != nil:
				t.Fatalf("ManagerUIDForPID() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("ManagerUIDForPID() = %d, want %d", got, tt.want)
			}
		})
	}
}
