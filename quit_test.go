package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// cutChatSetup is a fake Claude signed in as a, with one chat whose
// transcript ends in a tool call, so it counts as running when the quit
// starts. quitWrites runs as Claude quits.
func cutChatSetup(t *testing.T, quitWrites func(transcript string)) (*fakeClaudeApp, *switcher, string) {
	t.Helper()
	f := fakeApp(t)
	s := twoAccounts(t, f)
	entry := filepath.Join(f.d.sessionsDir(), "a", "oa", "local_one.json")
	write(t, entry, `{"cliSessionId":"c1","title":"One"}`)
	transcript := filepath.Join(f.projects, "proj", "c1.jsonl")
	write(t, transcript, `{"type":"user","message":{"content":"go"}}`+"\n"+`{"type":"assistant","message":{"model":"claude","stop_reason":"tool_use"}}`+"\n")
	quitApp = func() error {
		quitWrites(transcript)
		return nil
	}
	return f, s, entry
}

func appendLine(t *testing.T, path, line string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString(line + "\n"); err != nil {
		t.Fatal(err)
	}
}

// A chat whose reply ends while Claude is still deciding to quit was not cut
// off by the switch, so it must not be continued afterwards.
func TestChatFinishedDuringQuitIsNotContinued(t *testing.T) {
	f, s, entry := cutChatSetup(t, func(transcript string) {
		appendLine(t, transcript, `{"type":"user","message":{"content":[{"type":"tool_result"}]}}`)
		appendLine(t, transcript, `{"type":"assistant","message":{"model":"claude","stop_reason":"end_turn"}}`)
	})
	if err := s.switchTo("a", byHand); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(read(t, entry), "interruptedByQuitAt") || len(f.asked) != 0 {
		t.Fatalf("the finished chat was marked to continue: %s", read(t, entry))
	}
}

// Only a real reply that ends the turn, written once the quit started, takes
// a chat out. What Claude writes as it stops a chat, a background agent
// marked finished, and time passing do not: the chat was still cut off.
func TestChatCutOffByQuitIsContinued(t *testing.T) {
	for name, quitWrites := range map[string]func(t *testing.T, transcript string){
		"interrupted note": func(t *testing.T, transcript string) {
			appendLine(t, transcript, `{"type":"user","message":{"content":[{"type":"text","text":"[Request interrupted by user for tool use]"}]}}`)
		},
		"Claude Code's own note": func(t *testing.T, transcript string) {
			appendLine(t, transcript, `{"type":"assistant","message":{"model":"<synthetic>","stop_reason":"end_turn"}}`)
		},
		"ended before, prompt after": func(t *testing.T, transcript string) {
			appendLine(t, transcript, `{"type":"assistant","message":{"model":"claude","stop_reason":"end_turn"}}`)
			appendLine(t, transcript, `{"type":"user","message":{"content":"next"}}`)
		},
		"the quit took long": func(t *testing.T, transcript string) {
			old := time.Now().Add(-2 * runningWithin)
			if err := os.Chtimes(transcript, old, old); err != nil {
				t.Fatal(err)
			}
		},
		"nothing written": func(*testing.T, string) {},
	} {
		t.Run(name, func(t *testing.T) {
			f, s, entry := cutChatSetup(t, func(transcript string) { quitWrites(t, transcript) })
			if err := s.switchTo("a", byHand); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(read(t, entry), "interruptedByQuitAt") || len(f.asked) != 1 {
				t.Fatalf("the cut off chat was not marked to continue: %s", read(t, entry))
			}
		})
	}
}

// A chat that ended its reply to wait for a background agent counts as cut
// off, and still does when the quit marks that agent finished.
func TestChatWaitingOnAgentStaysCutOff(t *testing.T) {
	f := fakeApp(t)
	s := twoAccounts(t, f)
	entry := filepath.Join(f.d.sessionsDir(), "a", "oa", "local_one.json")
	write(t, entry, `{"cliSessionId":"c1","title":"One"}`)
	write(t, filepath.Join(f.projects, "proj", "c1.jsonl"), `{"type":"assistant","message":{"model":"claude","stop_reason":"end_turn"}}`+"\n")
	meta := filepath.Join(f.projects, "proj", "c1", "subagents", "agent-x.meta.json")
	write(t, meta, `{"requestShape":"background"}`)
	write(t, filepath.Join(f.projects, "proj", "c1", "subagents", "agent-x.jsonl"), `{"type":"assistant"}`+"\n")
	quitApp = func() error {
		write(t, meta, `{"requestShape":"background","finished":true}`)
		return nil
	}
	if err := s.switchTo("a", byHand); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(read(t, entry), "interruptedByQuitAt") {
		t.Fatalf("the chat waiting on its agent was not marked to continue: %s", read(t, entry))
	}
}

// A reply that lands right after the look that found the chat at work is
// seen: the switch reads on from the very point that look reached. Here it
// lands at the first moment the switch gives up control after that look.
func TestReplyRightAfterTheLookIsSeen(t *testing.T) {
	f, s, entry := cutChatSetup(t, func(string) {})
	transcript := filepath.Join(f.projects, "proj", "c1.jsonl")
	landed := false
	land := func() {
		if !landed {
			landed = true
			appendLine(t, transcript, `{"type":"assistant","message":{"model":"claude","stop_reason":"end_turn"}}`)
		}
	}
	looks := 0
	projectsDir = func() string {
		if looks++; looks > 1 {
			land()
		}
		return f.projects
	}
	quitApp = func() error {
		land()
		return nil
	}
	if err := s.switchTo("a", byHand); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(read(t, entry), "interruptedByQuitAt") {
		t.Fatal("missed the reply that ended the turn right after the look")
	}
}

// turnOpen and replyEnded agree on which stop reasons end a turn.
func TestStopReasonsAgree(t *testing.T) {
	for _, stop := range []string{"end_turn", "stop_sequence", "max_tokens", "refusal", "tool_use", "pause_turn", "something_new"} {
		line := []byte(`{"type":"assistant","message":{"model":"claude","stop_reason":"` + stop + `"}}` + "\n")
		if replyEnded(line) == turnOpen(line) {
			t.Errorf("%s: turn open %v, reply ended %v", stop, turnOpen(line), replyEnded(line))
		}
	}
}

func TestReplyEnded(t *testing.T) {
	for part, want := range map[string]bool{
		`{"type":"assistant","message":{"model":"claude","stop_reason":"end_turn"}}` + "\n":                                               true,
		`{"type":"assistant","message":{"model":"claude","stop_reason":"end_turn"}}` + "\n" + `{"type":"system","subtype":"info"}` + "\n": true,
		`{"type":"assistant","message":{"model":"claude","stop_reason":"end_turn"}}` + "\n" + `{"type":"assistant","isSidechain":true}`:   true,
		`{"type":"assistant","message":{"model":"claude","stop_reason":"tool_use"}}` + "\n":                                               false,
		`{"type":"assistant","message":{"model":"claude","stop_reason":"max_tokens"}}` + "\n":                                             true,
		`{"type":"assistant","message":{"stop_reason":"end_turn"}}` + "\n":                                                                false,
		`{"type":"assistant","message":{"model":"","stop_reason":"end_turn"}}` + "\n":                                                     false,
		`{"type":"assistant","message":{"model":"<synthetic>","stop_reason":"end_turn"}}` + "\n":                                          false,
		`{"type":"user","message":{"content":"[Request interrupted by user]"}}` + "\n":                                                    false,
		`ssistant","message":{"model":"claude","stop_reason":"end_turn"}}` + "\n":                                                         false,
		``: false,
	} {
		if got := replyEnded([]byte(part)); got != want {
			t.Errorf("replyEnded(%q) = %v, want %v", part, got, want)
		}
	}
}

// A running chat Claude did not mark, as after a forced quit, gets a mark
// that waits for the person: the switcher cannot tell whether it was
// waiting for an answer, and Claude would go on in its place.
func TestUnmarkedChatWaitsForPerson(t *testing.T) {
	f, s, entry := cutChatSetup(t, func(string) {})
	if err := s.switchTo("a", byHand); err != nil {
		t.Fatal(err)
	}
	o, err := readObject(entry)
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := o.get("interruptedAwaitingPerson"); string(v) != "true" || len(f.asked) != 1 {
		t.Fatalf("entry = %s, asked %d; want a mark that waits for the person", read(t, entry), len(f.asked))
	}
}

// Don't continue removes what Claude removes when it does not continue a
// chat: the mark itself. The notes on the cut turn stay, as Claude leaves
// them until the chat's next turn.
func TestDontContinueClearsTheMarkOnly(t *testing.T) {
	f := fakeApp(t)
	s := twoAccounts(t, f)
	entry := filepath.Join(f.d.sessionsDir(), "a", "oa", "local_one.json")
	write(t, entry, `{"cliSessionId":"c1","title":"One"}`)
	quitApp = func() error {
		mark := strings.Replace(wholeCutMark, "1500", strconv.FormatInt(time.Now().UnixMilli()+1000, 10), 1)
		write(t, entry, `{"cliSessionId":"c1","title":"One",`+mark+`}`)
		return nil
	}
	f.keep = func(chats []cutChat) []bool { return make([]bool, len(chats)) }
	if err := s.switchTo("a", byHand); err != nil {
		t.Fatal(err)
	}
	if got := entryKeys(t, entry); len(f.asked) != 1 || !reflect.DeepEqual(got, []string{"cliSessionId", "title", "quitCutOthersTurn", "stoppedTasks"}) {
		t.Fatalf("asked %d, entry keys %v; want the mark gone and the notes kept", len(f.asked), got)
	}
}
