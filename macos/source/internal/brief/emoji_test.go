package brief

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openclaw/slacrawl/internal/store"
)

func TestSchemaHasEmojiTableAtExt6(t *testing.T) {
	path := sendTestStore(t)
	db := openDB(t, path)
	if n := count(t, db, `select version from brief_ext`); n != ExtVersion {
		t.Fatalf("ext version = %d", n)
	}
	if n := count(t, db, `select count(*) from pragma_table_info('brief_emoji') where name in ('team_id','name','url','alias_for','updated_at')`); n != 5 {
		t.Fatalf("brief_emoji columns = %d", n)
	}
}

func TestSchemaUpgradesExt5StoreAndKeepsRows(t *testing.T) {
	path := sendTestStore(t)
	db := openDB(t, path)
	if _, err := db.Exec(`drop table brief_emoji; update brief_ext set version = 5`); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := EnsureSchema(context.Background(), st.DB()); err != nil {
		t.Fatal(err)
	}
	if n := count(t, db, `select version from brief_ext`); n != ExtVersion {
		t.Fatalf("ext version = %d", n)
	}
	if n := count(t, db, `select count(*) from brief_emoji`); n != 0 {
		t.Fatal("brief_emoji missing after upgrade")
	}
	if n := count(t, db, `select count(*) from brief_self where team_id = 'T1'`); n != 1 {
		t.Fatal("upgrade lost brief_self")
	}
}

func TestEmojiListReplacesTheWorkspaceRows(t *testing.T) {
	var run atomic.Int32
	bodies := []string{
		`{"ok":true,"emoji":{"a":"https://emoji.slack-edge.com/T1/a/1.png","b":"alias:a","c":"alias:rocket"}}`,
		`{"ok":true,"emoji":{"b":"alias:a","c":"alias:rocket"}}`,
		`{"ok":false,"error":"not_allowed_token_type"}`,
	}
	f, _ := newFakeSlackWith(t, func(method string, form url.Values, w http.ResponseWriter) bool {
		if method != "emoji.list" {
			return false
		}
		_, _ = io.WriteString(w, bodies[run.Add(1)-1])
		return true
	})
	path := sendTestStore(t)
	db := openDB(t, path)

	res := runBrief(t, f, "xoxc-good", "emoji", "--db", path)
	if res.err != nil || last(res)["emoji"].(map[string]any)["listed"] != float64(3) {
		t.Fatalf("first run: %v %v", res.err, res.events)
	}
	progress := false
	for _, ev := range res.events {
		progress = progress || (ev["event"] == "progress" && ev["phase"] == "emoji" && ev["listed"] == float64(3))
	}
	if !progress {
		t.Fatalf("no emoji progress event: %v", res.events)
	}
	if n := count(t, db, `select count(*) from brief_emoji where team_id = 'T1' and name = 'a' and url = 'https://emoji.slack-edge.com/T1/a/1.png' and alias_for is null`); n != 1 {
		t.Fatal("image row missing")
	}
	if n := count(t, db, `select count(*) from brief_emoji where url is null and ((name = 'b' and alias_for = 'a') or (name = 'c' and alias_for = 'rocket'))`); n != 2 {
		t.Fatal("alias rows missing")
	}

	res = runBrief(t, f, "xoxc-good", "emoji", "--db", path)
	if res.err != nil {
		t.Fatal(res.err, res.events)
	}
	if n := count(t, db, `select count(*) from brief_emoji`); n != 2 {
		t.Fatalf("rows after an answer without a = %d", n)
	}

	res = runBrief(t, f, "xoxc-good", "emoji", "--db", path)
	if res.err == nil || last(res)["event"] != "error" {
		t.Fatalf("a refused method should fail: %v", res.events)
	}
	if n := count(t, db, `select count(*) from brief_emoji`); n != 2 {
		t.Fatalf("a refused method changed rows: %d", n)
	}
}

// emojiFixture is a store with listed emoji whose addresses point at srv.
type emojiFixture struct {
	path, out string
	lines     []EmojiImage
}

func newEmojiFixture(t *testing.T, srv *httptest.Server, rows map[string]string) *emojiFixture {
	t.Helper()
	u, _ := url.Parse(srv.URL)
	allowTestHost(u.Host)
	path := sendTestStore(t)
	db := openDB(t, path)
	for name, value := range rows {
		var err error
		if strings.HasPrefix(value, "alias:") {
			_, err = db.Exec(`insert into brief_emoji(team_id,name,alias_for,updated_at) values('T1',?,?,'now')`, name, strings.TrimPrefix(value, "alias:"))
		} else {
			_, err = db.Exec(`insert into brief_emoji(team_id,name,url,updated_at) values('T1',?,?,'now')`, name, value)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return &emojiFixture{path: path, out: t.TempDir()}
}

func (f *emojiFixture) fetch(t *testing.T, names []string, yieldFile string) bool {
	t.Helper()
	db := openDB(t, f.path)
	f.lines = nil
	yielded, err := FetchEmoji(context.Background(), db, EmojiFetchOptions{
		Names: names, OutDir: f.out, YieldFile: yieldFile, UserAgent: "Brief/test",
		Sleep: func(context.Context, time.Duration) error { return nil },
		Line:  func(l EmojiImage) { f.lines = append(f.lines, l) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return yielded
}

func (f *emojiFixture) outcome(name string) string {
	for _, l := range f.lines {
		if l.Name == name {
			return l.Outcome
		}
	}
	return ""
}

func urlHash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func TestEmojiFetchSendsNoCredentialAndReportsEachOutcome(t *testing.T) {
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-cookie")
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "elsewhere") }))
	defer other.Close()
	var sawCredential atomic.Bool
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || strings.Contains(r.URL.RawQuery, "xox") {
			sawCredential.Store(true)
		}
		switch r.URL.Path {
		case "/ok.png":
			_, _ = io.WriteString(w, "PNGBYTES")
		case "/moved.png":
			http.Redirect(w, r, other.URL+"/x.png", http.StatusFound)
		case "/gone.png":
			w.WriteHeader(http.StatusNotFound)
		case "/big.png":
			_, _ = w.Write(bytes.Repeat([]byte{1}, EmojiMaxBytes+1))
		}
	}))
	defer srv.Close()
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	du, _ := url.Parse(deadURL)
	allowTestHost(du.Host)

	f := newEmojiFixture(t, srv, map[string]string{
		"ok": srv.URL + "/ok.png", "moved": srv.URL + "/moved.png", "gone": srv.URL + "/gone.png",
		"big": srv.URL + "/big.png", "dead": deadURL + "/dead.png", "nick": "alias:ok",
		"foreign": "https://evil.slack-edge.com/T1/x/1.png",
	})
	if f.fetch(t, []string{"ok", "moved", "gone", "big", "dead", "nick", "absent", "foreign"}, "") {
		t.Fatal("yielded without a yield file")
	}
	want := map[string]string{"ok": "ok", "moved": "redirect-refused", "gone": "http-error", "big": "too-large",
		"dead": "unreachable", "nick": "not-listed", "absent": "not-listed", "foreign": "redirect-refused"}
	for name, outcome := range want {
		if got := f.outcome(name); got != outcome {
			t.Errorf("%s: outcome = %q, want %q", name, got, outcome)
		}
	}
	if len(f.lines) != len(want) {
		t.Fatalf("lines = %d, want one for each name", len(f.lines))
	}
	if sawCredential.Load() {
		t.Fatal("an emoji request carried a credential")
	}
	for _, m := range methods {
		if m != http.MethodGet {
			t.Fatalf("method = %s", m)
		}
	}
	entries, _ := os.ReadDir(f.out)
	if len(entries) != 1 || entries[0].Name() != urlHash(srv.URL+"/ok.png") {
		t.Fatalf("staged files = %v", entries)
	}
	if f.lines[0].File != entries[0].Name() {
		t.Fatalf("ok line file = %q", f.lines[0].File)
	}
	if b, _ := os.ReadFile(filepath.Join(f.out, entries[0].Name())); string(b) != "PNGBYTES" {
		t.Fatalf("staged bytes = %q", b)
	}
}

func TestEmojiFetchYieldsAfterTheImageInFlight(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "read.yield")
	served := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served++
		if served == 2 {
			_ = os.WriteFile(marker, nil, 0o600)
		}
		_, _ = io.WriteString(w, "PNGBYTES")
	}))
	defer srv.Close()
	rows := map[string]string{}
	names := []string{"e1", "e2", "e3", "e4", "e5"}
	for _, n := range names {
		rows[n] = srv.URL + "/" + n + ".png"
	}
	f := newEmojiFixture(t, srv, rows)
	if !f.fetch(t, names, marker) {
		t.Fatal("yielded = false")
	}
	if served != 2 || len(f.lines) != 2 {
		t.Fatalf("served = %d, lines = %d; want 2 and 2", served, len(f.lines))
	}
}

func TestEmojiFetchStopsABatchThatCannotReachTheHost(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	rows := map[string]string{}
	names := []string{"e1", "e2", "e3", "e4", "e5", "e6"}
	for _, n := range names {
		rows[n] = deadURL + "/" + n + ".png"
	}
	live := httptest.NewServer(http.NotFoundHandler())
	defer live.Close()
	du, _ := url.Parse(deadURL)
	allowTestHost(du.Host)
	f := newEmojiFixture(t, live, rows)
	f.fetch(t, names, "")
	if len(f.lines) != 3 {
		t.Fatalf("lines = %d, want the batch to stop after 3 unreachable tries", len(f.lines))
	}
}

func TestEmojiFetchPacesRequestStarts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "PNGBYTES") }))
	defer srv.Close()
	f := newEmojiFixture(t, srv, map[string]string{"e1": srv.URL + "/1.png", "e2": srv.URL + "/2.png", "e3": srv.URL + "/3.png"})
	var slept []time.Duration
	db := openDB(t, f.path)
	if _, err := FetchEmoji(context.Background(), db, EmojiFetchOptions{
		Names: []string{"e1", "e2", "e3"}, OutDir: f.out,
		Sleep: func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil },
	}); err != nil {
		t.Fatal(err)
	}
	if len(slept) != 2 || slept[0] <= 0 || slept[0] > 500*time.Millisecond {
		t.Fatalf("slept = %v, want a wait of at most 500ms before images 2 and 3", slept)
	}
}

func TestEmojiHostAllowedOnlyForEmojiFetch(t *testing.T) {
	tr := &Transport{}
	req, _ := http.NewRequest(http.MethodPost, "https://emoji.slack-edge.com/api/auth.test", nil)
	if _, err := tr.RoundTrip(req); !errors.Is(err, ErrHostNotAllowed) {
		t.Fatalf("Web API transport accepted the emoji host: %v", err)
	}
	get, _ := http.NewRequest(http.MethodGet, "https://emoji.slack-edge.com/T1/a/1.png", nil)
	if _, err := tr.RoundTrip(get); !errors.Is(err, ErrHostNotAllowed) {
		t.Fatalf("file transport accepted the emoji host: %v", err)
	}
	for raw, want := range map[string]bool{
		"https://emoji.slack-edge.com/T1/a/1.png":         true,
		"https://EMOJI.slack-edge.com:443/T1/a/1.png":     true,
		"http://emoji.slack-edge.com/T1/a/1.png":          false,
		"https://evil.slack-edge.com/T1/a/1.png":          false,
		"https://emoji.slack-edge.com.example/T1/a/1.png": false,
		"https://slack.com/T1/a/1.png":                    false,
		"https://user@emoji.slack-edge.com/T1/a/1.png":    false,
	} {
		u, _ := url.Parse(raw)
		if got := emojiURLAllowed(u); got != want {
			t.Errorf("%s: allowed = %v, want %v", raw, got, want)
		}
	}
}

func TestEmojiFetchCommandNeedsNoSessionAndReportsYield(t *testing.T) {
	t.Setenv("SLACK_TOKEN", "")
	t.Setenv("SLACK_COOKIE", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "PNGBYTES") }))
	defer srv.Close()
	f := newEmojiFixture(t, srv, map[string]string{"ok": srv.URL + "/ok.png"})
	names := filepath.Join(t.TempDir(), "names.json")
	if err := os.WriteFile(names, []byte(`["ok","absent"]`), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(t.TempDir(), "read.yield")
	var out bytes.Buffer
	err := Run(context.Background(), []string{"emoji-fetch", "--db", f.path, "--out", f.out, "--names-file", names, "--yield-file", marker}, &out, "test")
	text := out.String()
	if err != nil || !strings.Contains(text, `"emoji_image":{"name":"ok","outcome":"ok","file":"`+urlHash(srv.URL+"/ok.png")+`"}`) ||
		!strings.Contains(text, `"emoji_image":{"name":"absent","outcome":"not-listed"}`) ||
		!strings.Contains(text, `"emoji_fetch":{"yielded":false}`) {
		t.Fatalf("err=%v events=%s", err, text)
	}
	out.Reset()
	if err := Run(context.Background(), []string{"emoji-fetch", "--db", f.path, "--out", f.out, "--names-file", names}, &out, "test"); err == nil {
		t.Fatalf("emoji-fetch without --yield-file should be a usage error: %s", out.String())
	}
}
