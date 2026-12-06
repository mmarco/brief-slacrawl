package brief

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	_ "modernc.org/sqlite"
)

// fakeSlack answers the methods the fork may call, and records each one.
type fakeSlack struct {
	mu      sync.Mutex
	methods []string
	tokens  []string
	cookies []string
	srv     *httptest.Server
}

func newFakeSlack(t *testing.T) *fakeSlack {
	t.Helper()
	f := &fakeSlack{}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

const (
	selfID = "U0SELF"
	teamID = "T0TEAM"
)

func (f *fakeSlack) serve(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/files/") {
		f.mu.Lock()
		f.methods = append(f.methods, "file")
		f.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/gone.png") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, "PNGBYTES")
		return
	}
	_ = r.ParseForm()
	method := strings.TrimPrefix(r.URL.Path, "/api/")
	f.mu.Lock()
	f.methods = append(f.methods, method)
	f.tokens = append(f.tokens, r.Form.Get("token"))
	f.cookies = append(f.cookies, r.Header.Get("Cookie"))
	f.mu.Unlock()
	if r.Form.Get("token") != "xoxc-good" {
		_, _ = io.WriteString(w, `{"ok":false,"error":"invalid_auth"}`)
		return
	}
	file := func(id, name string) string {
		return fmt.Sprintf(`{"id":%q,"name":%q,"mimetype":"image/png","size":8,"url_private":"%s/files/%s/%s","url_private_download":"%s/files/%s/%s"}`, id, name, f.srv.URL, id, name, f.srv.URL, id, name)
	}
	switch method {
	case "auth.test":
		fmt.Fprintf(w, `{"ok":true,"url":"https://acme.slack.com/","team":"Acme","user":"me","team_id":%q,"user_id":%q}`, teamID, selfID)
	case "conversations.info":
		switch r.Form.Get("channel") {
		case "C1":
			_, _ = io.WriteString(w, `{"ok":true,"channel":{"id":"C1","name":"design","is_channel":true,"is_member":true,"num_members":12}}`)
		case "D1":
			_, _ = io.WriteString(w, `{"ok":true,"channel":{"id":"D1","is_im":true,"user":"U1ANA"}}`)
		case "G1":
			_, _ = io.WriteString(w, `{"ok":true,"channel":{"id":"G1","is_mpim":true,"is_group":true,"is_private":true,"name":"mpdm-me--ana--dev-1","members":["U0SELF","U1ANA","U2DEV"]}}`)
		default:
			_, _ = io.WriteString(w, `{"ok":false,"error":"channel_not_found"}`)
		}
	case "conversations.history":
		switch r.Form.Get("channel") {
		case "C1":
			fmt.Fprintf(w, `{"ok":true,"has_more":false,"messages":[
{"type":"message","user":"U1ANA","text":"hi <@U0SELF> see <#C1|design>","ts":"1700000100.000100","thread_ts":"1700000100.000100","reply_count":1,"latest_reply":"1700000200.000100","last_read":"1700000100.000100","subscribed":true,"reactions":[{"name":"tada","users":["U2DEV"],"count":1}]},
{"type":"message","user":"U2DEV","text":"mockup","ts":"1700000050.000100","files":[%s,%s]}]}`, file("F1", "mock.png"), file("F2", "gone.png"))
		case "D1":
			_, _ = io.WriteString(w, `{"ok":true,"has_more":false,"messages":[{"type":"message","user":"U1ANA","text":"lunch?","ts":"1700000300.000100"},{"type":"message","user":"U0SELF","text":"yes","ts":"1700000400.000100","edited":{"user":"U0SELF","ts":"1700000401.000000"}}]}`)
		default:
			_, _ = io.WriteString(w, `{"ok":true,"has_more":false,"messages":[{"type":"message","user":"U2DEV","text":"group hello","ts":"1700000500.000100"}]}`)
		}
	case "conversations.replies":
		_, _ = io.WriteString(w, `{"ok":true,"has_more":false,"messages":[{"type":"message","user":"U1ANA","text":"hi","ts":"1700000100.000100","thread_ts":"1700000100.000100","reply_count":1,"last_read":"1700000100.000100","subscribed":true},{"type":"message","user":"U0SELF","text":"reply","ts":"1700000200.000100","thread_ts":"1700000100.000100","parent_user_id":"U1ANA"}]}`)
	case "users.info":
		id := r.Form.Get("user")
		fmt.Fprintf(w, `{"ok":true,"user":{"id":%q,"team_id":%q,"name":%q,"real_name":"Real %s","profile":{"email":"%s@acme.com","display_name":"d%s"}}}`, id, teamID, strings.ToLower(id), id, strings.ToLower(id), id)
	case "client.counts":
		_, _ = io.WriteString(w, `{"ok":true,"channels":[{"id":"C1","last_read":"1700000100.000100","latest":"1700000100.000100","mention_count":1,"has_unreads":true}],"ims":[{"id":"D1","last_read":"1700000400.000100","latest":"1700000400.000100","mention_count":0,"has_unreads":false}],"mpims":[{"id":"G1","last_read":"0000000000.000000","latest":"1700000500.000100","mention_count":0,"has_unreads":true}]}`)
	case "client.userBoot":
		_, _ = io.WriteString(w, `{"ok":true,"self":{"id":"U0SELF","name":"me"},"team":{"id":"T0TEAM","name":"Acme","domain":"acme","url":"https://acme.slack.com/"},
"channels":[{"id":"C1","name":"design","is_channel":true,"is_member":true},{"id":"C2","name":"random","is_channel":true,"is_member":true},{"id":"G1","name":"mpdm-x","is_mpim":true}],
"ims":[{"id":"D1","is_im":true,"user":"U1ANA"}],"starred":["C1"],"channels_priority":{"C1":0.9,"C2":0.1},
"prefs":{"vip_users":"U1ANA,U9VIP","muted_channels":"C2","all_notifications_prefs":"{\"channels\":{\"C3\":{\"muted\":true}}}"},"has_more_mpdms":false}`)
	case "users.channelSections.list":
		_, _ = io.WriteString(w, `{"ok":true,"channel_sections":[{"channel_section_id":"S1","name":"Projects","type":"standard","emoji":"rocket","channel_ids_page":{"channel_ids":["C1"]}},{"channel_section_id":"S2","name":"","type":"stars","channel_ids_page":{"channel_ids":[]}}]}`)
	case "search.messages":
		_, _ = io.WriteString(w, `{"ok":true,"messages":{"total":2,"matches":[{"ts":"1700000200.000100","channel":{"id":"C1"}},{"ts":"1700000400.000100","channel":{"id":"D1"}}],"paging":{"pages":1}}}`)
	case "auth.signout":
		_, _ = io.WriteString(w, `{"ok":true}`)
	default:
		_, _ = io.WriteString(w, `{"ok":false,"error":"unknown_method"}`)
	}
}

func (f *fakeSlack) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.methods...)
}

type runResult struct {
	events []map[string]any
	err    error
}

func runBrief(t *testing.T, f *fakeSlack, token string, args ...string) runResult {
	t.Helper()
	t.Setenv("SLACK_TOKEN", token)
	t.Setenv("SLACK_COOKIE", "xoxd-cookie")
	var out bytes.Buffer
	full := append([]string{args[0], "--api-url", f.srv.URL + "/api/", "--rpm-history", "6000", "--rpm-files", "6000", "--rpm-search", "6000", "--rpm-meta", "6000"}, args[1:]...)
	err := Run(context.Background(), full, &out, "test")
	var events []map[string]any
	sc := bufio.NewScanner(&out)
	for sc.Scan() {
		var ev map[string]any
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			t.Fatalf("malformed event line %q", sc.Text())
		}
		events = append(events, ev)
	}
	return runResult{events: events, err: err}
}

func last(r runResult) map[string]any { return r.events[len(r.events)-1] }

func openDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func count(t *testing.T, db *sql.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

func TestBriefSyncNamesOnlyGivenConversations(t *testing.T) {
	f := newFakeSlack(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "slacrawl.db")
	convs := filepath.Join(dir, "conversations.json")
	if err := os.WriteFile(convs, []byte(`[{"id":"C1","since":"1690000000.000000"},{"id":"D1","since":""},{"id":"G1","since":""},{"id":"C404","since":""}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	res := runBrief(t, f, "xoxc-good", "sync", "--db", dbPath, "--conversations-file", convs)
	if res.err != nil {
		t.Fatalf("sync failed: %v %v", res.err, res.events)
	}
	if last(res)["event"] != "done" {
		t.Fatalf("last event = %v", last(res))
	}
	unavailable := false
	for _, ev := range res.events {
		if ev["conversation_id"] == "C404" && ev["unavailable"] == true {
			unavailable = true
		}
	}
	if !unavailable {
		t.Fatal("missing conversation was not reported unavailable")
	}
	for _, m := range f.seen() {
		if m == "conversations.list" || m == "users.list" {
			t.Fatalf("listing method %s was called: %v", m, f.seen())
		}
		if _, ok := allowedMethods[m]; !ok && m != "file" {
			t.Fatalf("unexpected method %s", m)
		}
	}
	for _, c := range f.cookies {
		if c != "d=xoxd-cookie" {
			t.Fatalf("cookie = %q", c)
		}
	}
	db := openDB(t, dbPath)
	if n := count(t, db, `select count(*) from messages`); n < 5 {
		t.Fatalf("messages = %d", n)
	}
	if n := count(t, db, `select count(*) from messages where channel_id = 'C1' and thread_ts = '1700000100.000100' and ts = '1700000200.000100'`); n != 1 {
		t.Fatalf("thread reply missing: %d", n)
	}
	if n := count(t, db, `select count(*) from message_files where file_id in ('F1','F2')`); n != 2 {
		t.Fatalf("files = %d", n)
	}
	// Seen users only: Ana, Dev, self. Never a full member list.
	if n := count(t, db, `select count(*) from users`); n != 3 {
		t.Fatalf("users = %d", n)
	}
	var lastRead string
	if err := db.QueryRow(`select json_extract(raw_json,'$.last_read') from messages where channel_id='C1' and ts='1700000100.000100'`).Scan(&lastRead); err != nil || lastRead == "" {
		t.Fatalf("thread parent last_read not kept: %v %q", err, lastRead)
	}
}

func TestBriefBootCountsSuggest(t *testing.T) {
	f := newFakeSlack(t)
	dbPath := filepath.Join(t.TempDir(), "slacrawl.db")
	for _, cmd := range []string{"boot", "counts", "suggest"} {
		res := runBrief(t, f, "xoxc-good", cmd, "--db", dbPath)
		if res.err != nil || last(res)["event"] != "done" {
			t.Fatalf("%s: %v %v", cmd, res.err, res.events)
		}
	}
	db := openDB(t, dbPath)
	if n := count(t, db, `select count(*) from brief_catalog`); n != 4 {
		t.Fatalf("catalog = %d", n)
	}
	if n := count(t, db, `select starred from brief_catalog where conversation_id='C1'`); n != 1 {
		t.Fatal("C1 should be starred")
	}
	if n := count(t, db, `select muted from brief_catalog where conversation_id='C2'`); n != 1 {
		t.Fatal("C2 should be muted")
	}
	var vips string
	_ = db.QueryRow(`select value from brief_prefs where key='vip_users'`).Scan(&vips)
	if vips != `["U1ANA","U9VIP"]` {
		t.Fatalf("vips = %s", vips)
	}
	if n := count(t, db, `select count(*) from brief_section_members where section_id='S1' and conversation_id='C1'`); n != 1 {
		t.Fatal("section member missing")
	}
	if n := count(t, db, `select count(*) from brief_counts`); n != 3 {
		t.Fatalf("counts = %d", n)
	}
	if n := count(t, db, `select from_me from brief_suggestions where conversation_id='C1'`); n != 1 {
		t.Fatalf("suggestion from_me = %d", n)
	}
	if n := count(t, db, `select version from brief_ext`); n != ExtVersion {
		t.Fatalf("ext version = %d", n)
	}
}

func TestBriefFilesFetch(t *testing.T) {
	f := newFakeSlack(t)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "slacrawl.db")
	convs := filepath.Join(dir, "c.json")
	_ = os.WriteFile(convs, []byte(`[{"id":"C1","since":""}]`), 0o600)
	if res := runBrief(t, f, "xoxc-good", "sync", "--db", dbPath, "--conversations-file", convs); res.err != nil {
		t.Fatal(res.err, res.events)
	}
	out := filepath.Join(dir, "out", "mock.png")
	_ = os.MkdirAll(filepath.Dir(out), 0o700)
	res := runBrief(t, f, "xoxc-good", "files-fetch", "--db", dbPath, "--file", "F1", "--output", out)
	if res.err != nil {
		t.Fatal(res.err, res.events)
	}
	if b, _ := os.ReadFile(out); string(b) != "PNGBYTES" {
		t.Fatalf("bytes = %q", b)
	}
	if _, err := os.Stat(out + ".part"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial file left behind")
	}
	gone := runBrief(t, f, "xoxc-good", "files-fetch", "--db", dbPath, "--file", "F2", "--output", filepath.Join(dir, "out", "gone.png"))
	if last(gone)["code"] != CodeFileGone {
		t.Fatalf("gone: %v", gone.events)
	}
}

func TestBriefErrorsAreCodes(t *testing.T) {
	f := newFakeSlack(t)
	res := runBrief(t, f, "xoxc-bad", "auth-test")
	var exit *ExitError
	if !errors.As(res.err, &exit) || exit.Status != 3 || last(res)["code"] != CodeInvalidAuth {
		t.Fatalf("invalid auth: %v %v", res.err, res.events)
	}
	res = runBrief(t, f, "xoxc-good", "sync", "--db", filepath.Join(t.TempDir(), "x.db"), "--conversations-file", "/nope", "--token", "xoxc-leak")
	if !errors.As(res.err, &exit) || exit.Status != 2 {
		t.Fatalf("token in argv must be refused: %v", res.events)
	}
	for _, ev := range res.events {
		b, _ := json.Marshal(ev)
		if strings.Contains(string(b), "xoxc-") || strings.Contains(string(b), "xoxd-") {
			t.Fatalf("credential leaked into events: %s", b)
		}
	}
	res = runBrief(t, f, "xoxc-good", "send-message")
	if last(res)["code"] != CodeUsage {
		t.Fatalf("unknown command: %v", res.events)
	}
	ok := runBrief(t, f, "xoxc-good", "auth-test")
	if ok.err != nil || last(ok)["team_id"] != teamID || last(ok)["user_id"] != selfID {
		t.Fatalf("auth-test: %v", ok.events)
	}
}

func TestEventsEscapeLineSeparators(t *testing.T) {
	var out bytes.Buffer
	newEmitter(&out).emit("progress", map[string]any{"name": "a b c\nd"})
	if strings.Count(out.String(), "\n") != 1 || strings.ContainsRune(out.String(), ' ') {
		t.Fatalf("event not one line: %q", out.String())
	}
}

func TestInitStoreNeedsNoSession(t *testing.T) {
	t.Setenv("SLACK_TOKEN", "")
	t.Setenv("SLACK_COOKIE", "")
	dbPath := filepath.Join(t.TempDir(), "slacrawl.db")
	var out bytes.Buffer
	if err := Run(context.Background(), []string{"init-store", "--db", dbPath}, &out, "test"); err != nil {
		t.Fatal(err, out.String())
	}
	db := openDB(t, dbPath)
	if n := count(t, db, `select count(*) from sqlite_master where name in ('messages','brief_catalog','brief_ext')`); n != 3 {
		t.Fatalf("tables = %d", n)
	}
}
