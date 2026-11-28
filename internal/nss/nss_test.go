package nss

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// exitErr is an error carrying an exit status, like *exec.ExitError.
type exitErr int

func (e exitErr) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitErr) ExitCode() int { return int(e) }

// fakeRunner answers commands from a table keyed by the command line.
type fakeRunner struct {
	out   map[string]string
	errs  map[string]error
	calls []string
}

func (f *fakeRunner) run(_ context.Context, name string, args ...string) ([]byte, []byte, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, line)
	if err, ok := f.errs[line]; ok {
		return nil, []byte("boom"), err
	}
	out, ok := f.out[line]
	if !ok {
		return nil, nil, exitErr(2)
	}
	return []byte(out), nil, nil
}

func newFake() *fakeRunner {
	return &fakeRunner{
		out: map[string]string{
			"getent passwd -- 1000":  "alice:x:1000:1000:Alice:/home/alice:/bin/bash\n",
			"getent passwd -- alice": "alice:x:1000:1000:Alice:/home/alice:/bin/bash\n",
			"getent passwd -- 0":     "root:x:0:0:root:/root:/bin/bash\n",
			"getent passwd -- root":  "root:x:0:0:root:/root:/bin/bash\n",
			// uid 1800 is named "dup", but "dup" resolves to another account (duplicate across NSS sources).
			"getent passwd -- 1800": "dup:x:1800:1800::/home/dup:/bin/sh\n",
			"getent passwd -- dup":  "dup:x:1801:1801::/home/dup2:/bin/sh\n",
			// uid 1900 is named "1000", which resolves as alice's uid.
			"getent passwd -- 1900": "1000:x:1900:1900::/:/bin/sh\n",
			// uid 1950 is named "ghost", which does not resolve back at all.
			"getent passwd -- 1950": "ghost:x:1950:1950::/:/bin/sh\n",
			// uid 1960 has a name that could be taken for an option.
			"getent passwd -- 1960":  "-rf:x:1960:1960::/:/bin/sh\n",
			"getent passwd -- 1500":  "mallory:x:1501:1501::/home/m:/bin/sh\n",
			"getent passwd -- 1600":  "\n",
			"getent group -- locker": "locker:x:998:alice,bob\n",
			"getent group -- broken": "broken:x:notanumber:\n",
			"id -Gn -- alice":        "alice sudo locker\n",
			"id -Gn -- root":         "\n",
		},
		errs: map[string]error{
			"getent passwd -- 1700": exitErr(1),
			"getent group -- flaky": errors.New("signal: killed"),
		},
	}
}

func TestUserName(t *testing.T) {
	tests := []struct {
		name    string
		uid     uint32
		want    string
		wantErr error
		anyErr  bool
	}{
		{name: "user", uid: 1000, want: "alice"},
		{name: "root", uid: 0, want: "root"},
		{name: "unknown", uid: 4242, wantErr: ErrNotFound},
		{name: "mismatched uid", uid: 1500, anyErr: true},
		{name: "empty output", uid: 1600, wantErr: ErrNotFound},
		{name: "getent failure", uid: 1700, anyErr: true},
		{name: "name resolves to another uid", uid: 1800, wantErr: ErrIdentityMismatch},
		{name: "numeric name resolves elsewhere", uid: 1900, wantErr: ErrIdentityMismatch},
		{name: "name does not resolve back", uid: 1950, wantErr: ErrIdentityMismatch},
		{name: "option-like name", uid: 1960, wantErr: ErrIdentityMismatch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := New(WithRunner(newFake().run))
			got, err := r.UserName(context.Background(), tt.uid)
			checkErr(t, err, tt.wantErr, tt.anyErr)
			if got != tt.want {
				t.Errorf("UserName() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGroupID(t *testing.T) {
	tests := []struct {
		name    string
		group   string
		want    uint32
		wantErr error
		anyErr  bool
	}{
		{name: "group", group: "locker", want: 998},
		{name: "unknown", group: "nosuch", wantErr: ErrNotFound},
		{name: "bad gid", group: "broken", anyErr: true},
		{name: "lookup failure", group: "flaky", anyErr: true},
		{name: "empty name", group: "", anyErr: true},
		{name: "option-like name", group: "-x", anyErr: true},
		{name: "separator", group: "a:b", anyErr: true},
		{name: "space", group: "a b", anyErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake()
			r := New(WithRunner(f.run))
			got, err := r.GroupID(context.Background(), tt.group)
			checkErr(t, err, tt.wantErr, tt.anyErr)
			if got != tt.want {
				t.Errorf("GroupID() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestGroupNames(t *testing.T) {
	tests := []struct {
		name    string
		uid     uint32
		want    []string
		wantErr error
		anyErr  bool
	}{
		{name: "member", uid: 1000, want: []string{"alice", "sudo", "locker"}},
		{name: "unknown user", uid: 4242, wantErr: ErrNotFound},
		{name: "no groups", uid: 0, anyErr: true},
		{name: "identity mismatch never reaches id", uid: 1800, wantErr: ErrIdentityMismatch},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := New(WithRunner(newFake().run))
			got, err := r.GroupNames(context.Background(), tt.uid)
			checkErr(t, err, tt.wantErr, tt.anyErr)
			if !slices.Equal(got, tt.want) {
				t.Errorf("GroupNames() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExitCode(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want int
	}{
		{name: "nil", err: nil, want: -1},
		{name: "plain", err: errors.New("x"), want: -1},
		{name: "exit status", err: exitErr(2), want: 2},
		{name: "wrapped", err: fmt.Errorf("run: %w", exitErr(3)), want: 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ExitCode(tt.err); got != tt.want {
				t.Errorf("ExitCode() = %d, want %d", got, tt.want)
			}
		})
	}
}

// TestResolverSelf resolves the test process's own user through the real getent and id, which only read local
// databases and do not need the network.
func TestResolverSelf(t *testing.T) {
	if _, err := exec.LookPath("getent"); err != nil {
		t.Skip("getent is not installed")
	}
	r := New()
	uid := uint32(os.Getuid())
	name, err := r.UserName(context.Background(), uid)
	if err != nil {
		t.Skipf("the test user has no NSS entry: %v", err)
	}
	if name == "" {
		t.Fatal("UserName() returned an empty name")
	}
	groups, err := r.GroupNames(context.Background(), uid)
	if err != nil {
		t.Fatalf("GroupNames() error = %v", err)
	}
	if len(groups) == 0 {
		t.Error("GroupNames() returned no groups")
	}
}

func checkErr(t *testing.T, err, want error, anyErr bool) {
	t.Helper()
	switch {
	case want != nil:
		if !errors.Is(err, want) {
			t.Fatalf("error = %v, want %v", err, want)
		}
	case anyErr:
		if err == nil {
			t.Fatal("error = nil, want an error")
		}
	case err != nil:
		t.Fatalf("unexpected error: %v", err)
	}
}
