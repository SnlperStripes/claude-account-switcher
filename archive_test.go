package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func archivedIDs(t *testing.T, path string) []string {
	t.Helper()
	var idx struct {
		V        int      `json:"v"`
		Archived []string `json:"archived"`
	}
	if err := json.Unmarshal([]byte(read(t, path)), &idx); err != nil || idx.V != 1 {
		t.Fatalf("index %s: %v, v=%d", path, err, idx.V)
	}
	return idx.Archived
}

func isArchived(t *testing.T, path string) bool {
	t.Helper()
	var e struct {
		IsArchived bool `json:"isArchived"`
	}
	if err := json.Unmarshal([]byte(read(t, path)), &e); err != nil {
		t.Fatal(err)
	}
	return e.IsArchived
}

func touchAt(t *testing.T, path string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// archiveFixture is a chat in accounts a and b, a's copy written later.
func archiveFixture(t *testing.T, aArchived, bArchived bool) (root, a, b string) {
	t.Helper()
	root = t.TempDir()
	a = filepath.Join(root, "a", "oa", "local_chat.json")
	b = filepath.Join(root, "b", "ob", "local_chat.json")
	flag := map[bool]string{true: "true", false: "false"}
	write(t, a, `{"cliSessionId":"cli","isArchived":`+flag[aArchived]+`,"title":"A"}`)
	write(t, b, `{"cliSessionId":"cli","isArchived":`+flag[bArchived]+`,"title":"B","spaceId":"own"}`)
	now := time.Now()
	touchAt(t, b, now.Add(-2*time.Hour))
	touchAt(t, a, now.Add(-time.Hour))
	return root, a, b
}

func TestSyncArchiveTakesArchiveFromNewerCopy(t *testing.T) {
	root, _, b := archiveFixture(t, true, false)
	if n, err := syncArchive(root, "b", "ob"); err != nil || n != 1 {
		t.Fatalf("syncArchive = %d, %v", n, err)
	}
	if !isArchived(t, b) {
		t.Fatal("the chat archived in another account is not archived here")
	}
	var got bytes.Buffer
	if err := json.Compact(&got, []byte(read(t, b))); err != nil {
		t.Fatal(err)
	}
	if got.String() != `{"cliSessionId":"cli","isArchived":true,"title":"B","spaceId":"own"}` {
		t.Fatalf("archiving changed more than isArchived: %s", got.String())
	}
	if ids := archivedIDs(t, filepath.Join(root, "b", "ob", archivedIndex)); !slices.Equal(ids, []string{"local_chat"}) {
		t.Fatalf("archived index = %v", ids)
	}
	if n, err := syncArchive(root, "b", "ob"); err != nil || n != 0 {
		t.Fatalf("second run changed %d entries, %v", n, err)
	}
}

func TestSyncArchiveTakesUnarchiveFromNewerCopy(t *testing.T) {
	root, _, b := archiveFixture(t, false, true)
	idx := filepath.Join(root, "b", "ob", archivedIndex)
	write(t, idx, `{"v":1,"archived":["local_other","local_chat"]}`)
	if n, err := syncArchive(root, "b", "ob"); err != nil || n != 1 || isArchived(t, b) {
		t.Fatalf("syncArchive = %d, %v; chat still archived", n, err)
	}
	if ids := archivedIDs(t, idx); !slices.Equal(ids, []string{"local_other"}) {
		t.Fatalf("archived index = %v, want the unknown ID kept and the chat taken out", ids)
	}
}

func TestSyncArchiveKeepsNewerTargetState(t *testing.T) {
	root, a, b := archiveFixture(t, true, false)
	touchAt(t, b, time.Now())
	if n, err := syncArchive(root, "b", "ob"); err != nil || n != 0 || isArchived(t, b) {
		t.Fatalf("an older copy overrode the target: %d, %v", n, err)
	}
	if n, err := syncArchive(root, "a", "oa"); err != nil || n != 1 || isArchived(t, a) {
		t.Fatalf("the other account did not take the newer unarchive: %d, %v", n, err)
	}
}

func TestSyncArchiveFollowsAliasByCLISession(t *testing.T) {
	root, _, b := archiveFixture(t, true, false)
	alias := filepath.Join(root, "b", "ob", "local_alias.json")
	write(t, alias, read(t, b))
	touchAt(t, alias, time.Now().Add(-2*time.Hour))
	if n, err := syncArchive(root, "b", "ob"); err != nil || n != 2 || !isArchived(t, alias) {
		t.Fatalf("alias not archived: %d, %v", n, err)
	}
	if ids := archivedIDs(t, filepath.Join(root, "b", "ob", archivedIndex)); !slices.Equal(ids, []string{"local_alias", "local_chat"}) {
		t.Fatalf("archived index = %v", ids)
	}
}

func TestSyncArchiveIndexesImportedArchivedChat(t *testing.T) {
	root := t.TempDir()
	b := filepath.Join(root, "b", "ob", "local_chat.json")
	write(t, b, `{"cliSessionId":"cli","isArchived":true}`)
	if n, err := syncArchive(root, "b", "ob"); err != nil || n != 0 {
		t.Fatalf("syncArchive = %d, %v", n, err)
	}
	if ids := archivedIDs(t, filepath.Join(root, "b", "ob", archivedIndex)); !slices.Equal(ids, []string{"local_chat"}) {
		t.Fatalf("an archived chat is missing from the index: %v", ids)
	}
}

func TestSyncArchiveAcrossThreeAccounts(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	paths := map[string]string{}
	for i, acct := range []string{"a", "b", "c"} {
		p := filepath.Join(root, acct, "o"+acct, "local_chat.json")
		write(t, p, `{"cliSessionId":"cli","isArchived":false}`)
		touchAt(t, p, now.Add(time.Duration(i-5)*time.Hour))
		paths[acct] = p
	}
	// Archived last in c, the newest copy.
	write(t, paths["c"], `{"cliSessionId":"cli","isArchived":true}`)
	touchAt(t, paths["c"], now.Add(-time.Hour))
	for _, acct := range []string{"a", "b"} {
		if n, err := syncArchive(root, acct, "o"+acct); err != nil || n != 1 || !isArchived(t, paths[acct]) {
			t.Fatalf("account %s did not take the archive made in c: %d, %v", acct, n, err)
		}
	}
	// Then unarchived in a: b and c follow it.
	write(t, paths["a"], `{"cliSessionId":"cli","isArchived":false}`)
	// Later than anything written so far: file times can be coarse.
	touchAt(t, paths["a"], now.Add(time.Hour))
	for _, acct := range []string{"b", "c"} {
		if n, err := syncArchive(root, acct, "o"+acct); err != nil || n != 1 || isArchived(t, paths[acct]) {
			t.Fatalf("account %s did not take the unarchive made in a: %d, %v", acct, n, err)
		}
	}
}
