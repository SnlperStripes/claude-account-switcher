package main

import (
	"context"
	"fmt"
	"html"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

func claudeDesktop() desktop {
	home, _ := os.UserHomeDir()
	return desktop{dir: filepath.Join(home, "Library", "Application Support", "Claude")}
}

// The main process is named "Claude"; helpers are "Claude Helper (...)".
func desktopRunning() bool { return claudeRunning() }

// claudeRunning is replaced in tests.
var claudeRunning = func() bool {
	return runProgram(context.Background(), "pgrep", "-x", "Claude").Run() == nil
}

func desktopProcesses() ([]uint32, string) {
	if desktopRunning() {
		return []uint32{0}, ""
	}
	return nil, ""
}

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

// askQuit asks Claude to quit the way Quit in its menu does. The timeout only
// guards against an app that never answers the request.
var askQuit = func() {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = runProgram(ctx, "osascript", "-e", `tell application "Claude" to quit`).Run()
}

// quitDesktop asks Claude to quit and waits for it. It never force-quits:
// that would stop running tools mid-step and skip Claude's own shutdown,
// which saves its settings and marks the chats it stopped. When Claude is
// still running after quitWait, the switch is called off and Claude is left
// as it is.
func quitDesktop() error {
	if !desktopRunning() {
		return nil
	}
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

func startDesktop(string, ...string) error {
	return exec.Command("open", "-a", "Claude").Run()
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
