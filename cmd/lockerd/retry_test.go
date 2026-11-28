package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"locker/internal/nss"
	"locker/internal/unixsock"
)

// scriptedLookup answers successive group lookups from a list of results; the last one repeats.
type scriptedLookup struct {
	mu      sync.Mutex
	results []error // nil means the group resolves to gid
	gid     uint32
	calls   int
}

func (s *scriptedLookup) lookup(_ context.Context, name string) (uint32, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := min(s.calls, len(s.results)-1)
	s.calls++
	if err := s.results[i]; err != nil {
		return 0, err
	}
	return s.gid, nil
}

func (s *scriptedLookup) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func TestGroupRetrier(t *testing.T) {
	gid := uint32(os.Getegid())
	transient := errors.New("sssd is not ready")
	notFound := fmt.Errorf("group locker: %w", nss.ErrNotFound)

	tests := []struct {
		name      string
		results   []error
		setGroup  func(string, int) error
		wantMode  fs.FileMode
		wantCalls int
		wantInfo  string
		wantWarn  string
		wantError string
		// step is how far the clock moves during each lookup; pastWindow starts after the not-found grace period.
		step       time.Duration
		pastWindow bool
	}{
		{name: "recovers after transient failures", results: []error{transient, transient, nil},
			wantMode: unixsock.GroupMode, wantCalls: 3, wantInfo: "group is now available"},
		{name: "recovers at once", results: []error{nil},
			wantMode: unixsock.GroupMode, wantCalls: 1, wantInfo: "group is now available"},
		{name: "group turns out not to exist", results: []error{transient, notFound}, pastWindow: true,
			wantMode: unixsock.DefaultMode, wantCalls: 2, wantWarn: "GROUP DOES NOT EXIST"},
		{name: "not found while booting, then found", results: []error{notFound, notFound, nil}, step: groupRetryFastDelay,
			wantMode: unixsock.GroupMode, wantCalls: 3, wantInfo: "group is now available"},
		{name: "not found for the whole boot window", results: []error{notFound}, step: groupRetryFastDelay,
			wantMode: unixsock.DefaultMode, wantCalls: groupRetryFastAttempts, wantWarn: "GROUP DOES NOT EXIST"},
		{name: "transient errors outlast the window", results: []error{transient, transient, transient, nil},
			step: groupNotFoundGrace, wantMode: unixsock.GroupMode, wantCalls: 4, wantInfo: "group is now available"},
		{name: "socket cannot be changed", results: []error{nil},
			setGroup: func(string, int) error { return syscall.EPERM },
			wantMode: unixsock.DefaultMode, wantCalls: 1, wantError: "could not be given to it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(socketDir(t), "lockerd.sock")
			lis, err := unixsock.Listen(path)
			if err != nil {
				t.Fatalf("Listen() error = %v", err)
			}
			defer func() { _ = lis.Close() }()

			core, logs := observer.New(zapcore.DebugLevel)
			script := &scriptedLookup{results: tt.results, gid: gid}
			start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			var clockMu sync.Mutex
			now := start
			if tt.pastWindow {
				now = start.Add(groupNotFoundGrace)
			}
			clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return now }
			lookup := func(ctx context.Context, name string) (uint32, error) {
				clockMu.Lock()
				now = now.Add(tt.step)
				clockMu.Unlock()
				return script.lookup(ctx, name)
			}
			setGroup := tt.setGroup
			if setGroup == nil {
				setGroup = unixsock.SetGroup
			}
			var delays []time.Duration
			r := &groupRetrier{
				path: path, group: "locker", lookup: lookup, setGroup: setGroup, log: zap.New(core),
				now: clock, notFoundUntil: start.Add(groupNotFoundGrace),
				delay: func(n int) time.Duration {
					delays = append(delays, groupRetryDelay(n))
					return time.Millisecond
				},
			}

			done := make(chan struct{})
			go func() { r.run(context.Background()); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("retrier did not finish")
			}

			if got := script.count(); got != tt.wantCalls {
				t.Errorf("lookups = %d, want %d", got, tt.wantCalls)
			}
			for i, d := range delays {
				if d != groupRetryDelay(i) {
					t.Errorf("delay %d = %v, want %v", i, d, groupRetryDelay(i))
				}
			}
			fi, err := os.Lstat(path)
			if err != nil {
				t.Fatalf("Lstat() error = %v", err)
			}
			if fi.Mode().Perm() != tt.wantMode {
				t.Errorf("mode = %04o, want %04o", fi.Mode().Perm(), tt.wantMode)
			}
			for level, want := range map[zapcore.Level]string{
				zapcore.InfoLevel: tt.wantInfo, zapcore.WarnLevel: tt.wantWarn, zapcore.ErrorLevel: tt.wantError,
			} {
				got := logs.FilterLevelExact(level)
				if want == "" {
					if got.Len() != 0 {
						t.Errorf("unexpected %v logs: %v", level, got.All())
					}
					continue
				}
				if got.Len() != 1 || got.FilterMessageSnippet(want).Len() != 1 {
					t.Errorf("%v logs = %v, want exactly one containing %q", level, got.All(), want)
				}
			}
		})
	}
}

func TestGroupRetrierStops(t *testing.T) {
	script := &scriptedLookup{results: []error{errors.New("still down")}}
	r := &groupRetrier{
		path: "/nonexistent", group: "locker", lookup: script.lookup, now: time.Now,
		setGroup: func(string, int) error { t.Error("setGroup called"); return nil },
		delay:    func(int) time.Duration { return time.Millisecond }, log: zap.NewNop(),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.run(ctx); close(done) }()
	for script.count() < 3 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("retrier did not stop when its context ended")
	}
}

func TestGroupRetryDelay(t *testing.T) {
	tests := []struct {
		attempt int
		want    time.Duration
	}{
		{0, groupRetryFastDelay},
		{groupRetryFastAttempts - 1, groupRetryFastDelay},
		{groupRetryFastAttempts, groupRetrySlowDelay},
		{1000, groupRetrySlowDelay},
	}
	for _, tt := range tests {
		if got := groupRetryDelay(tt.attempt); got != tt.want {
			t.Errorf("groupRetryDelay(%d) = %v, want %v", tt.attempt, got, tt.want)
		}
	}
}

func TestSetGroupRefusesNonSocket(t *testing.T) {
	path := filepath.Join(socketDir(t), "file")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := unixsock.SetGroup(path, os.Getegid()); !errors.Is(err, unixsock.ErrNotSocket) {
		t.Errorf("SetGroup() error = %v, want ErrNotSocket", err)
	}
	if err := unixsock.SetGroup(path, -1); err == nil {
		t.Error("SetGroup(-1) error = nil, want an error")
	}
}

func TestListenSocketNotFoundWindow(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	missing := func(_ context.Context, name string) (uint32, error) {
		return 0, fmt.Errorf("group %s: %w", name, nss.ErrNotFound)
	}
	path := filepath.Join(socketDir(t), "lockerd.sock")
	lis, retry, err := listenSocketAt(path, "locker", missing, zap.NewNop(), func() time.Time { return start })
	if err != nil {
		t.Fatalf("listenSocketAt() error = %v", err)
	}
	defer func() { _ = lis.Close() }()
	if retry == nil {
		t.Fatal("no retrier for a group not found at start-up")
	}
	if want := start.Add(groupNotFoundGrace); !retry.notFoundUntil.Equal(want) {
		t.Errorf("notFoundUntil = %v, want %v", retry.notFoundUntil, want)
	}
	if groupNotFoundGrace != 3*time.Minute {
		t.Errorf("groupNotFoundGrace = %v, want 3m", groupNotFoundGrace)
	}
}
