package session

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// scriptRunner answers loginctl invocations by their last argument (the user or session ID).
type scriptRunner struct {
	users    map[string]string // uid -> show-user output
	userErr  map[string]string // uid -> stderr of a failing show-user
	sessions map[string]string // session ID -> show-session output
}

func (s scriptRunner) run(_ context.Context, _ string, args ...string) ([]byte, []byte, error) {
	key := args[len(args)-1]
	switch args[0] {
	case "show-user":
		if msg, ok := s.userErr[key]; ok {
			return nil, []byte(msg), errExit
		}
		return []byte(s.users[key]), nil, nil
	case "show-session":
		out, ok := s.sessions[key]
		if !ok {
			return nil, []byte("No session '" + key + "' known"), errExit
		}
		return []byte(out), nil, nil
	}
	return nil, []byte("unexpected command"), errExit
}

func TestUserSession(t *testing.T) {
	r := scriptRunner{
		users: map[string]string{
			"1000": "Display=3\nSessions=3 4\n",                  // GNOME user: display session wins
			"1001": "Display=\nSessions=7\n",                     // one SSH session
			"1002": "Display=\nSessions=8 9\n",                   // two open sessions, no display
			"1003": "Display=\nSessions=10 11\n",                 // one open, one closing
			"1004": "Display=\nSessions=12\n",                    // only a closing session
			"1005": "Display=\nSessions=\n",                      // lingering user without sessions
			"1006": "Display=self\nSessions=13 gone\n",           // bogus display ignored, vanished session skipped
			"1007": "Sessions=14 15\nDisplay=\n",                 // query failure for a listed session
			"1008": "Display=\nSessions=c4\n",                    // console session ID
			"1009": "Display=16\nSessions=16\nState=lingering\n", // extra properties ignored
		},
		userErr: map[string]string{
			"2000": "Failed to get user: User ID 2000 is not logged in or lingering",
			"2001": "Failed to look up user 2001: No such process",
			"2002": "Failed to connect to bus: Permission denied",
		},
		sessions: map[string]string{
			"7":  "State=active\nUser=1001\n",
			"8":  "State=active\nUser=1002\n",
			"9":  "State=online\nUser=1002\n",
			"10": "State=closing\nUser=1003\n",
			"11": "State=active\nUser=1003\n",
			"12": "State=closing\nUser=1004\n",
			"13": "State=active\nUser=1006\n",
			"14": "State=active\nUser=1007\n",
			"15": "TTY=pts/1\n", // no State: a query failure
			"c4": "State=online\nUser=1008\n",
		},
	}
	tests := []struct {
		name    string
		uid     uint32
		want    string
		wantErr []error
		anyErr  bool
	}{
		{name: "display session", uid: 1000, want: "3"},
		{name: "only session", uid: 1001, want: "7"},
		{name: "several sessions", uid: 1002, wantErr: []error{ErrNoSession, ErrAmbiguousSession}},
		{name: "closing sessions skipped", uid: 1003, want: "11"},
		{name: "only a closing session", uid: 1004, wantErr: []error{ErrNoSession}},
		{name: "no sessions", uid: 1005, wantErr: []error{ErrNoSession}},
		{name: "invalid display and vanished session", uid: 1006, want: "13"},
		{name: "session query failure", uid: 1007, anyErr: true},
		{name: "console session", uid: 1008, want: "c4"},
		{name: "extra properties", uid: 1009, want: "16"},
		{name: "not logged in", uid: 2000, wantErr: []error{ErrNoSession}},
		{name: "unknown user", uid: 2001, wantErr: []error{ErrNoSession}},
		{name: "logind unreachable", uid: 2002, anyErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := New(WithRunner(r.run))
			got, err := c.UserSession(context.Background(), tt.uid)
			switch {
			case tt.wantErr != nil:
				for _, want := range tt.wantErr {
					if !errors.Is(err, want) {
						t.Errorf("UserSession() error = %v, want %v", err, want)
					}
				}
			case tt.anyErr:
				if err == nil {
					t.Fatalf("UserSession() = %q, want an error", got)
				}
				if errors.Is(err, ErrNoSession) {
					t.Errorf("UserSession() error = %v, must not look like a missing session", err)
				}
			case err != nil:
				t.Fatalf("UserSession() error = %v", err)
			}
			if got != tt.want {
				t.Errorf("UserSession() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestUserSessionInvocation(t *testing.T) {
	r := &fakeRunner{stdout: "Display=3\n"}
	c := New(WithRunner(r.run), WithLoginctl("/usr/bin/loginctl"))
	if _, err := c.UserSession(context.Background(), 1000); err != nil {
		t.Fatalf("UserSession() error = %v", err)
	}
	got := strings.Join(r.calls[0], " ")
	if want := "/usr/bin/loginctl show-user --no-pager -p Display -p Sessions -- 1000"; got != want {
		t.Errorf("invocation = %q, want %q", got, want)
	}
}
