package restic

import (
	"context"
	"errors"
	"testing"
)

var errLocked = &ExitError{Code: exitLocked, Message: "repository is already locked by PID 4110083"}

// commands is the restic command of each call, in order.
func (f *fake) commands() []string {
	var out []string
	for _, c := range f.calls {
		if len(c.args) > 3 {
			out = append(out, c.args[3])
		} else {
			out = append(out, c.args[0])
		}
	}

	return out
}

// once fails the first time and succeeds after.
func once(err error) func() ([]byte, error) {
	failed := false

	return func() ([]byte, error) {
		if failed {
			return nil, nil
		}
		failed = true

		return nil, err
	}
}

func same(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}

	return true
}

func TestALockLeftBehindIsRemovedAndTheCommandTriedAgain(t *testing.T) {
	f := &fake{replies: map[string]func() ([]byte, error){
		"check":  once(errLocked),
		"unlock": reply("successfully removed 1 locks\n", nil),
	}}

	if err := engineWith(t, f).Check(context.Background(), "nas"); err != nil {
		t.Fatalf("the check should pass once the lock is gone: %v", err)
	}
	if got := f.commands(); !same(got, []string{"check", "unlock", "check"}) {
		t.Fatalf("commands = %v", got)
	}
	// --remove-all would take a running backup's lock away too
	if args := f.calls[1].args; len(args) != 1 {
		t.Fatalf("unlock ran with %v", args)
	}
}

func TestALockSomebodyHoldsIsLeftAlone(t *testing.T) {
	// unlock removed nothing: the lock belongs to a restic that is running
	f := &fake{replies: map[string]func() ([]byte, error){
		"check":  reply("", errLocked),
		"unlock": reply("", nil),
	}}

	err := engineWith(t, f).Check(context.Background(), "nas")
	if !errors.Is(err, error(errLocked)) {
		t.Fatalf("err = %v, want the lock error", err)
	}
	if got := f.commands(); !same(got, []string{"check", "unlock"}) {
		t.Fatalf("commands = %v", got)
	}
}

func TestStillLockedAfterUnlockIsTriedOnlyOnce(t *testing.T) {
	f := &fake{replies: map[string]func() ([]byte, error){
		"check":  reply("", errLocked),
		"unlock": reply("successfully removed 1 locks\n", nil),
	}}

	if err := engineWith(t, f).Check(context.Background(), "nas"); !errors.Is(err, error(errLocked)) {
		t.Fatalf("err = %v, want the lock error", err)
	}
	if got := f.commands(); !same(got, []string{"check", "unlock", "check"}) {
		t.Fatalf("commands = %v", got)
	}
}

func TestAFailedUnlockReturnsTheLockError(t *testing.T) {
	f := &fake{replies: map[string]func() ([]byte, error){
		"check":  reply("", errLocked),
		"unlock": reply("", errors.New("no network")),
	}}

	if err := engineWith(t, f).Check(context.Background(), "nas"); !errors.Is(err, error(errLocked)) {
		t.Fatalf("err = %v, want the lock error", err)
	}
}

func TestAnotherFailureIsNotUnlocked(t *testing.T) {
	f := &fake{replies: map[string]func() ([]byte, error){
		"check": reply("", &ExitError{Code: 1, Message: "pack is damaged"}),
	}}

	if err := engineWith(t, f).Check(context.Background(), "nas"); err == nil {
		t.Fatal("the check should fail")
	}
	if got := f.commands(); !same(got, []string{"check"}) {
		t.Fatalf("commands = %v", got)
	}
}

func TestAStoppedCommandIsNotUnlocked(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	f := &fake{replies: map[string]func() ([]byte, error){"check": reply("", errLocked)}}

	if err := engineWith(t, f).Check(ctx, "nas"); err == nil {
		t.Fatal("the check should fail")
	}
	if got := f.commands(); !same(got, []string{"check"}) {
		t.Fatalf("commands = %v", got)
	}
}

func TestAFollowedCommandIsUnlockedToo(t *testing.T) {
	f := &fake{
		streamErrs: []error{errLocked},
		replies:    map[string]func() ([]byte, error){"unlock": reply("successfully removed 1 locks\n", nil)},
	}

	if err := engineWith(t, f).callFollowed(context.Background(), "nas", "backup", "/vol/data"); err != nil {
		t.Fatalf("the backup should pass once the lock is gone: %v", err)
	}
	if got := f.commands(); !same(got, []string{"backup", "unlock", "backup"}) {
		t.Fatalf("commands = %v", got)
	}
}
