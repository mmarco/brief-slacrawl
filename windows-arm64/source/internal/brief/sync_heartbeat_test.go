package brief

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// bigChannel is CBIG: 15 top-level messages over 3 history pages of 5, every
// third one a thread parent with 2 replies (replies newer than every parent).
func bigChannel() func(string, url.Values, http.ResponseWriter) bool {
	ts := func(i int) string { return fmt.Sprintf("17000%02d000.000100", 50-i) } // newest first
	return func(method string, form url.Values, w http.ResponseWriter) bool {
		switch method {
		case "conversations.info":
			if form.Get("channel") != "CBIG" {
				return false
			}
			fmt.Fprint(w, `{"ok":true,"channel":{"id":"CBIG","name":"big","is_channel":true,"is_member":true}}`)
			return true
		case "conversations.history":
			if form.Get("channel") != "CBIG" {
				return false
			}
			latest, oldest := form.Get("latest"), form.Get("oldest")
			var all []int
			for i := 0; i < 15; i++ {
				t := ts(i)
				if latest != "" && !tsLess(t, latest) {
					continue
				}
				if oldest != "" && !tsLess(oldest, t) {
					continue
				}
				all = append(all, i)
			}
			start := 0
			if c := form.Get("cursor"); c != "" {
				_, _ = fmt.Sscanf(c, "at%d", &start)
			}
			end := min(start+5, len(all))
			var msgs []string
			for _, i := range all[start:end] {
				if i%3 == 0 {
					msgs = append(msgs, fmt.Sprintf(`{"type":"message","user":"U1ANA","text":"parent %d","ts":%q,"thread_ts":%q,"reply_count":2,"latest_reply":"1700099000.000100"}`, i, ts(i), ts(i)))
				} else {
					msgs = append(msgs, fmt.Sprintf(`{"type":"message","user":"U2DEV","text":"msg %d","ts":%q}`, i, ts(i)))
				}
			}
			next := ""
			if end < len(all) {
				next = fmt.Sprintf("at%d", end)
			}
			fmt.Fprintf(w, `{"ok":true,"has_more":%v,"messages":[%s],"response_metadata":{"next_cursor":%q}}`, next != "", strings.Join(msgs, ","), next)
			return true
		case "conversations.replies":
			if form.Get("channel") != "CBIG" {
				return false
			}
			parent := form.Get("ts")
			fmt.Fprintf(w, `{"ok":true,"has_more":false,"messages":[{"type":"message","user":"U1ANA","text":"parent","ts":%q,"thread_ts":%q,"reply_count":2},
{"type":"message","user":"U2DEV","text":"r1","ts":"1700098000.%s","thread_ts":%q,"parent_user_id":"U1ANA"},
{"type":"message","user":"U0SELF","text":"r2","ts":"1700099000.%s","thread_ts":%q,"parent_user_id":"U1ANA"}]}`,
				parent, parent, parent[3:9], parent, parent[3:9], parent)
			return true
		}
		return false
	}
}

func pageEvents(res runResult, conversation string) []float64 {
	var out []float64
	for _, ev := range res.events {
		if ev["event"] == "progress" && ev["phase"] == "page" && ev["conversation_id"] == conversation {
			out = append(out, ev["messages"].(float64))
		}
	}
	return out
}

func writeConversations(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "conversations.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBriefSyncEmitsAPageEventPerSlackRequest(t *testing.T) {
	f, log := newFakeSlackWith(t, bigChannel())
	dbPath := filepath.Join(t.TempDir(), "slacrawl.db")
	convs := writeConversations(t, `[{"id":"CBIG","since":"1690000000.000000"}]`)
	res := runBrief(t, f, "xoxc-good", "sync", "--db", dbPath, "--conversations-file", convs)
	if res.err != nil || last(res)["event"] != "done" {
		t.Fatalf("sync: %v %v", res.err, res.events)
	}
	history, replies := len(log.of("conversations.history")), len(log.of("conversations.replies"))
	if history < 3 || replies < 5 {
		t.Fatalf("fake walk too small: history=%d replies=%d", history, replies)
	}
	pages := pageEvents(res, "CBIG")
	if len(pages) != history+replies {
		t.Fatalf("page events = %d, Slack history+replies requests = %d", len(pages), history+replies)
	}
	for i := 1; i < len(pages); i++ {
		if pages[i] < pages[i-1] {
			t.Fatalf("messages went down: %v", pages)
		}
	}
	db := openDB(t, dbPath)
	// messages counts writes: 15 history messages, then each thread's parent
	// (re-written) and its 2 replies.
	if pages[len(pages)-1] != float64(15+3*replies) {
		t.Fatalf("last page event says %v messages, want %d", pages[len(pages)-1], 15+3*replies)
	}
	if total := count(t, db, `select count(*) from messages where channel_id = 'CBIG'`); total != 15+2*replies {
		t.Fatalf("store has %d messages", total)
	}
	// The existing events keep their shapes.
	conv := false
	for _, ev := range res.events {
		if ev["phase"] == "conversation" && ev["conversation_id"] == "CBIG" && ev["done"] == float64(1) && ev["total"] == float64(1) {
			conv = true
		}
	}
	if !conv || last(res)["conversations"] != float64(1) {
		t.Fatalf("conversation/done events changed: %v", res.events)
	}
}

func TestBriefSyncUntilBoundsTheHistoryWalk(t *testing.T) {
	f, log := newFakeSlackWith(t, bigChannel())
	dbPath := filepath.Join(t.TempDir(), "slacrawl.db")
	until := "1700043000.000100" // message 7: messages 0..7 are at or above it
	convs := writeConversations(t, `[{"id":"CBIG","since":"1690000000.000000","until":"`+until+`"}]`)
	res := runBrief(t, f, "xoxc-good", "sync", "--db", dbPath, "--conversations-file", convs)
	if res.err != nil || last(res)["event"] != "done" {
		t.Fatalf("sync: %v %v", res.err, res.events)
	}
	forms := log.of("conversations.history")
	if forms[0].Get("latest") != until || forms[0].Get("inclusive") != "0" {
		t.Fatalf("first history request latest=%q inclusive=%q", forms[0].Get("latest"), forms[0].Get("inclusive"))
	}
	db := openDB(t, dbPath)
	if n := count(t, db, `select count(*) from messages where channel_id = 'CBIG' and (thread_ts is null or thread_ts = '' or thread_ts = ts) and ts >= ?`, until); n != 0 {
		t.Fatalf("%d top-level messages at or above until were written", n)
	}
	if n := count(t, db, `select count(*) from messages where channel_id = 'CBIG' and (thread_ts is null or thread_ts = '' or thread_ts = ts)`); n != 7 {
		t.Fatalf("top-level messages below until = %d, want 7", n)
	}
	// Threads of the parents walked are read whole.
	if n := count(t, db, `select count(*) from messages where channel_id = 'CBIG' and thread_ts <> ts and thread_ts <> ''`); n != 4 {
		t.Fatalf("replies = %d, want 2 threads × 2", n)
	}
}

func TestBriefSyncWithoutUntilIsUnchanged(t *testing.T) {
	f, log := newFakeSlackWith(t, bigChannel())
	dbPath := filepath.Join(t.TempDir(), "slacrawl.db")
	convs := writeConversations(t, `[{"id":"CBIG","since":"1690000000.000000"}]`)
	if res := runBrief(t, f, "xoxc-good", "sync", "--db", dbPath, "--conversations-file", convs); res.err != nil {
		t.Fatal(res.err, res.events)
	}
	first := log.of("conversations.history")[0]
	if !tsLess("1700099000.000100", first.Get("latest")) {
		t.Fatalf("latest without until = %q, want the walk's horizon (now)", first.Get("latest"))
	}
	db := openDB(t, dbPath)
	if n := count(t, db, `select count(*) from messages where channel_id = 'CBIG' and (thread_ts is null or thread_ts = '' or thread_ts = ts)`); n != 15 {
		t.Fatalf("top-level messages = %d", n)
	}
}

func TestBriefSyncRefusesABadUntil(t *testing.T) {
	f, log := newFakeSlackWith(t, bigChannel())
	convs := writeConversations(t, `[{"id":"CBIG","since":"","until":"tomorrow"}]`)
	res := runBrief(t, f, "xoxc-good", "sync", "--db", filepath.Join(t.TempDir(), "x.db"), "--conversations-file", convs)
	if last(res)["code"] != CodeUsage {
		t.Fatalf("bad until: %v", res.events)
	}
	if len(log.of("auth.test")) != 0 || len(log.of("conversations.history")) != 0 {
		t.Fatal("a request was made before validation")
	}
}

func TestBriefRepliesEmitsAPageEventPerRequest(t *testing.T) {
	f, log := newFakeSlackWith(t, bigChannel())
	dir := t.TempDir()
	threads := filepath.Join(dir, "threads.json")
	_ = os.WriteFile(threads, []byte(`[{"conversation":"CBIG","thread_ts":"1700050000.000100","since":""},{"conversation":"CBIG","thread_ts":"1700047000.000100","since":""}]`), 0o600)
	res := runBrief(t, f, "xoxc-good", "replies", "--db", filepath.Join(dir, "slacrawl.db"), "--threads-file", threads)
	if res.err != nil {
		t.Fatal(res.err, res.events)
	}
	pages := pageEvents(res, "CBIG")
	if len(pages) != len(log.of("conversations.replies")) || len(pages) != 2 || pages[1] != 6 {
		t.Fatalf("page events = %v, replies requests = %d", pages, len(log.of("conversations.replies")))
	}
}
