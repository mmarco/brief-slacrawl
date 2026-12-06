package brief

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	eraseMarker = "zebraquokka41"
	eraseConv   = "D9"
	eraseTS     = "1700000700.000100"
	keepTS      = "1700000600.000100"
)

// eraseConversation serves D9: one message carrying a unique marker in its
// text, file and channel preview, and one other message that must survive. The
// marked message is edited on every later history read, so a second sync
// leaves edit history (message_events, message_event_heads).
func eraseConversation(reads *atomic.Int32) func(string, url.Values, http.ResponseWriter) bool {
	return func(method string, form url.Values, w http.ResponseWriter) bool {
		if form.Get("channel") != eraseConv {
			return false
		}
		switch method {
		case "conversations.info":
			fmt.Fprintf(w, `{"ok":true,"channel":{"id":%q,"is_im":true,"user":"U1ANA","latest":{"type":"message","user":"U1ANA","text":"%s preview","ts":%q}}}`, eraseConv, strings.ToUpper(eraseMarker), eraseTS)
			return true
		case "conversations.history":
			n := reads.Add(1)
			text, edited := strings.ToUpper(eraseMarker)+" hello <@U0SELF>", ""
			if n > 1 {
				text = fmt.Sprintf("%s edited %d <@U0SELF>", strings.ToUpper(eraseMarker), n)
				edited = fmt.Sprintf(`,"edited":{"user":"U1ANA","ts":"17000008%02d.000000"}`, n)
			}
			fmt.Fprintf(w, `{"ok":true,"has_more":false,"messages":[
{"type":"message","user":"U1ANA","text":%q,"ts":%q%s,"files":[{"id":"F9","name":"%s.txt","title":"%s title","mimetype":"text/plain","size":8,"plain_text":"%s plain"}]},
{"type":"message","user":"U1ANA","text":"keep this other note","ts":%q}]}`, text, eraseTS, edited, eraseMarker, eraseMarker, eraseMarker, keepTS)
			return true
		}
		return false
	}
}

// runOffline runs a brief command with no session in the environment.
func runOffline(t *testing.T, args ...string) runResult {
	t.Helper()
	t.Setenv("SLACK_TOKEN", "")
	t.Setenv("SLACK_COOKIE", "")
	var out bytes.Buffer
	err := Run(context.Background(), args, &out, "test")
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

func eraseArgs(dbPath, team, conversation, ts string) []string {
	return []string{"erase-message", "--db", dbPath, "--team", team, "--conversation", conversation, "--ts", ts}
}

func eraseOutcome(t *testing.T, res runResult) map[string]any {
	t.Helper()
	if res.err != nil || len(res.events) == 0 || last(res)["event"] != "done" {
		t.Fatalf("erase: %v %v", res.err, res.events)
	}
	if len(res.events) != 1 {
		t.Fatalf("erase printed %d events: %v", len(res.events), res.events)
	}
	out, ok := last(res)["erase"].(map[string]any)
	if !ok {
		t.Fatalf("done without erase: %v", last(res))
	}
	return out
}

func failedWith(t *testing.T, res runResult, code string, status int) {
	t.Helper()
	var exit *ExitError
	if !errors.As(res.err, &exit) || exit.Status != status || len(res.events) == 0 || last(res)["event"] != "error" || last(res)["code"] != code {
		t.Fatalf("want error %s/%d, got %v %v", code, status, res.err, res.events)
	}
}

// holders counts every row that holds the message (channel D9, eraseTS).
func holders(t *testing.T, path string) map[string]int {
	t.Helper()
	db := openDB(t, path)
	out := map[string]int{}
	for name, query := range map[string]string{
		"messages":       `select count(*) from messages where channel_id = ? and ts = ?`,
		"events":         `select count(*) from message_events where channel_id = ? and ts = ?`,
		"heads":          `select count(*) from message_event_heads where channel_id = ? and ts = ?`,
		"files":          `select count(*) from message_files where channel_id = ? and ts = ?`,
		"mentions":       `select count(*) from message_mentions where channel_id = ? and ts = ?`,
		"fts":            `select count(*) from message_fts where message_key = ? || '|' || ?`,
		"sweep_hits":     `select count(*) from brief_sweep_hits where conversation_id = ? and reply_ts = ?`,
		"ledger_raw":     `select count(*) from brief_send_ledger where conversation_id = ? and ts = ? and raw_message is not null`,
		"channel_latest": `select count(*) from channels where id = ? and json_extract(raw_json, '$.latest.ts') = ?`,
		"thread_keys": `select count(*) from sync_state where (entity_type = 'thread_pending_v1' and entity_id = json_array('T0TEAM', ?, ?))
		  or (entity_type = 'thread_skip' and entity_id = 'T0TEAM|' || ? || '|' || ?)`,
	} {
		args := []any{eraseConv, eraseTS}
		if name == "thread_keys" {
			args = append(args, eraseConv, eraseTS)
		}
		out[name] = count(t, db, query, args...)
	}
	return out
}

func containsMarker(t *testing.T, path string) bool {
	t.Helper()
	return bytes.Contains(bytes.ToLower(dbBytes(t, path)), []byte(eraseMarker))
}

// seedErasable fills a store with the marked message through the real sync
// path (twice, so it has edit history), plus the holders Brief's own commands
// write: thread work keys, a sweep hit and a send receipt with its provider body.
func seedErasable(t *testing.T) (string, *fakeSlack, string) {
	t.Helper()
	var reads atomic.Int32
	f, _ := newFakeSlackWith(t, eraseConversation(&reads))
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "slacrawl.db")
	if res := runBrief(t, f, "xoxc-good", "boot", "--db", dbPath); res.err != nil {
		t.Fatal(res.err, res.events)
	}
	convs := filepath.Join(dir, "convs.json")
	if err := os.WriteFile(convs, []byte(`[{"id":"`+eraseConv+`"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if res := runBrief(t, f, "xoxc-good", "sync", "--db", dbPath, "--conversations-file", convs); res.err != nil || last(res)["event"] != "done" {
			t.Fatal(res.err, res.events)
		}
	}
	db := openDB(t, dbPath)
	for _, stmt := range []string{
		`insert into sync_state (source_name, entity_type, entity_id, value, updated_at) values ('api-user', 'thread_pending_v1', json_array('T0TEAM', '` + eraseConv + `', '` + eraseTS + `'), '{}', 'now')`,
		`insert into sync_state (source_name, entity_type, entity_id, value, updated_at) values ('api-user', 'thread_skip', 'T0TEAM|` + eraseConv + `|` + eraseTS + `', '{}', 'now')`,
		`insert into brief_sweep_hits (conversation_id, reply_ts, thread_ts, seen_at) values ('` + eraseConv + `', '` + eraseTS + `', '1700000100.000100', 'now')`,
		`insert into brief_send_ledger (client_message_id, attempt_id, payload_digest, team_id, self_id, conversation_id, authorization_id, dispatched_at, state, ts, raw_message, updated_at)
		 values ('11111111-1111-4111-8111-111111111111', 'attempt', 'digest', 'T0TEAM', 'U0SELF', '` + eraseConv + `', 'authorization', 1700000000000, 'acknowledged', '` + eraseTS + `', '{"text":"` + eraseMarker + ` sent"}', 'now')`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	return dbPath, f, convs
}

func TestEraseMessageRemovesEveryHolderOffline(t *testing.T) {
	dbPath, f, _ := seedErasable(t)
	before := holders(t, dbPath)
	for name, n := range before {
		if n == 0 {
			t.Fatalf("seed has no %s row: %v", name, before)
		}
	}
	if !containsMarker(t, dbPath) {
		t.Fatal("seed does not hold the marker")
	}
	methods := len(f.seen())

	// A wrong team is refused before anything is touched.
	failedWith(t, runOffline(t, eraseArgs(dbPath, "T0OTHER", eraseConv, eraseTS)...), "identity-mismatch", 1)
	if got := holders(t, dbPath); got["messages"] != 1 {
		t.Fatalf("wrong team erased: %v", got)
	}

	got := eraseOutcome(t, runOffline(t, eraseArgs(dbPath, teamID, eraseConv, eraseTS)...))
	if got["erased"] != true || got["remaining"] != float64(0) || got["checkpoint"] != "truncated" {
		t.Fatalf("erase = %v", got)
	}
	if len(f.seen()) != methods {
		t.Fatalf("erase contacted Slack: %v", f.seen()[methods:])
	}
	for name, n := range holders(t, dbPath) {
		if n != 0 {
			t.Fatalf("%s still holds the message (%d)", name, n)
		}
	}
	if containsMarker(t, dbPath) {
		t.Fatal("the marker survives in the store or its WAL")
	}

	db := openDB(t, dbPath)
	// The receipt survives with its identity; only the provider body is gone.
	var state, ts string
	if err := db.QueryRow(`select state, ts from brief_send_ledger where client_message_id = '11111111-1111-4111-8111-111111111111' and raw_message is null`).Scan(&state, &ts); err != nil || state != "acknowledged" || ts != eraseTS {
		t.Fatalf("receipt = %q %q %v", state, ts, err)
	}
	if n := count(t, db, `select count(*) from brief_erasures where channel_id = ? and ts = ? and erased_at <> ''`, eraseConv, eraseTS); n != 1 {
		t.Fatalf("erasures = %d", n)
	}
	if n := count(t, db, `select count(*) from message_fts_config where k = 'secure-delete' and v = 1`); n != 1 {
		t.Fatalf("FTS secure-delete not set")
	}
	// The other message of the conversation is untouched and still searchable.
	if n := count(t, db, `select count(*) from messages where channel_id = ? and ts = ?`, eraseConv, keepTS); n != 1 {
		t.Fatal("the other message was erased")
	}
	if n := count(t, db, `select count(*) from message_fts where message_fts match 'other'`); n != 1 {
		t.Fatalf("other message search rows = %d", n)
	}
	if n := count(t, db, `select version from brief_ext where id = 1`); n != ExtVersion || ExtVersion != 7 {
		t.Fatalf("ext version = %d (%d)", n, ExtVersion)
	}
	_ = db.Close()

	again := eraseOutcome(t, runOffline(t, eraseArgs(dbPath, teamID, eraseConv, eraseTS)...))
	if again["erased"] != false || again["remaining"] != float64(0) {
		t.Fatalf("second erase = %v", again)
	}
}

func TestEraseMessageAbsentStillRecordsTheErasure(t *testing.T) {
	dbPath, _, _ := seedErasable(t)
	got := eraseOutcome(t, runOffline(t, eraseArgs(dbPath, teamID, "C77", "1700000999.000100")...))
	if got["erased"] != false || got["remaining"] != float64(0) {
		t.Fatalf("absent erase = %v", got)
	}
	db := openDB(t, dbPath)
	if n := count(t, db, `select count(*) from brief_erasures where channel_id = 'C77' and ts = '1700000999.000100'`); n != 1 {
		t.Fatalf("erasures = %d", n)
	}
}

func TestEraseMessageRefusesBadArguments(t *testing.T) {
	dbPath := sendTestStore(t) // brief_self team T1
	failedWith(t, runOffline(t, eraseArgs(dbPath, "T1", eraseConv, "17000.x")...), CodeUsage, 2)
	failedWith(t, runOffline(t, eraseArgs(dbPath, "t1", eraseConv, eraseTS)...), CodeUsage, 2)
	failedWith(t, runOffline(t, eraseArgs(dbPath, "T1", "D9/../x", eraseTS)...), CodeUsage, 2)
	failedWith(t, runOffline(t, "erase-message", "--team", "T1", "--conversation", eraseConv, "--ts", eraseTS), CodeUsage, 2)
	failedWith(t, runOffline(t, append(eraseArgs(dbPath, "T1", eraseConv, eraseTS), "--yield-file", filepath.Join(t.TempDir(), "y"))...), CodeUsage, 2)
	// A missing store is not created; a store Brief never booted has no team.
	missing := filepath.Join(t.TempDir(), "missing.db")
	failedWith(t, runOffline(t, eraseArgs(missing, "T1", eraseConv, eraseTS)...), CodeUsage, 2)
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("erase created a store: %v", err)
	}
	fresh := filepath.Join(t.TempDir(), "fresh.db")
	if res := runOffline(t, "init-store", "--db", fresh); res.err != nil {
		t.Fatal(res.err)
	}
	failedWith(t, runOffline(t, eraseArgs(fresh, "T1", eraseConv, eraseTS)...), "identity-mismatch", 1)
	// The ids-only flags belong to erase-message alone.
	failedWith(t, runOffline(t, "init-store", "--db", dbPath, "--team", "T1"), CodeUsage, 2)
}

func TestEraseMessageIsNotStoredAgainBySync(t *testing.T) {
	dbPath, f, convs := seedErasable(t)
	eraseOutcome(t, runOffline(t, eraseArgs(dbPath, teamID, eraseConv, eraseTS)...))
	// The next check walks the same history (now edited again) and channel info.
	if res := runBrief(t, f, "xoxc-good", "sync", "--db", dbPath, "--conversations-file", convs); res.err != nil || last(res)["event"] != "done" {
		t.Fatal(res.err, res.events)
	}
	for name, n := range holders(t, dbPath) {
		if name == "thread_keys" || name == "sweep_hits" || name == "ledger_raw" {
			continue
		}
		if n != 0 {
			t.Fatalf("sync stored the erased message again in %s (%d)", name, n)
		}
	}
	db := openDB(t, dbPath)
	if n := count(t, db, `select count(*) from messages where channel_id = ? and ts = ?`, eraseConv, keepTS); n != 1 {
		t.Fatal("sync no longer stores the other message")
	}
	if n := count(t, db, `select count(*) from channels where id = ?`, eraseConv); n != 1 {
		t.Fatal("sync no longer stores the channel")
	}
	_ = db.Close()
	if containsMarker(t, dbPath) {
		t.Fatal("the marker came back with the next sync")
	}
}

func TestEraseMessageIsNotSweptAgain(t *testing.T) {
	f, _ := newFakeSlackWith(t, sweepServer)
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "slacrawl.db")
	if res := runBrief(t, f, "xoxc-good", "boot", "--db", dbPath); res.err != nil {
		t.Fatal(res.err, res.events)
	}
	convs := filepath.Join(dir, "sweep.json")
	_ = os.WriteFile(convs, []byte(`[{"conversation":"C9","after_ts":"`+sweepAfter+`"}]`), 0o600)
	sweep := func() {
		if res := runBrief(t, f, "xoxc-good", "sweep", "--db", dbPath, "--conversations-file", convs, "--max-pages", "2"); res.err != nil || last(res)["event"] != "done" {
			t.Fatalf("sweep: %v %v", res.err, res.events)
		}
	}
	sweep()
	db := openDB(t, dbPath)
	hit := `select count(*) from brief_sweep_hits where conversation_id = 'C9' and reply_ts = '1700001010.000100'`
	if n := count(t, db, hit); n != 1 {
		t.Fatalf("seed hit = %d", n)
	}
	got := eraseOutcome(t, runOffline(t, eraseArgs(dbPath, teamID, "C9", "1700001010.000100")...))
	if got["erased"] != true {
		t.Fatalf("erase of a held hit = %v", got)
	}
	sweep()
	if n := count(t, db, hit); n != 0 {
		t.Fatalf("sweep stored the erased reply's hit again")
	}
	if n := count(t, db, `select count(*) from brief_sweep_hits where conversation_id = 'C9'`); n == 0 {
		t.Fatal("sweep stores no other hit")
	}
}

func TestHydrateKeepsAnErasedReceiptBodyless(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth.test" {
			_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"U1"}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"messages":[{"type":"message","ts":"1700000001.000001","thread_ts":"1700000001.000001","user":"U1","client_msg_id":"11111111-1111-4111-8111-111111111111","text":"provider body"}]}`)
	}))
	defer srv.Close()
	allowTestHost(strings.TrimPrefix(srv.URL, "http://"))
	path := sendTestStore(t)
	if got := eraseOutcome(t, runOffline(t, eraseArgs(path, "T1", "C1", "1700000001.000001")...)); got["erased"] != false {
		t.Fatalf("erase = %v", got)
	}
	db := openDB(t, path)
	if _, err := db.Exec(`insert into brief_send_ledger(client_message_id,attempt_id,payload_digest,team_id,self_id,conversation_id,authorization_id,dispatched_at,state,ts,updated_at) values(?,?,?,?,?,?,?,?,'acknowledged',?,'now')`, "11111111-1111-4111-8111-111111111111", "attempt", "digest", "T1", "U1", "C1", "authorization", 1700000000000, "1700000001.000001"); err != nil {
		t.Fatal(err)
	}
	transport := &Transport{Session: Session{Token: "xoxc-good", Cookie: "xoxd-good"}, Budgets: Budgets{ClassHistory: 6000}}
	api := &API{Token: "xoxc-good", HTTP: &http.Client{Transport: transport}, BaseURL: srv.URL + "/api/"}
	input, err := readStatusRequest(strings.NewReader(`{"team_id":"T1","self_id":"U1","conversation_id":"C1","thread_ts":null,"client_message_id":"11111111-1111-4111-8111-111111111111","ts":"1700000001.000001","dispatched_at":1700000000000,"hydrate":true}`))
	if err != nil {
		t.Fatal(err)
	}
	result := SendStatus(context.Background(), api, db, input)
	row, err := readSendLedger(context.Background(), db, input.ClientMessageID)
	if err != nil || result.State != "confirmed" || row == nil || row.raw != "" {
		t.Fatalf("result=%+v err=%v row=%+v", result, err, row)
	}
}

// After the first erase scrubbed the store, later syncs (here an edit of the
// marked message) delete securely, so the next erase needs no scrub.
func TestEraseAfterScrubLeavesNoOldVersion(t *testing.T) {
	dbPath, f, convs := seedErasable(t)
	eraseOutcome(t, runOffline(t, eraseArgs(dbPath, teamID, "C77", "1700000999.000100")...))
	if res := runBrief(t, f, "xoxc-good", "sync", "--db", dbPath, "--conversations-file", convs); res.err != nil || last(res)["event"] != "done" {
		t.Fatal(res.err, res.events)
	}
	db := openDB(t, dbPath)
	if n := count(t, db, `select count(*) from messages where channel_id = ? and ts = ? and text like '%edited 3%'`, eraseConv, eraseTS); n != 1 {
		t.Fatalf("the third sync did not edit the message")
	}
	_ = db.Close()
	got := eraseOutcome(t, runOffline(t, eraseArgs(dbPath, teamID, eraseConv, eraseTS)...))
	if got["erased"] != true || got["checkpoint"] != "truncated" {
		t.Fatalf("erase = %v", got)
	}
	if containsMarker(t, dbPath) {
		t.Fatal("an old version of the message survives the erase")
	}
}

func TestExtensionFourStoreUpgradesToCurrent(t *testing.T) {
	dbPath := sendTestStore(t)
	db := openDB(t, dbPath)
	if _, err := db.Exec(`drop table brief_erasures; update brief_ext set version = 4 where id = 1`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	res := runOffline(t, "init-store", "--db", dbPath)
	if res.err != nil || last(res)["ext_version"] != float64(ExtVersion) {
		t.Fatalf("init-store: %v %v", res.err, res.events)
	}
	db = openDB(t, dbPath)
	if n := count(t, db, `select count(*) from brief_ext where version = 7`) + count(t, db, `select count(*) from sqlite_master where name = 'brief_erasures'`); n != 2 {
		t.Fatalf("upgrade = %d", n)
	}
}
