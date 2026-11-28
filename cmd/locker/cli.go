package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/bgrewell/stencil"

	api "locker/api/go"
)

// appName is the name the CLI uses for itself in help and messages.
const appName = "locker"

// defaultRPCTimeout bounds each command's conversation with lockerd, including connecting.
const defaultRPCTimeout = 5 * time.Second

// shortUsage is printed when locker is run without a command or with an unknown one.
const shortUsage = `Usage: locker <command> [flags]

Commands:
  lock     Lock the system so that only you and the users you allow can log in
  unlock   Release your lock
  status   Show whether the system is locked, by whom and until when

Run 'locker --help' or 'locker <command> --help' for details.
`

// exitCodeHelp documents the exit codes in the help text.
const exitCodeHelp = `Exit codes:
  0  success (for status: the system is not locked)
  1  status only: the system is locked
  2  usage error, such as an unknown command or an invalid flag value
  3  the request failed, for example because the system is already locked
  4  lockerd could not be reached`

// connectFunc opens a connection to lockerd. It returns the client and a function that closes the connection.
type connectFunc func(ctx context.Context) (api.LockerServiceClient, func() error, error)

// cli holds the dependencies of the locker command. Its zero value is not usable; create one with newCLI.
type cli struct {
	stdout  io.Writer
	stderr  io.Writer
	connect connectFunc
	session sessionLookup
	now     func() time.Time
	timeout time.Duration
	version stencil.VersionInfo
}

// option configures a cli.
type option func(*cli)

// withOutput sets the writers for normal output and for errors.
func withOutput(stdout, stderr io.Writer) option {
	return func(c *cli) {
		c.stdout, c.stderr = stdout, stderr
	}
}

// withConnector sets the function used to reach lockerd.
func withConnector(f connectFunc) option {
	return func(c *cli) { c.connect = f }
}

// withSessionLookup sets the function used to find the caller's login session.
func withSessionLookup(f sessionLookup) option {
	return func(c *cli) { c.session = f }
}

// withClock sets the function used to get the current time.
func withClock(now func() time.Time) option {
	return func(c *cli) { c.now = now }
}

// withVersion sets the build information shown by --version.
func withVersion(v stencil.VersionInfo) option {
	return func(c *cli) { c.version = v }
}

// newCLI returns a cli that talks to lockerd at defaultAddress and writes to the process's stdout and stderr,
// adjusted by opts.
func newCLI(opts ...option) *cli {
	c := &cli{
		stdout:  os.Stdout,
		stderr:  os.Stderr,
		connect: grpcConnector(defaultAddress),
		session: getSessionStatus,
		now:     time.Now,
		timeout: defaultRPCTimeout,
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.version.Version == "" {
		c.version.Version = "dev"
	}
	return c
}

// commandFunc is the body of a subcommand. It returns the exit code to use when it succeeds; an error is
// reported on stderr and mapped to an exit code by exitCodeFor.
type commandFunc func(sc *stencil.Context) (int, error)

// run executes the command line args and returns the process exit code.
//
// Help and version text that stencil prints is buffered and sent to stdout on success or to stderr on a usage
// error, so that every error and the usage shown with it go to stderr.
func (c *cli) run(args []string) int {
	code := exitOK
	var helpOut bytes.Buffer
	app := stencil.NewApp(
		stencil.WithName(appName),
		stencil.WithDescription("Keeps other users off a shared system while you work on it, "+
			"except the users and groups you allow."),
		stencil.WithVersionInfo(c.version),
		stencil.WithColorMode(stencil.ColorOff),
		stencil.WithIO(os.Stdin, &helpOut, c.stderr),
		stencil.WithRootCommand(c.rootCommand(&code)),
	)
	if rc := app.Execute(args); rc != exitOK {
		c.copyOut(c.stderr, &helpOut)
		return rc
	}
	c.copyOut(c.stdout, &helpOut)
	return code
}

// copyOut writes buf to w. A failed write to the terminal cannot be reported anywhere useful, so it is ignored.
func (c *cli) copyOut(w io.Writer, buf *bytes.Buffer) {
	_, _ = buf.WriteTo(w)
}

// action wraps fn as a stencil run function. The exit code fn returns, or the one its error maps to, is stored in
// code, and the error is printed to stderr. It always returns nil so that stencil does not print the error again
// or override the exit code.
func (c *cli) action(code *int, name string, fn commandFunc) stencil.RunFunc {
	return func(sc *stencil.Context) error {
		rc, err := fn(sc)
		if err != nil {
			c.errorf("%v", err)
			var uerr *usageError
			if errors.As(err, &uerr) {
				_, _ = fmt.Fprintf(c.stderr, "Run '%s %s --help' for usage.\n", appName, name)
			}
			rc = exitCodeFor(err)
		}
		*code = rc
		return nil
	}
}

// errorf prints a message prefixed with the application name to stderr.
func (c *cli) errorf(format string, args ...any) {
	_, _ = fmt.Fprintf(c.stderr, appName+": "+format+"\n", args...)
}

// noArgs rejects positional arguments for commands that take none.
func noArgs(args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("unexpected argument %q", args[0])
	}
	return nil
}

// rootCommand builds the command tree. Each subcommand stores its exit code in code.
func (c *cli) rootCommand(code *int) *stencil.Command {
	root := &stencil.Command{
		Name:    appName,
		Summary: "Lock a shared system for exclusive use",
		Long: `Examples:
  locker lock -t 2h -r "kernel testing" -u tom -g devs
  locker lock --until 17:30 --no-auto-unlock
  locker status --json
  locker unlock

` + exitCodeHelp,
		PersistentFlags: stencil.NewFlagSet(),
		Flags:           stencil.NewFlagSet(),
		Run: func(sc *stencil.Context) error {
			if len(sc.Args) == 0 {
				c.errorf("a command is required")
			} else {
				c.errorf("unknown command %q", sc.Args[0])
			}
			_, _ = io.WriteString(c.stderr, shortUsage)
			*code = exitUsage
			return nil
		},
	}
	root.PersistentFlags.Bool("verbose", "v", "Print diagnostic notes to stderr", false)
	root.Sub = []*stencil.Command{
		c.lockCommand(code),
		c.unlockCommand(code),
		c.statusCommand(code),
	}
	return root
}
