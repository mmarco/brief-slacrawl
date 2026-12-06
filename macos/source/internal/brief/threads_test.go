package brief

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// formLog records the forms of overridden methods.
type formLog struct {
	mu    sync.Mutex
	forms map[string][]url.Values
}

func (l *formLog) add(method string, form url.Values) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.forms == nil {
		l.forms = map[string][]url.Values{}
	}
	l.forms[method] = append(l.forms[method], form)
}

func (l *formLog) of(method string) []url.Values {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]url.Values(nil), l.forms[method]...)
}

// newFakeSlackWith answers the methods override handles (returning true) and
// falls back to the shared fake for everything else.
func newFakeSlackWith(t *testing.T, override func(method string, form url.Values, w http.ResponseWriter) bool) (*fakeSlack, *formLog) {
	t.Helper()
	f := &fakeSlack{}
	log := &formLog{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		method := strings.TrimPrefix(r.URL.Path, "/api/")
		if r.Form.Get("token") == "xoxc-good" && override(method, r.Form, w) {
			f.mu.Lock()
			f.methods = append(f.methods, method)
			f.mu.Unlock()
			log.add(method, r.Form)
			return
		}
		log.add(method, r.Form)
		f.serve(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f, log
}

// dbBytes returns the store file and its WAL, to prove a string was never written.
func dbBytes(t *testing.T, path string) []byte {
	t.Helper()
	var all []byte
	for _, p := range []string{path, path + "-wal"} {
		if b, err := os.ReadFile(p); err == nil {
			all = append(all, b...)
		}
	}
	return all
}

// followedView serves 25 followed threads, newest reply first, ten per page
// below current_ts, each with a latest_replies body that must never be stored.
func followedView(n int) func(string, url.Values, http.ResponseWriter) bool {
	latest := func(i int) string { return fmt.Sprintf("17000%05d.000100", 90000-i*100) }
	return func(method string, form url.Values, w http.ResponseWriter) bool {
		if method != "subscriptions.thread.getView" {
			return false
		}
		current := form.Get("current_ts")
		var page []string
		more := false
		for i := 0; i < n; i++ {
			if !tsLess(latest(i), current) {
				continue
			}
			if len(page) == 10 {
				more = true
				break
			}
			page = append(page, fmt.Sprintf(`{"root_msg":{"channel":"C1","ts":"16000%05d.000100","thread_ts":"16000%05d.000100","latest_reply":%q,"last_read":"16000%05d.000100","reply_count":%d,"subscribed":true,"text":"ROOT SECRET TEXT"},
"latest_replies":[{"channel":"C1","ts":%q,"thread_ts":"16000%05d.000100","text":"REPLY SECRET TEXT","user":"U1ANA"}]}`,
				i, i, latest(i), i, i+1, latest(i), i))
		}
		fmt.Fprintf(w, `{"ok":true,"threads":[%s],"has_more":%v,"max_ts":%q,"new_threads_count":0,"total_unread_replies":0}`, strings.Join(page, ","), more, current)
		return true
	}
}

func TestBriefThreadsPagesToTheEndAndStoresNoText(t *testing.T) {
	f, log := newFakeSlackWith(t, followedView(25))
	dbPath := filepath.Join(t.TempDir(), "slacrawl.db")
	res := runBrief(t, f, "xoxc-good", "threads", "--db", dbPath)
	if res.err != nil || last(res)["event"] != "done" {
		t.Fatalf("threads: %v %v", res.err, res.events)
	}
	got := last(res)["threads"].(map[string]any)
	if got["pages"] != float64(3) || got["threads"] != float64(25) || got["reached"] != true {
		t.Fatalf("result = %v", got)
	}
	if got["newest_latest_reply"] != "1700090000.000100" {
		t.Fatalf("newest = %v", got["newest_latest_reply"])
	}
	forms := log.of("subscriptions.thread.getView")
	for i := 1; i < len(forms); i++ {
		if !tsLess(forms[i].Get("current_ts"), forms[i-1].Get("current_ts")) {
			t.Fatalf("current_ts did not move back: %v", forms)
		}
	}
	// The second page starts at the oldest latest_reply of the first.
	if forms[1].Get("current_ts") != "1700089100.000100" {
		t.Fatalf("page 2 current_ts = %s", forms[1].Get("current_ts"))
	}
	db := openDB(t, dbPath)
	if n := count(t, db, `select count(*) from brief_threads where subscribed = 1 and latest_reply <> '' and last_read <> ''`); n != 25 {
		t.Fatalf("rows = %d", n)
	}
	if n := count(t, db, `select reply_count from brief_threads where thread_ts = '1600000003.000100'`); n != 4 {
		t.Fatalf("reply_count = %d", n)
	}
	if n := count(t, db, `select version from brief_ext`); n != ExtVersion {
		t.Fatalf("ext version = %d", n)
	}
	_ = db.Close()
	if bytes.Contains(dbBytes(t, dbPath), []byte("SECRET TEXT")) {
		t.Fatal("message text reached the store")
	}
}

func TestBriefThreadsStopsAtUntilAndAtThePageCap(t *testing.T) {
	f, _ := newFakeSlackWith(t, followedView(25))
	dbPath := filepath.Join(t.TempDir(), "slacrawl.db")
	// Thread 12 (on page 2) is at the mark: the walk stops after page 2.
	res := runBrief(t, f, "xoxc-good", "threads", "--db", dbPath, "--until-ts", "1700088800.000100")
	got := last(res)["threads"].(map[string]any)
	if res.err != nil || got["pages"] != float64(2) || got["reached"] != true {
		t.Fatalf("until: %v %v", res.err, res.events)
	}
	res = runBrief(t, f, "xoxc-good", "threads", "--db", dbPath, "--max-pages", "1")
	got = last(res)["threads"].(map[string]any)
	if res.err != nil || got["pages"] != float64(1) || got["reached"] != false {
		t.Fatalf("cap: %v %v", res.err, res.events)
	}
	bad := runBrief(t, f, "xoxc-good", "threads", "--db", dbPath, "--until-ts", "yesterday")
	if last(bad)["code"] != CodeUsage {
		t.Fatalf("bad until: %v", bad.events)
	}
}

func TestBriefRepliesReadsNamedThreadsFromSince(t *testing.T) {
	f, log := newFakeSlackWith(t, func(method string, form url.Values, w http.ResponseWriter) bool {
		if method == "conversations.replies" && form.Get("ts") == "1700000999.000100" {
			_, _ = io.WriteString(w, `{"ok":false,"error":"thread_not_found"}`)
			return true
		}
		return false
	})
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "slacrawl.db")
	threads := filepath.Join(dir, "threads.json")
	_ = os.WriteFile(threads, []byte(`[{"conversation":"C1","thread_ts":"1700000100.000100","since":"1700000150.000000"},
{"conversation":"C1","thread_ts":"1700000999.000100","since":""},
{"conversation":"C404","thread_ts":"1700000100.000100","since":""}]`), 0o600)
	res := runBrief(t, f, "xoxc-good", "replies", "--db", dbPath, "--threads-file", threads)
	if res.err != nil || last(res)["event"] != "done" {
		t.Fatalf("replies: %v %v", res.err, res.events)
	}
	got := last(res)["replies"].(map[string]any)
	if got["threads"] != float64(1) || got["unavailable"] != float64(2) || got["messages"] != float64(2) {
		t.Fatalf("result = %v", got)
	}
	unavailable := 0
	for _, ev := range res.events {
		if ev["phase"] == "thread" && ev["unavailable"] == true {
			unavailable++
		}
	}
	if unavailable != 2 {
		t.Fatalf("unavailable events = %d", unavailable)
	}
	var first url.Values
	for _, form := range log.of("conversations.replies") {
		if form.Get("ts") == "1700000100.000100" {
			first = form
		}
	}
	if first.Get("oldest") != "1700000150.000000" || first.Get("inclusive") != "1" {
		t.Fatalf("oldest/inclusive = %q %q", first.Get("oldest"), first.Get("inclusive"))
	}
	for _, m := range f.seen() {
		if m == "conversations.history" || m == "conversations.list" || m == "users.list" {
			t.Fatalf("unexpected method %s", m)
		}
	}
	if n := len(log.of("conversations.info")); n != 2 {
		t.Fatalf("conversations.info calls = %d, want one per unknown conversation", n)
	}
	db := openDB(t, dbPath)
	if n := count(t, db, `select count(*) from messages where channel_id='C1' and thread_ts='1700000100.000100'`); n != 2 {
		t.Fatalf("thread messages = %d", n)
	}
	if n := count(t, db, `select count(*) from channels where id='C1'`); n != 1 {
		t.Fatal("conversation not resolved")
	}
	if n := count(t, db, `select count(*) from users where id in ('U1ANA','U0SELF')`); n != 2 {
		t.Fatalf("users seen = %d", n)
	}
}

func TestBriefRepliesRefusesBadFiles(t *testing.T) {
	f := newFakeSlack(t)
	dir := t.TempDir()
	threads := filepath.Join(dir, "threads.json")
	_ = os.WriteFile(threads, []byte(`[{"conversation":"C1","thread_ts":"soon"}]`), 0o600)
	res := runBrief(t, f, "xoxc-good", "replies", "--db", filepath.Join(dir, "x.db"), "--threads-file", threads)
	if last(res)["code"] != CodeUsage {
		t.Fatalf("bad thread_ts: %v", res.events)
	}
	if len(f.seen()) != 0 {
		t.Fatalf("a request was made: %v", f.seen())
	}
}

const sweepAfter = "1700000500.000000"

func sweepHit(channel, ts, threadTS string) string {
	link := "https://acme.slack.com/archives/" + channel + "/p" + strings.ReplaceAll(ts, ".", "")
	if threadTS != "" {
		link += "?thread_ts=" + threadTS + "&cid=" + channel
	}
	return fmt.Sprintf(`{"ts":%q,"channel":{"id":%q,"name":"x"},"permalink":%q,"text":"SWEEP SECRET TEXT","user":"U1ANA","files":[{"name":"secret.png"}]}`, ts, channel, link)
}

func sweepServer(method string, form url.Values, w http.ResponseWriter) bool {
	if method != "search.messages" {
		return false
	}
	q := form.Get("query")
	page := form.Get("page")
	write := func(pages int, hits ...string) {
		fmt.Fprintf(w, `{"ok":true,"query":%q,"messages":{"total":%d,"matches":[%s],"paging":{"count":100,"page":%s,"pages":%d}}}`, q, len(hits), strings.Join(hits, ","), page, pages)
	}
	switch {
	case strings.Contains(q, "in:<#C1>"):
		// A reply, its parent, another conversation's reply, then an old hit:
		// the walk stops on page 1 although Slack has 3.
		write(3, sweepHit("C1", "1700000700.000100", "1700000100.000100"), sweepHit("C1", "1700000600.000100", ""),
			sweepHit("C2", "1700000650.000100", "1700000100.000100"), sweepHit("C1", "1700000400.000100", "1700000100.000100"))
	case strings.Contains(q, "in:<@U1ANA>"):
		write(1, sweepHit("D1", "1700000800.000100", "1700000300.000100"))
	case strings.Contains(q, "in:<#G1>"):
		// Slack ignored the scope: only other conversations' hits.
		write(1, sweepHit("C2", "1700000900.000100", "1700000100.000100"))
	case strings.Contains(q, "in:<#C9>"):
		write(10, sweepHit("C9", "17000010"+page+"0.000100", "1700000100.000100"))
	case strings.Contains(q, "in:<#C8>"):
		_, _ = io.WriteString(w, `{"ok":false,"error":"invalid_query"}`)
	default:
		write(1)
	}
	return true
}

func TestBriefSweepScopesPerConversationAndKeepsOnlyKeys(t *testing.T) {
	f, log := newFakeSlackWith(t, sweepServer)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "slacrawl.db")
	if res := runBrief(t, f, "xoxc-good", "boot", "--db", dbPath); res.err != nil {
		t.Fatal(res.err, res.events)
	}
	convs := filepath.Join(dir, "sweep.json")
	_ = os.WriteFile(convs, []byte(`[{"conversation":"C1","after_ts":"`+sweepAfter+`"},{"conversation":"D1","after_ts":"`+sweepAfter+`"},
{"conversation":"G1","after_ts":"`+sweepAfter+`"},{"conversation":"DX","after_ts":"`+sweepAfter+`"},
{"conversation":"C9","after_ts":"`+sweepAfter+`"},{"conversation":"C8","after_ts":"`+sweepAfter+`"}]`), 0o600)
	res := runBrief(t, f, "xoxc-good", "sweep", "--db", dbPath, "--conversations-file", convs, "--max-pages", "2")
	if res.err != nil || last(res)["event"] != "done" {
		t.Fatalf("sweep: %v %v", res.err, res.events)
	}
	got := last(res)["sweep"].(map[string]any)
	if got["conversations"] != float64(6) || got["ok"] != float64(3) || got["unsupported"] != float64(2) || got["errors"] != float64(1) || got["hits"] != float64(4) {
		t.Fatalf("result = %v", got)
	}
	var queries []string
	for _, form := range log.of("search.messages") {
		q := form.Get("query")
		queries = append(queries, q)
		if !strings.HasPrefix(q, "is:thread in:<") || !strings.HasSuffix(q, " after:2023-11-13") {
			t.Fatalf("query = %q", q)
		}
		if form.Get("sort") != "timestamp" || form.Get("sort_dir") != "desc" {
			t.Fatalf("sort = %v", form)
		}
	}
	sort.Strings(queries)
	// C1 once (stopped by an old hit), C8 once, C9 twice (page cap), D1 once, G1 once; DX never.
	if len(queries) != 6 {
		t.Fatalf("queries = %v", queries)
	}
	db := openDB(t, dbPath)
	state := func(id string) (string, string, int) {
		var status, code string
		var pages int
		if err := db.QueryRow(`select status, error_code, pages from brief_sweep_state where conversation_id = ?`, id).Scan(&status, &code, &pages); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		return status, code, pages
	}
	for id, want := range map[string][3]any{
		"C1": {"ok", "", 1}, "D1": {"ok", "", 1}, "G1": {"unsupported", "scope-ignored", 1},
		"DX": {"unsupported", "kind-unknown", 0}, "C9": {"ok", "", 2}, "C8": {"error", "invalid_query", 0},
	} {
		s, c, p := state(id)
		if s != want[0] || c != want[1] || p != want[2] {
			t.Fatalf("%s state = %s %s %d, want %v", id, s, c, p, want)
		}
	}
	// Only replies of the requested conversation newer than after_ts.
	if n := count(t, db, `select count(*) from brief_sweep_hits where conversation_id='C1' and reply_ts='1700000700.000100' and thread_ts='1700000100.000100'`); n != 1 {
		t.Fatal("C1 reply missing")
	}
	if n := count(t, db, `select count(*) from brief_sweep_hits where conversation_id='C1'`); n != 1 {
		t.Fatal("a parent, an old reply or another conversation's hit was kept")
	}
	if n := count(t, db, `select count(*) from brief_sweep_hits where conversation_id in ('C2','G1')`); n != 0 {
		t.Fatal("another conversation's hit was kept")
	}
	if n := count(t, db, `select count(*) from brief_sweep_hits where conversation_id='C9'`); n != 2 {
		t.Fatal("C9 should have one hit per page")
	}
	if n := count(t, db, `select count(*) from brief_sweep_state where conversation_id='C1' and newest_hit_ts='1700000700.000100'`); n != 1 {
		t.Fatal("newest hit not recorded")
	}
	if n := count(t, db, `select count(*) from pragma_table_info('brief_sweep_hits')`); n != 4 {
		t.Fatalf("brief_sweep_hits has %d columns; it keeps only keys and seen_at", n)
	}
	_ = db.Close()
	b := dbBytes(t, dbPath)
	if bytes.Contains(b, []byte("SWEEP SECRET")) || bytes.Contains(b, []byte("secret.png")) {
		t.Fatal("search text or files reached the store")
	}
}

func TestBriefSweepDMWithoutUserIsUnsupported(t *testing.T) {
	f, log := newFakeSlackWith(t, sweepServer)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "slacrawl.db")
	convs := filepath.Join(dir, "sweep.json")
	_ = os.WriteFile(convs, []byte(`[{"conversation":"D7","after_ts":""}]`), 0o600)
	// D7 is in no catalog and no channels row: its kind is unknown.
	res := runBrief(t, f, "xoxc-good", "sweep", "--db", dbPath, "--conversations-file", convs)
	got := last(res)["sweep"].(map[string]any)
	if res.err != nil || got["unsupported"] != float64(1) || len(log.of("search.messages")) != 0 {
		t.Fatalf("sweep: %v %v", res.err, res.events)
	}
	db := openDB(t, dbPath)
	_, _ = db.Exec(`insert into brief_catalog (conversation_id, kind, user_id, updated_at) values ('D7','im','','x')`)
	_ = db.Close()
	res = runBrief(t, f, "xoxc-good", "sweep", "--db", dbPath, "--conversations-file", convs)
	db = openDB(t, dbPath)
	var code string
	_ = db.QueryRow(`select error_code from brief_sweep_state where conversation_id='D7'`).Scan(&code)
	if code != "dm-user-unknown" {
		t.Fatalf("code = %q (%v)", code, res.events)
	}
}
