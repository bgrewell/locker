package main

import (
	"context"
	"fmt"

	"github.com/bgrewell/stencil"

	api "locker/api/go"
)

// unlockCommand returns the "unlock" subcommand.
func (c *cli) unlockCommand(code *int) *stencil.Command {
	cmd := &stencil.Command{
		Name:    "unlock",
		Summary: "Release your lock",
		Long:    "Releases the system lock so that everyone can log in again.",
		Flags:   stencil.NewFlagSet(),
		Args:    stencil.ArgSpec{Validate: noArgs},
	}
	cmd.Run = c.action(code, cmd.Name, c.runUnlock)
	return cmd
}

// runUnlock implements "locker unlock".
func (c *cli) runUnlock(*stencil.Context) (int, error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	client, closeConn, err := c.connect(ctx)
	if err != nil {
		return 0, err
	}
	defer func() {
		_ = closeConn() // The unlock request has completed; a close error cannot change its outcome.
	}()

	if _, err := client.Unlock(ctx, &api.UnlockRequest{}); err != nil {
		return 0, rpcError("cannot unlock the system", err)
	}
	_, err = fmt.Fprintln(c.stdout, "System unlocked. Everyone can log in again.")
	return exitOK, err
}
