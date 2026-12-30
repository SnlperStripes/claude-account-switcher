package main

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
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
	t.Cleanup(func() { startFrom = "" })
	fakePrograms(t, nil) // the look for where Claude is installed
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
// against fake programs: nothing runs but lookups and the request to quit.
func TestQuitDesktopNeverForcesClaude(t *testing.T) {
	realAsk := askQuit
	fakeClaude(t, false)
	askQuit = realAsk
	ran := fakePrograms(t, nil)
	err := quitDesktop()
	if !errors.Is(err, errStillRunning) {
		t.Fatalf("quit = %v, want errStillRunning", err)
	}
	quits := 0
	for _, cmd := range ran() {
		switch {
		case strings.HasPrefix(cmd, "osascript -e ") && strings.HasSuffix(cmd, " to quit"):
			quits++
		case strings.HasPrefix(cmd, "lsappinfo info "):
		default:
			t.Fatalf("ran %q, want only lookups and the request to quit", cmd)
		}
	}
	if quits != 1 {
		t.Fatalf("asked Claude to quit %d times, want once", quits)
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

func TestFindClaude(t *testing.T) {
	for _, c := range []struct {
		name          string
		pgrep, lsinfo fakeProgram
		want          bool
	}{
		{"process found", fakeProgram{code: 0}, fakeProgram{}, true},
		{"process renamed, app ID found", fakeProgram{code: 1}, fakeProgram{out: "\"pid\"=4242\n"}, true},
		{"not running", fakeProgram{code: 1}, fakeProgram{}, false},
		{"pgrep failed", fakeProgram{code: 2}, fakeProgram{}, true},
		{"lsappinfo failed", fakeProgram{code: 1}, fakeProgram{code: 1}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakePrograms(t, map[string]fakeProgram{"pgrep": c.pgrep, "lsappinfo": c.lsinfo})
			if got := findClaude(); got != c.want {
				t.Fatalf("running = %v, want %v", got, c.want)
			}
		})
	}
}

// claudeData is a fake Claude data folder with config.json and the cookie
// store, but neither journal.
func claudeData(t *testing.T) desktop {
	t.Helper()
	d := desktop{dir: t.TempDir()}
	write(t, d.configPath(), "{}")
	write(t, d.cookieFiles()[0], "SQLite format 3")
	return d
}

// The look before a switch reads or writes Claude's files tells Claude
// found running, programs that have the files open, and a look that could
// not tell, apart.
func TestClosedCheck(t *testing.T) {
	closed := map[string]fakeProgram{"pgrep": {code: 1}, "/usr/sbin/lsof": {code: 1}}
	with := func(name string, p fakeProgram) map[string]fakeProgram {
		m := maps.Clone(closed)
		m[name] = p
		return m
	}
	for _, c := range []struct {
		name    string
		answers map[string]fakeProgram
		want    error
	}{
		{"closed and free", closed, nil},
		{"Claude running", with("pgrep", fakeProgram{}), errSettingsChanged},
		{"Claude renamed, app ID found", with("lsappinfo", fakeProgram{out: "\"pid\"=4242\n"}), errSettingsChanged},
		{"pgrep failed", with("pgrep", fakeProgram{code: 2}), errCheckFailed},
		{"lsappinfo failed", with("lsappinfo", fakeProgram{code: 1}), errCheckFailed},
		{"programs have the files open", with("/usr/sbin/lsof", fakeProgram{out: "p501\ncClaude Helper\nf27\np502\ncClaude Helper\nf31\np9\ncmdworker\nf4\n"}), filesInUse{[]string{"Claude Helper", "mdworker"}}},
		// The cookie store is open and config.json is not: lsof exits with 1 all the same.
		{"only some files open", with("/usr/sbin/lsof", fakeProgram{out: "p15404\ncClaude Helper\nf27\n", code: 1}), filesInUse{[]string{"Claude Helper"}}},
		// A program whose name lsof did not print still has the files open.
		{"a program without a name", with("/usr/sbin/lsof", fakeProgram{out: "p77\nf4\n"}), filesInUse{[]string{"a program without a name"}}},
		{"lsof failed", with("/usr/sbin/lsof", fakeProgram{code: 2}), errCheckFailed},
		{"lsof found nobody but could not look everywhere", with("/usr/sbin/lsof", fakeProgram{code: 1, stderr: "lsof: status error on Cookies: Permission denied\n"}), errCheckFailed},
		// The switcher reads config.json for a moment, as a usage check does.
		// lsof exits with 0 when every file asked about is open, also when
		// only the switcher has them open, and with 1 when only some are.
		{"only the switcher, every file", with("/usr/sbin/lsof", fakeProgram{out: "p" + strconv.Itoa(os.Getpid()) + "\nccas\nf9\nf10\n"}), nil},
		{"only the switcher, some files", with("/usr/sbin/lsof", fakeProgram{out: "p" + strconv.Itoa(os.Getpid()) + "\nccas\nf9\n", code: 1}), nil},
		{"only the switcher, but lsof warned", with("/usr/sbin/lsof", fakeProgram{out: "p" + strconv.Itoa(os.Getpid()) + "\nccas\nf9\nf10\n", stderr: "lsof: WARNING: something\n"}), errCheckFailed},
		{"the switcher and a program", with("/usr/sbin/lsof", fakeProgram{out: "p" + strconv.Itoa(os.Getpid()) + "\nccas\nf9\np9\ncmdworker\nf4\n"}), filesInUse{[]string{"mdworker"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := claudeData(t)
			fakePrograms(t, c.answers)
			if got := closedCheck(context.Background(), d); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("closedCheck = %v, want %v", got, c.want)
			}
		})
	}
}

// lsof is asked only about the files that are there, and without warnings
// about other file systems. With none there it is not asked at all: nobody
// can hold a file that is not there, and lsof would only complain about it.
func TestClosedCheckAsksAboutFilesThere(t *testing.T) {
	d := claudeData(t)
	ran := fakePrograms(t, map[string]fakeProgram{"pgrep": {code: 1}, "/usr/sbin/lsof": {code: 1}})
	faked := runProgram
	var lsofCmd *exec.Cmd
	runProgram = func(ctx context.Context, name string, args ...string) *exec.Cmd {
		cmd := faked(ctx, name, args...)
		if name == "/usr/sbin/lsof" {
			lsofCmd = cmd
		}
		return cmd
	}
	if err := closedCheck(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	want := "/usr/sbin/lsof -S 2 -w -F pc -- " + d.configPath() + " " + d.cookieFiles()[0]
	if got := ran(); !slices.Contains(got, want) {
		t.Fatalf("ran %q, want %q", got, want)
	}
	// A process lsof leaves behind on a drive that does not answer must not
	// hold the look past its time limit.
	if lsofCmd == nil || lsofCmd.WaitDelay != time.Second {
		t.Fatal("lsof may keep the look waiting after its time is up")
	}

	missing := "lsof: status error on Cookies: No such file or directory\n"
	ran = fakePrograms(t, map[string]fakeProgram{"pgrep": {code: 1}, "/usr/sbin/lsof": {code: 1, stderr: missing}})
	if err := closedCheck(context.Background(), desktop{dir: t.TempDir()}); err != nil {
		t.Fatalf("closedCheck = %v, want Claude closed", err)
	}
	for _, cmd := range ran() {
		if strings.Contains(cmd, "lsof") {
			t.Fatalf("asked lsof about files that are not there: %s", cmd)
		}
	}
}

// A file that comes or goes while lsof looks, as Cookies-journal does while
// Claude writes, makes lsof look once more, at the files there now. A set
// that changes again gets no clear answer.
func TestClosedCheckLooksAgainWhenFilesChange(t *testing.T) {
	gone := "lsof: status error on Cookies-journal: No such file or directory\n"
	for _, c := range []struct {
		name    string
		journal bool   // Cookies-journal is there before the first look
		flips   int    // lsof runs during which Cookies-journal comes or goes
		stderr  string // what the first lsof run prints on stderr
		want    error
		runs    int
	}{
		{"stays", false, 0, "", nil, 1},
		{"comes once", false, 1, "", nil, 2},
		{"goes once", true, 1, gone, nil, 2},
		{"keeps changing", false, 2, "", errCheckFailed, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := claudeData(t)
			journal := d.cookieFiles()[1]
			if c.journal {
				write(t, journal, "")
			}
			answers := map[string]fakeProgram{"pgrep": {code: 1}, "/usr/sbin/lsof": {code: 1, stderr: c.stderr}}
			fakePrograms(t, answers)
			faked := runProgram
			var asked []string
			runProgram = func(ctx context.Context, name string, args ...string) *exec.Cmd {
				if name == "/usr/sbin/lsof" {
					asked = append(asked, strings.Join(args, " "))
					if len(asked) <= c.flips {
						if _, err := os.Stat(journal); err == nil {
							os.Remove(journal)
						} else {
							write(t, journal, "")
						}
					}
					cmd := faked(ctx, name, args...)
					answers[name] = fakeProgram{code: 1} // only the first run complains
					return cmd
				}
				return faked(ctx, name, args...)
			}
			if got := closedCheck(context.Background(), d); got != c.want {
				t.Fatalf("closedCheck = %v, want %v", got, c.want)
			}
			if len(asked) != c.runs {
				t.Fatalf("asked lsof %d times, want %d: %q", len(asked), c.runs, asked)
			}
			if c.runs > 1 && strings.Contains(asked[1], journal) == strings.Contains(asked[0], journal) {
				t.Fatalf("the second look did not follow the file that came or went: %q", asked)
			}
		})
	}
}

// A program that keeps Claude's files open through the whole wait is named
// when the wait ends, not reported as a look that ran out of time: the wait
// does not start a look it has no time left to finish, and a last look cut
// off by the time limit gives way to the answer before it.
func TestWaitNamesProgramThatKeepsFiles(t *testing.T) {
	f := fakeApp(t)
	appClosed = closedCheck
	waitFiles(t, 1500*time.Millisecond)
	d := claudeData(t)
	fakePrograms(t, map[string]fakeProgram{
		"pgrep":          {code: 1},
		"/usr/sbin/lsof": {out: "p501\ncClaude Helper\nf27\n", code: 1, slow: 250 * time.Millisecond},
	})
	began := time.Now()
	err := waitClosed(d)
	if !reflect.DeepEqual(err, filesInUse{[]string{"Claude Helper"}}) {
		t.Fatalf("wait = %v after %d pauses, want Claude Helper named", err, len(f.pauses))
	}
	if took := time.Since(began); took > filesWait+time.Second {
		t.Fatalf("the wait took %v, past its limit", took)
	}
}

// A look that runs out of time, as lsof can on a network drive that does not
// answer, stops when its time is up and says that it timed out.
func TestClosedCheckTimesOut(t *testing.T) {
	d := claudeData(t)
	fakePrograms(t, map[string]fakeProgram{"pgrep": {code: 1}, "/usr/sbin/lsof": {code: 1, slow: time.Minute}})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	began := time.Now()
	err := closedCheck(ctx, d)
	if err != errCheckTimedOut || !errors.Is(err, errCheckFailed) {
		t.Fatalf("closedCheck = %v, want errCheckTimedOut", err)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Fatalf("took %v, want it to stop at its time limit", took)
	}
	if !strings.Contains(err.Error(), "within 10 seconds") {
		t.Fatalf("error = %q, want the time limit named", err)
	}
}

// The real lsof finds a program holding a file of a fake Claude data folder
// open, though not the journal next to it, and nobody once it is gone. This
// test holds the file open too, and does not count, as the switcher itself
// does not. It never asks about Claude's own files, and only runs when
// CLAUDE_ACCOUNT_SWITCHER_HOST_TESTS=1.
func TestLsofOnThisMac(t *testing.T) {
	if os.Getenv("CLAUDE_ACCOUNT_SWITCHER_HOST_TESTS") != "1" {
		t.Skip("set CLAUDE_ACCOUNT_SWITCHER_HOST_TESTS=1 to ask this Mac's lsof about a file in a temp folder")
	}
	d := claudeData(t)
	write(t, d.cookieFiles()[1], "")
	old := runProgram
	t.Cleanup(func() { runProgram = old })
	runProgram = exec.CommandContext
	file, err := os.Open(d.cookieFiles()[0])
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if users, clear := filesOpenBy(context.Background(), d); !clear || len(users) != 0 {
		t.Fatalf("users %q, clear %v with only this test holding the file; want nobody", users, clear)
	}
	// Holding every file it is asked about, lsof exits with 0.
	only := desktop{dir: t.TempDir()}
	write(t, only.cookieFiles()[0], "SQLite format 3")
	held, err := os.Open(only.cookieFiles()[0])
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	if users, clear := filesOpenBy(context.Background(), only); !clear || len(users) != 0 {
		t.Fatalf("users %q, clear %v with this test holding every file; want nobody", users, clear)
	}
	holder := exec.Command("/bin/sleep", "30")
	holder.Stdin = file
	if err := holder.Start(); err != nil {
		t.Fatal(err)
	}
	users, clear := filesOpenBy(context.Background(), d)
	holder.Process.Kill()
	holder.Wait()
	if !clear || !slices.Equal(users, []string{"sleep"}) {
		t.Fatalf("users %q, clear %v; want sleep named", users, clear)
	}
	if users, clear := filesOpenBy(context.Background(), d); !clear || len(users) != 0 {
		t.Fatalf("users %q, clear %v once sleep is gone; want nobody", users, clear)
	}
}

func TestQuitAndStartByAppID(t *testing.T) {
	byID := `osascript -e tell application id "com.anthropic.claudefordesktop" to quit`
	byName := `osascript -e tell application "Claude" to quit`
	for _, c := range []struct {
		name   string
		answer fakeProgram
		want   []string
	}{
		{"quit by ID", fakeProgram{}, []string{byID}},
		{"no app with that ID", fakeProgram{out: "execution error: Can’t get application id. (-1728)", code: 1}, []string{byID, byName}},
		{"quit canceled", fakeProgram{out: "execution error: User canceled. (-128)", code: 1}, []string{byID}},
	} {
		ran := fakePrograms(t, map[string]fakeProgram{"osascript": c.answer})
		askQuit()
		if got := ran(); !slices.Equal(got, c.want) {
			t.Errorf("%s: ran %q, want %q", c.name, got, c.want)
		}
	}

	t.Cleanup(func() { startFrom = "" })
	startFrom = fakeBundle(t, "Claude.app")
	ran := fakePrograms(t, nil)
	if err := startDesktop(""); err != nil {
		t.Fatal(err)
	}
	if got := ran(); len(got) != 1 || got[0] != "open "+startFrom {
		t.Fatalf("started with %q, want the copy that was running", got)
	}

	// The copy that ran cannot be started: no other copy is opened instead.
	ran = fakePrograms(t, map[string]fakeProgram{"open": {code: 1}})
	if err := startDesktop(""); err == nil || !strings.Contains(err.Error(), startFrom) {
		t.Fatalf("start = %v, want an error naming the copy", err)
	}
	if got := ran(); len(got) != 1 || got[0] != "open "+startFrom {
		t.Fatalf("started with %q, want only the copy that was running", got)
	}

	// Where Claude runs is not known: started by its name, as before.
	startFrom = ""
	ran = fakePrograms(t, nil)
	if err := startDesktop(""); err != nil {
		t.Fatal(err)
	}
	if got := ran(); len(got) != 1 || got[0] != "open -a Claude" {
		t.Fatalf("started with %q, want Claude by its name", got)
	}
}

// fakeBundle is an empty folder named like an app, in a temp dir.
func fakeBundle(t *testing.T, name string) string {
	t.Helper()
	app := filepath.Join(t.TempDir(), name)
	if err := os.Mkdir(app, 0o700); err != nil {
		t.Fatal(err)
	}
	return app
}

// A switch starts the copy of Claude that was running when it quit, looked
// up right before the quit, not a path remembered from an earlier look,
// which can be an old copy that still exists. When the lookup fails, or
// Claude was not running, it starts Claude by its name, as before.
func TestStartUsesTheCopyFoundAtQuit(t *testing.T) {
	stale, now := fakeBundle(t, "Claude.app"), fakeBundle(t, "Claude.app")
	for _, c := range []struct {
		name    string
		running bool
		lookup  fakeProgram
		want    string
	}{
		{"found at the quit", true, fakeProgram{out: `"LSBundlePath"="` + now + `"` + "\n"}, "open " + now},
		{"lookup failed", true, fakeProgram{code: 1}, "open -a Claude"},
		{"lookup said nothing useful", true, fakeProgram{out: `"LSBundlePath"=[ NULL ]` + "\n"}, "open -a Claude"},
		{"Claude was not running", false, fakeProgram{out: `"LSBundlePath"="` + now + `"` + "\n"}, "open -a Claude"},
	} {
		t.Run(c.name, func(t *testing.T) {
			fakeClaude(t, true)
			if !c.running {
				claudeRunning = func() bool { return false }
			}
			fakePrograms(t, map[string]fakeProgram{"lsappinfo": c.lookup})
			if err := quitDesktop(); err != nil {
				t.Fatal(err)
			}
			ran := fakePrograms(t, nil)
			if err := startDesktop(stale); err != nil {
				t.Fatal(err)
			}
			if got := ran(); len(got) != 1 || got[0] != c.want {
				t.Fatalf("started with %q, want %q", got, c.want)
			}
		})
	}
}

// lsappinfo's answers, as macOS 14.5 prints them.
func TestLsappinfoAnswers(t *testing.T) {
	for _, c := range []struct {
		out  string
		pid  int
		path string
	}{
		{"\"pid\"=813\n", 813, ""},
		{"\"LSBundlePath\"=\"/Applications/Claude.app\"\n", 0, "/Applications/Claude.app"},
		{"\"LSBundlePath\"=\"/Users/ada/Applications/Claude Beta.app\"\n", 0, "/Users/ada/Applications/Claude Beta.app"},
		{"", 0, ""}, // an app that does not run: nothing, exit code 0
		{"\"pid\"=\n", 0, ""},
		{"something else\n", 0, ""},
	} {
		if got := appPID([]byte(c.out)); got != c.pid {
			t.Errorf("appPID(%q) = %d, want %d", c.out, got, c.pid)
		}
		if got := lsappinfoValue([]byte(c.out), "LSBundlePath"); got != c.path {
			t.Errorf("bundle path in %q = %q, want %q", c.out, got, c.path)
		}
	}
}

// The real lsappinfo still answers in that format. It only asks about
// Finder, never about Claude, and only runs when
// CLAUDE_ACCOUNT_SWITCHER_HOST_TESTS=1.
func TestLsappinfoOnThisMac(t *testing.T) {
	if os.Getenv("CLAUDE_ACCOUNT_SWITCHER_HOST_TESTS") != "1" {
		t.Skip("set CLAUDE_ACCOUNT_SWITCHER_HOST_TESTS=1 to ask this Mac's lsappinfo about Finder")
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "lsappinfo", "info", "-only", "pid", "-app", "com.apple.finder").Output()
	if err != nil || len(out) == 0 {
		t.Skip("no Finder here")
	}
	if appPID(out) <= 0 {
		t.Fatalf("could not read a pid from %q", out)
	}
}
