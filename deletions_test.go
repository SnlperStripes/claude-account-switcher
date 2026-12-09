package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// deletionFixture is two accounts, a and b, and a transcript folder. The
// chat "chat" with CLI session "cli" was copied from a to b and then deleted
// in a at deletedAt, an hour after since.
type deletionFixture struct {
	root, projects, backups string
	since, deletedAt        time.Time
	entry, transcript       string
	running                 map[string]bool
}

func newDeletionFixture(t *testing.T) deletionFixture {
	t.Helper()
	base := t.TempDir()
	f := deletionFixture{
		root:      filepath.Join(base, "sessions"),
		projects:  filepath.Join(base, "projects"),
		backups:   filepath.Join(base, "backups"),
		since:     time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC),
		deletedAt: time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC),
	}
	f.entry = filepath.Join(f.root, "b", "ob", "local_chat.json")
	write(t, f.entry, fmt.Sprintf(`{"cliSessionId":"cli","lastActivityAt":%d}`, f.since.Add(-time.Hour).UnixMilli()))
	f.mark(t, "a", "oa", "chat", f.deletedAt)
	f.mark(t, "a", "oa", "cli", f.deletedAt)
	f.transcript = filepath.Join(f.projects, "E--work", "cli.jsonl")
	write(t, f.transcript, "{}\n")
	write(t, filepath.Join(f.projects, "E--work", "cli", "subagents", "agent.jsonl"), "{}\n")
	setTime(t, f.transcript, f.deletedAt.Add(-time.Minute))
	return f
}

func (f deletionFixture) mark(t *testing.T, account, org, id string, at time.Time) {
	t.Helper()
	path := filepath.Join(f.root, account, org, "deleted_"+id)
	write(t, path, "")
	setTime(t, path, at)
}

func (f deletionFixture) sync(t *testing.T) (int, int) {
	t.Helper()
	n, m, err := syncDeletions(f.root, "b", "ob", f.projects, f.backups, f.since, f.running)
	if err != nil {
		t.Fatal(err)
	}
	return n, m
}

func setTime(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestSyncDeletionsRemovesChatDeletedElsewhere(t *testing.T) {
	f := newDeletionFixture(t)
	original := read(t, f.entry)
	if n, m := f.sync(t); n != 1 || m != 1 {
		t.Fatalf("removed %d entries and %d transcripts, want 1 and 1", n, m)
	}
	if exists(f.entry) {
		t.Fatal("the chat deleted in another account is still listed")
	}
	if read(t, filepath.Join(f.backups, "local_chat.json")) != original {
		t.Fatal("the removed entry was not backed up")
	}
	for _, id := range []string{"chat", "cli"} {
		if !exists(filepath.Join(f.root, "b", "ob", "deleted_"+id)) {
			t.Fatalf("target has no deleted_%s marker", id)
		}
	}
	if exists(f.transcript) || exists(filepath.Join(f.projects, "E--work", "cli")) {
		t.Fatal("the transcript of a chat no account lists was kept")
	}
	if n, err := syncSessions(f.root, "b", "ob"); err != nil || n != 0 {
		t.Fatalf("sync after the deletion imported %d chats, %v", n, err)
	}
	if n, m := f.sync(t); n != 0 || m != 0 {
		t.Fatalf("second run removed %d entries and %d transcripts", n, m)
	}
}

func TestSyncDeletionsIgnoresDeletionsBeforeTurnedOn(t *testing.T) {
	f := newDeletionFixture(t)
	f.since = f.deletedAt.Add(time.Minute)
	if n, m := f.sync(t); n != 0 || m != 0 || !exists(f.entry) || !exists(f.transcript) {
		t.Fatalf("an old deletion removed %d entries and %d transcripts", n, m)
	}
}

func TestSyncDeletionsKeepsChatUsedAfterDeletion(t *testing.T) {
	f := newDeletionFixture(t)
	write(t, f.entry, fmt.Sprintf(`{"cliSessionId":"cli","lastActivityAt":%d}`, f.deletedAt.Add(time.Minute).UnixMilli()))
	if n, m := f.sync(t); n != 0 || m != 0 || !exists(f.entry) {
		t.Fatalf("a chat used after the deletion lost %d entries and %d transcripts", n, m)
	}
}

func TestSyncDeletionsIgnoresMarkerOfChatStillListed(t *testing.T) {
	f := newDeletionFixture(t)
	// The account with the markers still lists the chat, under a new CLI session.
	write(t, filepath.Join(f.root, "a", "oa", "local_chat.json"), `{"cliSessionId":"newer","lastActivityAt":1}`)
	if err := os.Remove(filepath.Join(f.root, "a", "oa", "deleted_cli")); err != nil {
		t.Fatal(err)
	}
	if n, m := f.sync(t); n != 0 || m != 0 || !exists(f.entry) {
		t.Fatalf("a marker for a listed chat removed %d entries and %d transcripts", n, m)
	}
}

func TestSyncDeletionsFollowsAliasByCLISession(t *testing.T) {
	f := newDeletionFixture(t)
	alias := filepath.Join(f.root, "b", "ob", "local_alias.json")
	if err := os.Rename(f.entry, alias); err != nil {
		t.Fatal(err)
	}
	if n, _ := f.sync(t); n != 1 || exists(alias) {
		t.Fatalf("an alias of the deleted chat was kept, %d removed", n)
	}
}

func TestSyncDeletionsKeepsTranscriptAnotherAccountLists(t *testing.T) {
	f := newDeletionFixture(t)
	third := filepath.Join(f.root, "c", "oc", "local_chat.json")
	write(t, third, read(t, f.entry))
	if n, m := f.sync(t); n != 1 || m != 0 || !exists(f.transcript) {
		t.Fatalf("removed %d entries and %d transcripts while a third account lists the chat", n, m)
	}
	// Switching to the third account removes its copy and then the transcript.
	n, m, err := syncDeletions(f.root, "c", "oc", f.projects, f.backups, f.since, nil)
	if err != nil || n != 1 || m != 1 || exists(third) || exists(f.transcript) {
		t.Fatalf("third account: removed %d entries and %d transcripts, %v", n, m, err)
	}
}

func TestSyncDeletionsKeepsTranscriptOfRunningChat(t *testing.T) {
	f := newDeletionFixture(t)
	f.running = map[string]bool{"cli": true}
	if n, m := f.sync(t); n != 1 || m != 0 || !exists(f.transcript) {
		t.Fatalf("the transcript of a running chat was removed: %d entries, %d transcripts", n, m)
	}
}

func TestSyncDeletionsRemovesTranscriptWrittenAsTheChatStopped(t *testing.T) {
	f := newDeletionFixture(t)
	// The chat's CLI wrote its last lines after the app marked the chat deleted.
	setTime(t, f.transcript, f.deletedAt.Add(time.Minute))
	if n, m := f.sync(t); n != 1 || m != 1 || exists(f.transcript) {
		t.Fatalf("a stopped chat's transcript was kept: %d entries, %d transcripts", n, m)
	}
}
