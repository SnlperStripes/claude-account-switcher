package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// A switch on the fake Claude quits it once, swaps the sign-in and the
// cookie store, keeps the account it leaves and starts Claude once.
func TestSwitchOnFakeClaude(t *testing.T) {
	f := fakeApp(t)
	s := twoAccounts(t, f)
	if err := s.switchTo("b", byHand); err != nil {
		t.Fatal(err)
	}
	if id, _ := f.d.activeAccount(); id != "b" {
		t.Fatalf("signed in as %q, want b", id)
	}
	if got := read(t, f.d.cookieFiles()[0]); got != "cookies-b" {
		t.Fatalf("cookie store = %q, want b's", got)
	}
	if cache, err := tokenCacheOf(filepath.Join(s.profileDir("a"), "config.json")); err != nil || cache != "djEwA" {
		t.Fatalf("a's saved token cache = %q, %v", cache, err)
	}
	if quits, launches := f.count(); quits != 1 || launches != 1 {
		t.Fatalf("Claude quit %d and started %d times, want once each", quits, launches)
	}
	if !appRunning() {
		t.Fatal("the fake Claude does not run after it was started again")
	}
}

// A switch holds the computer awake from before Claude quits until a while
// after it starts again, and starts it with the options it was started
// with. When Claude does not quit, the hold ends at once and Claude is not
// started.
func TestRestartKeepsAwakeAndLaunchOptions(t *testing.T) {
	f := fakeApp(t)
	s := twoAccounts(t, f)
	f.restartExe, f.restartArgs = "/opt/Claude/claude", []string{"--ozone-platform=wayland"}
	if err := s.restart(func(string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if f.atQuit != [2]int{1, 0} {
		t.Fatalf("when Claude quit, %d holds were taken and %d freed; want one held", f.atQuit[0], f.atQuit[1])
	}
	if f.atLaunch != [2]int{1, 0} {
		t.Fatalf("when Claude started, %d holds were taken and %d freed; want one still held", f.atLaunch[0], f.atLaunch[1])
	}
	if len(f.launched) != 1 || strings.Join(f.launched[0], " ") != "/opt/Claude/claude --ozone-platform=wayland" {
		t.Fatalf("started %q, want the program and options Claude ran with", f.launched)
	}
	timers := f.timers()
	if len(timers) != 1 || timers[0].wait != awakeAfterStart {
		t.Fatalf("timers %+v, want one that frees the hold after %v", timers, awakeAfterStart)
	}
	if _, frees := f.awake(); frees != 0 {
		t.Fatal("let the computer sleep before Claude had time to take its own keep-awake back")
	}
	timers[0].run()
	if holds, frees := f.awake(); holds != 1 || frees != 1 {
		t.Fatalf("after the timer, %d held and %d freed; want the hold freed", holds, frees)
	}

	f.quitErr = errors.New("Claude did not quit")
	if err := s.restart(func(string) error { return nil }); err == nil {
		t.Fatal("restart went on although Claude did not quit")
	}
	if holds, frees := f.awake(); holds != 2 || frees != 2 {
		t.Fatalf("held %d and freed %d, want the second hold freed when Claude did not quit", holds, frees)
	}
	if len(f.timers()) != 1 {
		t.Fatal("started a timer although Claude was not started")
	}
	if _, launches := f.count(); launches != 1 {
		t.Fatalf("Claude started %d times, want only after the first restart", launches)
	}
}

// A change that fails puts config.json and the cookie store back from the
// backup, and Claude starts again on them.
func TestFailedChangePutsBackupBack(t *testing.T) {
	f := fakeApp(t)
	s := twoAccounts(t, f)
	before := read(t, f.d.configPath())
	err := s.restart(func(string) error {
		if err := restoreProfile(s.app(), s.profileDir("b")); err != nil {
			t.Fatal(err)
		}
		return errors.New("something later failed")
	})
	if err == nil {
		t.Fatal("restart did not report the failed change")
	}
	if read(t, f.d.configPath()) != before || read(t, f.d.cookieFiles()[0]) != "cookies-a" {
		t.Fatal("the backup was not put back")
	}
	if _, launches := f.count(); launches != 1 {
		t.Fatalf("Claude started %d times, want once", launches)
	}
}

// waitFiles sets how long a switch waits for Claude's files to be free.
func waitFiles(t *testing.T, wait time.Duration) {
	t.Helper()
	old := filesWait
	t.Cleanup(func() { filesWait = old })
	filesWait = wait
}

// A helper that lets go of Claude's files a moment after Claude quit does
// not stop the switch: it waits, then looks again before the change.
func TestSwitchWaitsForClaudesFiles(t *testing.T) {
	f := fakeApp(t)
	s := twoAccounts(t, f)
	looks := 0
	f.closed = func(context.Context) error {
		if looks++; looks == 1 {
			return filesInUse{[]string{"Claude Helper"}}
		}
		return nil
	}
	if err := s.switchTo("b", byHand); err != nil {
		t.Fatal(err)
	}
	if id, _ := f.d.activeAccount(); id != "b" || read(t, f.d.cookieFiles()[0]) != "cookies-b" {
		t.Fatalf("signed in as %q, want b", id)
	}
	if looks != 3 {
		t.Fatalf("looked %d times, want twice before the backup and once before the change", looks)
	}
	if len(f.pauses) != 1 || f.pauses[0] != 300*time.Millisecond {
		t.Fatalf("paused %v between looks, want once for 300ms", f.pauses)
	}
}

// One time limit covers the whole wait: every look gets it, a look that runs
// into it ends the wait, and the pause between looks never goes past it.
func TestWaitClosedKeepsOneTimeLimit(t *testing.T) {
	f := fakeApp(t)
	waitFiles(t, 200*time.Millisecond)
	looks := 0
	f.closed = func(ctx context.Context) error {
		looks++
		if deadline, ok := ctx.Deadline(); !ok || deadline.After(time.Now().Add(200*time.Millisecond)) {
			t.Errorf("look %d has the time limit %v, want the wait's", looks, deadline)
		}
		// A look as slow as lsof on a network drive that does not answer.
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Error("the look ran past the wait's time limit")
		}
		return errCheckTimedOut
	}
	if err := waitClosed(f.d); err != errCheckTimedOut || looks != 1 || len(f.pauses) != 0 {
		t.Fatalf("wait = %v after %d looks and pauses %v; want it to end with the look that timed out", err, looks, f.pauses)
	}

	waitFiles(t, 100*time.Millisecond)
	looks = 0
	f.closed = func(context.Context) error {
		if looks++; looks == 1 {
			return filesInUse{[]string{"Claude Helper"}}
		}
		return nil
	}
	if err := waitClosed(f.d); err != nil {
		t.Fatal(err)
	}
	if len(f.pauses) != 1 || f.pauses[0] <= 0 || f.pauses[0] > 100*time.Millisecond {
		t.Fatalf("paused %v, want one pause of at most the 100ms left", f.pauses)
	}
}

// Claude's files still open once the wait is over, or a look that cannot
// tell, call the switch off before it backs anything up or changes it, and
// Claude starts again. The menu says which it was, not that Claude was
// started again by hand.
func TestSwitchCalledOffWhileFilesInUse(t *testing.T) {
	for _, c := range []struct {
		name  string
		found error
		says  string
	}{
		{"a program has them open", filesInUse{[]string{"mdworker", "Claude Helper"}}, "mdworker, Claude Helper still had Claude's files open"},
		{"the look could not tell", errCheckFailed, "could not check"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := fakeApp(t)
			s := twoAccounts(t, f)
			waitFiles(t, 0)
			f.closed = func(context.Context) error { return c.found }
			before := read(t, f.d.configPath())
			s.run(tr("Switch", "切换"), func() error { return s.switchTo("b", byHand) })
			if status := s.snapshot().Status; !strings.Contains(status, c.says) || !strings.Contains(status, "sign-in and chat list were not changed") || strings.Contains(status, "started again") {
				t.Fatalf("menu says %q, want %q", status, c.says)
			}
			if read(t, f.d.configPath()) != before || read(t, f.d.cookieFiles()[0]) != "cookies-a" {
				t.Fatal("changed Claude's files")
			}
			if backups, _ := os.ReadDir(s.backupsDir()); len(backups) != 0 {
				t.Fatal("backed up files a program had open")
			}
			if _, launches := f.count(); launches != 1 {
				t.Fatalf("Claude started %d times, want once", launches)
			}
		})
	}
}

// The look right before the change stops a switch, and Add account, when
// Claude was started again, a program has its files open, or the look cannot
// tell. The sign-in is not written, the backup does not go back over what
// Claude wrote since, and Claude starts again.
func TestLookBeforeChangeStopsSwitch(t *testing.T) {
	for _, add := range []bool{false, true} {
		for name, found := range map[string]error{
			"Claude started again": errSettingsChanged,
			"files open":           filesInUse{[]string{"Claude Helper"}},
			"could not tell":       errCheckFailed,
		} {
			t.Run(fmt.Sprintf("add account %v, %s", add, name), func(t *testing.T) {
				f := fakeApp(t)
				s := twoAccounts(t, f)
				waitFiles(t, 0)
				looks := 0
				f.closed = func(context.Context) error {
					if looks++; looks == 1 {
						return nil // before the backup
					}
					write(t, f.d.cookieFiles()[0], "cookies Claude wrote since")
					return found
				}
				var err error
				if add {
					err = s.addAccount()
				} else {
					err = s.switchTo("b", byHand)
				}
				if !reflect.DeepEqual(err, found) {
					t.Fatalf("got %v, want %v", err, found)
				}
				if id, _ := f.d.activeAccount(); id != "a" || read(t, f.d.cookieFiles()[0]) != "cookies Claude wrote since" {
					t.Fatalf("signed in as %q with cookies %q: the switch or its rollback wrote under Claude", id, read(t, f.d.cookieFiles()[0]))
				}
				if _, launches := f.count(); launches != 1 {
					t.Fatalf("Claude started %d times, want once", launches)
				}
			})
		}
	}
}

// The menu says why the switch was called off in its own language.
func TestFilesCheckInChinese(t *testing.T) {
	inChinese(t)
	if got := (filesInUse{[]string{"mdworker"}}).Error(); !strings.HasPrefix(got, "mdworker 仍然打开着 Claude 的文件") {
		t.Fatalf("error = %q", got)
	}
	if got := errCheckFailed.Error(); !strings.HasPrefix(got, "切换器无法确认 Claude 已关闭") {
		t.Fatalf("error = %q", got)
	}
}

// With a settings journal to settle, that is the first write to Claude's
// files, and the look comes right before it: a refusal leaves the journal
// and config.json as they were. A refusal between applying the journal and
// removing it puts nothing back over what Claude may have written since.
func TestLookBeforeJournalIsApplied(t *testing.T) {
	for _, c := range []struct {
		name    string
		refused int // the look that refuses: 1 before the backup, 2 before applying, 3 before removing
		applied bool
	}{
		{"before the journal is applied", 2, false},
		{"before the journal is removed", 3, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := fakeApp(t)
			s := twoAccounts(t, f)
			waitFiles(t, 0)
			before := read(t, f.d.configPath())
			last := strings.Replace(before, "en-US", "de-DE", 1)
			j := journal(last, sha256Hex([]byte(before)))
			write(t, f.d.journalPath(), j)
			looks := 0
			f.closed = func(context.Context) error {
				if looks++; looks < c.refused {
					return nil
				}
				return filesInUse{[]string{"Claude Helper"}}
			}
			if err := s.switchTo("b", byHand); !reflect.DeepEqual(err, filesInUse{[]string{"Claude Helper"}}) {
				t.Fatalf("switch = %v, want it called off", err)
			}
			want := before
			if c.applied {
				want = last
			}
			if read(t, f.d.configPath()) != want || read(t, f.d.journalPath()) != j || read(t, f.d.cookieFiles()[0]) != "cookies-a" {
				t.Fatalf("config.json %q, journal or cookies changed; want config.json %q and the rest as it was", read(t, f.d.configPath()), want)
			}
		})
	}
}

// A switch called off at the look before the change leaves the chat list to
// Claude, or to the program that has its files open: it does not ask which
// stopped chats continue, marks none of them, and does not sync the chat
// list, which would also tidy up temporary entries a stopped sync left.
func TestRefusalLeavesChatListAlone(t *testing.T) {
	for name, found := range map[string]error{
		"Claude started again": errSettingsChanged,
		"files open":           filesInUse{[]string{"Claude Helper"}},
		"could not tell":       errCheckFailed,
	} {
		t.Run(name, func(t *testing.T) {
			f, s, entry := cutChatSetup(t, func(string) {})
			waitFiles(t, 0)
			before := read(t, entry)
			leftover := filepath.Join(f.d.sessionsDir(), "b", "ob", "local_two.json.1234"+entryTempSuffix)
			write(t, leftover, "{}")
			looks := 0
			f.closed = func(context.Context) error {
				if looks++; looks == 1 {
					return nil // before the backup
				}
				return found
			}
			if err := s.switchTo("b", byHand); !reflect.DeepEqual(err, found) {
				t.Fatalf("switch = %v, want %v", err, found)
			}
			if read(t, entry) != before || len(f.asked) != 0 {
				t.Fatalf("the chat list changed under Claude, or the user was asked: %s", read(t, entry))
			}
			if _, err := os.Stat(leftover); err != nil {
				t.Fatalf("the chat list was synced under Claude: %v", err)
			}
			if _, launches := f.count(); launches != 1 {
				t.Fatalf("Claude started %d times, want once", launches)
			}
		})
	}
}

// Claude found running again ends the wait at once: it would not quit by
// itself, so waiting for it could only make the switch slower.
func TestWaitEndsAtOnceWhenClaudeIsBack(t *testing.T) {
	f := fakeApp(t)
	waitFiles(t, 200*time.Millisecond)
	f.running = true
	if err := waitClosed(f.d); err != errSettingsChanged || len(f.pauses) != 0 {
		t.Fatalf("wait = %v after pauses %v; want errSettingsChanged at once", err, f.pauses)
	}
}

// On Windows and Linux closedCheck finds Claude's files free, and the check
// that Claude does not run, right before the change, is all there is, as
// before: Claude started again by hand right after it quit stops the switch
// there, before the sign-in is written.
func TestClaudeRunsCheckBeforeChangeWithoutFilesCheck(t *testing.T) {
	f := fakeApp(t)
	s := twoAccounts(t, f)
	appClosed = func(context.Context, desktop) error { return nil } // closedCheck on Windows and Linux
	quitApp = func() error {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.running = true
		return nil
	}
	if err := s.switchTo("b", byHand); !errors.Is(err, errSettingsChanged) {
		t.Fatalf("switch = %v, want it called off", err)
	}
	if id, _ := f.d.activeAccount(); id != "a" || read(t, f.d.cookieFiles()[0]) != "cookies-a" {
		t.Fatalf("changed the sign-in under a running Claude: signed in as %q", id)
	}
}

// A last look that hangs until the wait's time is up, as lsof can on a
// network drive that does not answer, gives way to the answer before it, so
// the menu names the program that had the files open.
func TestWaitKeepsAnswerBeforeLookThatHung(t *testing.T) {
	f := fakeApp(t)
	waitFiles(t, 200*time.Millisecond)
	looks := 0
	f.closed = func(ctx context.Context) error {
		if looks++; looks == 1 {
			return filesInUse{[]string{"mdworker"}}
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
			t.Error("the look ran past the wait's time limit")
		}
		return errCheckTimedOut
	}
	if err := waitClosed(f.d); !reflect.DeepEqual(err, filesInUse{[]string{"mdworker"}}) || looks != 2 {
		t.Fatalf("wait = %v after %d looks, want mdworker named after the second look hung", err, looks)
	}
}

// A look that takes more than half the wait leaves too little time for
// another one, so the wait ends with its answer instead of starting a look
// the time limit would cut off.
func TestWaitStartsNoLookItCannotFinish(t *testing.T) {
	f := fakeApp(t)
	waitFiles(t, 200*time.Millisecond)
	looks := 0
	f.closed = func(context.Context) error {
		looks++
		time.Sleep(120 * time.Millisecond) // a slow look, not a pause
		return filesInUse{[]string{"Claude Helper"}}
	}
	err := waitClosed(f.d)
	if !reflect.DeepEqual(err, filesInUse{[]string{"Claude Helper"}}) || looks != 1 || len(f.pauses) != 0 {
		t.Fatalf("wait = %v after %d looks and pauses %v; want one look and no pause", err, looks, f.pauses)
	}
}
