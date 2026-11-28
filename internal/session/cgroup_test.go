package session

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestFromCgroup(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		want    string
		wantErr error
	}{
		{name: "v2 session", data: "0::/user.slice/user-1000.slice/session-3.scope\n", want: "3"},
		{name: "v2 console session id", data: "0::/user.slice/user-1000.slice/session-c12.scope\n", want: "c12"},
		{name: "v2 without trailing newline", data: "0::/user.slice/user-1000.slice/session-42.scope", want: "42"},
		{name: "v2 nested below scope", data: "0::/user.slice/user-1000.slice/session-7.scope/sub\n", want: "7"},
		{
			name: "v1 hierarchies",
			data: "12:cpuset:/\n11:pids:/user.slice/user-1000.slice/session-5.scope\n" +
				"4:memory:/user.slice/user-1000.slice/session-5.scope\n1:name=systemd:/user.slice/user-1000.slice/session-5.scope\n",
			want: "5",
		},
		{
			name: "hybrid",
			data: "1:name=systemd:/user.slice/user-1000.slice/session-9.scope\n0::/user.slice/user-1000.slice/session-9.scope\n",
			want: "9",
		},
		{
			name:    "user manager is not a session",
			data:    "0::/user.slice/user-1000.slice/user@1000.service/app.slice/tmux.scope\n",
			wantErr: ErrNoSession,
		},
		{name: "system service", data: "0::/system.slice/cron.service\n", wantErr: ErrNoSession},
		{name: "root cgroup", data: "0::/\n", wantErr: ErrNoSession},
		{name: "look-alike scope", data: "0::/user.slice/session-3.scope.evil\n", wantErr: ErrNoSession},
		{name: "self is not an id", data: "0::/user.slice/session-self.scope\n", wantErr: ErrNoSession},
		{name: "overlong id", data: "0::/session-12345678901234567.scope\n", wantErr: ErrNoSession},
		{name: "empty", data: "", wantErr: ErrMalformedCgroup},
		{name: "blank lines only", data: "\n\n", wantErr: ErrMalformedCgroup},
		{name: "missing fields", data: "0:/user.slice\n", wantErr: ErrMalformedCgroup},
		{name: "relative path", data: "0::user.slice/session-3.scope\n", wantErr: ErrMalformedCgroup},
		{name: "bad hierarchy id", data: "x::/user.slice/session-3.scope\n", wantErr: ErrMalformedCgroup},
		{
			name:    "conflicting sessions",
			data:    "1:name=systemd:/user.slice/session-3.scope\n0::/user.slice/session-4.scope\n",
			wantErr: ErrMalformedCgroup,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := FromCgroup(strings.NewReader(tt.data))
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("FromCgroup() error = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("FromCgroup() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("FromCgroup() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestForPID(t *testing.T) {
	proc := t.TempDir()
	write := func(pid int, data string) {
		t.Helper()
		dir := filepath.Join(proc, strconv.Itoa(pid))
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatalf("Mkdir() error = %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte(data), 0o644); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
	}
	write(100, "0::/user.slice/user-1000.slice/session-3.scope\n")
	write(200, "0::/system.slice/cron.service\n")
	write(300, "garbage\n")

	tests := []struct {
		name    string
		pid     int
		want    string
		wantErr error
		anyErr  bool
	}{
		{name: "session", pid: 100, want: "3"},
		{name: "no session", pid: 200, wantErr: ErrNoSession},
		{name: "malformed", pid: 300, wantErr: ErrMalformedCgroup},
		{name: "missing process", pid: 400, wantErr: fs.ErrNotExist},
		{name: "zero pid", pid: 0, anyErr: true},
		{name: "negative pid", pid: -1, anyErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ForPID(proc, tt.pid)
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("ForPID() error = %v, want %v", err, tt.wantErr)
				}
			case tt.anyErr:
				if err == nil {
					t.Fatal("ForPID() error = nil, want an error")
				}
			case err != nil:
				t.Fatalf("ForPID() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("ForPID() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestForPIDSelf reads the real cgroup file of the test process. Whether it is in a session depends on how the
// tests are run, so only the outcome's shape is checked.
func TestForPIDSelf(t *testing.T) {
	if _, err := os.Stat("/proc/self/cgroup"); err != nil {
		t.Skip("no /proc on this host")
	}
	id, err := ForPID("", os.Getpid())
	if err != nil && !errors.Is(err, ErrNoSession) {
		t.Fatalf("ForPID(self) error = %v", err)
	}
	if err == nil && ValidateSessionID(id) != nil {
		t.Errorf("ForPID(self) = %q, not a session id", id)
	}
}

func TestQueryOwner(t *testing.T) {
	tests := []struct {
		name    string
		stdout  string
		want    int
		wantErr bool
	}{
		{name: "owner reported", stdout: "State=active\nTTY=pts/1\nUser=1000\n", want: 1000},
		{name: "root owner", stdout: "State=active\nUser=0\n", want: 0},
		{name: "owner missing", stdout: "State=active\n", want: -1},
		{name: "owner malformed", stdout: "State=active\nUser=ben\n", wantErr: true},
		{name: "owner negative", stdout: "State=active\nUser=-1\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &fakeRunner{stdout: tt.stdout}
			c := New(WithRunner(r.run))
			info, err := c.Query(context.Background(), "3")
			if (err != nil) != tt.wantErr {
				t.Fatalf("Query() error = %v, wantErr %t", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if info.UID != tt.want {
				t.Errorf("Query().UID = %d, want %d", info.UID, tt.want)
			}
			if !slices.Contains(r.calls[0], "User") {
				t.Errorf("loginctl invocation %q does not request User", r.calls[0])
			}
		})
	}
}
