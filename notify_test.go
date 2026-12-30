package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func titles(ns []notice) []string {
	var out []string
	for _, n := range ns {
		out = append(out, n.title)
	}
	return out
}

func TestNotices(t *testing.T) {
	now := time.Now()
	s := newSwitcher(t.TempDir())
	a := &Account{UUID: "a", Name: "Work", Usage: &Usage{Session: 50, SessionReset: now.Add(2 * time.Hour), CheckedAt: now}}
	b := &Account{UUID: "b", Name: "Home", Usage: &Usage{Session: 20, CheckedAt: now}}
	s.st.Accounts = []*Account{a, b}
	s.active = "a"

	if got := s.notices(nil, now); len(got) != 0 {
		t.Fatalf("first look said %q", titles(got))
	}

	// The active account gets nearly full and Auto-switch has nowhere to go.
	a.Usage.Session = 97
	got := s.notices(nil, now)
	if len(got) != 1 || got[0].title != "Work is nearly full" || !strings.Contains(got[0].body, "Home has the most room left.") {
		t.Fatalf("nearly full: %+v", got)
	}
	if got := s.notices(nil, now); len(got) != 0 {
		t.Fatalf("still full said %q again", titles(got))
	}

	// Its 5 hours reset while it is still active.
	later := now.Add(3 * time.Hour)
	b.Usage.CheckedAt = later
	got = s.notices(nil, later)
	if len(got) != 1 || got[0].title != "Work has room again" {
		t.Fatalf("reset: %+v", got)
	}

	// Signed out says so once.
	b.Problem = signedOut
	got = s.notices(nil, later)
	if len(got) != 1 || got[0].title != "Home is signed out" {
		t.Fatalf("signed out: %+v", got)
	}
	if got := s.notices(nil, later); len(got) != 0 {
		t.Fatalf("still signed out said %q again", titles(got))
	}
}

// An auto switch that is about to happen says so itself, so nearly full
// stays quiet.
func TestNoticesQuietBeforeAutoSwitch(t *testing.T) {
	now := time.Now()
	s := newSwitcher(t.TempDir())
	a := &Account{UUID: "a", Usage: &Usage{Session: 50, CheckedAt: now}}
	b := &Account{UUID: "b", Usage: &Usage{Session: 20, CheckedAt: now}}
	s.st.Accounts = []*Account{a, b}
	s.active = "a"
	s.notices(nil, now)
	a.Usage.Session = 97
	if got := s.notices(b, now); len(got) != 0 {
		t.Fatalf("said %q before the auto switch", titles(got))
	}
}

// failingSwitchOnA is nearlyFullOnA after a first look that saw room on a,
// on a Claude that will not quit, so an auto switch from a fails. shown
// returns the notifications sent so far.
func failingSwitchOnA(t *testing.T) (f *fakeClaudeApp, s *switcher, shown func() []notice) {
	t.Helper()
	f, s = nearlyFullOnA(t)
	var sent []notice
	s.notify = func(n notice) { sent = append(sent, n) }
	a := s.account("a")
	a.Usage.Session = 50
	s.look() // the first look only records
	a.Usage.Session = 97
	f.quitErr = errors.New("Claude did not quit")
	return f, s, func() []notice { return sent }
}

// failAutoSwitch runs the auto switch to b that a look finds due, which
// fails and pauses Auto-switch.
func failAutoSwitch(t *testing.T, s *switcher) {
	t.Helper()
	target, cause := s.look()
	if target == nil || target.UUID != "b" {
		t.Fatalf("auto switch to %v due, want b", target)
	}
	s.run(tr("Auto switch", "自动切换"), func() error { return s.autoSwitch(target.UUID, cause) })
	if !s.autoPause.After(time.Now()) {
		t.Fatal("no pause after the auto switch failed")
	}
}

// While an auto switch is due, nearly full stays quiet. When the switch
// fails, the next look, in the pause, says the account is nearly full after
// all and that the switch failed. Once, however often the switch fails.
func TestFailedAutoSwitchSaysNearlyFullOnce(t *testing.T) {
	_, s, shown := failingSwitchOnA(t)
	for try := range 3 {
		s.autoPause = time.Time{} // the pause after the last try is over
		failAutoSwitch(t, s)
		if try == 0 && len(shown()) != 0 {
			t.Fatalf("said %q before the look after the failed switch", titles(shown()))
		}
		for range 2 { // the looks in the pause
			if target, _ := s.look(); target != nil {
				t.Fatalf("auto switch to %s due in the pause", target.label())
			}
		}
	}
	got := shown()
	if len(got) != 1 || got[0].title != "Ada is nearly full" || !strings.Contains(got[0].body, "Auto-switch to Bea failed, see the menu.") {
		t.Fatalf("said %+v, want Ada is nearly full once, with the failed switch", got)
	}
}

// An account whose limit resets right after an auto switch from it failed
// is told it has room again.
func TestRoomAgainAfterFailedAutoSwitch(t *testing.T) {
	_, s, shown := failingSwitchOnA(t)
	failAutoSwitch(t, s)
	s.account("a").Usage = &Usage{Session: 3, CheckedAt: time.Now()}
	s.look()
	if got := shown(); len(got) != 1 || got[0].title != "Ada has room again" {
		t.Fatalf("said %q, want Ada has room again", titles(got))
	}
}

// leaveClaudeClosed makes the next switch fail and fail to put Claude's
// files back too, which leaves Claude closed: a file where b's chat folder
// goes fails the switch, and a folder where the journal's temp copy goes
// blocks putting the files back.
func leaveClaudeClosed(t *testing.T, f *fakeClaudeApp) {
	t.Helper()
	f.quitErr = nil
	write(t, filepath.Join(f.d.sessionsDir(), "b"), "not a folder")
	write(t, f.d.journalPath(), journal("{\n\t\"locale\": \"en-US\"\n}", sha256Hex([]byte(read(t, f.d.configPath())))))
	if err := os.MkdirAll(f.d.journalPath()+".switcher-tmp", 0o700); err != nil {
		t.Fatal(err)
	}
}

// An auto switch that fails and cannot put Claude's files back leaves Claude
// closed, and says so. Nearly full stays quiet then, also when an earlier try
// failed the usual way and no look has said so yet: the error in the menu
// matters more.
func TestAutoSwitchThatLeftClaudeClosedSaysSo(t *testing.T) {
	for _, earlier := range []bool{false, true} {
		f, s, shown := failingSwitchOnA(t)
		if earlier {
			failAutoSwitch(t, s)      // Claude does not quit
			s.autoPause = time.Time{} // and the pause is over before a look in it
		}
		leaveClaudeClosed(t, f)
		failAutoSwitch(t, s)
		if status := s.snapshot().Status; !strings.Contains(status, "Claude was not started again") {
			t.Fatalf("menu says %q, want that Claude stays closed", status)
		}
		s.look()
		if got := shown(); len(got) != 1 || got[0].title != "Claude was left closed" || !strings.Contains(got[0].body, "Auto-switch to Bea failed") {
			t.Fatalf("earlier failure %v: said %+v, want only that Claude was left closed", earlier, got)
		}
	}
}

// A nearly full told before, when no account had room, does not use up the
// one about a failed switch: once Bea has room again and the switch there
// fails, Ada is told it is nearly full and that the switch failed.
func TestFailedAutoSwitchAfterEarlierNearlyFull(t *testing.T) {
	f, s := nearlyFullOnA(t)
	var shown []notice
	s.notify = func(n notice) { shown = append(shown, n) }
	a, b := s.account("a"), s.account("b")
	a.Usage.Session, b.Usage.Session = 50, 97
	s.look() // the first look only records
	a.Usage.Session = 97
	s.look() // both full: nearly full, with nowhere to go
	b.Usage = &Usage{Session: 10, CheckedAt: time.Now()}
	f.quitErr = errors.New("Claude did not quit")
	failAutoSwitch(t, s) // its look says Bea has room again
	s.look()
	want := []string{"Ada is nearly full", "Bea has room again", "Ada is nearly full"}
	if got := titles(shown); strings.Join(got, "|") != strings.Join(want, "|") || !strings.Contains(shown[2].body, "Auto-switch to Bea failed") {
		t.Fatalf("said %+v, want %q, the last with the failed switch", shown, want)
	}
}

// After a failed switch is told, a switch away by hand and back, and another
// failed switch from the still full account, that one is told too.
func TestFailedAutoSwitchToldAgainAfterSwitchBack(t *testing.T) {
	f, s, shown := failingSwitchOnA(t)
	failAutoSwitch(t, s)
	s.look()
	f.quitErr = nil
	if err := s.switchTo("b", byHand); err != nil {
		t.Fatal(err)
	}
	s.look()
	if err := s.switchTo("a", byHand); err != nil {
		t.Fatal(err)
	}
	s.look()
	s.autoPause, s.st.LastSwitch = time.Time{}, time.Time{} // the pause and the cooldown are over
	f.quitErr = errors.New("Claude did not quit")
	failAutoSwitch(t, s)
	s.look()
	if got := titles(shown()); len(got) != 2 || got[0] != "Ada is nearly full" || got[1] != "Ada is nearly full" {
		t.Fatalf("said %q, want Ada is nearly full after each failed switch", got)
	}
}

// A failure is forgotten once Claude is on another account: back on the
// account it failed from, still full, nothing brings it up again.
func TestFailedAutoSwitchForgottenAfterSwitchAway(t *testing.T) {
	f, s, shown := failingSwitchOnA(t)
	failAutoSwitch(t, s)
	f.quitErr = nil
	if err := s.switchTo("b", byHand); err != nil {
		t.Fatal(err)
	}
	s.look()
	if err := s.switchTo("a", byHand); err != nil {
		t.Fatal(err)
	}
	s.look()
	if got := shown(); len(got) != 0 {
		t.Fatalf("said %q after switching away and back", titles(got))
	}
}

// A look that ran while the switch was under way may have seen another
// account signed in. The failure still counts for the account the switch
// started from.
func TestFailedAutoSwitchCountsForItsStart(t *testing.T) {
	_, s, shown := failingSwitchOnA(t)
	quitApp = func() error {
		s.mu.Lock()
		s.active = "b" // what a look meanwhile read
		s.mu.Unlock()
		return errors.New("Claude did not quit")
	}
	failAutoSwitch(t, s)
	s.mu.Lock()
	s.active = "a" // what the next check reads: Claude is still on a
	s.mu.Unlock()
	s.look()
	if got := shown(); len(got) != 1 || got[0].title != "Ada is nearly full" {
		t.Fatalf("said %q, want Ada is nearly full", titles(got))
	}
}

// With notifications turned off, the notice after a failed switch is not
// used up: once they are on again, the next look sends it.
func TestMutedNoticeAfterFailedAutoSwitchComesLater(t *testing.T) {
	_, s, shown := failingSwitchOnA(t)
	s.st.NoNotifications = true
	failAutoSwitch(t, s)
	s.look()
	s.st.NoNotifications = false
	s.look()
	if got := shown(); len(got) != 1 || got[0].title != "Ada is nearly full" {
		t.Fatalf("said %q, want Ada is nearly full once notifications are on", titles(got))
	}
}

// An account that is not active and has room again only matters while the
// active one is full.
func TestNoticesRoomAgainOnlyWhenNeeded(t *testing.T) {
	now := time.Now()
	s := newSwitcher(t.TempDir())
	a := &Account{UUID: "a", Usage: &Usage{Session: 20, CheckedAt: now}}
	b := &Account{UUID: "b", Name: "Home", Usage: &Usage{Session: 99, SessionReset: now.Add(time.Hour), CheckedAt: now}}
	s.st.Accounts = []*Account{a, b}
	s.active = "a"
	s.notices(nil, now)
	later := now.Add(2 * time.Hour)
	if got := s.notices(nil, later); len(got) != 0 {
		t.Fatalf("active has room, still said %q", titles(got))
	}

	b.Usage = &Usage{Session: 99, SessionReset: later.Add(time.Hour), CheckedAt: later}
	a.Usage.Session = 98
	s.notices(b, later)
	last := later.Add(2 * time.Hour)
	got := s.notices(nil, last)
	if len(got) != 1 || got[0].title != "Home has room again" {
		t.Fatalf("active full, Home reset: %+v", got)
	}
}

func TestSwitchNotice(t *testing.T) {
	now := time.Now()
	s := newSwitcher(t.TempDir())
	s.st.Accounts = []*Account{{UUID: "a", Name: "Work"}, {UUID: "b", Name: "Home"}}
	n := s.switchNotice(s.st.Accounts[1], nearlyFull, "a", now)
	if n.title != "Switched to Home" || n.body != "Work was nearly full." {
		t.Fatalf("nearly full: %+v", n)
	}
	s.st.SpendUntil = now.Add(time.Hour)
	if n := s.switchNotice(s.st.Accounts[1], spendWeekly, "a", now); !strings.HasPrefix(n.body, "To use up its week") {
		t.Fatalf("spend weekly: %+v", n)
	}
}

func TestSendRespectsToggle(t *testing.T) {
	s := newSwitcher(t.TempDir())
	var shown []notice
	ns := []notice{{"t", "b"}}
	s.send(ns) // -status: nothing to show them
	s.notify = func(n notice) { shown = append(shown, n) }
	s.st.NoNotifications = true
	s.send(ns)
	if len(shown) != 0 {
		t.Fatal("shown while turned off")
	}
	s.st.NoNotifications = false
	s.send(ns)
	if len(shown) != 1 {
		t.Fatalf("shown %d, want 1", len(shown))
	}
}
