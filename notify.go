package main

import (
	"fmt"
	"log"
	"time"
)

// Desktop notifications: the active account got nearly full with nowhere to
// switch to, an account has room again, an account got signed out, and
// Auto-switch moved Claude to another account. They are on unless turned off
// in the menu.

// notice is one desktop notification.
type notice struct{ title, body string }

// watch is what the last look at the accounts saw, to notice changes.
type watch struct {
	seeded bool
	full   map[string]bool
	out    map[string]bool
	// failed holds, for the active account an auto switch could not leave,
	// the account that switch went to. warned holds the accounts already told
	// they are nearly full after such a failure. An account leaves both once
	// it has room again, failed once it is no longer the active one, and
	// warned once a switch away from it went through.
	failed map[string]string
	warned map[string]bool
}

// switchFailed notes that an auto switch from the account from to the
// account to failed. Callers hold s.mu.
func (w *watch) switchFailed(from, to string) {
	if w.failed == nil {
		w.failed = map[string]string{}
	}
	w.failed[from] = to
}

// notices compares the accounts with the last look and says what changed.
// target is the account an auto switch goes to next, nil when none does. The
// first look only records. Callers hold s.mu.
func (s *switcher) notices(target *Account, now time.Time) []notice {
	w := &s.watch
	first := !w.seeded
	if first {
		w.seeded, w.full, w.out, w.warned = true, map[string]bool{}, map[string]bool{}, map[string]bool{}
	}
	isFull := func(a *Account) bool {
		return a.Usage != nil && a.Usage.current(now).load(s.st.ModelLimit) >= s.st.Threshold
	}
	cur := s.account(s.active)
	activeFull := cur != nil && isFull(cur)

	var out []notice
	for _, a := range s.st.Accounts {
		full, signedOff := isFull(a), a.Problem == signedOut
		wasFull, wasOut := w.full[a.UUID], w.out[a.UUID]
		w.full[a.UUID], w.out[a.UUID] = full, signedOff
		failedTo := w.failed[a.UUID]
		if !full || a != cur {
			delete(w.failed, a.UUID)
		}
		if !full {
			delete(w.warned, a.UUID)
		}
		if first {
			continue
		}
		switch {
		case signedOff && !wasOut:
			out = append(out, notice{
				fmt.Sprintf(tr("%s is signed out", "%s 的登录已失效"), a.label()),
				tr("Sign in again with Add account in the switcher's menu.", "请在切换器菜单中使用“添加账号”重新登录。"),
			})
		// While an auto switch is due, it says itself that the account is
		// nearly full. When it fails, the account is told so after all, once
		// however often the switch fails.
		case a == cur && full && target == nil && (!wasFull || failedTo != "" && !w.warned[a.UUID]):
			out = append(out, s.fullNotice(a, failedTo, now))
			if failedTo != "" {
				// Muted, the notice does not use up the one warning.
				w.warned[a.UUID] = s.shower() != nil
			}
		case wasFull && !full && a.Usage != nil && (a == cur || activeFull):
			out = append(out, notice{
				fmt.Sprintf(tr("%s has room again", "%s 又有额度了"), a.label()),
				usageText(*a, s.st.Threshold, now),
			})
		}
	}
	return out
}

// fullNotice says the active account a is nearly full and where to go
// instead. failedTo is the account an auto switch from a failed to go to, ""
// when none did. Callers hold s.mu.
func (s *switcher) fullNotice(a *Account, failedTo string, now time.Time) notice {
	title := fmt.Sprintf(tr("%s is nearly full", "%s 的额度快用完了"), a.label())
	var best *Account
	for _, o := range s.st.Accounts {
		if s.usable(o, a, now) && (best == nil || o.Usage.current(now).load(s.st.ModelLimit) < best.Usage.current(now).load(s.st.ModelLimit)) {
			best = o
		}
	}
	body := usageText(*a, s.st.Threshold, now)
	if failedTo != "" {
		name := tr("another account", "另一个账号")
		if t := s.account(failedTo); t != nil {
			name = t.label()
		}
		body += "\n" + fmt.Sprintf(tr("Auto-switch to %s failed, see the menu.", "自动切换到 %s 失败，原因见菜单。"), name)
	}
	if best != nil {
		body += "\n" + fmt.Sprintf(tr("%s has the most room left.", "%s 剩余额度最多。"), best.label())
	} else if len(s.st.Accounts) > 1 {
		body += "\n" + tr("No other account has room left.", "其他账号也没有剩余额度了。")
	}
	return notice{title, body}
}

// switchNotice says that Auto-switch moved Claude to target. Callers hold s.mu.
func (s *switcher) switchNotice(target *Account, cause switchCause, from string, now time.Time) notice {
	title := fmt.Sprintf(tr("Switched to %s", "已切换到 %s"), target.label())
	if cause == spendWeekly {
		return notice{title, fmt.Sprintf(tr("To use up its week before it resets %s.", "在 %s 重置前用掉它的周额度。"), resetText(s.st.SpendUntil, now))}
	}
	name := tr("The last account", "上一个账号")
	if a := s.account(from); a != nil {
		name = a.label()
	}
	return notice{title, fmt.Sprintf(tr("%s was nearly full.", "%s 的额度快用完了。"), name)}
}

// shower is what shows notices, nil when they are turned off or nothing
// shows them, as in -status. Callers hold s.mu.
func (s *switcher) shower() func(notice) {
	if s.st.NoNotifications {
		return nil
	}
	return s.notify
}

// send shows the notices unless they are turned off or nothing shows them.
func (s *switcher) send(ns []notice) {
	s.mu.Lock()
	show := s.shower()
	s.mu.Unlock()
	deliver(show, ns)
}

// deliver shows ns with show, nil showing none.
func deliver(show func(notice), ns []notice) {
	if show == nil {
		return
	}
	for _, n := range ns {
		show(n)
	}
}

// closedNotice says that an auto switch to the account to failed and left
// Claude closed. Callers hold s.mu.
func (s *switcher) closedNotice(to string) notice {
	name := tr("another account", "另一个账号")
	if t := s.account(to); t != nil {
		name = t.label()
	}
	return notice{
		tr("Claude was left closed", "Claude 没有重新启动"),
		fmt.Sprintf(tr("Auto-switch to %s failed and Claude's files could not be put back, see the menu.",
			"自动切换到 %s 失败，Claude 的文件也没能放回，原因见菜单。"), name),
	}
}

// showNotice shows n on the desktop and logs a failure.
func showNotice(n notice) {
	if err := showNotification(appName(), n.title, n.body); err != nil {
		log.Printf("notification: %v", err)
	}
}

func (s *switcher) setNotifications(on bool) {
	s.mu.Lock()
	s.st.NoNotifications = !on
	s.saveState()
	s.mu.Unlock()
	s.onChange()
}
