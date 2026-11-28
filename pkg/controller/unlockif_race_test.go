package controller

import (
	"errors"
	"sync"
	"testing"

	"locker/internal/lock"
)

// ownerCheck returns an UnlockCheck that allows the unlock only when uid holds the lock, like the server's check
// for a non-root caller, and records every holder it approved.
func ownerCheck(uid int, approved *[]int, mu *sync.Mutex) UnlockCheck {
	return func(holder *lock.LockFile) error {
		if holder == nil || holder.UID != uid {
			return errDenied
		}
		mu.Lock()
		*approved = append(*approved, holder.UID)
		mu.Unlock()
		return nil
	}
}

// errDenied is returned by ownerCheck for a lock its uid does not hold.
var errDenied = errors.New("denied")

// TestUnlockIfConcurrent races the holder's unlock, a non-holder's unlock and another user's lock-then-unlock
// against each other. Run it with -race. Whatever the interleaving, the non-holder never releases a lock, every
// released lock was approved for its own holder, and the system ends up unlocked with no lockfile on disk.
func TestUnlockIfConcurrent(t *testing.T) {
	const (
		alice   = 1000
		bob     = 1001
		mallory = 1002
		rounds  = 50
	)
	h := newHarness(t)
	for round := range rounds {
		if err := h.lc.Lock(&lock.LockFile{User: "alice", UID: alice}); err != nil {
			t.Fatalf("round %d: Lock(alice) error = %v", round, err)
		}

		var mu sync.Mutex
		var approved []int
		results := make(map[string]error)
		record := func(who string, err error) {
			mu.Lock()
			defer mu.Unlock()
			results[who] = err
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			<-start
			record("alice", h.lc.UnlockIf(ownerCheck(alice, &approved, &mu)))
		}()
		go func() {
			defer wg.Done()
			<-start
			record("mallory", h.lc.UnlockIf(ownerCheck(mallory, &approved, &mu)))
		}()
		go func() {
			defer wg.Done()
			<-start
			err := h.lc.Lock(&lock.LockFile{User: "bob", UID: bob})
			if err == nil {
				err = h.lc.UnlockIf(ownerCheck(bob, &approved, &mu))
				record("bob-unlock", err)
			} else if !errors.Is(err, ErrAlreadyLocked) {
				record("bob-lock", err)
			}
		}()
		close(start)
		wg.Wait()

		if err := results["mallory"]; err == nil {
			t.Fatalf("round %d: the non-holder released a lock", round)
		} else if !errors.Is(err, errDenied) && !errors.Is(err, ErrNotLocked) {
			t.Fatalf("round %d: non-holder UnlockIf() error = %v", round, err)
		}
		if err := results["bob-lock"]; err != nil {
			t.Fatalf("round %d: Lock(bob) error = %v", round, err)
		}
		if err := results["bob-unlock"]; err != nil {
			t.Fatalf("round %d: bob could not release his own lock: %v", round, err)
		}
		for _, uid := range approved {
			if uid != alice && uid != bob {
				t.Fatalf("round %d: approved an unlock of uid %d", round, uid)
			}
		}
		// alice's unlock is refused only while bob holds the lock, and bob then releases it himself.
		if err := results["alice"]; err != nil && !errors.Is(err, errDenied) {
			t.Fatalf("round %d: holder UnlockIf() error = %v", round, err)
		}
		if st, lf := h.status(t); st != lock.StatusUnlocked {
			t.Fatalf("round %d: Status() = %v (%+v), want unlocked", round, st, lf)
		}
		if fileExists(h.path) {
			t.Fatalf("round %d: lockfile left on disk", round)
		}
	}
}
