package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func claudeDesktop() desktop {
	home, _ := os.UserHomeDir()
	return desktop{dir: filepath.Join(home, "Library", "Application Support", "Claude")}
}

// bundleID names the Claude app to macOS, whatever its process is called.
const bundleID = "com.anthropic.claudefordesktop"

func desktopRunning() bool { return claudeRunning() }

// claudeRunning is replaced in tests.
var claudeRunning = findClaude

// probeTimeout bounds each question to macOS about Claude.
const probeTimeout = 5 * time.Second

// probe asks macOS one question about Claude, with a timeout of its own
// within ctx's.
func probe(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	return runProgram(ctx, name, args...).Output()
}

// findClaude looks for the main process, named "Claude" (helpers are
// "Claude Helper (...)"), and asks macOS for the app by its ID. Should an
// update rename the process, Claude still counts as running, and the switcher
// does not change its files under it. A question that gets no clear answer
// counts as running too: the safe mistake is a switch that waits.
func findClaude() bool {
	running, clear := lookForClaude(context.Background())
	return running || !clear
}

// lookForClaude is findClaude's look, and whether both answers were clear.
func lookForClaude(ctx context.Context) (running, clear bool) {
	var exit *exec.ExitError
	switch _, err := probe(ctx, "pgrep", "-x", "Claude"); {
	case err == nil:
		return true, true
	case !errors.As(err, &exit) || exit.ExitCode() != 1: // 1 means no such process
		return false, false
	}
	out, err := probe(ctx, "lsappinfo", "info", "-only", "pid", "-app", bundleID)
	if err != nil {
		return false, false
	}
	return appPID(out) > 0, true
}

// closedCheck is the look a switch takes before it reads Claude's files for
// the backup and before each first write to them: nil when Claude is closed and
// no program has config.json, its journal or the cookie store open. Claude
// found running again is errSettingsChanged; programs that have the files
// open are filesInUse, by name; an answer that was not clear is
// errCheckFailed, or errCheckTimedOut when ctx ran out first. A running
// Claude always has its cookie store open, however an update names it, and
// a helper can hold the store a moment after Claude quit, so this also finds
// what the look by name and ID cannot.
func closedCheck(ctx context.Context, d desktop) error {
	running, clear := lookForClaude(ctx)
	if !clear {
		return checkFailure(ctx)
	}
	if running {
		return errSettingsChanged
	}
	users, clear := filesOpenBy(ctx, d)
	switch {
	case !clear:
		return checkFailure(ctx)
	case len(users) > 0:
		return filesInUse{users}
	}
	return nil
}

// checkFailure is a look that got no clear answer: errCheckTimedOut when ctx
// ran out, errCheckFailed otherwise.
func checkFailure(ctx context.Context) error {
	if ctx.Err() != nil {
		return errCheckTimedOut
	}
	return errCheckFailed
}

// filesOpenBy asks lsof which programs have Claude's files open, the ones a
// switch backs up and changes, and reports whether the answer was clear.
// lsof gets all the time left in ctx, not probeTimeout: it looks at every
// mounted file system, which takes longer than the other questions.
//
// lsof is asked only about the files that are there: it complains about a
// missing one, and nobody can hold that. If a file came or went while lsof
// looked, as the journals do while Claude saves, its answer was about other
// files than are there now, so lsof is asked once more; a set that changes
// again gets no clear answer.
func filesOpenBy(ctx context.Context, d desktop) ([]string, bool) {
	files, ok := filesThere(d)
	for try := 0; ok && try < 2; try++ {
		if len(files) == 0 {
			return nil, true
		}
		users, clear := lsof(ctx, files)
		if len(users) > 0 {
			return users, true
		}
		var now []string
		if now, ok = filesThere(d); ok && slices.Equal(now, files) {
			return nil, clear
		}
		files = now
	}
	return nil, false
}

// filesThere lists the files of d a switch backs up that exist, and false
// when that cannot be told.
func filesThere(d desktop) ([]string, bool) {
	var files []string
	for _, f := range snapshotFiles(d) {
		if _, err := os.Lstat(f); err == nil {
			files = append(files, f)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, false
		}
	}
	return files, true
}

// lsof asks lsof once which other programs have any of files open, by name.
// The switcher itself does not count: it may be reading one of them for a
// moment, as a usage check reads config.json.
//
// With -F pc it prints a "p<pid>" and a "c<name>" line for each program. It
// exits with 0 when every file is open, the switcher's own included, and
// with 1 when some or none are, so what it prints decides. Nobody else counts
// only with one of those two exit codes and nothing on stderr, such as
// "Permission denied": then it could not look at everything. -w leaves out
// warnings that have nothing to do with these files, such as about a stale
// network mount, which lsof would print on every run. -S 2 makes lsof give
// up on a file system that does not answer, such as a network drive out of
// reach, after 2 seconds instead of 15. Once ctx ends, a process lsof left
// behind on such a drive keeps its output open for at most a second.
//
// lsof runs as the user, so it does not see the files of other users'
// processes, such as root's; those count as nobody.
func lsof(ctx context.Context, files []string) (users []string, clear bool) {
	cmd := runProgram(ctx, "/usr/sbin/lsof", append([]string{"-S", "2", "-w", "-F", "pc", "--"}, files...)...)
	cmd.WaitDelay = time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	self := "p" + strconv.Itoa(os.Getpid())
	found, other := false, false
	for line := range strings.Lines(string(out)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "p") {
			other = line != self
			found = found || other
		} else if name, ok := strings.CutPrefix(line, "c"); ok && other && name != "" && !slices.Contains(users, name) {
			users = append(users, name)
		}
	}
	var exit *exec.ExitError
	answered := err == nil || errors.As(err, &exit) && exit.ExitCode() == 1
	switch {
	case found && len(users) == 0:
		return []string{tr("a program without a name", "一个没有名称的程序")}, true
	case found:
		return users, true
	case answered && len(bytes.TrimSpace(stderr.Bytes())) == 0:
		return nil, true
	}
	return nil, false
}

// appPID reads the pid from lsappinfo's `"pid"=123` answer, 0 when there is none.
func appPID(out []byte) int {
	n, _ := strconv.Atoi(lsappinfoValue(out, "pid"))
	return n
}

// lsappinfoValue reads key from lsappinfo's `"key"=value` answer.
func lsappinfoValue(out []byte, key string) string {
	_, v, ok := strings.Cut(string(out), `"`+key+`"=`)
	if !ok {
		return ""
	}
	return strings.Trim(strings.TrimSpace(v), `"`)
}

func desktopProcesses() ([]uint32, string) {
	if desktopRunning() {
		return []uint32{0}, ""
	}
	return nil, ""
}

// runningApp is where the running Claude is installed, "" when macOS does
// not say or the answer is not the path of an app.
func runningApp() string {
	out, err := probe(context.Background(), "lsappinfo", "info", "-only", "bundlepath", "-app", bundleID)
	app := lsappinfoValue(out, "LSBundlePath")
	if err != nil || !filepath.IsAbs(app) || !strings.HasSuffix(app, ".app") {
		return ""
	}
	return app
}

// startFrom is the copy of Claude the last quit found running, "" when it
// found none or could not tell where it is. The switch starts that same
// copy again. A path remembered from an earlier look is not used: Claude may
// have been moved or installed again since.
var startFrom string

// quitWait is how long a switch waits for Claude to quit. With chats or
// background commands running, Claude first asks whether to stop them, and
// someone has to answer.
var quitWait = time.Minute

// errStillRunning is translated when it is shown, since the language is picked after start.
var errStillRunning error = stillRunning{}

type stillRunning struct{}

func (stillRunning) Error() string {
	return tr("Claude did not quit within a minute, so the switch was called off. If Claude is asking whether to stop running chats and you choose to quit later, start Claude again yourself, then try the switch again",
		"Claude 在一分钟内没有退出，因此切换已取消。如果 Claude 正在询问是否停止正在运行的聊天，而你稍后选择退出，请自己重新启动 Claude，然后再试一次切换")
}

// askQuit asks Claude to quit the way Quit in its menu does: the app with
// Claude's ID, then the app named Claude if that request failed, as it would
// after an update that changed the ID.
var askQuit = func() {
	if quitRequest(`tell application id "` + bundleID + `" to quit`) {
		return
	}
	quitRequest(`tell application "Claude" to quit`)
}

// quitRequest sends one request to quit and reports whether it is settled:
// it went through, the user canceled the quit (error -128), or it ran out of
// time, as it can while Claude asks whether to stop running chats. Asking
// again then could ask twice. The timeout only guards against an app that
// never answers.
func quitRequest(script string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := runProgram(ctx, "osascript", "-e", script).CombinedOutput()
	return err == nil || ctx.Err() != nil || strings.Contains(string(out), "(-128)")
}

// quitDesktop asks Claude to quit and waits for it. It never force-quits:
// that would stop running tools mid-step and skip Claude's own shutdown,
// which saves its settings and marks the chats it stopped. When Claude is
// still running after quitWait, the switch is called off and Claude is left
// as it is.
func quitDesktop() error {
	startFrom = ""
	if !desktopRunning() {
		return nil
	}
	startFrom = runningApp()
	askQuit()
	if waitGone(quitWait) {
		return nil
	}
	return errStillRunning
}

// quitGrace is how long helpers get to let go of Claude's files after the
// main process is gone.
var quitGrace = 700 * time.Millisecond

// waitGone waits until Claude has quit and stayed quit through quitGrace, so
// a Claude started again in that moment is not mistaken for gone.
func waitGone(timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(300 * time.Millisecond) {
		if !desktopRunning() {
			time.Sleep(quitGrace)
			if !desktopRunning() {
				return true
			}
		}
	}
	return false
}

// startDesktop starts the copy of Claude the quit found running again.
// When that copy cannot be started, it says so rather than open some other
// Claude on the same data. When the quit found no copy, or could not tell
// where it is, it starts Claude by its name, as before. The program restart
// passes in, remembered from an earlier look, is left out: Claude may have
// moved since. macOS keeps no launch options to pass on, see
// desktopRestartLaunch.
func startDesktop(string, ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if app := startFrom; app != "" {
		if err := runProgram(ctx, "open", app).Run(); err != nil {
			return fmt.Errorf(tr("could not start %s again: %w", "无法重新启动 %s：%w"), app, err)
		}
		return nil
	}
	return runProgram(ctx, "open", "-a", "Claude").Run()
}

// shellOpen opens a folder, or a web page in the default browser.
func shellOpen(target string) { _ = exec.Command("open", target).Start() }

// launch starts the switcher at exe in its own session, so it keeps running
// after this process quits.
func launch(exe string) error {
	cmd := exec.Command(exe)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// askToQuitOld would tell the user to quit a switcher from before 0.3.3.
// Those were never tested on a Mac, so only the log says it.
func askToQuitOld() {}

func launchAgentPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", "io.github.snlperstripes.claude-account-switcher.plist")
}

func autostartEnabled() bool {
	_, err := os.Stat(launchAgentPath())
	return err == nil
}

func setAutostart(on bool) error {
	if !on {
		return os.Remove(launchAgentPath())
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	plist := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>io.github.snlperstripes.claude-account-switcher</string>
	<key>ProgramArguments</key><array><string>%s</string></array>
	<key>RunAtLoad</key><true/>
</dict>
</plist>
`, html.EscapeString(exe))
	if err := os.MkdirAll(filepath.Dir(launchAgentPath()), 0o755); err != nil {
		return err
	}
	return os.WriteFile(launchAgentPath(), []byte(plist), 0o644)
}

func relaunchOutsideDesktop(string) bool { return false }

// systemLanguages lists the user's languages, preferred first, such as
// "zh-Hans-CN". A login item gets no LANG, so they come from the defaults.
func systemLanguages() []string {
	out, err := exec.Command("defaults", "read", "-g", "AppleLanguages").Output()
	if err != nil {
		return nil
	}
	return parseAppleLanguages(string(out))
}

func desktopRestartLaunch() (string, []string) { return "", nil }

// instanceAddress is where the single-instance lock listens.
func instanceAddress() (string, string) { return "tcp", instancePort }

// sameUser reports whether the peer on the lock may make this switcher
// quit. A loopback port carries no user, so every caller may.
func sameUser(net.Conn) bool { return true }
