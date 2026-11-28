package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	api "locker/api/go"
)

// fullStatus returns a LOCKED status response with every field set.
func fullStatus() *api.StatusResponse {
	return &api.StatusResponse{
		State:           api.StatusResponse_LOCKED,
		User:            "alice",
		Uid:             1000,
		Tty:             "pts/1",
		SessionId:       "42",
		AllowedUsers:    []string{"tom", "jerry"},
		AllowedGroups:   []string{"devs"},
		Reason:          "kernel tests",
		Email:           "alice@example.com",
		UnlockOnExit:    true,
		UnlockTime:      durationpb.New(150 * time.Minute),
		UnlockAfterIdle: durationpb.New(30 * time.Minute),
		LockedAt:        timestamppb.New(testNow.Add(-2*time.Hour - 5*time.Minute)),
	}
}

func TestWriteStatusText(t *testing.T) {
	tests := []struct {
		name string
		resp *api.StatusResponse
		want string
	}{
		{
			name: "unlocked",
			resp: &api.StatusResponse{State: api.StatusResponse_UNLOCKED},
			want: "The system is not locked.\n",
		},
		{
			name: "unknown",
			resp: &api.StatusResponse{State: api.StatusResponse_UNKNOWN},
			want: "The lock state is unknown; check the lockerd log.\n",
		},
		{
			name: "every field",
			resp: fullStatus(),
			want: `The system is locked.

  Held by:  alice (uid 1000, alice@example.com)
  Since:    2026-05-01 10:55 UTC (2h 5m ago)
  Session:  42 on pts/1
  Reason:   kernel tests
  Allowed:  alice, users tom, jerry; members of devs
  Unlocks:  at 2026-05-01 15:30 UTC (in 2h 30m)
            or after 30m of inactivity
            or when alice logs out
`,
		},
		{
			name: "minimal lock",
			resp: &api.StatusResponse{State: api.StatusResponse_LOCKED, User: "root", Uid: 0},
			want: `The system is locked.

  Held by:  root (uid 0)
  Reason:   (none given)
  Allowed:  root only
  Unlocks:  only when root runs 'locker unlock'
`,
		},
		{
			name: "hostile text is sanitised",
			resp: &api.StatusResponse{State: api.StatusResponse_LOCKED, User: "eve\x1b[2J", Reason: "a\nb\x07", Tty: "pts/\x1b[0m9",
				AllowedUsers: []string{"\x1b[31m", "tom"}, UnlockOnExit: true},
			want: `The system is locked.

  Held by:  eve (uid 0)
  Session:  pts/9
  Reason:   a b
  Allowed:  eve, users tom
  Unlocks:  when eve logs out
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b bytes.Buffer
			if err := writeStatusText(&b, tt.resp, testNow); err != nil {
				t.Fatalf("writeStatusText() error = %v", err)
			}
			if got := b.String(); got != tt.want {
				t.Errorf("writeStatusText() =\n%s\nwant\n%s", got, tt.want)
			}
		})
	}
}

func TestSessionText(t *testing.T) {
	tests := []struct{ id, tty, want string }{
		{"42", "pts/1", "42 on pts/1"},
		{"42", "", "42"},
		{"", "pts/1", "pts/1"},
		{"", "", ""},
		{"\x1b[2J", " ", ""},
	}
	for _, tt := range tests {
		if got := sessionText(tt.id, tt.tty); got != tt.want {
			t.Errorf("sessionText(%q, %q) = %q, want %q", tt.id, tt.tty, got, tt.want)
		}
	}
}

func TestWriteStatusJSON(t *testing.T) {
	tests := []struct {
		name string
		resp *api.StatusResponse
		want string
	}{
		{
			name: "unlocked",
			resp: &api.StatusResponse{State: api.StatusResponse_UNLOCKED},
			want: `{"state":"unlocked"}`,
		},
		{
			name: "unknown",
			resp: &api.StatusResponse{},
			want: `{"state":"unknown"}`,
		},
		{
			name: "every field",
			resp: fullStatus(),
			want: `{"state":"locked","user":"alice","uid":1000,"email":"alice@example.com","reason":"kernel tests",` +
				`"tty":"pts/1","session_id":"42","allowed_users":["tom","jerry"],"allowed_groups":["devs"],` +
				`"locked_at":"2026-05-01T10:55:00Z","unlock_on_exit":true,"unlock_at":"2026-05-01T15:30:00Z",` +
				`"unlock_in_seconds":9000,"unlock_after_idle_seconds":1800}`,
		},
		{
			name: "root lock keeps uid and false flags",
			resp: &api.StatusResponse{State: api.StatusResponse_LOCKED, User: "root"},
			want: `{"state":"locked","user":"root","uid":0,"unlock_on_exit":false}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b bytes.Buffer
			if err := writeStatusJSON(&b, tt.resp, testNow); err != nil {
				t.Fatalf("writeStatusJSON() error = %v", err)
			}
			if !json.Valid(b.Bytes()) {
				t.Fatalf("output is not valid JSON: %s", b.String())
			}
			var compact bytes.Buffer
			if err := json.Compact(&compact, b.Bytes()); err != nil {
				t.Fatalf("compact: %v", err)
			}
			if got := compact.String(); got != tt.want {
				t.Errorf("writeStatusJSON() =\n%s\nwant\n%s", got, tt.want)
			}
			if !strings.HasSuffix(b.String(), "}\n") {
				t.Errorf("output does not end with a newline: %q", b.String())
			}
		})
	}
}
