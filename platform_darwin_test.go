package main

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClaude replaces the process check and the quit request for one test.
func fakeClaude(t *testing.T, quits bool) (asked *atomic.Int32) {
	t.Helper()
	asked = &atomic.Int32{}
	var running atomic.Bool
	running.Store(true)
	oldRunning, oldAsk, oldWait, oldGrace := claudeRunning, askQuit, quitWait, quitGrace
	t.Cleanup(func() { claudeRunning, askQuit, quitWait, quitGrace = oldRunning, oldAsk, oldWait, oldGrace })
	claudeRunning = running.Load
	askQuit = func() {
		asked.Add(1)
		if quits {
			running.Store(false)
		}
	}
	quitWait, quitGrace = time.Second, 10*time.Millisecond
	return asked
}

func TestQuitDesktopWaitsForClaude(t *testing.T) {
	asked := fakeClaude(t, true)
	if err := quitDesktop(); err != nil {
		t.Fatalf("quit = %v, want nil", err)
	}
	if asked.Load() != 1 {
		t.Fatalf("asked %d times, want once", asked.Load())
	}
}

// Claude asking whether to stop running chats, with nobody answering, must
// call the switch off rather than end Claude. The real quit request runs
// against fake programs: the only program run is the request to quit.
func TestQuitDesktopNeverForcesClaude(t *testing.T) {
	realAsk := askQuit
	fakeClaude(t, false)
	askQuit = realAsk
	ran := fakePrograms(t, nil)
	err := quitDesktop()
	if !errors.Is(err, errStillRunning) {
		t.Fatalf("quit = %v, want errStillRunning", err)
	}
	if got := ran(); len(got) != 1 || !strings.HasPrefix(got[0], "osascript -e ") || !strings.HasSuffix(got[0], " to quit") {
		t.Fatalf("ran %q, want only the request to quit", got)
	}
	if !desktopRunning() {
		t.Fatal("Claude was ended")
	}
}

// Claude started again during the grace period is not gone.
func TestWaitGoneRechecksAfterGrace(t *testing.T) {
	fakeClaude(t, false)
	var calls atomic.Int32
	claudeRunning = func() bool { return calls.Add(1) != 1 } // gone once, then back
	if waitGone(300 * time.Millisecond) {
		t.Fatal("reported Claude gone although it came back")
	}
}

// A switch called off while Claude still asks whether to stop running chats
// says what to do when the user answers Quit later: nobody starts Claude
// again then.
func TestStillRunningSaysToStartClaude(t *testing.T) {
	if got := errStillRunning.Error(); !strings.Contains(got, "start Claude again yourself") {
		t.Fatalf("error = %q", got)
	}
}

// The menu says why the switch was called off in its own language.
func TestStillRunningInChinese(t *testing.T) {
	inChinese(t)
	if got := errStillRunning.Error(); !strings.HasPrefix(got, "Claude 在一分钟内没有退出") || !strings.Contains(got, "请自己重新启动 Claude") {
		t.Fatalf("error = %q", got)
	}
}
