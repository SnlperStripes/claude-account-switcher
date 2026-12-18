package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The app lists Claude Code chats from claude-code-sessions/<account>/<org>/,
// one local_<id>.json per chat. The conversations themselves live in
// ~/.claude/projects and are shared, so making a chat visible in another
// account only needs its entry file. A deleted_<id> file, holding the time
// of the deletion in milliseconds, marks a chat the user deleted; such chats
// are never copied back.

// syncSessions copies chat entries from every other account folder into the
// target account's folder. It adds missing chats and refreshes older copies.
// Local IDs differ between accounts; cliSessionId identifies the actual
// conversation. An existing target entry keeps its own local ID and
// account-specific settings. Archiving and deleting a chat follow it into
// the target too, see followArchive and followDeletions; an entry removed
// for a deletion is kept in removed/<account>/<org>. Returns how many
// entries it wrote.
func syncSessions(root, account, org, removed string) (int, error) {
	target := filepath.Join(root, account, org)
	dirs, err := filepath.Glob(filepath.Join(root, "*", "*"))
	if err != nil {
		return 0, err
	}

	deleted := map[string]bool{}
	// Deletions made in other folders, by local ID, with their time.
	deletedAt := map[string]int64{}
	var all, sources []sessionIndex
	targets := map[string]sessionIndex{}
	protectedTargets := map[string]bool{}
	byIdentity := map[string]string{}
	for _, dir := range dirs {
		entries, err := os.ReadDir(dir)
		if err != nil {
			log.Printf("Skip session index folder %s: %v", dir, err)
			if samePath(dir, target) {
				// Without the target's indexes, importing could overwrite its entries.
				return 0, nil
			}
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			switch {
			case strings.HasPrefix(name, "deleted_"):
				id := strings.TrimPrefix(name, "deleted_")
				deleted[id] = true
				if !samePath(dir, target) {
					deletedAt[id] = max(deletedAt[id], deletionTime(filepath.Join(dir, name)))
				}
			case strings.HasPrefix(name, "local_") && strings.HasSuffix(name, ".json"):
				entry, err := readSessionIndex(filepath.Join(dir, name))
				if err != nil {
					log.Printf("Skip session index %s: %v", filepath.Join(dir, name), err)
					if samePath(dir, target) {
						protectedTargets[name] = true
					}
					continue
				}
				all = append(all, entry)
				if samePath(dir, target) {
					targets[name] = entry
					byIdentity[entry.identity()] = name
				} else {
					sources = append(sources, entry)
				}
			}
		}
	}
	// A deletion marker may name another local alias of the same conversation.
	deletedCLI := map[string]bool{}
	deletedCLIAt := map[string]int64{}
	for _, entry := range all {
		if deleted[entry.localID()] && entry.cli != "" {
			deletedCLI[entry.cli] = true
			deletedCLIAt[entry.cli] = max(deletedCLIAt[entry.cli], deletedAt[entry.localID()])
		}
	}
	// A new account imports the freshest copy once, even with many source aliases.
	sort.SliceStable(sources, func(i, j int) bool { return sources[i].activity > sources[j].activity })

	if err := os.MkdirAll(target, 0o700); err != nil {
		return 0, err
	}
	// What the sync leaves in each entry it writes or removes, for
	// archived-sessions.idx: whether the chat is archived.
	archived := map[string]bool{}
	// Read before the copies below overwrite any of them.
	last := latestArchives(all)
	followDeletions(target, filepath.Join(removed, account, org), targets, func(s sessionIndex) int64 {
		at := deletedAt[s.localID()]
		if s.cli != "" {
			at = max(at, deletedCLIAt[s.cli])
		}
		return at
	}, archived)
	written := map[string]bool{}
	for _, s := range sources {
		if deleted[s.localID()] || deletedCLI[s.cli] {
			continue
		}
		if protectedTargets[s.name] {
			log.Printf("Skip session index %s: target index could not be read", s.path)
			continue
		}
		if name, exists := byIdentity[s.identity()]; exists && name != s.name {
			// Do not replace account-local settings with another account's alias.
			continue
		}
		// The app makes up a local ID once per chat, so the same file name in
		// two accounts is the same chat, copied here earlier. Its CLI session
		// can still differ: /clear moves a chat to a new one. The newer copy
		// wins either way, or the chat would stay apart in the accounts forever.
		old, exists := targets[s.name]
		if exists && s.activity <= old.activity {
			continue
		}
		if err := importEntry(s.path, filepath.Join(target, s.name), exists); err != nil {
			return len(written), err
		}
		written[s.name] = true
		if exists && old.cli != s.cli {
			log.Printf("%s moved to another Claude Code session, the newer one is kept", s.name)
			if byIdentity[old.identity()] == s.name {
				delete(byIdentity, old.identity())
			}
		}
		archived[s.name] = s.archived
		targets[s.name] = s
		byIdentity[s.identity()] = s.name
	}
	err = followArchive(target, targets, last, archived, written)
	updateArchivedIndex(target, archived)
	return len(written), err
}

// The keys that hold whether a chat is archived. Claude sets
// archiveSetAtMs to the time of every archive and unarchive, also an
// automatic one, and archivedInTerminalAtMs when a chat was archived in the
// terminal, which the app may show as archived.
var archiveKeys = []string{"isArchived", "archiveSetAtMs", "archivedInTerminalAtMs"}

// followArchive gives each target entry the archive state of the copy of
// the chat that knew it last, in any account (issue #108), from last, see
// latestArchives. Only the archive keys change, and the entry keeps the
// later of its own file time and that of the copy it took them from, so the
// change does not look like work in Claude. It adds the entries it writes
// to written.
func followArchive(target string, targets, last map[string]sessionIndex, archived, written map[string]bool) error {
	names := make([]string, 0, len(targets))
	for name := range targets {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		own, from := targets[name], last[name]
		if from.path == "" || own.archived == from.archived && own.inTerminal == from.inTerminal {
			continue
		}
		if err := copyArchiveKeys(from, filepath.Join(target, name)); err != nil {
			return err
		}
		written[name] = true
		archived[name] = from.archived
	}
	return nil
}

// latestArchives picks for each chat, by file name, the copy that knew last
// whether it is archived. Archiving does not change a chat's last activity,
// so the newest copy, which the rest of the entry comes from, says nothing
// about it. A copy knew its state at its latest archive stamp, or when the
// chat was last worked on in it: a chat worked on in one account after it
// was archived in another stays open. At the same time an archived copy
// wins, so an archive Claude did not stamp still reaches a copy that was
// not worked on since. On a full tie the first copy in all wins.
func latestArchives(all []sessionIndex) map[string]sessionIndex {
	last := map[string]sessionIndex{}
	for _, s := range all {
		b, ok := last[s.name]
		if !ok || s.knownAt() > b.knownAt() || s.knownAt() == b.knownAt() && s.shelved() && !b.shelved() {
			last[s.name] = s
		}
	}
	return last
}

// copyArchiveKeys sets the archiveKeys of the entry at dst to those the
// copy from was read with.
func copyArchiveKeys(from sessionIndex, dst string) error {
	o, err := readObject(dst)
	if err != nil {
		return err
	}
	at := from.modTime
	if info, err := os.Stat(dst); err == nil && info.ModTime().After(at) {
		at = info.ModTime()
	}
	for i, k := range archiveKeys {
		if v := from.archiveVals[i]; v != nil {
			o.set(k, v)
		} else {
			o.del(k)
		}
	}
	if err := o.write(dst); err != nil {
		return err
	}
	if !at.IsZero() {
		return os.Chtimes(dst, at, at)
	}
	return nil
}

// followDeletions removes the target entries of chats deleted in another
// account, as Claude does when the chat is deleted: it writes the deletion
// marker with the time of the deletion and takes the entry out. The entry
// goes to keep, so nothing is lost. A chat worked on, archived or unarchived
// in the target after the deletion stays, and so does one whose deletion
// time cannot be read. A failure is logged and the entry stays: the chat
// then shows as before. deletedAt gives the time a target entry's chat was
// deleted elsewhere, or 0.
func followDeletions(target, keep string, targets map[string]sessionIndex, deletedAt func(sessionIndex) int64, archived map[string]bool) {
	names := make([]string, 0, len(targets))
	for name := range targets {
		names = append(names, name)
	}
	sort.Strings(names)
	n := 0
	for _, name := range names {
		s := targets[name]
		at := deletedAt(s)
		if at <= 0 || at < s.knownAt() {
			continue
		}
		if err := removeDeletedEntry(s.path, filepath.Join(keep, name), filepath.Join(target, "deleted_"+s.localID()), at); err != nil {
			log.Printf("Keep %s, deleted in another account: %v", s.path, err)
			continue
		}
		delete(targets, name)
		archived[name] = false
		n++
	}
	if n > 0 {
		log.Printf("%d chats deleted as in another account, the entries are kept in %s", n, keep)
	}
}

// removeDeletedEntry keeps the entry at path in kept, writes the deletion
// marker and removes the entry.
func removeDeletedEntry(path, kept, marker string, at int64) error {
	if err := copyFile(path, kept); err != nil {
		return err
	}
	if _, err := os.Stat(marker); errors.Is(err, os.ErrNotExist) {
		if err := writeFileAtomic(marker, []byte(strconv.FormatInt(at, 10))); err != nil {
			return err
		}
	}
	return os.Remove(path)
}

// deletionTime reads the time in a deletion marker, or 0 when it holds none.
func deletionTime(path string) int64 {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	at, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil || at < 0 {
		return 0
	}
	return at
}

// updateArchivedIndex keeps the target's archived-sessions.idx in step with
// the entries the sync wrote or removed. Claude reads the index as a hint,
// to load archived chats later, and writes it itself, sorted and without
// spaces. An index that is not there or that the switcher cannot read is
// left to Claude.
func updateArchivedIndex(target string, archived map[string]bool) {
	if len(archived) == 0 {
		return
	}
	path := filepath.Join(target, "archived-sessions.idx")
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var idx struct {
		V        int      `json:"v"`
		Archived []string `json:"archived"`
	}
	if json.Unmarshal(data, &idx) != nil || idx.V != 1 || idx.Archived == nil {
		return
	}
	ids := map[string]bool{}
	for _, id := range idx.Archived {
		ids[id] = true
	}
	for name, on := range archived {
		ids[strings.TrimSuffix(name, ".json")] = on
	}
	list := []string{}
	for id, on := range ids {
		if on {
			list = append(list, id)
		}
	}
	sort.Strings(list)
	out, err := json.Marshal(struct {
		V        int      `json:"v"`
		Archived []string `json:"archived"`
	}{1, list})
	if err != nil || bytes.Equal(out, data) {
		return
	}
	if err := writeFileAtomic(path, out); err != nil {
		log.Printf("update %s: %v", path, err)
	}
}

// A chat's Remote Control and cloud sessions live on claude.ai under the
// account that started them. Another account cannot reattach to them, so its
// app starts a new remote session, and an auto named chat then takes that
// session's made up name, like desktop-<pc>-fluttering-lovelace (issue #81).
// These keys stay with each account's own copy of the chat.
var accountKeys = []string{"bridgeSessionIds", "cloudSessionId", "remoteControlKeptServerCopyId"}

// importEntry copies another account's chat entry to dst and keeps the
// accountKeys of the entry already at dst, or leaves them out for a new one.
func importEntry(src, dst string, hasDst bool) error {
	o, err := readObject(src)
	if err != nil {
		return err
	}
	own := &object{vals: map[string]json.RawMessage{}}
	if hasDst {
		if own, err = readObject(dst); err != nil {
			return err
		}
	}
	changed := false
	for _, k := range accountKeys {
		_, inSrc := o.get(k)
		v, inOwn := own.get(k)
		changed = changed || inSrc || inOwn
		if inOwn {
			o.set(k, v)
		} else {
			o.del(k)
		}
	}
	if !changed {
		return copyFile(src, dst)
	}
	return o.write(dst)
}

type sessionIndex struct {
	path, name, cli string
	activity        int64
	// archived is isArchived, inTerminal whether archivedInTerminalAtMs is
	// set, and archiveAt the later of archiveSetAtMs and
	// archivedInTerminalAtMs, see archiveKeys.
	archived, inTerminal bool
	archiveAt            int64
	// archiveVals are the values of archiveKeys, nil where a key is missing,
	// and modTime when the entry was last written.
	archiveVals [3]json.RawMessage
	modTime     time.Time
}

func readSessionIndex(path string) (sessionIndex, error) {
	info, err := os.Stat(path)
	if err != nil {
		return sessionIndex{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return sessionIndex{}, err
	}
	var entry *struct {
		CLISessionID   string `json:"cliSessionId"`
		LastActivityAt int64  `json:"lastActivityAt"`
		// Read leniently: an odd value here must not cost the chat.
		IsArchived             json.RawMessage `json:"isArchived"`
		ArchiveSetAtMs         json.RawMessage `json:"archiveSetAtMs"`
		ArchivedInTerminalAtMs json.RawMessage `json:"archivedInTerminalAtMs"`
	}
	if err := json.Unmarshal(data, &entry); err != nil {
		return sessionIndex{}, fmt.Errorf("read session index %s: %w", path, err)
	}
	if entry == nil {
		return sessionIndex{}, fmt.Errorf("session index %s is not an object", path)
	}
	terminalAt, inTerminal := millis(entry.ArchivedInTerminalAtMs)
	setAt, _ := millis(entry.ArchiveSetAtMs)
	return sessionIndex{
		path: path, name: filepath.Base(path), cli: entry.CLISessionID, activity: entry.LastActivityAt,
		archived: string(entry.IsArchived) == "true", inTerminal: inTerminal, archiveAt: max(setAt, terminalAt),
		archiveVals: [3]json.RawMessage{entry.IsArchived, entry.ArchiveSetAtMs, entry.ArchivedInTerminalAtMs},
		modTime:     info.ModTime(),
	}, nil
}

// millis reads a time in milliseconds the way Claude checks one: a number.
func millis(raw json.RawMessage) (int64, bool) {
	var v float64
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil {
		return 0, false
	}
	return int64(v), true
}

// knownAt is when this copy of a chat last knew whether the chat is
// archived: at its latest archive stamp, or when the chat was last worked
// on in it.
func (s sessionIndex) knownAt() int64 {
	return max(s.activity, s.archiveAt)
}

// shelved reports whether the copy shows the chat as archived.
func (s sessionIndex) shelved() bool {
	return s.archived || s.inTerminal
}

func (s sessionIndex) identity() string {
	if s.cli != "" {
		return "cli:" + s.cli
	}
	// Legacy entries without a CLI ID remain distinct unless their filenames match.
	return "file:" + s.name
}

func (s sessionIndex) localID() string {
	return strings.TrimSuffix(strings.TrimPrefix(s.name, "local_"), ".json")
}

func lastActivity(path string) (int64, error) {
	entry, err := readSessionIndex(path)
	return entry.activity, err
}

func samePath(a, b string) bool {
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

// When the app quits it marks the chats it stopped mid-turn, and on its next
// start it sends them a message to go on. These are the keys of that mark.
var cutMarkKeys = []string{"interruptedByQuitAt", "interruptedUnseenResume", "interruptedAwaitingPerson"}

// cutChat is a chat whose turn the app stopped when it quit.
type cutChat struct {
	path, title, folder string
}

// takeCutChats marks the chats stopped mid-turn by the quit at since on
// their entry in the account's folder, where the app looks for the mark on
// its next start. Those are the chats the app marked itself and the running
// ones from runningChats: the app only marks when it quits through its own
// cleanup, which a quit from outside does not always reach. Marks left on
// other accounts' copies would continue the chat a second time after a later
// switch, so they are removed. Chats the account cannot see keep their mark.
func takeCutChats(root, account, org string, since time.Time, running map[string]bool) []cutChat {
	target := filepath.Join(root, account, org)
	paths, _ := filepath.Glob(filepath.Join(root, "*", "*", "local_*.json"))
	type entry struct {
		path string
		obj  *object
	}
	marked := map[string][]entry{}
	inTarget := map[string]entry{}
	for _, p := range paths {
		o, err := readObject(p)
		if err != nil {
			continue
		}
		cli := stringField(o, "cliSessionId")
		if cli == "" {
			continue
		}
		if samePath(filepath.Dir(p), target) {
			inTarget[cli] = entry{p, o}
		}
		var at int64
		if raw, ok := o.get("interruptedByQuitAt"); ok && json.Unmarshal(raw, &at) == nil && at >= since.UnixMilli() {
			marked[cli] = append(marked[cli], entry{p, o})
		}
	}
	for cli := range running {
		if _, ok := marked[cli]; !ok {
			marked[cli] = nil
		}
	}
	var cut []cutChat
	for cli, sources := range marked {
		dst, ok := inTarget[cli]
		if !ok {
			continue
		}
		switch {
		case len(sources) == 0:
			at, _ := json.Marshal(since.UnixMilli())
			dst.obj.set("interruptedByQuitAt", at)
			dst.obj.set("interruptedAwaitingPerson", json.RawMessage("false"))
		case !samePath(sources[0].path, dst.path):
			for _, k := range cutMarkKeys {
				if v, ok := sources[0].obj.get(k); ok {
					dst.obj.set(k, v)
				}
			}
		}
		if len(sources) == 0 || !samePath(sources[0].path, dst.path) {
			if err := dst.obj.write(dst.path); err != nil {
				log.Printf("move quit mark to %s: %v", dst.path, err)
				continue
			}
		}
		for _, src := range sources {
			if !samePath(src.path, dst.path) {
				if err := clearCutMark(src.path); err != nil {
					log.Printf("clear quit mark of %s: %v", src.path, err)
				}
			}
		}
		folder := stringField(dst.obj, "originCwd")
		if folder == "" {
			folder = stringField(dst.obj, "cwd")
		}
		if folder != "" {
			folder = filepath.Base(folder)
		}
		title := stringField(dst.obj, "title")
		if title == "" {
			title = folder
		}
		cut = append(cut, cutChat{path: dst.path, title: title, folder: folder})
	}
	sort.Slice(cut, func(i, j int) bool { return cut[i].title < cut[j].title })
	return cut
}

// A transcript written to within this long can belong to a running chat. A
// chat that sat this long on an open turn is waiting for someone anyway.
const runningWithin = 30 * time.Minute

// runningChats returns the CLI session IDs of the chats at work, from the
// transcripts the CLI keeps in projectsDir/<folder>/<id>.jsonl: the chats
// whose turn is open and the ones that ended their turn to wait for a
// background agent. The quit stops that agent too, and then nothing starts
// the chat's next turn.
func runningChats(projectsDir string, now time.Time) map[string]bool {
	running, _ := chatsAtWork(projectsDir, now)
	return running
}

// agentUnfinished reads the note the CLI keeps next to a subagent's
// transcript, which gets "finished": true when the agent is done. Only a
// background agent counts: a foreground one cannot outlive its chat's turn,
// and an older CLI never wrote "finished" at all. A note that cannot be read
// counts as finished.
func agentUnfinished(metaPath string) bool {
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return false
	}
	var meta struct {
		Shape    string `json:"requestShape"`
		Finished bool   `json:"finished"`
	}
	return json.Unmarshal(data, &meta) == nil && meta.Shape == "background" && !meta.Finished
}

// turnOpen reads a transcript's last message: the turn is open while Claude
// still has to answer a prompt or a tool result, or has called a tool.
func turnOpen(tail []byte) bool {
	lines := bytes.Split(tail, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		var e struct {
			Type        string `json:"type"`
			IsSidechain bool   `json:"isSidechain"`
			Message     struct {
				StopReason *string         `json:"stop_reason"`
				Content    json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(lines[i], &e) != nil || e.IsSidechain {
			continue
		}
		switch e.Type {
		case "assistant":
			if e.Message.StopReason == nil {
				return true
			}
			return !endsTurn(*e.Message.StopReason)
		case "user":
			return !bytes.Contains(e.Message.Content, []byte("[Request interrupted by user"))
		}
	}
	return false
}

// clearCutMark removes a chat's quit mark, so the app leaves the chat alone.
func clearCutMark(path string) error {
	o, err := readObject(path)
	if err != nil {
		return err
	}
	for _, k := range cutMarkKeys {
		o.del(k)
	}
	return o.write(path)
}

func stringField(o *object, key string) string {
	var s string
	if raw, ok := o.get(key); ok {
		_ = json.Unmarshal(raw, &s)
	}
	return s
}

// lastChatWrite is when any chat entry was last written. The app rewrites
// the entry of a running Claude Code chat as it goes, so this tells whether
// someone is at work in Claude right now.
func lastChatWrite(root string) time.Time {
	var last time.Time
	paths, _ := filepath.Glob(filepath.Join(root, "*", "*", "local_*.json"))
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil && info.ModTime().After(last) {
			last = info.ModTime()
		}
	}
	return last
}

// claudeProjectsDir is where the Claude Code CLI keeps its transcripts.
func claudeProjectsDir() string {
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, "projects")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", "projects")
}
