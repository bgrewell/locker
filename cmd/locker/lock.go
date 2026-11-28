package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/bgrewell/stencil"
	"google.golang.org/protobuf/types/known/durationpb"

	api "locker/api/go"
	"locker/internal/timefmt"
)

// lockOptions holds the validated settings of a lock command.
type lockOptions struct {
	reason        string
	email         string
	allowedUsers  []string
	allowedGroups []string
	autoUnlock    bool
	// unlockAfter is the time until the automatic unlock, or zero for none.
	unlockAfter time.Duration
	// idleAfter is the idle time after which the lock is released, or zero for none.
	idleAfter time.Duration
}

// lockCommand returns the "lock" subcommand.
func (c *cli) lockCommand(code *int) *stencil.Command {
	cmd := &stencil.Command{
		Name:    "lock",
		Summary: "Lock the system so that only you and the users you allow can log in",
		Long: `Takes the system lock for your login session. While it is held, other users
are refused at login unless you allow them with --users-allowed or
--groups-allowed. By default the lock is released when you log out.

Examples:
  locker lock -t 2h -r "kernel testing"
  locker lock --until 17:30 -u tom,jerry -g devs
  locker lock -i 30m --no-auto-unlock`,
		Flags: stencil.NewFlagSet(),
		Args:  stencil.ArgSpec{Validate: noArgs},
	}
	cmd.Run = c.action(code, cmd.Name, c.runLock)
	f := cmd.Flags
	f.String("reason", "r", "Reason for the lock, shown to users who are refused", "")
	f.String("email", "m", "Contact email shown to users who are refused (looked up if not given)", "")
	f.StringArray("users-allowed", "u", "Users allowed to log in while locked (comma-separated or repeated)", nil)
	f.StringArray("groups-allowed", "g", "Groups whose members may log in while locked (comma-separated or repeated)", nil)
	f.String("time-unlock", "t", "Unlock automatically after this duration, e.g. 45m or 2h", "")
	f.String("until", "", "Unlock automatically at this time: HH:MM (next occurrence) or RFC 3339", "")
	f.String("idle-time-unlock", "i", "Unlock automatically after this much idle time, e.g. 30m", "")
	f.Bool("auto-unlock", "a", "Unlock when you log out; disable with --no-auto-unlock", true)
	return cmd
}

// lockOptionsFromFlags validates the lock flags in flags against the current time now.
func lockOptionsFromFlags(flags *stencil.ResolvedFlags, now time.Time) (lockOptions, error) {
	opts := lockOptions{
		reason:        strings.TrimSpace(flags.String("reason")),
		email:         strings.TrimSpace(flags.String("email")),
		allowedUsers:  splitList(flags.StringArray("users-allowed")),
		allowedGroups: splitList(flags.StringArray("groups-allowed")),
		autoUnlock:    flags.Bool("auto-unlock"),
	}

	timeUnlock := flags.String("time-unlock")
	until := flags.String("until")
	if strings.TrimSpace(timeUnlock) != "" && strings.TrimSpace(until) != "" {
		return lockOptions{}, usagef("--time-unlock and --until cannot be used together")
	}
	var err error
	if opts.unlockAfter, err = parsePositiveDuration("time-unlock", timeUnlock); err != nil {
		return lockOptions{}, err
	}
	if strings.TrimSpace(until) != "" {
		t, err := parseUntil(until, now)
		if err != nil {
			return lockOptions{}, err
		}
		opts.unlockAfter = t.Sub(now)
	}
	if opts.idleAfter, err = parsePositiveDuration("idle-time-unlock", flags.String("idle-time-unlock")); err != nil {
		return lockOptions{}, err
	}
	return opts, nil
}

// runLock implements "locker lock".
func (c *cli) runLock(sc *stencil.Context) (int, error) {
	now := c.now()
	opts, err := lockOptionsFromFlags(sc.Flags, now)
	if err != nil {
		return 0, err
	}

	sessionID, tty, user, uid, err := c.session()
	if err != nil {
		return 0, fmt.Errorf("cannot determine your login session: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	client, closeConn, err := c.connect(ctx)
	if err != nil {
		return 0, err
	}
	defer func() {
		_ = closeConn() // The lock request has completed; a close error cannot change its outcome.
	}()

	if opts.email == "" {
		email, err := getUserEmail(ctx, client, user)
		if err != nil && sc.Flags.Bool("verbose") {
			c.errorf("note: continuing without a contact email: %v", err)
		}
		opts.email = email
	}

	req := &api.LockRequest{
		User:          user,
		Uid:           int32(uid),
		Tty:           tty,
		SessionId:     sessionID,
		AllowedUsers:  opts.allowedUsers,
		AllowedGroups: opts.allowedGroups,
		Reason:        opts.reason,
		Email:         opts.email,
		UnlockOnExit:  opts.autoUnlock,
	}
	if opts.unlockAfter > 0 {
		req.UnlockTime = durationpb.New(opts.unlockAfter)
	}
	if opts.idleAfter > 0 {
		req.UnlockAfterIdle = durationpb.New(opts.idleAfter)
	}

	if _, err := client.Lock(ctx, req); err != nil {
		return 0, rpcError("cannot lock the system", err)
	}
	_, err = fmt.Fprintln(c.stdout, lockMessage(opts, now))
	return exitOK, err
}

// getUserEmail asks lockerd for the contact email of username. It returns an empty address and no error when
// lockerd knows none, and an error when the lookup fails.
func getUserEmail(ctx context.Context, client api.LockerServiceClient, username string) (string, error) {
	resp, err := client.Email(ctx, &api.EmailRequest{Username: username})
	if err != nil {
		return "", rpcError("look up the email address of "+username, err)
	}
	if !resp.GetFound() {
		return "", nil
	}
	return strings.TrimSpace(resp.GetEmail()), nil
}

// lockMessage returns the confirmation printed after a successful lock, for example "System locked. Only you,
// tom and members of devs can log in. Auto-unlocks at 15:30 (in 2h) or when you log out."
func lockMessage(opts lockOptions, now time.Time) string {
	who := []string{"you"}
	who = append(who, opts.allowedUsers...)
	for _, g := range opts.allowedGroups {
		who = append(who, "members of "+g)
	}

	var conds []string
	if opts.unlockAfter > 0 {
		at := now.Add(opts.unlockAfter)
		conds = append(conds, fmt.Sprintf("at %s (in %s)", clockTime(at, now), timefmt.Duration(opts.unlockAfter)))
	}
	if opts.idleAfter > 0 {
		conds = append(conds, "after "+timefmt.Duration(opts.idleAfter)+" of inactivity")
	}
	if opts.autoUnlock {
		conds = append(conds, "when you log out")
	}

	msg := "System locked. Only " + joinList(who, "and") + " can log in."
	if len(conds) == 0 {
		return msg + " It stays locked until you run 'locker unlock'."
	}
	return msg + " Auto-unlocks " + joinList(conds, "or") + "."
}

// clockTime formats t for a message read at now: just the time of day when t is on the same day as now, and the
// date as well otherwise.
func clockTime(t, now time.Time) string {
	t = t.In(now.Location())
	y1, m1, d1 := t.Date()
	y2, m2, d2 := now.Date()
	if y1 == y2 && m1 == m2 && d1 == d2 {
		return t.Format("15:04")
	}
	return t.Format("Mon 2 Jan 15:04")
}

// joinList joins items as an English list with the given conjunction: "a", "a and b", "a, b and c".
func joinList(items []string, conj string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	default:
		return strings.Join(items[:len(items)-1], ", ") + " " + conj + " " + items[len(items)-1]
	}
}
