package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"slices"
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
// are never copied back. An unattended run of a scheduled task older than
// runsFollowFor stays in the account that ran it, see unattendedRun. Each run
// is a chat entry of its own, often about 1 MB, and a task that runs every
// few hours leaves thousands of them. The task itself is shared by syncTasks,
// so it still runs once in whichever account is signed in.

// runsFollowFor is how long after its last activity an unattended run of a
// scheduled task still comes along like any chat, so a run that was just at
// work follows the switch.
const runsFollowFor = 24 * time.Hour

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
	removeLeftoverTemps(target)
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
	oldRun := time.Now().Add(-runsFollowFor).UnixMilli()
	for _, s := range sources {
		if deleted[s.localID()] || deletedCLI[s.cli] {
			continue
		}
		// An older run stays where it ran, unless the target lists it
		// already: then it is refreshed like any chat, or the copies would
		// drift apart.
		if _, listed := targets[s.name]; s.run && s.activity < oldRun && !listed {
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
// The keys that point at those sessions belong to the account as well:
//   - remoteControlKeptServerCopyId, remoteControlCopyKeptToPark and
//     pinCopyId each name one of the entry's own remote sessions, and the app
//     drops them when they are not among the entry's bridgeSessionIds.
//     pinCopyId is the remote copy that holds the chat's star.
//   - remoteControlLiveAtUpdateQuit and remoteControlAwaitsSignIn bring
//     Remote Control back after a restart or a sign-in. Each holds the
//     account it was set in, and the app passes over another account's.
//
// A value copied from another account is of no use here, and it replaces
// this account's own. These keys stay with each account's own copy of the
// chat. cloudMoveLeftFiles is not among them: it says a move left files in
// the chat's folder on this computer, which keeps the app from discarding
// them, so it comes with the newest copy.
var accountKeys = []string{"bridgeSessionIds", "cloudSessionId", "remoteControlKeptServerCopyId", "remoteControlCopyKeptToPark", "pinCopyId", "remoteControlLiveAtUpdateQuit", "remoteControlAwaitsSignIn"}

// remoteControlSpawn marks a chat started from the phone or claude.ai. Its
// ccrSessionId is the Remote Control session the chat was started from,
// under the account that started it, and detachedAt says when the chat let
// go of that session. The app reads them without looking at
// bridgeSessionIds and attaches to ccrSessionId, so they stay with each
// account's own copy of the chat too. Without them the app treats the chat
// as detached. The rest of remoteControlSpawn comes with the newest copy:
// folder and pickedFolder keep the deny rules and sandbox needs of the
// folder Remote Control served the chat from.
const spawnKey = "remoteControlSpawn"

var spawnAccountKeys = []string{"ccrSessionId", "detachedAt"}

// The app learns these about a chat started from the phone only in the
// account where it is attached, and only ever moves them from unset to
// false or true, and from false to true. A newer copy from an account where
// the chat is detached can hold older values, so the further of the two
// copies' values is kept.
var spawnLearnedKeys = []string{"projectThreadChild", "rcChild", "createdByProgram"}

// Each account also has its own star and connectors for a chat. The app
// shows the star from a list of starred chats it keeps per account, and from
// that list only ever sets isStarred to true, so a star copied in from
// another account would stay in the entry without showing in the sidebar.
// The chat's connectors and which of their tools are on belong to the
// account too, since each account has connectors of its own. These keys
// stay with each account's own copy of the chat as well. The connectors
// withheld from the chat, withheldConnectorHosts, are not among them: the
// app matches that list by the connector's address, whichever account it
// belongs to, so it comes with the newest copy like the rest of the entry.
var accountLocalKeys = []string{"isStarred", "remoteMcpServersConfig", "enabledMcpTools", "connectorWireNames"}

// importEntry copies another account's chat entry to dst and keeps the
// accountKeys and accountLocalKeys of the entry already at dst, and the
// spawnAccountKeys in its remoteControlSpawn, or leaves them out for a new
// one, see keepOwnSpawn for the rest of remoteControlSpawn. A quit mark,
// cutMarkKeys, never comes from src: only takeCutChats moves one, to the
// account switched to as it quits. Copied along, a mark Claude has not acted
// on yet would continue the chat in a third account too. dst keeps its own
// mark only while it is newer than the chat's last activity in src and src
// goes on in the same conversation: a chat that went on after that quit, or
// was cleared since, is no longer where the mark left it. A mark dst keeps
// comes exactly as it is, a key it lacks included: Claude takes a mark
// without interruptedAwaitingPerson for one that waits for the person, but a
// null there for one that does not. Without such a mark, the null Claude
// saves in interruptedAwaitingPerson of every entry is no mark and stays as
// it is in src. When all that leaves the entry as it is in src, it writes the
// bytes of src it read. Either way dst gets src's time, see writeEntry. It
// writes nothing when src cannot be read: copying src again by its path could
// bring bytes nobody looked at, and a src gone by then would remove dst's
// entry, see copyFile.
func importEntry(src, dst string, hasDst bool) error {
	data, at, err := readWithTime(src)
	if err != nil {
		return err
	}
	o, err := parseObject(src, data)
	if err != nil {
		return err
	}
	own := &object{vals: map[string]json.RawMessage{}}
	if hasDst {
		if own, err = readObject(dst); err != nil {
			return err
		}
	}
	rewritten := hasDst && (cliSession(o) != cliSession(own) || newRewindEdge(o, own))
	changed := keepOwn(o, own, slices.Concat(accountKeys, accountLocalKeys))
	spawnChanged, err := keepOwnSpawn(o, own, rewritten)
	if err != nil {
		return err
	}
	ownMark := cutMarkTime(own) > timeField(o, "lastActivityAt") && stringField(own, "cliSessionId") == stringField(o, "cliSessionId")
	for _, k := range cutMarkKeys {
		v, inSrc := o.get(k)
		w, inOwn := own.get(k)
		switch {
		case ownMark && inOwn:
			changed = changed || !inSrc || !sameJSON(v, w)
			o.set(k, w)
		case inSrc && (ownMark || !isNull(v)):
			o.del(k)
			changed = true
		}
	}
	entryRead(src)
	if changed || spawnChanged {
		if data, err = o.encode("\t"); err != nil {
			return err
		}
	}
	return writeEntry(dst, data, at)
}

// keepOwn gives o the keys of own, removes those own does not have, and
// reports whether that changed o.
func keepOwn(o, own *object, keys []string) bool {
	changed := false
	for _, k := range keys {
		changed = changed || !sameKey(o, own, k)
		if w, ok := own.get(k); ok {
			o.set(k, w)
		} else {
			o.del(k)
		}
	}
	return changed
}

// sameKey reports whether a and b both lack key k, or hold the same value
// for it.
func sameKey(a, b *object, k string) bool {
	v, inA := a.get(k)
	w, inB := b.get(k)
	return inA == inB && (!inA || sameJSON(v, w))
}

// cliSession is the CLI session o names, or "" when it names none: a
// missing cliSessionId, null and "" are the same absent ID.
func cliSession(o *object) string {
	var id string
	v, _ := o.get("cliSessionId")
	_ = json.Unmarshal(v, &id)
	return id
}

// newRewindEdge reports whether o's rewindEdges has an edge, by its id,
// that own's does not. The app adds one with a new id for every rewind,
// also for one that keeps the chat's CLI session: that rewind copies the
// old transcript to a new ID and rewinds the running process.
func newRewindEdge(o, own *object) bool {
	ids := func(x *object) map[string]bool {
		var edges []any
		v, _ := x.get("rewindEdges")
		_ = json.Unmarshal(v, &edges)
		ids := map[string]bool{}
		for _, e := range edges {
			if m, ok := e.(map[string]any); ok {
				if id, ok := m["id"].(string); ok {
					ids[id] = true
				}
			}
		}
		return ids
	}
	have := ids(own)
	for id := range ids(o) {
		if !have[id] {
			return true
		}
	}
	return false
}

// keepOwnSpawn gives the remoteControlSpawn of o, another account's entry,
// the spawnAccountKeys of own's and the further value of each of the
// spawnLearnedKeys, and reports whether that changed o. The app never
// removes remoteControlSpawn, so when o has none, or one that is not an
// object, o takes own's as it is, or none.
//
// rewritten says that o brings another conversation than own: another CLI
// session, as after a /clear, or a rewind own does not have. The app
// refuses /clear and rewinds while a chat is attached, so its conversation
// stays the one the phone session shows, but it allows them in a detached
// copy in another account. So a spawn that is still attached is detached
// then: it gets detachedAt, the time in milliseconds, as the app does for a
// chat whose Remote Control session does not match.
func keepOwnSpawn(o, own *object, rewritten bool) (bool, error) {
	var changed bool
	spawn, ok := objectAt(o, spawnKey)
	if ok {
		mine, _ := objectAt(own, spawnKey)
		changed = keepOwn(spawn, mine, spawnAccountKeys)
		for _, k := range spawnLearnedKeys {
			if learned(mine, k) > learned(spawn, k) {
				w, _ := mine.get(k)
				spawn.set(k, w)
				changed = true
			}
		}
	} else {
		changed = keepOwn(o, own, []string{spawnKey})
		if spawn, ok = objectAt(o, spawnKey); !ok {
			return changed, nil
		}
	}
	if rewritten && attached(spawn) {
		spawn.set("detachedAt", json.RawMessage(strconv.FormatInt(time.Now().UnixMilli(), 10)))
		changed = true
	}
	if !changed {
		return false, nil
	}
	data, err := spawn.encode("")
	if err != nil {
		return false, err
	}
	o.set(spawnKey, data)
	return true, nil
}

// objectAt reads the value of key k in o as an object. It reports false,
// with an empty object, when o has no k or k does not hold an object.
func objectAt(o *object, k string) (*object, bool) {
	if v, ok := o.get(k); ok {
		if m, err := parseObject(k, v); err == nil {
			return m, true
		}
	}
	return &object{vals: map[string]json.RawMessage{}}, false
}

// learned ranks the value of one of the spawnLearnedKeys in spawn by how
// far the app has moved it: unset 0, false 1, true 2.
func learned(spawn *object, k string) int {
	v, _ := spawn.get(k)
	x, _ := decodeJSON(v)
	b, ok := x.(bool)
	switch {
	case !ok:
		return 0
	case b:
		return 2
	}
	return 1
}

// attached reports whether the app attaches the chat of spawn to its
// Remote Control session: spawn names a session, and has no detachedAt
// time.
func attached(spawn *object) bool {
	v, _ := spawn.get("ccrSessionId")
	x, _ := decodeJSON(v)
	id, _ := x.(string)
	w, _ := spawn.get("detachedAt")
	at, _ := decodeJSON(w)
	_, detached := at.(json.Number)
	return id != "" && !detached
}

// sameJSON reports whether a and b hold the same JSON value, whatever their
// spacing or the order of their keys.
func sameJSON(a, b json.RawMessage) bool {
	if bytes.Equal(a, b) {
		return true
	}
	x, errA := decodeJSON(a)
	y, errB := decodeJSON(b)
	return errA == nil && errB == nil && reflect.DeepEqual(x, y)
}

// decodeJSON reads data as any JSON value, numbers as written.
func decodeJSON(data []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	err := dec.Decode(&v)
	return v, err
}

// readWithTime reads the file at path, and when it was last written, from
// one open of it.
func readWithTime(path string) ([]byte, time.Time, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, time.Time{}, err
	}
	return data, info.ModTime(), nil
}

// entryTempSuffix ends the name of the temporary file writeEntry writes
// next to an entry, local_<id>.json.<random>.switcher-tmp.
const entryTempSuffix = ".switcher-tmp"

// removeLeftoverTemps removes the temporary files writeEntry left in dir when
// the switcher stopped between writing one and renaming it into place. Each
// has a name of its own, so a new write does not replace an old one. Only
// the switcher writes such names, and only during a sync, which runs one at
// a time, so none of them is still in use.
func removeLeftoverTemps(dir string) {
	paths, _ := filepath.Glob(filepath.Join(dir, "local_*.json.*"+entryTempSuffix))
	n := 0
	for _, p := range paths {
		if info, err := os.Lstat(p); err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := os.Remove(p); err != nil {
			log.Printf("remove leftover %s: %v", p, err)
			continue
		}
		n++
	}
	if n > 0 {
		log.Printf("removed %d leftover temporary chat entries in %s", n, dir)
	}
}

// writeEntry writes data, made from a file last written at, to dst and
// gives dst that time too, as copyFile does: a copy, or a copy that keeps
// some of dst's own, is no sign that anyone is at work in Claude, see
// lastChatWrite. It writes a temporary file of its own next to dst and
// gives it the time before it takes dst's place, so dst never shows a
// write that did not happen. On an error it removes that file and no other.
func writeEntry(dst string, data []byte, at time.Time) (err error) {
	f, err := os.CreateTemp(filepath.Dir(dst), filepath.Base(dst)+".*"+entryTempSuffix)
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		if rmErr := os.Remove(f.Name()); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			err = errors.Join(err, rmErr)
		}
	}()
	_, err = f.Write(data)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = setFileTime(f.Name(), at, at)
	}
	if err == nil {
		err = os.Rename(f.Name(), dst)
	}
	return err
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
	// run is whether the entry is an unattended run of a scheduled task.
	run bool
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
		ScheduledTaskID        json.RawMessage `json:"scheduledTaskId"`
		ImportedRunOf          json.RawMessage `json:"importedRunOf"`
		PersonWroteAfterStart  json.RawMessage `json:"personWroteAfterStart"`
		ScheduledRunContinued  json.RawMessage `json:"scheduledRunContinued"`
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
		run:         unattendedRun(entry.ScheduledTaskID, entry.ImportedRunOf, entry.PersonWroteAfterStart, entry.ScheduledRunContinued),
	}, nil
}

// unattendedRun tells a run of a scheduled task nobody took over the way
// Claude does: the entry names its task in scheduledTaskId, or in
// importedRunOf for a run Claude imported, and Claude has not marked that a
// person wrote in it (personWroteAfterStart) or that it was continued
// (scheduledRunContinued). A value of another type counts as not set, so an
// odd entry is copied like any chat.
func unattendedRun(task, imported, wrote, continued json.RawMessage) bool {
	return (stringOrEmpty(task) != "" || stringOrEmpty(imported) != "") && string(wrote) != "true" && string(continued) != "true"
}

// stringOrEmpty reads raw as a JSON string, or "" when it holds another
// value.
func stringOrEmpty(raw json.RawMessage) string {
	var v string
	_ = json.Unmarshal(raw, &v)
	return v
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
// start it sends them a message to go on. quitMarkKeys are the keys of that
// mark as Claude (checked in 20.3155.2) saves it, which it clears together
// when it is done with a mark or does not continue the chat. Some decide
// whether Claude continues the chat on its own at all: with
// interruptedAwaitingPerson or interruptedUnseenResume set it waits until
// someone opens the chat, and interruptedAtPermissionsCard makes it wait at
// a permissions card. So a mark is always written whole, see setCutMark: a
// key left over from an older mark would change what Claude does with the
// new one.
var quitMarkKeys = []string{
	"turnOpenAt", "turnOpenFor", "interruptedByAppCrash", "interruptedByQuitAt",
	"interruptedUnseenResume", "interruptedAwaitingPerson", "interruptedByQuitFor",
	"interruptedAgentsOnly", "interruptedAtPermissionsCard", "interruptedInMadeFolder",
}

// cutMarkKeys are quitMarkKeys and two more keys Claude saves about the turn
// the quit cut off, which move with the mark: quitCutOthersTurn says the
// person did not start that turn, so the message that continues it is not
// shown as theirs, and stoppedTasks names the background tasks that message
// tells Claude not to start again. Claude clears them later than the mark,
// so a chat that is not continued keeps them.
var cutMarkKeys = append(slices.Clone(quitMarkKeys), "quitCutOthersTurn", "stoppedTasks")

// cutChat is a chat whose turn the app stopped when it quit.
type cutChat struct {
	path, title, folder string
}

// markLasts is how long Claude acts on a quit mark: it leaves an older one
// alone. An earlier mark is only moved with markMargin of that left, time
// for the restart and the window that asks about it.
const (
	markLasts  = 24 * time.Hour
	markMargin = 10 * time.Minute
)

// takeCutChats marks the chats stopped mid-turn by the quit at since on
// their entry in the account's folder, where the app looks for the mark on
// its next start. Those are the chats the app marked itself and the running
// ones from runningChats: the app only marks when it quits through its own
// cleanup, which a quit from outside does not always reach. A running chat
// without a mark from this quit takes the mark of an earlier one that Claude
// has not acted on yet, such as one that waits for the person: one written
// after the chat's last activity on every copy, with markMargin of its day
// left. Otherwise it gets fallbackMark. Of several marks the newest counts.
// Marks left on other accounts' copies would continue the chat a second time
// after a later switch, so every other copy loses Claude's mark, and if one
// cannot, the target is put back. Chats the account cannot see keep their
// mark.
func takeCutChats(root, account, org string, since time.Time, running map[string]bool) []cutChat {
	target := filepath.Join(root, account, org)
	paths, _ := filepath.Glob(filepath.Join(root, "*", "*", "local_*.json"))
	type entry struct {
		path string
		obj  *object
		at   int64 // when its mark was written, 0 without one
	}
	marked := map[string][]entry{}
	inTarget := map[string]entry{}
	copies := map[string][]entry{}
	for _, p := range paths {
		o, err := readObject(p)
		if err != nil {
			continue
		}
		cli := stringField(o, "cliSessionId")
		if cli == "" {
			continue
		}
		e := entry{p, o, cutMarkTime(o)}
		copies[cli] = append(copies[cli], e)
		if samePath(filepath.Dir(p), target) {
			inTarget[cli] = e
		}
		if e.at >= since.UnixMilli() {
			marked[cli] = append(marked[cli], e)
		}
	}
	for cli := range running {
		if _, ok := marked[cli]; ok {
			continue
		}
		var active int64
		for _, e := range copies[cli] {
			active = max(active, timeField(e.obj, "lastActivityAt"))
		}
		var earlier []entry
		for _, e := range copies[cli] {
			if e.at > active && e.at > since.Add(markMargin-markLasts).UnixMilli() {
				earlier = append(earlier, e)
			}
		}
		marked[cli] = earlier
	}
	var cut []cutChat
	for cli, sources := range marked {
		dst, ok := inTarget[cli]
		if !ok {
			continue
		}
		sort.SliceStable(sources, func(i, j int) bool { return sources[i].at > sources[j].at })
		// What leaves the other copies: every one loses what Claude removes
		// from a mark it does not act on, so that no mark or open turn of
		// the chat is left to continue it a second time. The copy the mark
		// moves from loses all of it, and last: if another cannot be
		// cleared, the mark is still there when the target is put back.
		var others []func() error
		var moved string
		switch {
		case len(sources) == 0:
			var objs []*object
			for _, e := range copies[cli] {
				objs = append(objs, e.obj)
			}
			setCutMark(dst.obj, fallbackMark(since, objs))
		case !samePath(sources[0].path, dst.path):
			setCutMark(dst.obj, sources[0].obj)
			moved = sources[0].path
		}
		for _, e := range copies[cli] {
			if p := e.path; !samePath(p, dst.path) && (moved == "" || !samePath(p, moved)) && holdsAny(e.obj, quitMarkKeys) {
				others = append(others, func() error { return wrap(p, declineCutMark(p)) })
			}
		}
		if moved != "" {
			others = append(others, func() error { return wrap(moved, clearCutMark(moved)) })
		}
		wrote := len(sources) == 0 || !samePath(sources[0].path, dst.path)
		var before []byte
		if wrote {
			var err error
			if before, err = os.ReadFile(dst.path); err != nil {
				log.Printf("quit mark of %s left where it is: %v", dst.path, err)
				continue
			}
			if err := dst.obj.write(dst.path); err != nil {
				log.Printf("move quit mark to %s: %v", dst.path, err)
				continue
			}
		}
		// With the target's own mark there is nothing to put back: every copy
		// that can be cleared is.
		if err := runAll(others, !wrote); err != nil {
			if !wrote {
				log.Printf("clear quit marks: %v", err)
			} else {
				// Two copies with a mark would continue the chat twice, so
				// the target is put back and the chat is not offered.
				log.Printf("quit mark of %s not written: clear %v", dst.path, err)
				if err := writeFileAtomic(dst.path, before); err != nil {
					log.Printf("put back %s: %v", dst.path, err)
				}
				continue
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

// cutMarkTime is when the entry's quit mark was written, in Unix
// milliseconds, 0 without one.
func cutMarkTime(o *object) int64 { return timeField(o, "interruptedByQuitAt") }

// timeField is the time in milliseconds o holds in key, 0 without one.
func timeField(o *object, key string) int64 {
	v, _ := o.get(key)
	at, _ := millis(v)
	return at
}

// runAll runs each of steps in turn and stops at the first that fails, or
// with keepGoing runs every one and returns the errors of all that failed.
func runAll(steps []func() error, keepGoing bool) error {
	var errs []error
	for _, step := range steps {
		if err := step(); err != nil {
			if !keepGoing {
				return err
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// wrap names path in err, if there is one.
func wrap(path string, err error) error {
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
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

// clearCutMark removes a chat's whole quit mark from a copy it moved away
// from, so the app leaves the chat alone there.
func clearCutMark(path string) error { return removeKeys(path, cutMarkKeys) }

// declineCutMark removes what Claude removes when it does not continue a
// chat, as for Don't continue: the mark itself, quitMarkKeys. The notes on
// the cut turn stay until the chat's next turn, as Claude leaves them.
func declineCutMark(path string) error { return removeKeys(path, quitMarkKeys) }

func removeKeys(path string, keys []string) error {
	o, err := readObject(path)
	if err != nil {
		return err
	}
	for _, k := range keys {
		o.del(k)
	}
	return o.write(path)
}

// setCutMark gives the chat entry o the quit mark of mark in place of the
// one it has, so no key of an older mark stays next to the new one.
func setCutMark(o, mark *object) {
	for _, k := range cutMarkKeys {
		if v, ok := mark.get(k); ok {
			o.set(k, v)
		} else {
			o.del(k)
		}
	}
}

// fallbackMark is the mark for a chat seen at work that Claude did not mark
// as it quit at since, such as after a forced quit: the time, and
// interruptedAwaitingPerson set, so that Claude continues the chat once
// someone opens it, not on its own. From outside the switcher cannot tell
// whether the chat was waiting for an answer, a plan to approve or a
// permission, and going on with "continue" there would answer for the
// person. Claude sets interruptedAwaitingPerson with every mark it writes,
// and takes a mark without it for one from an older version that waits for
// the person too. A copy that waits at a permissions card keeps doing so.
func fallbackMark(since time.Time, copies []*object) *object {
	m := &object{vals: map[string]json.RawMessage{}}
	at, _ := json.Marshal(since.UnixMilli())
	m.set("interruptedByQuitAt", at)
	m.set("interruptedAwaitingPerson", json.RawMessage("true"))
	for _, o := range copies {
		if v, _ := o.get("interruptedAtPermissionsCard"); string(v) == "true" {
			m.set("interruptedAtPermissionsCard", v)
		}
	}
	return m
}

// holdsAny reports whether o has a value other than null in one of keys.
// Claude saves interruptedAwaitingPerson as null in every entry.
func holdsAny(o *object, keys []string) bool {
	return slices.ContainsFunc(keys, func(k string) bool {
		v, ok := o.get(k)
		return ok && !isNull(v)
	})
}

// isNull reports whether v is the JSON null.
func isNull(v json.RawMessage) bool { return string(bytes.TrimSpace(v)) == "null" }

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
