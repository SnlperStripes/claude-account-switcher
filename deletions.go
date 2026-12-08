package main

import (
	"os"
	"path/filepath"
	"strings"
	"time"
)

// syncDeletions removes from the target account the chats deleted in another
// account at or after since, then the transcripts of those chats once no
// account lists them any more. The app marks a deleted chat with an empty
// deleted_<id> file in that account's folder, one for its local ID and one
// for its CLI session. A marker only counts while its own folder no longer
// lists the chat, and a chat used after the deletion, in any account, is
// kept, and so is the transcript of a chat still at work. Each removed entry is
// copied to backupDir first, and the target gets the same markers the app
// writes, so syncSessions does not bring it back. Returns how many entries
// and transcripts it removed.
func syncDeletions(root, account, org, projectsDir, backupDir string, since time.Time, running map[string]bool) (entries, transcripts int, err error) {
	target := filepath.Join(root, account, org)
	dirs, err := filepath.Glob(filepath.Join(root, "*", "*"))
	if err != nil {
		return 0, 0, err
	}

	type folder struct {
		markers map[string]time.Time
		entries []sessionIndex
	}
	var others []folder
	var own, live []sessionIndex
	for _, dir := range dirs {
		items, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		inTarget := samePath(dir, target)
		f := folder{markers: map[string]time.Time{}}
		for _, e := range items {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			switch {
			case strings.HasPrefix(name, "deleted_"):
				if info, err := e.Info(); err == nil && !info.ModTime().Before(since) {
					f.markers[strings.TrimPrefix(name, "deleted_")] = info.ModTime()
				}
			case strings.HasPrefix(name, "local_") && strings.HasSuffix(name, ".json"):
				entry, err := readSessionIndex(filepath.Join(dir, name))
				if err != nil {
					continue
				}
				live = append(live, entry)
				f.entries = append(f.entries, entry)
				if inTarget {
					own = append(own, entry)
				}
			}
		}
		if !inTarget {
			others = append(others, f)
		}
	}

	// deleted holds when each chat was deleted in another account.
	deleted := map[string]time.Time{}
	for _, f := range others {
		for id, at := range f.markers {
			if listsChat(f.entries, id) {
				continue
			}
			if at.After(deleted[id]) {
				deleted[id] = at
			}
		}
	}
	if len(deleted) == 0 {
		return 0, 0, nil
	}

	// gone holds the CLI sessions of the removed entries, with their deletion time.
	gone := map[string]time.Time{}
	removed := map[string]bool{}
	for _, s := range own {
		at, ok := deletedAt(deleted, s)
		if !ok || usedSince(live, s, at) {
			continue
		}
		if err := copyFile(s.path, filepath.Join(backupDir, s.name)); err != nil {
			return entries, transcripts, err
		}
		for _, id := range []string{s.localID(), s.cli} {
			if id == "" {
				continue
			}
			if err := os.WriteFile(filepath.Join(target, "deleted_"+id), nil, 0o600); err != nil {
				return entries, transcripts, err
			}
		}
		if err := os.Remove(s.path); err != nil {
			return entries, transcripts, err
		}
		removed[s.path] = true
		entries++
		if s.cli != "" {
			gone[s.cli] = at
		}
	}

	for id, at := range deleted {
		if at.After(gone[id]) {
			gone[id] = at
		}
	}
	listed := map[string]bool{}
	for _, s := range live {
		if !removed[s.path] && s.cli != "" {
			listed[s.cli] = true
		}
	}
	for cli := range gone {
		// A transcript still at work, for example resumed in a terminal, stays.
		// A write after the deletion alone does not count: the chat's CLI
		// writes its last lines as it is stopped, after the app marked it.
		if listed[cli] || running[cli] {
			continue
		}
		matches, _ := filepath.Glob(filepath.Join(projectsDir, "*", cli+".jsonl"))
		for _, path := range matches {
			if err := os.Remove(path); err != nil {
				return entries, transcripts, err
			}
			if err := os.RemoveAll(strings.TrimSuffix(path, ".jsonl")); err != nil {
				return entries, transcripts, err
			}
			transcripts++
		}
	}
	return entries, transcripts, nil
}

// listsChat reports whether one of entries is the chat a marker names, by
// local ID or CLI session.
func listsChat(entries []sessionIndex, id string) bool {
	for _, s := range entries {
		if s.localID() == id || (s.cli != "" && s.cli == id) {
			return true
		}
	}
	return false
}

// deletedAt returns when s was deleted in another account, if it was.
func deletedAt(deleted map[string]time.Time, s sessionIndex) (time.Time, bool) {
	at, ok := deleted[s.localID()]
	if s.cli != "" {
		if cliAt, cliOK := deleted[s.cli]; cliOK && (!ok || cliAt.After(at)) {
			at, ok = cliAt, true
		}
	}
	return at, ok
}

// usedSince reports whether any account's copy of s had activity after at.
func usedSince(live []sessionIndex, s sessionIndex, at time.Time) bool {
	for _, o := range live {
		same := o.localID() == s.localID() || (s.cli != "" && o.cli == s.cli)
		if same && o.activity > at.UnixMilli() {
			return true
		}
	}
	return false
}
