package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"time"
)

// archivedIndex lists an account's archived chats by local ID, next to their
// entries. The app keeps it in step with each entry's isArchived.
const archivedIndex = "archived-sessions.idx"

type archiveCopy struct {
	path, name, cli string
	archived        bool
	written         time.Time
}

func readArchiveCopy(path string) (archiveCopy, *object, error) {
	o, err := readObject(path)
	if err != nil {
		return archiveCopy{}, nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return archiveCopy{}, nil, err
	}
	c := archiveCopy{path: path, name: filepath.Base(path), cli: stringField(o, "cliSessionId"), written: info.ModTime()}
	if raw, ok := o.get("isArchived"); ok {
		_ = json.Unmarshal(raw, &c.archived)
	}
	return c, o, nil
}

// syncArchive gives every chat in the target account the archive state of
// the copy written last, in any account, and then brings the target's
// archived-sessions.idx in line with its entries. Archiving rewrites a chat's
// entry but leaves lastActivityAt alone, so syncSessions never carries it;
// the entry's file time does show it. Returns how many entries it changed.
func syncArchive(root, account, org string) (int, error) {
	target := filepath.Join(root, account, org)
	paths, err := filepath.Glob(filepath.Join(root, "*", "*", "local_*.json"))
	if err != nil {
		return 0, err
	}
	type entry struct {
		c archiveCopy
		o *object
	}
	var own []entry
	var others []archiveCopy
	for _, p := range paths {
		c, o, err := readArchiveCopy(p)
		if err != nil {
			continue
		}
		if samePath(filepath.Dir(p), target) {
			own = append(own, entry{c, o})
		} else {
			others = append(others, c)
		}
	}

	changed := 0
	state := map[string]bool{}
	for _, e := range own {
		newest := e.c
		for _, c := range others {
			same := c.name == e.c.name || (e.c.cli != "" && c.cli == e.c.cli)
			if same && c.written.After(newest.written) {
				newest = c
			}
		}
		if newest.archived != e.c.archived {
			e.o.set("isArchived", json.RawMessage(strconv.FormatBool(newest.archived)))
			if err := e.o.write(e.c.path); err != nil {
				return changed, err
			}
			changed++
		}
		state[e.c.name[:len(e.c.name)-len(".json")]] = newest.archived
	}
	return changed, updateArchivedIndex(filepath.Join(target, archivedIndex), state)
}

// updateArchivedIndex adds the archived chats of state to the index and
// takes out the ones state has as not archived. IDs it does not know about
// stay as they are.
func updateArchivedIndex(path string, state map[string]bool) error {
	o, err := readObject(path)
	if errors.Is(err, os.ErrNotExist) {
		o = &object{vals: map[string]json.RawMessage{}}
		o.set("v", json.RawMessage("1"))
	} else if err != nil {
		return err
	}
	var ids []string
	if raw, ok := o.get("archived"); ok {
		if err := json.Unmarshal(raw, &ids); err != nil {
			return err
		}
	}
	next := slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
		archived, known := state[id]
		return known && !archived
	})
	var added []string
	for id, archived := range state {
		if archived && !slices.Contains(next, id) {
			added = append(added, id)
		}
	}
	sort.Strings(added)
	next = append(next, added...)
	if slices.Equal(ids, next) {
		return nil
	}
	if next == nil {
		next = []string{}
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	o.set("archived", raw)
	return o.write(path)
}
