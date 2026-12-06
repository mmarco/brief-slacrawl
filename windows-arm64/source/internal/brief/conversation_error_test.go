package brief

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// refusingSlack answers one conversation's own requests with a Slack error,
// as an Enterprise Grid workspace does for a conversation the user may not
// read (restricted_action, team_access_not_granted, ekm_access_denied, …).
//
//	CBAD     conversations.history answers historyCode
//	CINFO    conversations.info answers infoCode
//	CTHREAD  history holds one thread parent; its conversations.replies answers repliesCode
//
// Everything else falls back to the shared fake (C1, D1, G1) and bigChannel (CBIG).
func refusingSlack(historyCode, infoCode, repliesCode string) func(string, url.Values, http.ResponseWriter) bool {
	big := bigChannel()
	return func(method string, form url.Values, w http.ResponseWriter) bool {
		channel := form.Get("channel")
		switch {
		case method == "conversations.info" && channel == "CINFO":
			fmt.Fprintf(w, `{"ok":false,"error":%q}`, infoCode)
			return true
		case method == "conversations.info" && (channel == "CBAD" || channel == "CTHREAD"):
			fmt.Fprintf(w, `{"ok":true,"channel":{"id":%q,"name":"x","is_channel":true,"is_member":true}}`, channel)
			return true
		case method == "conversations.history" && channel == "CBAD":
			fmt.Fprintf(w, `{"ok":false,"error":%q}`, historyCode)
			return true
		case method == "conversations.history" && channel == "CTHREAD":
			_, _ = fmt.Fprint(w, `{"ok":true,"has_more":false,"messages":[{"type":"message","user":"U1ANA","text":"parent","ts":"1700000700.000100","thread_ts":"1700000700.000100","reply_count":1}]}`)
			return true
		case method == "conversations.replies" && channel == "CTHREAD":
			fmt.Fprintf(w, `{"ok":false,"error":%q}`, repliesCode)
			return true
		case method == "conversations.replies" && channel == "CBIG" && form.Get("ts") == "1700050000.000100":
			fmt.Fprintf(w, `{"ok":false,"error":%q}`, repliesCode)
			return true
		}
		return big(method, form, w)
	}
}

func eventsNamed(res runResult, name string) []map[string]any {
	var out []map[string]any
	for _, ev := range res.events {
		if ev["event"] == name {
			out = append(out, ev)
		}
	}
	return out
}

func conversationDone(res runResult, id string) bool {
	for _, ev := range res.events {
		if ev["event"] == "progress" && ev["phase"] == "conversation" && ev["conversation_id"] == id && ev["unavailable"] == nil {
			return true
		}
	}
	return false
}

// Value: protects=one conversation Slack refuses (history or conversations.info) no longer ends the walk, so the conversations after it in Brief's stable plan order are walked, and (0.2.4) a refused thread inside a walk is a thread_error while its conversation finishes; fails_when=SyncNamed returns the per-conversation Slack error instead of reporting it and going on, a refused thread still ends its conversation's walk as a conversation_error, or the event is missing, renamed or carries more than ids and the code; why_new=P1 TODO "one refused conversation blocks every later check" (2026-10-04 /ship adversarial review), and the 2026-10-05 review finding that a refused thread ended its conversation's walk; seam=none
func TestBriefSyncContinuesPastConversationError(t *testing.T) {
	f, _ := newFakeSlackWith(t, refusingSlack("restricted_action", "team_access_not_granted", "ekm_access_denied"))
	dbPath := filepath.Join(t.TempDir(), "slacrawl.db")
	convs := writeConversations(t, `[{"id":"CBAD","since":""},{"id":"CINFO","since":""},{"id":"CTHREAD","since":""},{"id":"C1","since":"1690000000.000000"},{"id":"D1","since":""}]`)
	res := runBrief(t, f, "xoxc-good", "sync", "--db", dbPath, "--conversations-file", convs)
	if res.err != nil || last(res)["event"] != "done" {
		t.Fatalf("sync: %v %v", res.err, res.events)
	}
	want := map[string]string{"CBAD": "restricted_action", "CINFO": "team_access_not_granted"}
	errs := eventsNamed(res, "conversation_error")
	if len(errs) != len(want) {
		t.Fatalf("conversation_error events = %v", errs)
	}
	for i, ev := range errs {
		id, _ := ev["conversation_id"].(string)
		if want[id] != ev["code"] || ev["done"] != float64(i+1) || ev["total"] != float64(5) {
			t.Fatalf("conversation_error %d = %v", i, ev)
		}
		for k := range ev {
			if k != "event" && k != "conversation_id" && k != "code" && k != "done" && k != "total" {
				t.Fatalf("conversation_error carries %q: %v", k, ev)
			}
		}
		if conversationDone(res, id) {
			t.Fatalf("%s was refused and reported done too", id)
		}
	}
	if !conversationDone(res, "C1") || !conversationDone(res, "D1") {
		t.Fatalf("the conversations after the refused ones were not walked: %v", res.events)
	}
	// CTHREAD's one thread was refused: a thread_error, and the conversation's walk finished.
	threadErrs := eventsNamed(res, "thread_error")
	if len(threadErrs) != 1 || threadErrs[0]["conversation_id"] != "CTHREAD" || threadErrs[0]["thread_ts"] != "1700000700.000100" ||
		threadErrs[0]["code"] != "ekm_access_denied" || threadErrs[0]["done"] != float64(2) || threadErrs[0]["total"] != float64(5) {
		t.Fatalf("thread_error events = %v", threadErrs)
	}
	if !conversationDone(res, "CTHREAD") {
		t.Fatalf("CTHREAD's walk did not finish past its refused thread: %v", res.events)
	}
	db := openDB(t, dbPath)
	if n := count(t, db, `select count(*) from messages where channel_id in ('C1','D1')`); n < 4 {
		t.Fatalf("messages after the refused conversations = %d", n)
	}
	// The refused thread's parent page was committed before the refusal.
	if n := count(t, db, `select count(*) from messages where channel_id = 'CTHREAD'`); n != 1 {
		t.Fatalf("CTHREAD messages = %d", n)
	}
	if last(res)["conversations"] != float64(5) {
		t.Fatalf("done = %v", last(res))
	}
}

// Value: protects=a thread Slack refuses in `replies` is reported and the other threads are still read, with the done event counting it; fails_when=SyncThreadReplies returns the per-thread Slack error, or thread_error lacks the conversation, thread ts or code; why_new=P1 TODO "one refused conversation blocks every later check" (the replies turn had the same abort); seam=none
func TestBriefRepliesContinuesPastThreadError(t *testing.T) {
	f, log := newFakeSlackWith(t, refusingSlack("", "team_access_not_granted", "restricted_action"))
	dir := t.TempDir()
	threads := filepath.Join(dir, "threads.json")
	_ = os.WriteFile(threads, []byte(`[{"conversation":"CBIG","thread_ts":"1700050000.000100","since":""},{"conversation":"CINFO","thread_ts":"1700000001.000100","since":""},{"conversation":"CINFO","thread_ts":"1700000002.000100","since":""},{"conversation":"CBIG","thread_ts":"1700047000.000100","since":""}]`), 0o600)
	res := runBrief(t, f, "xoxc-good", "replies", "--db", filepath.Join(dir, "slacrawl.db"), "--threads-file", threads)
	if res.err != nil || last(res)["event"] != "done" {
		t.Fatalf("replies: %v %v", res.err, res.events)
	}
	errs := eventsNamed(res, "thread_error")
	want := [][3]string{{"CBIG", "1700050000.000100", "restricted_action"}, {"CINFO", "1700000001.000100", "team_access_not_granted"}, {"CINFO", "1700000002.000100", "team_access_not_granted"}}
	if len(errs) != len(want) {
		t.Fatalf("thread_error events = %v", errs)
	}
	for i, ev := range errs {
		if ev["conversation_id"] != want[i][0] || ev["thread_ts"] != want[i][1] || ev["code"] != want[i][2] {
			t.Fatalf("thread_error %d = %v", i, ev)
		}
	}
	// conversations.info is asked once for the refused conversation, not once per thread.
	infos := 0
	for _, form := range log.of("conversations.info") {
		if form.Get("channel") == "CINFO" {
			infos++
		}
	}
	if infos != 1 {
		t.Fatalf("conversations.info for CINFO = %d", infos)
	}
	replies := last(res)["replies"].(map[string]any)
	if replies["threads"] != float64(1) || replies["failed"] != float64(3) || replies["unavailable"] != float64(0) {
		t.Fatalf("done replies = %v", replies)
	}
	// The thread after the refused ones was read.
	if pages := pageEvents(res, "CBIG"); len(pages) == 0 {
		t.Fatalf("the later thread was not read: %v", res.events)
	}
}

// Value: protects=errors about the session, Slack itself or the pace still end the whole run with their own code and exit status, and never become a per-conversation event that would put every conversation into Brief's backoff; fails_when=conversationErrorCode treats a run-level Slack code (account_inactive, internal_error) or a non-Slack error (rate pause) as a conversation's own refusal; why_new=P1 TODO "one refused conversation blocks every later check" (the run-level boundary is new); seam=none
func TestBriefSyncRunLevelErrorsStillAbort(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		status     int
	}{
		{"account_inactive", CodeInvalidAuth, 3},
		{"token_revoked", CodeInvalidAuth, 3},
		{"internal_error", CodeFailed, 1},
		{"ratelimited", CodeFailed, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, log := newFakeSlackWith(t, refusingSlack(tc.name, "channel_not_found", "x"))
			convs := writeConversations(t, `[{"id":"CBAD","since":""},{"id":"C1","since":""}]`)
			res := runBrief(t, f, "xoxc-good", "sync", "--db", filepath.Join(t.TempDir(), "s.db"), "--conversations-file", convs)
			var exit *ExitError
			if !errors.As(res.err, &exit) || exit.Status != tc.status || last(res)["code"] != tc.code {
				t.Fatalf("err = %v, events = %v", res.err, res.events)
			}
			if len(eventsNamed(res, "conversation_error")) != 0 {
				t.Fatalf("a run-level error was reported per conversation: %v", res.events)
			}
			for _, form := range log.of("conversations.history") {
				if form.Get("channel") == "C1" {
					t.Fatal("the run went on after a run-level error")
				}
			}
		})
	}
	t.Run("rate-paused", func(t *testing.T) {
		f, log := newFakeSlackWith(t, func(method string, form url.Values, w http.ResponseWriter) bool {
			if method == "conversations.history" && form.Get("channel") == "C1" {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				return true
			}
			return false
		})
		convs := writeConversations(t, `[{"id":"C1","since":""},{"id":"D1","since":""}]`)
		res := runBrief(t, f, "xoxc-good", "sync", "--db", filepath.Join(t.TempDir(), "s.db"), "--conversations-file", convs)
		var exit *ExitError
		if !errors.As(res.err, &exit) || exit.Status != 4 || last(res)["code"] != CodeRatePaused {
			t.Fatalf("err = %v, events = %v", res.err, res.events)
		}
		if len(eventsNamed(res, "conversation_error")) != 0 || len(log.of("conversations.history")) != 2 {
			t.Fatalf("rate pause: %v history=%d", res.events, len(log.of("conversations.history")))
		}
		for _, form := range log.of("conversations.history") {
			if form.Get("channel") == "D1" {
				t.Fatal("the run went on after a rate pause")
			}
		}
	})
}

// Value: protects=the refusal events carry Slack's error code only, never a malformed or unbounded string that could carry text; fails_when=conversationErrorCode accepts a code outside [a-z0-9_.-]{1,64}; why_new=the event is new and reaches Brief's database; seam=none
func TestBriefSyncOddSlackCodesEndTheRun(t *testing.T) {
	f, _ := newFakeSlackWith(t, refusingSlack("Not A Code: "+strings.Repeat("x", 10), "channel_not_found", "x"))
	convs := writeConversations(t, `[{"id":"CBAD","since":""},{"id":"C1","since":""}]`)
	res := runBrief(t, f, "xoxc-good", "sync", "--db", filepath.Join(t.TempDir(), "s.db"), "--conversations-file", convs)
	if res.err == nil || len(eventsNamed(res, "conversation_error")) != 0 {
		t.Fatalf("an odd code was reported as a conversation's refusal: %v", res.events)
	}
}

// Value: protects=a thread Slack refuses inside a conversation's history walk (0.2.4) is reported as thread_error and skipped, while the walk goes on through the page and the conversation's other threads, the conversation finishes, and the next conversation is walked; fails_when=syncThreadOnce returns the thread's conversation-level Slack error (the conversation becomes conversation_error and its later threads and pages are lost), the event is missing, or it skips the channel's other threads; why_new=2026-10-05 review finding (CRITICAL): one refused thread ended its conversation's walk; seam=none
func TestBriefSyncContinuesPastARefusedThreadInTheWalk(t *testing.T) {
	f, _ := newFakeSlackWith(t, refusingSlack("", "channel_not_found", "ekm_access_denied"))
	dbPath := filepath.Join(t.TempDir(), "slacrawl.db")
	convs := writeConversations(t, `[{"id":"CBIG","since":""},{"id":"C1","since":"1690000000.000000"}]`)
	res := runBrief(t, f, "xoxc-good", "sync", "--db", dbPath, "--conversations-file", convs)
	if res.err != nil || last(res)["event"] != "done" {
		t.Fatalf("sync: %v %v", res.err, res.events)
	}
	if errs := eventsNamed(res, "conversation_error"); len(errs) != 0 {
		t.Fatalf("a refused thread was reported as its conversation's refusal: %v", errs)
	}
	errs := eventsNamed(res, "thread_error")
	if len(errs) != 1 {
		t.Fatalf("thread_error events = %v", errs)
	}
	ev := errs[0]
	if ev["conversation_id"] != "CBIG" || ev["thread_ts"] != "1700050000.000100" || ev["code"] != "ekm_access_denied" || ev["done"] != float64(0) || ev["total"] != float64(2) {
		t.Fatalf("thread_error = %v", ev)
	}
	for k := range ev {
		if k != "event" && k != "conversation_id" && k != "thread_ts" && k != "code" && k != "done" && k != "total" {
			t.Fatalf("thread_error carries %q: %v", k, ev)
		}
	}
	if !conversationDone(res, "CBIG") || !conversationDone(res, "C1") {
		t.Fatalf("the walk did not finish CBIG past its refused thread, or stopped before C1: %v", res.events)
	}
	db := openDB(t, dbPath)
	// Every history page of CBIG (15 messages), the other four threads' replies (two each), none of the refused one's.
	if n := count(t, db, `select count(*) from messages where channel_id = 'CBIG' and (thread_ts = '' or thread_ts = ts)`); n != 15 {
		t.Fatalf("CBIG top-level messages = %d", n)
	}
	if n := count(t, db, `select count(*) from messages where channel_id = 'CBIG' and thread_ts != '' and thread_ts != ts`); n != 8 {
		t.Fatalf("CBIG replies = %d", n)
	}
	if n := count(t, db, `select count(*) from messages where channel_id = 'CBIG' and thread_ts = '1700050000.000100' and ts != thread_ts`); n != 0 {
		t.Fatalf("the refused thread's replies were stored: %d", n)
	}
	if n := count(t, db, `select count(*) from messages where channel_id = 'C1'`); n == 0 {
		t.Fatal("the next conversation was not walked")
	}
}

// Value: protects=a run-level Slack error (the session, Slack itself) answered for a thread's replies inside a walk still ends the whole run with its own code and exit status, never a thread_error; fails_when=the walk's new thread-refusal path treats a run-level code as one thread's refusal and goes on; why_new=the thread path inside the walk is new in 0.2.4; seam=none
func TestBriefSyncRunLevelThreadErrorStillAborts(t *testing.T) {
	for _, tc := range []struct {
		name, code string
		status     int
	}{
		{"account_inactive", CodeInvalidAuth, 3},
		{"internal_error", CodeFailed, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, log := newFakeSlackWith(t, refusingSlack("", "channel_not_found", tc.name))
			convs := writeConversations(t, `[{"id":"CBIG","since":""},{"id":"C1","since":""}]`)
			res := runBrief(t, f, "xoxc-good", "sync", "--db", filepath.Join(t.TempDir(), "s.db"), "--conversations-file", convs)
			var exit *ExitError
			if !errors.As(res.err, &exit) || exit.Status != tc.status || last(res)["code"] != tc.code {
				t.Fatalf("err = %v, events = %v", res.err, res.events)
			}
			if len(eventsNamed(res, "thread_error")) != 0 || len(eventsNamed(res, "conversation_error")) != 0 {
				t.Fatalf("a run-level error was reported per thread or conversation: %v", res.events)
			}
			for _, form := range log.of("conversations.history") {
				if form.Get("channel") == "C1" {
					t.Fatal("the run went on after a run-level error")
				}
			}
		})
	}
}
