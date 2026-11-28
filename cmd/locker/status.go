package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/bgrewell/stencil"

	api "locker/api/go"
	"locker/internal/termtext"
	"locker/internal/timefmt"
)

// statusTimeLayout formats absolute times in the human-readable status.
const statusTimeLayout = "2006-01-02 15:04 MST"

// statusCommand returns the "status" subcommand.
func (c *cli) statusCommand(code *int) *stencil.Command {
	cmd := &stencil.Command{
		Name:    "status",
		Summary: "Show whether the system is locked, by whom and until when",
		Long: `Shows who holds the lock, since when, why, who else may log in and when the
lock ends. With --json the same details are printed as a JSON object for
scripts; times are RFC 3339 and durations are whole seconds.

` + exitCodeHelp,
		Flags: stencil.NewFlagSet(),
		Args:  stencil.ArgSpec{Validate: noArgs},
	}
	cmd.Run = c.action(code, cmd.Name, c.runStatus)
	cmd.Flags.Bool("json", "", "Print the status as JSON", false)
	return cmd
}

// runStatus implements "locker status". It returns exitOK when the system is unlocked and exitLocked when it is
// locked.
func (c *cli) runStatus(sc *stencil.Context) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	client, closeConn, err := c.connect(ctx)
	if err != nil {
		return 0, err
	}
	defer func() {
		_ = closeConn() // The status request has completed; a close error cannot change its outcome.
	}()

	resp, err := client.Status(ctx, &api.StatusRequest{})
	if err != nil {
		return 0, rpcError("cannot get the lock status", err)
	}

	now := c.now()
	if sc.Flags.Bool("json") {
		err = writeStatusJSON(c.stdout, resp, now)
	} else {
		err = writeStatusText(c.stdout, resp, now)
	}
	if err != nil {
		return 0, fmt.Errorf("write status: %w", err)
	}
	return statusExitCode(resp.GetState()), nil
}

// statusExitCode maps a lock state to the status command's exit code.
func statusExitCode(state api.StatusResponse_LockState) int {
	switch state {
	case api.StatusResponse_UNLOCKED:
		return exitOK
	case api.StatusResponse_LOCKED:
		return exitLocked
	default:
		return exitFailed
	}
}

// statusJSON is the JSON form of the lock status. Fields that do not apply are omitted.
type statusJSON struct {
	State                  string   `json:"state"`
	User                   string   `json:"user,omitempty"`
	UID                    *int32   `json:"uid,omitempty"`
	Email                  string   `json:"email,omitempty"`
	Reason                 string   `json:"reason,omitempty"`
	TTY                    string   `json:"tty,omitempty"`
	SessionID              string   `json:"session_id,omitempty"`
	AllowedUsers           []string `json:"allowed_users,omitempty"`
	AllowedGroups          []string `json:"allowed_groups,omitempty"`
	LockedAt               string   `json:"locked_at,omitempty"`
	UnlockOnExit           *bool    `json:"unlock_on_exit,omitempty"`
	UnlockAt               string   `json:"unlock_at,omitempty"`
	UnlockInSeconds        *int64   `json:"unlock_in_seconds,omitempty"`
	UnlockAfterIdleSeconds *int64   `json:"unlock_after_idle_seconds,omitempty"`
}

// stateName returns the lower-case name of a lock state used in the JSON output.
func stateName(state api.StatusResponse_LockState) string {
	switch state {
	case api.StatusResponse_LOCKED:
		return "locked"
	case api.StatusResponse_UNLOCKED:
		return "unlocked"
	default:
		return "unknown"
	}
}

// writeStatusJSON writes resp to w as an indented statusJSON object. The unlock time is given both as an
// absolute time computed from now and as the remaining seconds.
func writeStatusJSON(w io.Writer, resp *api.StatusResponse, now time.Time) error {
	out := statusJSON{State: stateName(resp.GetState())}
	if resp.GetState() == api.StatusResponse_LOCKED {
		uid := resp.GetUid()
		onExit := resp.GetUnlockOnExit()
		out.User = resp.GetUser()
		out.UID = &uid
		out.Email = resp.GetEmail()
		out.Reason = resp.GetReason()
		out.TTY = resp.GetTty()
		out.SessionID = resp.GetSessionId()
		out.AllowedUsers = resp.GetAllowedUsers()
		out.AllowedGroups = resp.GetAllowedGroups()
		out.UnlockOnExit = &onExit
		if resp.GetLockedAt() != nil {
			out.LockedAt = resp.GetLockedAt().AsTime().In(now.Location()).Format(time.RFC3339)
		}
		if resp.GetUnlockTime() != nil {
			left := resp.GetUnlockTime().AsDuration()
			secs := int64(left / time.Second)
			out.UnlockAt = now.Add(left).Format(time.RFC3339)
			out.UnlockInSeconds = &secs
		}
		if resp.GetUnlockAfterIdle() != nil {
			secs := int64(resp.GetUnlockAfterIdle().AsDuration() / time.Second)
			out.UnlockAfterIdleSeconds = &secs
		}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// writeStatusText writes a human-readable description of resp to w. Every value that came from the lock holder
// is sanitised, since it is shown on another user's terminal.
func writeStatusText(w io.Writer, resp *api.StatusResponse, now time.Time) error {
	switch resp.GetState() {
	case api.StatusResponse_UNLOCKED:
		_, err := fmt.Fprintln(w, "The system is not locked.")
		return err
	case api.StatusResponse_LOCKED:
	default:
		_, err := fmt.Fprintln(w, "The lock state is unknown; check the lockerd log.")
		return err
	}

	user := clean(resp.GetUser(), termtext.MaxUserRunes)
	holder := fmt.Sprintf("%s (uid %d", user, resp.GetUid())
	if email := clean(resp.GetEmail(), termtext.MaxEmailRunes); email != "" {
		holder += ", " + email
	}
	holder += ")"

	type row struct{ label, value string }
	rows := []row{{"Held by", holder}}
	if resp.GetLockedAt() != nil {
		at := resp.GetLockedAt().AsTime()
		rows = append(rows, row{"Since", at.In(now.Location()).Format(statusTimeLayout) + " (" + timefmt.Relative(at, now) + ")"})
	}
	if session := sessionText(resp.GetSessionId(), resp.GetTty()); session != "" {
		rows = append(rows, row{"Session", session})
	}
	rows = append(rows, row{"Reason", orNone(clean(resp.GetReason(), termtext.MaxReasonRunes))})
	rows = append(rows, row{"Allowed", allowedText(user, resp.GetAllowedUsers(), resp.GetAllowedGroups())})
	for i, cond := range unlockConditions(resp, user, now) {
		label := ""
		if i == 0 {
			label = "Unlocks"
		}
		rows = append(rows, row{label, cond})
	}

	var b strings.Builder
	b.WriteString("The system is locked.\n\n")
	for _, r := range rows {
		label := ""
		if r.label != "" {
			label = r.label + ":"
		}
		fmt.Fprintf(&b, "  %-9s %s\n", label, r.value)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// unlockConditions lists, one per entry, the ways the lock described by resp ends.
func unlockConditions(resp *api.StatusResponse, user string, now time.Time) []string {
	var conds []string
	if resp.GetUnlockTime() != nil {
		left := resp.GetUnlockTime().AsDuration()
		conds = append(conds, fmt.Sprintf("at %s (in %s)", now.Add(left).Format(statusTimeLayout), timefmt.Duration(left)))
	}
	if resp.GetUnlockAfterIdle() != nil {
		conds = append(conds, "after "+timefmt.Duration(resp.GetUnlockAfterIdle().AsDuration())+" of inactivity")
	}
	if resp.GetUnlockOnExit() {
		conds = append(conds, "when "+user+" logs out")
	}
	if len(conds) == 0 {
		conds = append(conds, "only when "+user+" runs 'locker unlock'")
	}
	for i := 1; i < len(conds); i++ {
		conds[i] = "or " + conds[i]
	}
	return conds
}

// sessionText describes the holder's login session as "<id> on <tty>", or whichever of the two is known.
func sessionText(id, tty string) string {
	id, tty = clean(id, termtext.MaxUserRunes), clean(tty, termtext.MaxUserRunes)
	switch {
	case id != "" && tty != "":
		return id + " on " + tty
	case id != "":
		return id
	default:
		return tty
	}
}

// allowedText describes who besides the holder may log in.
func allowedText(holder string, users, groups []string) string {
	var parts []string
	if names := cleanList(users); len(names) > 0 {
		parts = append(parts, "users "+strings.Join(names, ", "))
	}
	if names := cleanList(groups); len(names) > 0 {
		parts = append(parts, "members of "+strings.Join(names, ", "))
	}
	if len(parts) == 0 {
		return holder + " only"
	}
	return holder + ", " + strings.Join(parts, "; ")
}

// clean sanitises s for display and caps it at maxRunes runes.
func clean(s string, maxRunes int) string {
	return strings.TrimSpace(termtext.Sanitize(s, maxRunes))
}

// cleanList sanitises each name in names, dropping any that end up empty.
func cleanList(names []string) []string {
	var out []string
	for _, n := range names {
		if c := clean(n, termtext.MaxUserRunes); c != "" {
			out = append(out, c)
		}
	}
	return out
}

// orNone returns s, or "(none given)" when s is empty.
func orNone(s string) string {
	if s == "" {
		return "(none given)"
	}
	return s
}
