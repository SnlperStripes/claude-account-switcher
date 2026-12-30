package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSyncSessionsKeepsAccountLocalIdentity(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_source.json"), `{"sessionId":"local_source","cliSessionId":"shared","lastActivityAt":300,"isStarred":false,"isArchived":false}`)
	target := filepath.Join(root, "b", "ob", "local_target.json")
	want := `{"sessionId":"local_target","cliSessionId":"shared","lastActivityAt":100,"isStarred":true,"isArchived":true,"spaceId":"own-project","futureSetting":42}`
	write(t, target, want)
	for range 2 {
		n, err := syncSessions(root, "b", "ob", root+".removed")
		if err != nil || n != 0 {
			t.Fatalf("sync = %d, %v; want no imported aliases", n, err)
		}
		if read(t, target) != want {
			t.Fatal("another account overwrote the target's identity or settings")
		}
		if _, err := os.Stat(filepath.Join(root, "b", "ob", "local_source.json")); !os.IsNotExist(err) {
			t.Fatal("same CLI session was imported under a second local ID")
		}
	}
}

func TestSyncSessionsNewAccountGetsOneEntryPerConversation(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_old.json"), `{"sessionId":"local_old","cliSessionId":"shared","title":"Same title","lastActivityAt":100}`)
	write(t, filepath.Join(root, "b", "ob", "local_new.json"), `{"sessionId":"local_new","cliSessionId":"shared","title":"Same title","lastActivityAt":300,"future":true}`)
	write(t, filepath.Join(root, "a", "oa", "local_other.json"), `{"sessionId":"local_other","cliSessionId":"different","title":"Same title","lastActivityAt":200}`)
	for i := range 2 {
		n, err := syncSessions(root, "c", "oc", root+".removed")
		if err != nil || (i == 0 && n != 2) || (i == 1 && n != 0) {
			t.Fatalf("sync %d = %d, %v", i, n, err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(root, "c", "oc"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("new account entries = %d, %v; want two distinct conversations", len(entries), err)
	}
	if got := read(t, filepath.Join(root, "c", "oc", "local_new.json")); got != read(t, filepath.Join(root, "b", "ob", "local_new.json")) {
		t.Fatal("new account did not get the newest complete source entry")
	}
}

// Unattended runs of a scheduled task older than a day stay in the account
// that ran them, for their size: the task itself is shared by syncTasks. Runs
// Claude imported, with importedRunOf, count too. Chats started by hand come
// along, and so does a run active in the last day. An odd scheduledTaskId
// does not cost the chat: it comes along as before.
func TestSyncSessionsLeavesOlderScheduledTaskRuns(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_chat.json"), `{"cliSessionId":"c1","lastActivityAt":100}`)
	run := filepath.Join(root, "a", "oa", "local_run.json")
	write(t, run, `{"cliSessionId":"c2","lastActivityAt":200,"scheduledTaskId":"nightly-check"}`)
	write(t, filepath.Join(root, "a", "oa", "local_imported.json"), `{"cliSessionId":"c5","lastActivityAt":200,"importedRunOf":"nightly-check"}`)
	recent := time.Now().Add(-time.Hour).UnixMilli()
	write(t, filepath.Join(root, "a", "oa", "local_recent.json"), `{"cliSessionId":"c3","lastActivityAt":`+strconv.FormatInt(recent, 10)+`,"scheduledTaskId":"nightly-check"}`)
	write(t, filepath.Join(root, "a", "oa", "local_odd.json"), `{"cliSessionId":"c4","lastActivityAt":150,"scheduledTaskId":7}`)
	for i := range 2 {
		n, err := syncSessions(root, "b", "ob", root+".removed")
		if err != nil || (i == 0 && n != 3) || (i == 1 && n != 0) {
			t.Fatalf("sync %d = %d, %v; want the chats started by hand and the recent run, once", i, n, err)
		}
	}
	for _, name := range []string{"local_chat.json", "local_recent.json", "local_odd.json"} {
		if _, err := os.Stat(filepath.Join(root, "b", "ob", name)); err != nil {
			t.Fatalf("%s did not come along", name)
		}
	}
	for _, name := range []string{"local_run.json", "local_imported.json"} {
		if _, err := os.Stat(filepath.Join(root, "b", "ob", name)); !os.IsNotExist(err) {
			t.Fatalf("%s, an older run, was copied into another account", name)
		}
	}
	if _, err := os.Stat(run); err != nil {
		t.Fatal("the run is gone from the account that ran it")
	}
}

// A run someone wrote in or continued is no longer unattended, as Claude
// marks it, and comes along like any chat, however long ago it was active.
func TestSyncSessionsCopiesRunsTakenOver(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_wrote.json"), `{"cliSessionId":"w","lastActivityAt":200,"scheduledTaskId":"nightly","personWroteAfterStart":true}`)
	write(t, filepath.Join(root, "a", "oa", "local_continued.json"), `{"cliSessionId":"c","lastActivityAt":200,"scheduledTaskId":"nightly","scheduledRunContinued":true}`)
	write(t, filepath.Join(root, "a", "oa", "local_not.json"), `{"cliSessionId":"n","lastActivityAt":200,"scheduledTaskId":"nightly","personWroteAfterStart":false,"scheduledRunContinued":false}`)
	if n, err := syncSessions(root, "b", "ob", root+".removed"); err != nil || n != 2 {
		t.Fatalf("sync = %d, %v; want the two runs taken over", n, err)
	}
	for _, name := range []string{"local_wrote.json", "local_continued.json"} {
		if _, err := os.Stat(filepath.Join(root, "b", "ob", name)); err != nil {
			t.Fatalf("%s did not come along", name)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "b", "ob", "local_not.json")); !os.IsNotExist(err) {
		t.Fatal("an older run nobody took over was copied")
	}
}

// An older run an account lists already, copied there before, is still
// refreshed from the newer copy, both ways, so the copies do not drift apart.
func TestSyncSessionsRefreshesListedRun(t *testing.T) {
	root := t.TempDir()
	inA := filepath.Join(root, "a", "oa", "local_run.json")
	inB := filepath.Join(root, "b", "ob", "local_run.json")
	write(t, inA, `{"cliSessionId":"r","title":"Kept going","lastActivityAt":300,"scheduledTaskId":"nightly"}`)
	write(t, inB, `{"cliSessionId":"r","title":"Nightly","lastActivityAt":200,"scheduledTaskId":"nightly"}`)
	if n, err := syncSessions(root, "b", "ob", root+".removed"); err != nil || n != 1 || read(t, inB) != read(t, inA) {
		t.Fatalf("sync into b = %d, %v; want b's copy refreshed from a", n, err)
	}
	write(t, inB, `{"cliSessionId":"r","title":"Kept going in b","lastActivityAt":400,"scheduledTaskId":"nightly"}`)
	if n, err := syncSessions(root, "a", "oa", root+".removed"); err != nil || n != 1 || read(t, inA) != read(t, inB) {
		t.Fatalf("sync into a = %d, %v; want a's copy refreshed from b", n, err)
	}
}

func TestSyncSessionsDoesNotRestoreDeletedAlias(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_first.json"), `{"cliSessionId":"shared","lastActivityAt":100}`)
	write(t, filepath.Join(root, "b", "ob", "local_alias.json"), `{"cliSessionId":"shared","lastActivityAt":200}`)
	write(t, filepath.Join(root, "a", "oa", "deleted_first"), "1")
	if n, err := syncSessions(root, "c", "oc", root+".removed"); err != nil || n != 0 {
		t.Fatalf("deleted conversation restored through its alias: %d, %v", n, err)
	}
}

func TestSyncSessionsSkipsStrayFile(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", ".DS_Store"), "Finder metadata")
	source := filepath.Join(root, "a", "oa", "local_valid.json")
	write(t, source, `{"cliSessionId":"valid","lastActivityAt":100}`)
	for i := range 2 {
		n, err := syncSessions(root, "b", "ob", root+".removed")
		if err != nil || (i == 0 && n != 1) || (i == 1 && n != 0) {
			t.Fatalf("sync %d with a stray file = %d, %v", i, n, err)
		}
	}
	if got := read(t, filepath.Join(root, "b", "ob", "local_valid.json")); got != read(t, source) {
		t.Fatal("stray file prevented a valid conversation from being imported")
	}
}

func TestSyncSessionsSkipsMalformedSourceIndex(t *testing.T) {
	for _, data := range []string{"", "{broken", "null", "[]"} {
		t.Run(data, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "a", "oa", "local_broken.json")
			write(t, path, data)
			write(t, filepath.Join(root, "a", "oa", "local_valid.json"), `{"cliSessionId":"valid","lastActivityAt":100}`)
			for i := range 2 {
				n, err := syncSessions(root, "b", "ob", root+".removed")
				if err != nil || (i == 0 && n != 1) || (i == 1 && n != 0) {
					t.Fatalf("sync %d with a malformed source = %d, %v", i, n, err)
				}
			}
			if _, err := os.Stat(filepath.Join(root, "b", "ob", "local_broken.json")); !os.IsNotExist(err) {
				t.Fatal("malformed source was copied")
			}
			if read(t, path) != data {
				t.Fatal("malformed source was modified")
			}
		})
	}
}

func TestSyncSessionsPreservesMalformedTargetIndex(t *testing.T) {
	for _, data := range []string{"", "{broken", "null", "[]"} {
		t.Run(data, func(t *testing.T) {
			root := t.TempDir()
			write(t, filepath.Join(root, "a", "oa", "local_broken.json"), `{"cliSessionId":"same-name","lastActivityAt":200}`)
			write(t, filepath.Join(root, "a", "oa", "local_valid.json"), `{"cliSessionId":"valid","lastActivityAt":100}`)
			target := filepath.Join(root, "b", "ob", "local_broken.json")
			write(t, target, data)
			for i := range 2 {
				n, err := syncSessions(root, "b", "ob", root+".removed")
				if err != nil || (i == 0 && n != 1) || (i == 1 && n != 0) {
					t.Fatalf("sync %d with a malformed target = %d, %v", i, n, err)
				}
				if read(t, target) != data {
					t.Fatal("a source overwrote the malformed target index")
				}
			}
		})
	}
}

// /clear keeps a chat's local ID but moves it to a new CLI session (issue #38).
func TestSyncSessionsFollowsClearedChat(t *testing.T) {
	root := t.TempDir()
	cleared := filepath.Join(root, "a", "oa", "local_same.json")
	write(t, cleared, `{"cliSessionId":"after-clear","lastActivityAt":200}`)
	write(t, filepath.Join(root, "a", "oa", "local_other.json"), `{"cliSessionId":"other","lastActivityAt":300}`)
	stale := filepath.Join(root, "b", "ob", "local_same.json")
	write(t, stale, `{"cliSessionId":"before-clear","lastActivityAt":100}`)
	for i := range 2 {
		n, err := syncSessions(root, "b", "ob", root+".removed")
		if err != nil || (i == 0 && n != 2) || (i == 1 && n != 0) {
			t.Fatalf("sync %d after /clear = %d, %v", i, n, err)
		}
	}
	if read(t, stale) != read(t, cleared) {
		t.Fatal("the cleared chat did not reach the other account")
	}
	// The way back leaves the newer copy alone.
	if n, err := syncSessions(root, "a", "oa", root+".removed"); err != nil || n != 0 {
		t.Fatalf("sync back = %d, %v; want nothing to write", n, err)
	}
}

func TestSyncSessionsKeepsNewerChatAfterClear(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_same.json"), `{"cliSessionId":"before-clear","lastActivityAt":100}`)
	target := filepath.Join(root, "b", "ob", "local_same.json")
	want := `{"cliSessionId":"after-clear","lastActivityAt":200}`
	write(t, target, want)
	if n, err := syncSessions(root, "b", "ob", root+".removed"); err != nil || n != 0 {
		t.Fatalf("sync = %d, %v; want nothing to write", n, err)
	}
	if read(t, target) != want {
		t.Fatal("an older copy replaced the chat after /clear")
	}
}

// The keys a chat keeps per account for its Remote Control and cloud sessions.
var remoteSessionKeys = []string{"bridgeSessionIds", "cloudSessionId", "remoteControlKeptServerCopyId", "remoteControlCopyKeptToPark", "pinCopyId", "remoteControlLiveAtUpdateQuit", "remoteControlAwaitsSignIn"}

// Remote Control and cloud sessions belong to the account that started them
// (issue #81), and so do the keys that point at them. A newer copy from
// another account brings none of them and leaves the account's own alone,
// and a new copy has none.
func TestSyncSessionsKeepsRemoteSessionsPerAccount(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_same.json"), `{"cliSessionId":"chat","title":"Fix login","lastActivityAt":300,`+
		`"bridgeSessionIds":["session_a1","session_a2"],"cloudSessionId":"cse_cloud_a",`+
		`"remoteControlKeptServerCopyId":"session_a1","remoteControlCopyKeptToPark":"session_a1","pinCopyId":"session_a2",`+
		`"remoteControlLiveAtUpdateQuit":{"at":1767000000000,"accountId":"account-a","bridgeSessionId":"session_a2"},`+
		`"remoteControlAwaitsSignIn":{"at":1767000000000,"accountId":"account-a","query":null},`+
		`"cloudMoveLeftFiles":true,"remoteControlUserEnabled":true}`)
	// Each of the account's own keys names one of its own sessions, so the
	// app would keep them all. It has no sign-in mark.
	own := filepath.Join(root, "b", "ob", "local_same.json")
	before := `{"cliSessionId":"chat","title":"Old title","lastActivityAt":100,` +
		`"bridgeSessionIds":["session_b1","session_b2"],"cloudSessionId":"cse_cloud_b",` +
		`"remoteControlKeptServerCopyId":"session_b1","remoteControlCopyKeptToPark":"session_b1","pinCopyId":"cse_b2",` +
		`"remoteControlLiveAtUpdateQuit":{"at":1766000000000,"accountId":"account-b","bridgeSessionId":"session_b2","byApp":true}}`
	write(t, own, before)
	var want map[string]any
	if err := json.Unmarshal([]byte(before), &want); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		n, err := syncSessions(root, "b", "ob", root+".removed")
		if err != nil || (i == 0 && n != 1) || (i == 1 && n != 0) {
			t.Fatalf("sync %d = %d, %v", i, n, err)
		}
	}
	got := readJSON(t, own)
	if got["title"] != "Fix login" || got["lastActivityAt"] != float64(300) || got["remoteControlUserEnabled"] != true {
		t.Fatalf("the newer chat did not arrive: %v", got)
	}
	if got["cloudMoveLeftFiles"] != true {
		t.Error("cloudMoveLeftFiles, about files on this computer, did not come with the newer copy")
	}
	for _, k := range remoteSessionKeys {
		if !reflect.DeepEqual(got[k], want[k]) {
			t.Errorf("%s = %v; want the account's own, %v", k, got[k], want[k])
		}
	}

	if _, err := syncSessions(root, "c", "oc", root+".removed"); err != nil {
		t.Fatal(err)
	}
	fresh := readJSON(t, filepath.Join(root, "c", "oc", "local_same.json"))
	if fresh["title"] != "Fix login" || fresh["cloudMoveLeftFiles"] != true {
		t.Fatalf("new account got %v", fresh)
	}
	for _, k := range remoteSessionKeys {
		if _, ok := fresh[k]; ok {
			t.Errorf("new account got another account's %s", k)
		}
	}
}

// spawnAt reads the remoteControlSpawn of the entry at path.
func spawnAt(t *testing.T, path string) map[string]any {
	t.Helper()
	spawn, _ := readJSON(t, path)["remoteControlSpawn"].(map[string]any)
	return spawn
}

// wantSpawn fails unless the entry at path has the remoteControlSpawn want.
func wantSpawn(t *testing.T, path, want string) {
	t.Helper()
	var w map[string]any
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if got := spawnAt(t, path); !reflect.DeepEqual(got, w) {
		t.Fatalf("%s: remoteControlSpawn = %v; want %v", path, got, w)
	}
}

// A chat started from the phone or claude.ai names the Remote Control session
// it came from in remoteControlSpawn. That session stays with the account
// that started the chat, and the other account gets the chat detached from
// it. The rest of remoteControlSpawn, with the folder the chat was served
// from, comes with the newest copy, but flags the app only turns on are not
// turned back off.
func TestSyncSessionsKeepsPhoneStartedSessionPerAccount(t *testing.T) {
	root := t.TempDir()
	started := filepath.Join(root, "a", "oa", "local_phone.json")
	write(t, started, `{"cliSessionId":"phone","title":"From the phone","lastActivityAt":300,"bridgeSessionIds":["session_p1"],`+
		`"remoteControlSpawn":{"ccrSessionId":"session_p1","folder":"/work","pickedFolder":"/work/app","rcChild":false,"createdByProgram":false}}`)

	if _, err := syncSessions(root, "c", "oc", root+".removed"); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(root, "c", "oc", "local_phone.json")
	wantSpawn(t, copied, `{"folder":"/work","pickedFolder":"/work/app","rcChild":false,"createdByProgram":false}`)

	// The account where the chat is attached learns more about it.
	write(t, started, `{"cliSessionId":"phone","title":"From the phone","lastActivityAt":300,"bridgeSessionIds":["session_p1"],`+
		`"remoteControlSpawn":{"ccrSessionId":"session_p1","folder":"/work","pickedFolder":"/work/app","rcChild":false,"createdByProgram":true,"projectThreadChild":true}}`)
	// The app saves a spawn without a session as detached, with an empty
	// ccrSessionId. Then the chat is worked on in the other account, in
	// the same CLI session. A key the switcher does not know comes along.
	write(t, copied, `{"cliSessionId":"phone","title":"Renamed elsewhere","lastActivityAt":400,`+
		`"remoteControlSpawn":{"ccrSessionId":"","folder":"/work","pickedFolder":"/work/app","detachedAt":0,"rcChild":false,"createdByProgram":false,"futureKey":1}}`)
	for i := range 2 {
		n, err := syncSessions(root, "a", "oa", root+".removed")
		if err != nil || (i == 0 && n != 1) || (i == 1 && n != 0) {
			t.Fatalf("sync back %d = %d, %v", i, n, err)
		}
	}
	if got := readJSON(t, started); got["title"] != "Renamed elsewhere" {
		t.Fatalf("the newer chat did not arrive: %v", got)
	}
	wantSpawn(t, started, `{"ccrSessionId":"session_p1","folder":"/work","pickedFolder":"/work/app","rcChild":false,"createdByProgram":true,"projectThreadChild":true,"futureKey":1}`)

	// The app never removes remoteControlSpawn, so a copy without one
	// leaves the account's own as it is.
	write(t, filepath.Join(root, "a", "oa", "local_plain.json"), `{"cliSessionId":"plain","lastActivityAt":300}`)
	plain := filepath.Join(root, "b", "ob", "local_plain.json")
	write(t, plain, `{"cliSessionId":"plain","lastActivityAt":100,"remoteControlSpawn":{"ccrSessionId":"session_q1","folder":"/work"}}`)
	if _, err := syncSessions(root, "b", "ob", root+".removed"); err != nil {
		t.Fatal(err)
	}
	wantSpawn(t, plain, `{"ccrSessionId":"session_q1","folder":"/work"}`)
}

// The app refuses /clear in a chat attached to the phone session it was
// started from, but not in the detached copy in another account. When that
// copy brings a cleared conversation, the account where the chat is
// attached detaches it, as the app does, and keeps its session.
func TestSyncSessionsDetachesPhoneStartedChatClearedElsewhere(t *testing.T) {
	root := t.TempDir()
	attachedChat := filepath.Join(root, "a", "oa", "local_phone.json")
	write(t, attachedChat, `{"cliSessionId":"before-clear","lastActivityAt":100,"bridgeSessionIds":["session_p1"],`+
		`"remoteControlSpawn":{"ccrSessionId":"session_p1","folder":"/work"}}`)
	write(t, filepath.Join(root, "c", "oc", "local_phone.json"), `{"cliSessionId":"after-clear","lastActivityAt":300,`+
		`"remoteControlSpawn":{"ccrSessionId":"","folder":"/work","detachedAt":0}}`)
	// A chat detached before keeps the time it was detached.
	detachedChat := filepath.Join(root, "a", "oa", "local_done.json")
	write(t, detachedChat, `{"cliSessionId":"done-before-clear","lastActivityAt":100,`+
		`"remoteControlSpawn":{"ccrSessionId":"session_d1","folder":"/work","detachedAt":1234}}`)
	write(t, filepath.Join(root, "c", "oc", "local_done.json"), `{"cliSessionId":"done-after-clear","lastActivityAt":300,`+
		`"remoteControlSpawn":{"ccrSessionId":"","folder":"/work","detachedAt":0}}`)

	from := time.Now().UnixMilli()
	for i := range 2 {
		n, err := syncSessions(root, "a", "oa", root+".removed")
		if err != nil || (i == 0 && n != 2) || (i == 1 && n != 0) {
			t.Fatalf("sync %d = %d, %v", i, n, err)
		}
	}
	to := time.Now().UnixMilli()
	if got := readJSON(t, attachedChat); got["cliSessionId"] != "after-clear" {
		t.Fatalf("the cleared chat did not arrive: %v", got)
	}
	spawn := spawnAt(t, attachedChat)
	at, _ := spawn["detachedAt"].(float64)
	if spawn["ccrSessionId"] != "session_p1" || at < float64(from) || at > float64(to) {
		t.Fatalf("remoteControlSpawn = %v; want session_p1, detached between %d and %d", spawn, from, to)
	}
	wantSpawn(t, detachedChat, `{"ccrSessionId":"session_d1","folder":"/work","detachedAt":1234}`)
}

// A chat without a CLI session can name it as missing, null or "". Those are
// the same absent ID, so a copy that differs only in how it says so leaves
// the chat attached.
func TestSyncSessionsAbsentCLISessionKeepsChatAttached(t *testing.T) {
	root := t.TempDir()
	cases := []struct{ name, own, src string }{
		{"local_null.json", `"cliSessionId":null,`, ``},
		{"local_empty.json", `"cliSessionId":"",`, `"cliSessionId":null,`},
		{"local_missing.json", ``, `"cliSessionId":"",`},
	}
	for i, c := range cases {
		write(t, filepath.Join(root, "a", "oa", c.name), fmt.Sprintf(`{%s"lastActivityAt":100,"bridgeSessionIds":["session_n%d"],`+
			`"remoteControlSpawn":{"ccrSessionId":"session_n%d","folder":"/work"}}`, c.own, i, i))
		write(t, filepath.Join(root, "c", "oc", c.name), `{`+c.src+`"lastActivityAt":300,`+
			`"remoteControlSpawn":{"ccrSessionId":"","folder":"/work","detachedAt":0}}`)
	}
	if n, err := syncSessions(root, "a", "oa", root+".removed"); err != nil || n != len(cases) {
		t.Fatalf("sync = %d, %v", n, err)
	}
	for i, c := range cases {
		wantSpawn(t, filepath.Join(root, "a", "oa", c.name), fmt.Sprintf(`{"ccrSessionId":"session_n%d","folder":"/work"}`, i))
	}
}

// The app can also rewind a chat and keep its CLI session: it copies the
// old transcript to a new ID and adds a rewind edge with a new id. It refuses
// that too while the chat is attached, so a newer copy with an edge the
// account does not have detaches the chat there. An edge that only changed
// is no rewind.
func TestSyncSessionsDetachesPhoneStartedChatRewoundElsewhere(t *testing.T) {
	root := t.TempDir()
	const edge = `{"id":"edge-1","parent":"cli-old","child":"%s","at":1000}`
	rewound := filepath.Join(root, "a", "oa", "local_phone.json")
	write(t, rewound, `{"cliSessionId":"rw-phone","lastActivityAt":100,"bridgeSessionIds":["session_p1"],`+
		`"rewindEdges":[`+fmt.Sprintf(edge, "rw-phone")+`],"remoteControlSpawn":{"ccrSessionId":"session_p1","folder":"/work"}}`)
	write(t, filepath.Join(root, "c", "oc", "local_phone.json"), `{"cliSessionId":"rw-phone","lastActivityAt":300,`+
		`"rewindEdges":[`+fmt.Sprintf(edge, "copy-2")+`,{"id":"edge-2","parent":"copy-2","child":"rw-phone","at":2000,"forkPoint":"m1","parentIsCopy":true}],`+
		`"remoteControlSpawn":{"ccrSessionId":"","folder":"/work","detachedAt":0}}`)
	kept := filepath.Join(root, "a", "oa", "local_kept.json")
	write(t, kept, `{"cliSessionId":"rw-kept","lastActivityAt":100,"bridgeSessionIds":["session_k1"],`+
		`"rewindEdges":[`+fmt.Sprintf(edge, "rw-kept")+`],"remoteControlSpawn":{"ccrSessionId":"session_k1","folder":"/work"}}`)
	write(t, filepath.Join(root, "c", "oc", "local_kept.json"), `{"cliSessionId":"rw-kept","lastActivityAt":300,`+
		`"rewindEdges":[`+fmt.Sprintf(edge, "copy-k")+`],"remoteControlSpawn":{"ccrSessionId":"","folder":"/work","detachedAt":0}}`)

	from := time.Now().UnixMilli()
	if n, err := syncSessions(root, "a", "oa", root+".removed"); err != nil || n != 2 {
		t.Fatalf("sync = %d, %v", n, err)
	}
	to := time.Now().UnixMilli()
	if edges, _ := readJSON(t, rewound)["rewindEdges"].([]any); len(edges) != 2 {
		t.Fatalf("the rewound chat did not arrive: %v", edges)
	}
	spawn := spawnAt(t, rewound)
	at, _ := spawn["detachedAt"].(float64)
	if spawn["ccrSessionId"] != "session_p1" || at < float64(from) || at > float64(to) {
		t.Fatalf("remoteControlSpawn = %v; want session_p1, detached between %d and %d", spawn, from, to)
	}
	wantSpawn(t, kept, `{"ccrSessionId":"session_k1","folder":"/work"}`)
}

// /clear moves a chat to a new CLI session (issue #38). The newer copy brings
// the new one, and the account keeps its own remote sessions for the chat.
func TestSyncSessionsKeepsRemoteSessionsAcrossClear(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_same.json"), `{"cliSessionId":"after-clear","lastActivityAt":300,"bridgeSessionIds":["session_a1"],`+
		`"remoteControlCopyKeptToPark":"session_a1","pinCopyId":"session_a1","remoteControlLiveAtUpdateQuit":{"at":1767000000000,"accountId":"account-a"}}`)
	own := filepath.Join(root, "b", "ob", "local_same.json")
	before := `{"cliSessionId":"before-clear","lastActivityAt":100,"bridgeSessionIds":["session_b1"],` +
		`"remoteControlKeptServerCopyId":"session_b1","remoteControlCopyKeptToPark":"session_b1","pinCopyId":"session_b1",` +
		`"remoteControlLiveAtUpdateQuit":{"at":1766000000000,"accountId":"account-b","bridgeSessionId":"session_b1"}}`
	write(t, own, before)
	var want map[string]any
	if err := json.Unmarshal([]byte(before), &want); err != nil {
		t.Fatal(err)
	}
	if n, err := syncSessions(root, "b", "ob", root+".removed"); err != nil || n != 1 {
		t.Fatalf("sync = %d, %v", n, err)
	}
	got := readJSON(t, own)
	if got["cliSessionId"] != "after-clear" {
		t.Fatalf("the cleared chat did not arrive: %v", got)
	}
	for _, k := range remoteSessionKeys {
		if !reflect.DeepEqual(got[k], want[k]) {
			t.Errorf("%s = %v; want the account's own, %v", k, got[k], want[k])
		}
	}
}

// A star and the connectors belong to the account that set them. A newer
// copy from another account brings neither, and a new copy has none.
func TestSyncSessionsKeepsStarAndConnectorsPerAccount(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_one.json"), `{"cliSessionId":"one","title":"Starred in A","lastActivityAt":300,"isStarred":true,"remoteMcpServersConfig":["A"],"enabledMcpTools":{"a":true},"connectorWireNames":{"a":"a"},"withheldConnectorHosts":[]}`)
	write(t, filepath.Join(root, "a", "oa", "local_two.json"), `{"cliSessionId":"two","title":"Starred in B","lastActivityAt":300}`)
	one, two := filepath.Join(root, "b", "ob", "local_one.json"), filepath.Join(root, "b", "ob", "local_two.json")
	write(t, one, `{"cliSessionId":"one","title":"Old","lastActivityAt":100,"remoteMcpServersConfig":["B"],"enabledMcpTools":{"b":false},"withheldConnectorHosts":["mcp.example.com"]}`)
	write(t, two, `{"cliSessionId":"two","title":"Old","lastActivityAt":100,"isStarred":true}`)
	for i := range 2 {
		n, err := syncSessions(root, "b", "ob", root+".removed")
		if err != nil || (i == 0 && n != 2) || (i == 1 && n != 0) {
			t.Fatalf("sync %d = %d, %v", i, n, err)
		}
	}
	for path, want := range map[string]string{
		one: `{"cliSessionId":"one","title":"Starred in A","lastActivityAt":300,"remoteMcpServersConfig":["B"],"enabledMcpTools":{"b":false},"withheldConnectorHosts":[]}`,
		two: `{"cliSessionId":"two","title":"Starred in B","lastActivityAt":300,"isStarred":true}`,
	} {
		var w map[string]any
		if err := json.Unmarshal([]byte(want), &w); err != nil {
			t.Fatal(err)
		}
		if got := readJSON(t, path); !reflect.DeepEqual(got, w) {
			t.Fatalf("%s\n got %v\nwant %v", filepath.Base(path), got, w)
		}
	}

	if _, err := syncSessions(root, "c", "oc", root+".removed"); err != nil {
		t.Fatal(err)
	}
	fresh := readJSON(t, filepath.Join(root, "c", "oc", "local_one.json"))
	if fresh["title"] != "Starred in A" {
		t.Fatalf("new account got %v", fresh)
	}
	for _, k := range accountLocalKeys {
		if _, ok := fresh[k]; ok {
			t.Fatalf("new account got another account's %s", k)
		}
	}
}

// The connectors withheld from a chat come with the newest copy, like the
// rest of the entry: a first copy keeps them, and a refresh takes the
// newer copy's.
func TestSyncSessionsCopiesWithheldConnectors(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_one.json"), `{"cliSessionId":"one","lastActivityAt":300,"withheldConnectorHosts":["slack.example.com"]}`)
	own := filepath.Join(root, "b", "ob", "local_one.json")
	write(t, own, `{"cliSessionId":"one","lastActivityAt":100,"withheldConnectorHosts":["drive.example.com"]}`)
	for _, account := range []string{"b", "c"} {
		if n, err := syncSessions(root, account, "o"+account, root+".removed"); err != nil || n != 1 {
			t.Fatalf("sync into %s = %d, %v", account, n, err)
		}
	}
	for _, path := range []string{own, filepath.Join(root, "c", "oc", "local_one.json")} {
		if got := readJSON(t, path)["withheldConnectorHosts"]; !reflect.DeepEqual(got, []any{"slack.example.com"}) {
			t.Fatalf("%s withholds %v; want the newest copy's", path, got)
		}
	}
}

// Bringing an old chat along is no sign that anyone is at work in Claude:
// an entry written with some of the account's own, as a refresh or as a
// first copy, gets the time of the copy it came from, as a plain copy does.
func TestSyncSessionsLeavesLastChatWrite(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "a", "oa", "local_one.json")
	write(t, src, `{"cliSessionId":"one","lastActivityAt":300,"isStarred":true,"remoteMcpServersConfig":["A"]}`)
	own := filepath.Join(root, "b", "ob", "local_one.json")
	write(t, own, `{"cliSessionId":"one","lastActivityAt":100,"remoteMcpServersConfig":["B"]}`)
	at := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	for path, when := range map[string]time.Time{src: at, own: at.Add(-time.Hour)} {
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	for _, account := range []string{"b", "c"} {
		if n, err := syncSessions(root, account, "o"+account, root+".removed"); err != nil || n != 1 {
			t.Fatalf("sync into %s = %d, %v", account, n, err)
		}
		if got := lastChatWrite(root); !got.Equal(at) {
			t.Fatalf("after the sync into %s the last chat write is %v; want the source's %v", account, got, at)
		}
		dst := filepath.Join(root, account, "o"+account, "local_one.json")
		if info, err := os.Stat(dst); err != nil || !info.ModTime().Equal(at) {
			t.Fatalf("entry written into %s: %v, %v; want the source's time %v", account, info, err, at)
		}
	}
	if got := readJSON(t, own)["remoteMcpServersConfig"]; !reflect.DeepEqual(got, []any{"B"}) {
		t.Fatalf("refresh did not keep the account's connectors: %v", got)
	}
}

// A copy writes what it read and looked at, with the source's time, and
// writes nothing when the source cannot be read. Copying the source again
// by its path would bring what changed since, or remove the target's entry
// once the source was gone.
func TestImportEntryWritesWhatItRead(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "src.json"), filepath.Join(dir, "dst.json")
	own := `{"cliSessionId":"c1","lastActivityAt":100,"bridgeSessionIds":["s"],"remoteMcpServersConfig":["X"],"enabledMcpTools":{"a":true,"b":false}}`
	write(t, dst, own)
	for _, hasDst := range []bool{true, false} {
		if err := importEntry(src, dst, hasDst); err == nil {
			t.Fatal("copied a source that is not there")
		}
		if read(t, dst) != own {
			t.Fatal("a source that could not be read changed the target")
		}
	}
	defer func(f func(string)) { entryRead = f }(entryRead)
	at := time.Now().Add(-time.Hour).Truncate(time.Second)
	// Between the read and the write, the source goes away, or another
	// account starts a Remote Control session in the chat and saves its
	// entry anew in the source's place.
	for how, change := range map[string]func() error{
		"removed": func() error { return os.Remove(src) },
		"replaced": func() error {
			newer := src + ".new"
			if err := os.WriteFile(newer, []byte(`{"cliSessionId":"c1","lastActivityAt":400,"bridgeSessionIds":["other"]}`), 0o600); err != nil {
				return err
			}
			return os.Rename(newer, src)
		},
	} {
		for _, c := range []struct {
			entry, want string
			hasDst      bool
		}{
			{`{"cliSessionId":"c1",  "lastActivityAt":200}`, "", false},
			// The target's own Remote Control session and connectors are
			// the same, in other spacing and key order: nothing to keep.
			{`{"cliSessionId":"c1",  "lastActivityAt":300, "bridgeSessionIds":[ "s" ], "remoteMcpServersConfig":["X"], "enabledMcpTools":{"b":false,"a":true}}`, "", true},
			// The connectors differ: the target keeps its own.
			{
				`{"cliSessionId":"c1","lastActivityAt":300,"bridgeSessionIds":["s"],"remoteMcpServersConfig":["Y"],"enabledMcpTools":{"a":true,"b":false}}`,
				`{"cliSessionId":"c1","lastActivityAt":300,"bridgeSessionIds":["s"],"remoteMcpServersConfig":["X"],"enabledMcpTools":{"a":true,"b":false}}`,
				true,
			},
		} {
			write(t, dst, own)
			write(t, src, c.entry)
			if err := os.Chtimes(src, at, at); err != nil {
				t.Fatal(err)
			}
			var changed string
			var changeErr error
			entryRead = func(path string) { changed, changeErr = path, change() }
			if err := importEntry(src, dst, c.hasDst); err != nil {
				t.Fatalf("source %s: %v", how, err)
			}
			if changed != src || changeErr != nil {
				t.Fatalf("source %s: the source was changed at %q between the read and the write: %v", how, changed, changeErr)
			}
			info, err := os.Stat(dst)
			if err != nil {
				t.Fatalf("source %s: %v", how, err)
			}
			got, want := read(t, dst), c.entry
			if c.want != "" {
				var w map[string]any
				if err := json.Unmarshal([]byte(c.want), &w); err != nil {
					t.Fatal(err)
				}
				if reflect.DeepEqual(readJSON(t, dst), w) {
					got = c.want
				}
				want = c.want
			}
			if got != want || !info.ModTime().Equal(at) {
				t.Fatalf("source %s: copy = %q from %v; want %q from %v", how, got, info.ModTime(), want, at)
			}
		}
	}
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(read(t, path)), &m); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return m
}

// A write that fails is reported and leaves the destination as it was. It
// removes the temporary file it made, and nothing else that has a name
// like it.
func TestSyncSessionsReportsWriteFailure(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_valid.json"), `{"cliSessionId":"valid","lastActivityAt":100}`)
	target := filepath.Join(root, "b", "ob")
	// A folder in the entry's place, which the copy cannot replace.
	want := []string{"local_valid.json", "local_valid.json.switcher-tmp"}
	for _, name := range want {
		if err := os.MkdirAll(filepath.Join(target, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := syncSessions(root, "b", "ob", root+".removed"); err == nil || n != 0 {
		t.Fatalf("sync with a blocked destination = %d, %v; want a write error", n, err)
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		if !e.IsDir() {
			t.Fatalf("failed write left the file %s", e.Name())
		}
		got = append(got, e.Name())
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("after a failed write the folder holds %v; want %v", got, want)
	}
}

// The time goes on the temporary file before it takes the entry's place.
// When that fails, the entry stays as it was and the temporary file goes.
func TestWriteEntryKeepsEntryWhenTimeFails(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "local_one.json")
	write(t, dst, "old")
	defer func(f func(string, time.Time, time.Time) error) { setFileTime = f }(setFileTime)
	var timed string
	setFileTime = func(path string, _, _ time.Time) error {
		timed = path
		return errors.New("no time for this file")
	}
	if err := writeEntry(dst, []byte("new"), time.Now()); err == nil {
		t.Fatal("a time that could not be set was not reported")
	}
	if timed == "" || samePath(timed, dst) {
		t.Fatalf("time set on %q; want the temporary file", timed)
	}
	if got := read(t, dst); got != "old" {
		t.Fatalf("entry = %q after the failed write; want it as it was", got)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("folder holds %v, %v; want only the entry", entries, err)
	}
}

// Keep the identity assertion explicit: titles and local IDs are not conversation IDs.
func TestSessionIdentityWithoutCLI(t *testing.T) {
	root := t.TempDir()
	for _, id := range []string{"one", "two"} {
		data, _ := json.Marshal(map[string]any{"sessionId": "local_" + id, "title": "Same title", "lastActivityAt": 1})
		write(t, filepath.Join(root, "a", "oa", "local_"+id+".json"), string(data))
	}
	if n, err := syncSessions(root, "b", "ob", root+".removed"); err != nil || n != 2 {
		t.Fatalf("legacy entries without CLI IDs were merged: %d, %v", n, err)
	}
}

// SESSION_INDEX_SAMPLE must name an offline copy of claude-code-sessions.
// Work only on a temporary copy; never modify the provided sample.
func TestSyncSessionsRealSample(t *testing.T) {
	sample := os.Getenv("SESSION_INDEX_SAMPLE")
	if sample == "" {
		t.Skip("SESSION_INDEX_SAMPLE not set")
	}
	root := filepath.Join(t.TempDir(), "sessions")
	if err := os.CopyFS(root, os.DirFS(sample)); err != nil {
		t.Fatal(err)
	}
	dirs, err := filepath.Glob(filepath.Join(root, "*", "*"))
	if err != nil || len(dirs) == 0 {
		t.Fatalf("no sample account folders: %v", err)
	}
	before := map[string]bool{}
	originalIdentities := map[string]map[string]bool{}
	for _, dir := range dirs {
		originalIdentities[dir] = map[string]bool{}
		paths, _ := filepath.Glob(filepath.Join(dir, "local_*.json"))
		for _, path := range paths {
			before[path] = true
			entry, err := readSessionIndex(path)
			if err != nil {
				t.Fatal(err)
			}
			originalIdentities[dir][entry.identity()] = true
		}
	}
	for round := range 2 {
		for _, dir := range dirs {
			n, err := syncSessions(root, filepath.Base(filepath.Dir(dir)), filepath.Base(dir), root+".removed")
			if err != nil {
				t.Fatal(err)
			}
			if round == 1 && n != 0 {
				t.Fatal("second round trip was not idempotent")
			}
		}
	}
	for _, dir := range dirs {
		paths, _ := filepath.Glob(filepath.Join(dir, "local_*.json"))
		seen := map[string]bool{}
		for _, path := range paths {
			entry, err := readSessionIndex(path)
			if err != nil {
				t.Fatal(err)
			}
			if seen[entry.identity()] || (!before[path] && originalIdentities[dir][entry.identity()]) {
				t.Fatal("round trip introduced another local alias")
			}
			seen[entry.identity()] = true
			delete(before, path)
		}
	}
	// An entry goes only to follow a deletion in another account: its
	// account then has the deletion marker, and the switcher keeps the entry.
	for path := range before {
		dir, name := filepath.Dir(path), filepath.Base(path)
		id := strings.TrimSuffix(strings.TrimPrefix(name, "local_"), ".json")
		kept := filepath.Join(root+".removed", filepath.Base(filepath.Dir(dir)), filepath.Base(dir), name)
		if _, err := os.Stat(filepath.Join(dir, "deleted_"+id)); err != nil {
			t.Fatalf("round trip removed %s without a deletion marker", path)
		}
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("round trip removed %s and did not keep it: %v", path, err)
		}
	}
}

func TestTakeCutChatsMovesMarkToTargetAccount(t *testing.T) {
	root := t.TempDir()
	since := time.UnixMilli(1000)
	src := filepath.Join(root, "a", "oa", "local_one.json")
	write(t, src, `{"cliSessionId":"run","title":"Running","interruptedByQuitAt":1500,"interruptedAwaitingPerson":false,"isArchived":false}`)
	dst := filepath.Join(root, "b", "ob", "local_one.json")
	write(t, dst, `{"cliSessionId":"run","title":"Running","isArchived":false}`)
	write(t, filepath.Join(root, "a", "oa", "local_old.json"), `{"cliSessionId":"old","interruptedByQuitAt":500}`)
	write(t, filepath.Join(root, "b", "ob", "local_old.json"), `{"cliSessionId":"old"}`)
	write(t, filepath.Join(root, "a", "oa", "local_hidden.json"), `{"cliSessionId":"hidden","interruptedByQuitAt":1500}`)

	cut := takeCutChats(root, "b", "ob", since, nil)
	if len(cut) != 1 || cut[0].title != "Running" || !samePath(cut[0].path, dst) {
		t.Fatalf("cut = %+v, want only the chat stopped by this quit, at its target entry", cut)
	}
	o, err := readObject(dst)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := o.get("interruptedByQuitAt"); string(v) != "1500" {
		t.Fatalf("target mark = %s, want 1500", v)
	}
	if v, _ := o.get("interruptedAwaitingPerson"); string(v) != "false" {
		t.Fatalf("target awaiting = %s, want false", v)
	}
	if o, _ := readObject(src); o != nil {
		if _, ok := o.get("interruptedByQuitAt"); ok {
			t.Fatal("source kept its mark, a later switch back would continue the chat again")
		}
	}
	if o, _ := readObject(filepath.Join(root, "a", "oa", "local_hidden.json")); o != nil {
		if _, ok := o.get("interruptedByQuitAt"); !ok {
			t.Fatal("removed the mark of a chat the target account cannot see")
		}
	}
	if err := clearCutMark(dst); err != nil {
		t.Fatal(err)
	}
	if got := read(t, dst); got != "{\n\t\"cliSessionId\": \"run\",\n\t\"title\": \"Running\",\n\t\"isArchived\": false\n}" {
		t.Fatalf("cleared entry = %q", got)
	}
}

func TestTakeCutChatsSameAccount(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "a", "oa", "local_one.json")
	write(t, p, `{"cliSessionId":"run","cwd":"/proj/app","interruptedByQuitAt":1500}`)
	cut := takeCutChats(root, "a", "oa", time.UnixMilli(1000), nil)
	if len(cut) != 1 || cut[0].title != "app" {
		t.Fatalf("cut = %+v, want the chat named after its folder", cut)
	}
	if o, _ := readObject(p); o != nil {
		if _, ok := o.get("interruptedByQuitAt"); !ok {
			t.Fatal("restart in the same account removed the mark")
		}
	}
}

// archivedIndex reads the archived-sessions.idx of an account folder.
func archivedIndex(t *testing.T, dir string) []string {
	t.Helper()
	var idx struct {
		V        int      `json:"v"`
		Archived []string `json:"archived"`
	}
	if err := json.Unmarshal([]byte(read(t, filepath.Join(dir, "archived-sessions.idx"))), &idx); err != nil || idx.V != 1 {
		t.Fatalf("archived-sessions.idx of %s: %v, v%d", dir, err, idx.V)
	}
	return idx.Archived
}

// syncTwice syncs into an account twice: the first sync writes want entries,
// the second has nothing left to do.
func syncTwice(t *testing.T, root, account string, want int) {
	t.Helper()
	for i, w := range []int{want, 0} {
		if n, err := syncSessions(root, account, "o"+account, root+".removed"); err != nil || n != w {
			t.Fatalf("sync %d into %s = %d, %v; want %d", i, account, n, err, w)
		}
	}
}

// Archiving does not change a chat's last activity, so the newest copy of
// the chat says nothing about it. Claude stamps every archive and unarchive
// with archiveSetAtMs, and the latest stamp wins in every account (issue
// #108). The rest of the entry stays the account's own.
func TestSyncSessionsCarriesArchive(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_one.json"), `{"cliSessionId":"one","title":"A","lastActivityAt":300,"isArchived":true,"archiveSetAtMs":500}`)
	write(t, filepath.Join(root, "a", "oa", "local_two.json"), `{"cliSessionId":"two","title":"A","lastActivityAt":300,"isArchived":false,"archiveSetAtMs":600}`)
	one, two := filepath.Join(root, "b", "ob", "local_one.json"), filepath.Join(root, "b", "ob", "local_two.json")
	write(t, one, `{"cliSessionId":"one","title":"B","lastActivityAt":300,"isArchived":false}`)
	write(t, two, `{"cliSessionId":"two","title":"B","lastActivityAt":300,"isArchived":true,"archiveSetAtMs":550}`)
	write(t, filepath.Join(root, "b", "ob", "archived-sessions.idx"), `{"v":1,"archived":["local_other","local_two"]}`)
	syncTwice(t, root, "b", 2)
	for path, want := range map[string]map[string]any{
		one: {"cliSessionId": "one", "title": "B", "lastActivityAt": float64(300), "isArchived": true, "archiveSetAtMs": float64(500)},
		two: {"cliSessionId": "two", "title": "B", "lastActivityAt": float64(300), "isArchived": false, "archiveSetAtMs": float64(600)},
	} {
		if got := readJSON(t, path); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s\n got %v\nwant %v", filepath.Base(path), got, want)
		}
	}
	if got := archivedIndex(t, filepath.Join(root, "b", "ob")); !reflect.DeepEqual(got, []string{"local_one", "local_other"}) {
		t.Fatalf("archived-sessions.idx = %v; want the archived chats", got)
	}

	// A new account gets the chat as it was archived last.
	syncTwice(t, root, "c", 2)
	for name, want := range map[string]bool{"local_one.json": true, "local_two.json": false} {
		if got := readJSON(t, filepath.Join(root, "c", "oc", name))["isArchived"]; got != want {
			t.Fatalf("new account: %s isArchived = %v; want %v", name, got, want)
		}
	}
	// Claude writes the index itself where it uses one, the switcher only
	// keeps an index that is there.
	if _, err := os.Stat(filepath.Join(root, "c", "oc", "archived-sessions.idx")); !os.IsNotExist(err) {
		t.Fatal("the switcher made an archived-sessions.idx")
	}
}

// A chat archived in one account and later worked on in another, where it
// was not archived, stays open: the work is newer than the archive. The way
// back brings the newer work and keeps a later archive.
func TestSyncSessionsArchiveAgainstActivity(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_worked.json"), `{"cliSessionId":"worked","title":"A","lastActivityAt":300,"isArchived":true,"archiveSetAtMs":500}`)
	write(t, filepath.Join(root, "b", "ob", "local_worked.json"), `{"cliSessionId":"worked","title":"B","lastActivityAt":700,"isArchived":false}`)
	write(t, filepath.Join(root, "a", "oa", "local_later.json"), `{"cliSessionId":"later","title":"A","lastActivityAt":300,"isArchived":true,"archiveSetAtMs":800}`)
	write(t, filepath.Join(root, "b", "ob", "local_later.json"), `{"cliSessionId":"later","title":"B","lastActivityAt":700,"isArchived":false}`)
	syncTwice(t, root, "a", 2)
	worked, later := readJSON(t, filepath.Join(root, "a", "oa", "local_worked.json")), readJSON(t, filepath.Join(root, "a", "oa", "local_later.json"))
	if worked["title"] != "B" || worked["isArchived"] != false {
		t.Fatalf("chat worked on after its archive: %v; want B's open copy", worked)
	}
	if later["title"] != "B" || later["isArchived"] != true || later["archiveSetAtMs"] != float64(800) {
		t.Fatalf("chat archived after the work: %v; want B's copy, archived", later)
	}
	syncTwice(t, root, "b", 1)
	if got := readJSON(t, filepath.Join(root, "b", "ob", "local_worked.json"))["isArchived"]; got != false {
		t.Fatalf("the open copy was archived: %v", got)
	}
	if got := readJSON(t, filepath.Join(root, "b", "ob", "local_later.json"))["isArchived"]; got != true {
		t.Fatalf("the later archive did not reach B: %v", got)
	}
}

// An archive made before Claude stamped archives still wins over a copy of
// the chat that was not worked on since.
func TestSyncSessionsCarriesUnstampedArchive(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_one.json"), `{"cliSessionId":"one","lastActivityAt":300,"isArchived":true}`)
	own := filepath.Join(root, "b", "ob", "local_one.json")
	write(t, own, `{"cliSessionId":"one","lastActivityAt":300,"isArchived":false}`)
	syncTwice(t, root, "b", 1)
	if got := readJSON(t, own)["isArchived"]; got != true {
		t.Fatalf("isArchived = %v; want the archive", got)
	}
}

// An archive copied in does not look like work in Claude: the entry keeps
// the later of its own time and the time of the copy it took it from.
func TestSyncSessionsArchiveKeepsFileTime(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "a", "oa", "local_one.json")
	write(t, src, `{"cliSessionId":"one","lastActivityAt":300,"isArchived":true,"archiveSetAtMs":500}`)
	own := filepath.Join(root, "b", "ob", "local_one.json")
	write(t, own, `{"cliSessionId":"one","lastActivityAt":300,"isArchived":false}`)
	at := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	for path, when := range map[string]time.Time{src: at, own: at.Add(-time.Hour)} {
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	syncTwice(t, root, "b", 1)
	if info, err := os.Stat(own); err != nil || !info.ModTime().Equal(at) {
		t.Fatalf("archived entry: %v, %v; want the time %v", info, err, at)
	}
}

// A chat deleted in one account goes away in the others, unless it was
// worked on there after the deletion. Its account gets Claude's deletion
// marker, and the switcher keeps the entry it removes.
func TestSyncSessionsFollowsDeletion(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "deleted_gone"), "1000")
	write(t, filepath.Join(root, "a", "oa", "deleted_kept"), "200")
	write(t, filepath.Join(root, "a", "oa", "deleted_blank"), "")
	target := filepath.Join(root, "b", "ob")
	gone := `{"cliSessionId":"gone","lastActivityAt":300,"isArchived":true,"archiveSetAtMs":400}`
	write(t, filepath.Join(target, "local_gone.json"), gone)
	write(t, filepath.Join(target, "local_kept.json"), `{"cliSessionId":"kept","lastActivityAt":300}`)
	write(t, filepath.Join(target, "local_blank.json"), `{"cliSessionId":"blank","lastActivityAt":300}`)
	write(t, filepath.Join(target, "archived-sessions.idx"), `{"v":1,"archived":["local_gone"]}`)
	syncTwice(t, root, "b", 0)
	if _, err := os.Stat(filepath.Join(target, "local_gone.json")); !os.IsNotExist(err) {
		t.Fatal("the chat deleted in another account is still there")
	}
	if got := read(t, filepath.Join(target, "deleted_gone")); got != "1000" {
		t.Fatalf("deletion marker = %q; want the time of the deletion", got)
	}
	if got := read(t, filepath.Join(root+".removed", "b", "ob", "local_gone.json")); got != gone {
		t.Fatalf("kept entry = %q; want the removed entry", got)
	}
	if got := archivedIndex(t, target); len(got) != 0 {
		t.Fatalf("archived-sessions.idx = %v; want the removed chat out", got)
	}
	// Worked on after the deletion, or deleted at an unknown time: it stays.
	for _, id := range []string{"kept", "blank"} {
		if _, err := os.Stat(filepath.Join(target, "local_"+id+".json")); err != nil {
			t.Fatalf("local_%s: %v", id, err)
		}
		if _, err := os.Stat(filepath.Join(target, "deleted_"+id)); !os.IsNotExist(err) {
			t.Fatalf("deleted_%s written for a chat that stays", id)
		}
	}
}

// A deletion also reaches another local ID of the same conversation, as it
// already keeps that alias from being copied back.
func TestSyncSessionsFollowsDeletionOfAlias(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "deleted_first"), "1000")
	write(t, filepath.Join(root, "c", "oc", "local_first.json"), `{"cliSessionId":"shared","lastActivityAt":100}`)
	alias := filepath.Join(root, "b", "ob", "local_alias.json")
	write(t, alias, `{"cliSessionId":"shared","lastActivityAt":100}`)
	for _, account := range []string{"b", "c"} {
		syncTwice(t, root, account, 0)
	}
	for _, path := range []string{alias, filepath.Join(root, "c", "oc", "local_first.json")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("%s is still there", path)
		}
	}
	for _, path := range []string{filepath.Join(root, "b", "ob", "deleted_alias"), filepath.Join(root, "c", "oc", "deleted_first")} {
		if got := read(t, path); got != "1000" {
			t.Fatalf("%s = %q", path, got)
		}
	}
}

// An index the switcher cannot read is Claude's to repair: it stays as it is.
func TestSyncSessionsLeavesUnreadableArchivedIndex(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_one.json"), `{"cliSessionId":"one","lastActivityAt":300,"isArchived":true,"archiveSetAtMs":500}`)
	write(t, filepath.Join(root, "b", "ob", "local_one.json"), `{"cliSessionId":"one","lastActivityAt":300,"isArchived":false}`)
	idx := filepath.Join(root, "b", "ob", "archived-sessions.idx")
	write(t, idx, `{"v":2}`)
	syncTwice(t, root, "b", 1)
	if got := read(t, idx); got != `{"v":2}` {
		t.Fatalf("archived-sessions.idx = %q; want it left alone", got)
	}
}

// A switcher that stopped between writing an entry's temporary file and
// renaming it leaves that file behind, under a name no later write reuses.
// The next sync into that folder removes such files and nothing else: not
// the entries, not a file of another name, not a folder with such a name.
func TestSyncSessionsRemovesLeftoverTemps(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "b", "ob")
	write(t, filepath.Join(target, "local_kept.json"), `{"cliSessionId":"kept","lastActivityAt":100}`)
	for _, name := range []string{"local_kept.json.123456.switcher-tmp", "local_gone.json.987.switcher-tmp"} {
		write(t, filepath.Join(target, name), `{"cliSessionId":"half"}`)
	}
	others := []string{"local_kept.json.switcher-tmp", "notes.123.switcher-tmp"}
	for _, name := range others {
		write(t, filepath.Join(target, name), "not ours")
	}
	if err := os.MkdirAll(filepath.Join(target, "local_dir.json.1.switcher-tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Another account's folder is left to the sync into that account.
	elsewhere := filepath.Join(root, "a", "oa", "local_x.json.5.switcher-tmp")
	write(t, elsewhere, "half")

	if _, err := syncSessions(root, "b", "ob", root+".removed"); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(target)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	want := []string{"local_dir.json.1.switcher-tmp", "local_kept.json", "local_kept.json.switcher-tmp", "notes.123.switcher-tmp"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("after the sync the folder holds %v; want %v", got, want)
	}
	if _, err := os.Stat(elsewhere); err != nil {
		t.Fatalf("a temporary file in another account's folder was touched: %v", err)
	}
}

// wholeCutMark holds every key of the mark Claude 20 saves on a chat it
// stopped as it quit, quitMarkKeys and the notes on the cut turn. The values
// are only there to see each key move or go.
const wholeCutMark = `"turnOpenAt":1400,"turnOpenFor":"","interruptedByAppCrash":true,"interruptedByQuitAt":1500,` +
	`"interruptedUnseenResume":true,"interruptedAwaitingPerson":true,"interruptedByQuitFor":"person",` +
	`"interruptedAgentsOnly":true,"interruptedAtPermissionsCard":true,"interruptedInMadeFolder":true,` +
	`"quitCutOthersTurn":true,"stoppedTasks":["b1"]`

// entryKeys are the keys of a chat entry, in order.
func entryKeys(t *testing.T, path string) []string {
	t.Helper()
	o, err := readObject(path)
	if err != nil {
		t.Fatal(err)
	}
	return o.keys
}

// The fixture holds the whole mark, so the tests below see every key of it.
func TestWholeCutMarkHasEveryKey(t *testing.T) {
	o, err := parseObject("mark", []byte(`{`+wholeCutMark+`}`))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(o.keys, cutMarkKeys) {
		t.Fatalf("fixture keys = %v, want %v", o.keys, cutMarkKeys)
	}
}

// The whole mark moves to the account switched to, as Claude wrote it: the
// keys that say what the quit stopped, the notes on the cut turn, and a
// mark that leaves the chat for the person keeps doing so. None of it stays
// on the other account's copy.
func TestTakeCutChatsMovesWholeMark(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "a", "oa", "local_one.json")
	write(t, src, `{"cliSessionId":"c1",`+wholeCutMark+`,"title":"One"}`)
	dst := filepath.Join(root, "b", "ob", "local_one.json")
	write(t, dst, `{"cliSessionId":"c1","title":"One"}`)
	if cut := takeCutChats(root, "b", "ob", time.UnixMilli(1000), nil); len(cut) != 1 {
		t.Fatalf("cut = %+v, want the chat", cut)
	}
	o, err := parseObject("want", []byte(`{"cliSessionId":"c1","title":"One",`+wholeCutMark+`}`))
	if err != nil {
		t.Fatal(err)
	}
	want, err := o.encode("\t")
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, dst); got != string(want) {
		t.Errorf("moved mark = %s, want %s", got, want)
	}
	if got := entryKeys(t, src); !reflect.DeepEqual(got, []string{"cliSessionId", "title"}) {
		t.Errorf("other account's copy kept %v, want no part of the mark", got)
	}
}

// A moved mark replaces the whole older one on the entry it goes to. Each
// key the older mark has would stop Claude from continuing the chat on its
// own, or change how.
func TestTakeCutChatsReplacesOlderMark(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_one.json"), `{"cliSessionId":"c1","interruptedByQuitAt":1500,"interruptedAwaitingPerson":false}`)
	dst := filepath.Join(root, "b", "ob", "local_one.json")
	write(t, dst, `{"cliSessionId":"c1",`+strings.Replace(wholeCutMark, `"interruptedByQuitAt":1500`, `"interruptedByQuitAt":200`, 1)+`}`)
	if cut := takeCutChats(root, "b", "ob", time.UnixMilli(1000), nil); len(cut) != 1 {
		t.Fatalf("cut = %+v, want the chat", cut)
	}
	want := "{\n\t\"cliSessionId\": \"c1\",\n\t\"interruptedByQuitAt\": 1500,\n\t\"interruptedAwaitingPerson\": false\n}"
	if got := read(t, dst); got != want {
		t.Errorf("marked entry = %q, want %q", got, want)
	}
}

// laterQuit is a quit a little over a day after the marks in the fixtures, so
// that those are too old for Claude to act on and the ones just before it
// are not.
var laterQuit = time.UnixMilli(1500 + markLasts.Milliseconds() + 1)

// A running chat Claude did not mark, with no mark of an earlier quit that
// Claude still acts on, gets a mark that waits for the person, and keeps
// waiting at a permissions card if a copy does. The rest of an older mark
// goes, and the other accounts' copies lose the open turn and quit mark
// they hold, so that account does not mark the chat again. Like Claude,
// they keep the notes on the cut turn.
func TestTakeCutChatsFallbackMark(t *testing.T) {
	stale := `{"cliSessionId":"c1",` + wholeCutMark + `}`
	// Claude saves interruptedAwaitingPerson as null in every entry: that is
	// no mark, and such a copy is left as it is.
	const bare, plain = `{"cliSessionId":"c1"}`, `{"cliSessionId":"c1","interruptedAwaitingPerson":null}`
	const card = `,` + "\n\t" + `"interruptedAtPermissionsCard": true`
	for name, c := range map[string]struct {
		dst, other string
		want       string
		wantOther  []string
	}{
		"no mark":     {bare, plain, "", []string{"cliSessionId", "interruptedAwaitingPerson"}},
		"target card": {stale, plain, card, []string{"cliSessionId", "interruptedAwaitingPerson"}},
		"other card":  {bare, stale, card, []string{"cliSessionId", "quitCutOthersTurn", "stoppedTasks"}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dst := filepath.Join(root, "b", "ob", "local_one.json")
			write(t, dst, c.dst)
			other := filepath.Join(root, "a", "oa", "local_one.json")
			write(t, other, c.other)
			if cut := takeCutChats(root, "b", "ob", laterQuit, map[string]bool{"c1": true}); len(cut) != 1 {
				t.Fatalf("cut = %+v, want the chat", cut)
			}
			want := fmt.Sprintf("{\n\t\"cliSessionId\": \"c1\",\n\t\"interruptedByQuitAt\": %d,\n\t\"interruptedAwaitingPerson\": true%s\n}", laterQuit.UnixMilli(), c.want)
			if got := read(t, dst); got != want {
				t.Errorf("marked entry = %s, want %s", got, want)
			}
			if got := entryKeys(t, other); !reflect.DeepEqual(got, c.wantOther) {
				t.Errorf("other account's copy has %v, want %v", got, c.wantOther)
			}
		})
	}
}

// A running chat with no mark from this quit, but one from an earlier quit
// that Claude has not acted on yet, such as one waiting for the person,
// keeps that mark whole, moved to the account switched to: written anew it
// would lose what the mark says and start its day again. Of two such marks
// the newer counts. The copy it moved from loses all of it, any other the
// mark Claude would drop, which leaves the notes on the cut turn.
func TestTakeCutChatsMovesEarlierMark(t *testing.T) {
	earlier := func(at int64) string {
		return `{"cliSessionId":"c1",` + strings.Replace(wholeCutMark, "1500", strconv.FormatInt(at, 10), 1) + `}`
	}
	newer, older := laterQuit.UnixMilli()-1000, laterQuit.UnixMilli()-2000
	bare := []string{"cliSessionId"}
	notes := []string{"cliSessionId", "quitCutOthersTurn", "stoppedTasks"}
	for name, c := range map[string]struct {
		dst, a, c    string
		want         int64
		wantA, wantC []string
	}{
		"from another account": {`{"cliSessionId":"c1"}`, earlier(newer), `{"cliSessionId":"c1"}`, newer, bare, bare},
		"the target's own":     {earlier(newer), `{"cliSessionId":"c1"}`, earlier(older), newer, bare, notes},
		"the newer of two":     {`{"cliSessionId":"c1"}`, earlier(older), earlier(newer), newer, notes, bare},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dst := filepath.Join(root, "b", "ob", "local_one.json")
			write(t, dst, c.dst)
			write(t, filepath.Join(root, "a", "oa", "local_one.json"), c.a)
			write(t, filepath.Join(root, "c", "oc", "local_one.json"), c.c)
			if cut := takeCutChats(root, "b", "ob", laterQuit, map[string]bool{"c1": true}); len(cut) != 1 {
				t.Fatalf("cut = %+v, want the chat", cut)
			}
			wantObj, err := parseObject("want", []byte(earlier(c.want)))
			if err != nil {
				t.Fatal(err)
			}
			gotObj, err := readObject(dst)
			if err != nil {
				t.Fatal(err)
			}
			want, _ := wantObj.encode("")
			if got, _ := gotObj.encode(""); string(got) != string(want) {
				t.Errorf("marked entry = %s, want %s", got, want)
			}
			if got := entryKeys(t, filepath.Join(root, "a", "oa", "local_one.json")); !reflect.DeepEqual(got, c.wantA) {
				t.Errorf("copy in a has %v, want %v", got, c.wantA)
			}
			if got := entryKeys(t, filepath.Join(root, "c", "oc", "local_one.json")); !reflect.DeepEqual(got, c.wantC) {
				t.Errorf("copy in c has %v, want %v", got, c.wantC)
			}
		})
	}
}

// An earlier mark that no longer says where the chat is, or that Claude
// would drop right after the restart, is not moved: the chat gets a mark
// that waits for the person. That is a mark written no later than the
// chat's last activity on any copy, or with less than markMargin of its day
// left.
func TestTakeCutChatsSkipsOutdatedEarlierMark(t *testing.T) {
	fresh := laterQuit.UnixMilli() - 1000
	edge := laterQuit.Add(markMargin - markLasts).UnixMilli()
	for name, c := range map[string]struct {
		at, activity int64
		moves        bool
	}{
		"fresh":                {fresh, 0, true},
		"activity after it":    {fresh, fresh + 1, false},
		"activity at its time": {fresh, fresh, false},
		"activity before it":   {fresh, fresh - 1, true},
		"margin just left":     {edge + 1, 0, true},
		"margin used up":       {edge, 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			dst := filepath.Join(root, "b", "ob", "local_one.json")
			write(t, dst, fmt.Sprintf(`{"cliSessionId":"c1","lastActivityAt":%d}`, c.activity))
			mark := fmt.Sprintf(`{"cliSessionId":"c1","interruptedByQuitAt":%d,"interruptedAwaitingPerson":false}`, c.at)
			write(t, filepath.Join(root, "a", "oa", "local_one.json"), mark)
			if cut := takeCutChats(root, "b", "ob", laterQuit, map[string]bool{"c1": true}); len(cut) != 1 {
				t.Fatalf("cut = %+v, want the chat", cut)
			}
			got := readJSON(t, dst)
			want := map[string]any{"cliSessionId": "c1", "lastActivityAt": float64(c.activity), "interruptedByQuitAt": float64(c.at), "interruptedAwaitingPerson": false}
			if !c.moves {
				want["interruptedByQuitAt"], want["interruptedAwaitingPerson"] = float64(laterQuit.UnixMilli()), true
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("target = %v, want %v", got, want)
			}
		})
	}
}

// When Claude marked the chat at this quit, a copy that still holds an
// earlier mark loses it too, so that only the target holds one.
func TestTakeCutChatsClearsEveryOtherMark(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_one.json"), `{"cliSessionId":"c1","interruptedByQuitAt":1500,"interruptedAwaitingPerson":false}`)
	other := filepath.Join(root, "c", "oc", "local_one.json")
	write(t, other, `{"cliSessionId":"c1","interruptedByQuitAt":900,"interruptedAwaitingPerson":true,"turnOpenAt":800}`)
	dst := filepath.Join(root, "b", "ob", "local_one.json")
	write(t, dst, `{"cliSessionId":"c1"}`)
	if cut := takeCutChats(root, "b", "ob", time.UnixMilli(1000), nil); len(cut) != 1 {
		t.Fatalf("cut = %+v, want the chat", cut)
	}
	if got := readJSON(t, dst); got["interruptedByQuitAt"] != float64(1500) {
		t.Errorf("target = %v, want the mark of this quit", got)
	}
	if got := entryKeys(t, other); !reflect.DeepEqual(got, []string{"cliSessionId"}) {
		t.Errorf("third copy kept %v", got)
	}
}

// The copy the mark moves from is cleared last: when another copy cannot
// be cleared and the target is put back, the newest mark is still there.
func TestTakeCutChatsClearsMovedCopyLast(t *testing.T) {
	root := t.TempDir()
	const newest = `{"cliSessionId":"c1","interruptedByQuitAt":1600,"interruptedAwaitingPerson":false}`
	src := filepath.Join(root, "a", "oa", "local_one.json")
	write(t, src, newest)
	other := filepath.Join(root, "c", "oc", "local_one.json")
	write(t, other, `{"cliSessionId":"c1","interruptedByQuitAt":1500,"interruptedAwaitingPerson":false}`)
	if err := os.MkdirAll(other+".switcher-tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(root, "b", "ob", "local_one.json")
	const own = `{"cliSessionId":"c1"}`
	write(t, dst, own)
	if cut := takeCutChats(root, "b", "ob", time.UnixMilli(1000), nil); len(cut) != 0 {
		t.Fatalf("cut = %+v, want none", cut)
	}
	if got := read(t, dst); got != own {
		t.Errorf("target = %s, want it as it was", got)
	}
	if got := read(t, src); got != newest {
		t.Errorf("source = %s, want the newest mark kept", got)
	}
}

// When the target holds the newest mark itself, a copy that cannot be
// cleared does not stop the others from being cleared: there is nothing to
// put back, and any mark left could continue the chat again.
func TestTakeCutChatsClearsWhatItCan(t *testing.T) {
	root := t.TempDir()
	dst := filepath.Join(root, "b", "ob", "local_one.json")
	const own = `{"cliSessionId":"c1","interruptedByQuitAt":1500,"interruptedAwaitingPerson":false}`
	write(t, dst, own)
	stuck := filepath.Join(root, "a", "oa", "local_one.json")
	const older = `{"cliSessionId":"c1","interruptedByQuitAt":900,"interruptedAwaitingPerson":true}`
	write(t, stuck, older)
	if err := os.MkdirAll(stuck+".switcher-tmp", 0o700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "c", "oc", "local_one.json")
	write(t, other, `{"cliSessionId":"c1","interruptedByQuitAt":800,"interruptedAwaitingPerson":true}`)
	if cut := takeCutChats(root, "b", "ob", time.UnixMilli(1000), nil); len(cut) != 1 {
		t.Fatalf("cut = %+v, want the chat", cut)
	}
	if got := read(t, dst); got != own {
		t.Errorf("target = %s, want its own mark", got)
	}
	if got := read(t, stuck); got != older {
		t.Errorf("copy that cannot be written = %s, want it as it was", got)
	}
	if got := entryKeys(t, other); !reflect.DeepEqual(got, []string{"cliSessionId"}) {
		t.Errorf("writable copy kept %v", got)
	}
}

// Of two marks from this quit, the newer moves, whichever folder comes
// first.
func TestTakeCutChatsTakesNewestMark(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_one.json"), `{"cliSessionId":"c1","interruptedByQuitAt":1500,"interruptedAwaitingPerson":true}`)
	write(t, filepath.Join(root, "c", "oc", "local_one.json"), `{"cliSessionId":"c1","interruptedByQuitAt":1600,"interruptedAwaitingPerson":false}`)
	dst := filepath.Join(root, "b", "ob", "local_one.json")
	write(t, dst, `{"cliSessionId":"c1"}`)
	if cut := takeCutChats(root, "b", "ob", time.UnixMilli(1000), nil); len(cut) != 1 {
		t.Fatalf("cut = %+v, want the chat", cut)
	}
	want := "{\n\t\"cliSessionId\": \"c1\",\n\t\"interruptedByQuitAt\": 1600,\n\t\"interruptedAwaitingPerson\": false\n}"
	if got := read(t, dst); got != want {
		t.Errorf("marked entry = %s, want %s", got, want)
	}
}

// When a copy cannot be cleared, the target gets no mark: two copies with
// one would continue the chat twice. The target is put back as it was and
// the chat is not offered. That holds for a moved mark, and for a running
// chat whose other copy keeps an open turn or older mark.
func TestTakeCutChatsKeepsMarkThatCannotLeave(t *testing.T) {
	for name, c := range map[string]struct {
		src     string
		running map[string]bool
	}{
		"moved":   {`{"cliSessionId":"c1","interruptedByQuitAt":1500,"interruptedAwaitingPerson":false}`, nil},
		"running": {`{"cliSessionId":"c1","turnOpenAt":1200,"turnOpenFor":""}`, map[string]bool{"c1": true}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			src := filepath.Join(root, "a", "oa", "local_one.json")
			write(t, src, c.src)
			// The temporary file the entry would be rewritten through cannot
			// be made.
			if err := os.MkdirAll(src+".switcher-tmp", 0o700); err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(root, "b", "ob", "local_one.json")
			const own = `{"cliSessionId":"c1","title":"One"}`
			write(t, dst, own)
			if cut := takeCutChats(root, "b", "ob", time.UnixMilli(1000), c.running); len(cut) != 0 {
				t.Fatalf("cut = %+v, want none", cut)
			}
			if got := read(t, dst); got != own {
				t.Errorf("target = %s, want it as it was", got)
			}
			if got := read(t, src); got != c.src {
				t.Errorf("source = %s, want it as it was", got)
			}
		})
	}
}

// clearCutMark, for a copy the mark moved away from, removes every key of it.
func TestClearCutMarkRemovesEveryKey(t *testing.T) {
	p := filepath.Join(t.TempDir(), "local_one.json")
	write(t, p, `{"cliSessionId":"c1",`+wholeCutMark+`}`)
	if err := clearCutMark(p); err != nil {
		t.Fatal(err)
	}
	if got := entryKeys(t, p); !reflect.DeepEqual(got, []string{"cliSessionId"}) {
		t.Fatalf("left %v", got)
	}
}

// Ordinary imports never bring a quit mark: a new copy starts without one.
// A copy brought up to date keeps its own while it is newer than the chat's
// last activity in the other copy, and loses it when the chat went on
// after it: opening the chat would then continue it from a turn long gone.
func TestSyncSessionsLeavesQuitMarksOut(t *testing.T) {
	root := t.TempDir()
	write(t, filepath.Join(root, "a", "oa", "local_one.json"), `{"cliSessionId":"c1","lastActivityAt":300,`+wholeCutMark+`}`)
	write(t, filepath.Join(root, "a", "oa", "local_two.json"), `{"cliSessionId":"c2","lastActivityAt":300,`+wholeCutMark+`}`)
	write(t, filepath.Join(root, "a", "oa", "local_three.json"), `{"cliSessionId":"c3","lastActivityAt":300,`+wholeCutMark+`}`)
	write(t, filepath.Join(root, "a", "oa", "local_four.json"), `{"cliSessionId":"c4","lastActivityAt":300,`+wholeCutMark+`}`)
	// b's older copy of c2 was marked after a's last activity, its copy of
	// c3 before it.
	two := filepath.Join(root, "b", "ob", "local_two.json")
	write(t, two, `{"cliSessionId":"c2","lastActivityAt":100,"interruptedByQuitAt":900,"interruptedAwaitingPerson":false}`)
	three := filepath.Join(root, "b", "ob", "local_three.json")
	write(t, three, `{"cliSessionId":"c3","lastActivityAt":100,"interruptedByQuitAt":200,"interruptedAwaitingPerson":true,"stoppedTasks":["b0"]}`)
	// b's copy of c4 was marked at the very moment of a's last activity.
	four := filepath.Join(root, "b", "ob", "local_four.json")
	write(t, four, `{"cliSessionId":"c4","lastActivityAt":100,"interruptedByQuitAt":300,"interruptedAwaitingPerson":true}`)
	if n, err := syncSessions(root, "b", "ob", root+".removed"); err != nil || n != 4 {
		t.Fatalf("sync = %d, %v; want every chat", n, err)
	}
	if got := entryKeys(t, filepath.Join(root, "b", "ob", "local_one.json")); !reflect.DeepEqual(got, []string{"cliSessionId", "lastActivityAt"}) {
		t.Errorf("new copy has %v, want no mark", got)
	}
	want := "{\n\t\"cliSessionId\": \"c2\",\n\t\"lastActivityAt\": 300,\n\t\"interruptedByQuitAt\": 900,\n\t\"interruptedAwaitingPerson\": false\n}"
	if got := read(t, two); got != want {
		t.Errorf("copy marked after the activity = %s, want the newer chat with its own mark", got)
	}
	for name, p := range map[string]string{"before": three, "at": four} {
		if got := entryKeys(t, p); !reflect.DeepEqual(got, []string{"cliSessionId", "lastActivityAt"}) {
			t.Errorf("copy marked %s the activity has %v, want no mark", name, got)
		}
	}
}

// A copy brought up to date from one that goes on in another conversation,
// as after a /clear, loses its mark whatever its time: the mark is about
// the conversation the chat left.
func TestImportEntryDropsMarkOfConversationLeft(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.json")
	write(t, src, `{"cliSessionId":"c2","lastActivityAt":300}`)
	dst := filepath.Join(dir, "dst.json")
	write(t, dst, `{"cliSessionId":"c1","lastActivityAt":100,"interruptedByQuitAt":900,"interruptedAwaitingPerson":true}`)
	if err := importEntry(src, dst, true); err != nil {
		t.Fatal(err)
	}
	if got := entryKeys(t, dst); !reflect.DeepEqual(got, []string{"cliSessionId", "lastActivityAt"}) {
		t.Errorf("copy has %v, want no mark", got)
	}
}

// A mark a copy keeps comes exactly as it is. Claude takes one without
// interruptedAwaitingPerson for a mark that waits for the person, and the
// null of the newer copy must not turn it into one that goes on by itself.
func TestSyncSessionsKeepsOwnMarkExactly(t *testing.T) {
	root := t.TempDir()
	const newer = `{"cliSessionId":"c1","lastActivityAt":300,"interruptedAwaitingPerson":null}`
	write(t, filepath.Join(root, "a", "oa", "local_one.json"), newer)
	write(t, filepath.Join(root, "a", "oa", "local_two.json"), strings.Replace(newer, "c1", "c2", 1))
	waits := filepath.Join(root, "b", "ob", "local_one.json")
	write(t, waits, `{"cliSessionId":"c1","lastActivityAt":100,"interruptedByQuitAt":900}`)
	goesOn := filepath.Join(root, "b", "ob", "local_two.json")
	write(t, goesOn, `{"cliSessionId":"c2","lastActivityAt":100,"interruptedByQuitAt":900,"interruptedAwaitingPerson":null}`)
	if n, err := syncSessions(root, "b", "ob", root+".removed"); err != nil || n != 2 {
		t.Fatalf("sync = %d, %v; want both chats", n, err)
	}
	if got := entryKeys(t, waits); !reflect.DeepEqual(got, []string{"cliSessionId", "lastActivityAt", "interruptedByQuitAt"}) {
		t.Errorf("kept mark without interruptedAwaitingPerson came out with keys %v", got)
	}
	if got := readJSON(t, goesOn); len(got) != 4 || got["interruptedByQuitAt"] != float64(900) || got["interruptedAwaitingPerson"] != nil {
		t.Errorf("kept mark with a null = %v, want it as it was", got)
	}
}

// Claude saves interruptedAwaitingPerson as null in every entry. That is no
// mark, so an entry with nothing else to keep out is copied byte for byte,
// and a refresh leaves the null as it is.
func TestSyncSessionsLeavesNullMarkAlone(t *testing.T) {
	root := t.TempDir()
	const entry = `{"cliSessionId":"c1","lastActivityAt":300,"title":"One","interruptedAwaitingPerson":null}`
	write(t, filepath.Join(root, "a", "oa", "local_one.json"), entry)
	write(t, filepath.Join(root, "a", "oa", "local_two.json"), strings.Replace(entry, "c1", "c2", 1))
	two := filepath.Join(root, "b", "ob", "local_two.json")
	write(t, two, `{"cliSessionId":"c2","lastActivityAt":100,"interruptedAwaitingPerson":null}`)
	if n, err := syncSessions(root, "b", "ob", root+".removed"); err != nil || n != 2 {
		t.Fatalf("sync = %d, %v; want both chats", n, err)
	}
	if got := read(t, filepath.Join(root, "b", "ob", "local_one.json")); got != entry {
		t.Errorf("new copy = %s, want %s as it was", got, entry)
	}
	if got := read(t, two); got != strings.Replace(entry, "c1", "c2", 1) {
		t.Errorf("updated copy = %s, want the newer entry as it was", got)
	}
}
