package brief

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"github.com/openclaw/slacrawl/internal/store"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func sendTextDigest(text string) string {
	h := sha256.Sum256([]byte(text))
	return hex.EncodeToString(h[:])
}

func TestTopLevelContradictoryThreadIsUncertain(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth.test" {
			_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"U1"}`)
			return
		}
		posts.Add(1)
		_, _ = io.WriteString(w, `{"ok":true,"channel":"C1","ts":"1700000001.000001","message":{"user":"U1","ts":"1700000001.000001","thread_ts":"1700000000.000001"}}`)
	}))
	defer srv.Close()
	allowTestHost(strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	path := sendTestStore(t)
	request := `{"team_id":"T1","self_id":"U1","conversation_id":"C1","thread_ts":null,"attempt_id":"22222222-2222-4222-8222-222222222222","client_message_id":"11111111-1111-4111-8111-111111111111","authorization_id":"33333333-3333-4333-8333-333333333333","dispatched_at":1700000000000,"payload_digest":"` + sendTextDigest("hello") + `","text":"hello"}`
	for i := 0; i < 2; i++ {
		var out bytes.Buffer
		if err := RunWithInput(context.Background(), []string{"send", "--db", path, "--request-stdin", "--api-url", srv.URL + "/api/"}, strings.NewReader(request), &out, "test"); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), `"state":"uncertain"`) {
			t.Fatalf("contradictory thread acknowledged: %s", out.String())
		}
	}
	if posts.Load() != 1 {
		t.Fatalf("posts=%d, want 1", posts.Load())
	}
}

func TestConcurrentRetryClaimsOnePost(t *testing.T) {
	var posts atomic.Int32
	var checks atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth.test" {
			if checks.Add(1) == 2 {
				close(release)
			}
			select {
			case <-release:
			case <-time.After(5 * time.Second):
				t.Error("auth barrier timeout")
			}
			_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"U1"}`)
			return
		}
		posts.Add(1)
		_, _ = io.WriteString(w, `{"ok":true,"channel":"C1","ts":"1700000001.000001","message":{"type":"message","user":"U1","text":"hello","ts":"1700000001.000001","client_msg_id":"11111111-1111-4111-8111-111111111111"}}`)
	}))
	defer srv.Close()
	allowTestHost(strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	path := sendTestStore(t)
	db := openDB(t, path)
	_, err := db.Exec(`insert into brief_send_ledger(client_message_id,attempt_id,payload_digest,team_id,self_id,conversation_id,authorization_id,dispatched_at,state,code,updated_at) values(?,?,?,?,?,?,?,?,'rejected','rate-paused','now')`, "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", sendTextDigest("hello"), "T1", "U1", "C1", "old-authorization", 1700000000000)
	if err != nil {
		t.Fatal(err)
	}
	request := `{"team_id":"T1","self_id":"U1","conversation_id":"C1","thread_ts":null,"attempt_id":"22222222-2222-4222-8222-222222222222","client_message_id":"11111111-1111-4111-8111-111111111111","authorization_id":"33333333-3333-4333-8333-333333333333","dispatched_at":1700000000000,"payload_digest":"` + sendTextDigest("hello") + `","text":"hello"}`
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out bytes.Buffer
			if err := RunWithInput(context.Background(), []string{"send", "--db", path, "--request-stdin", "--api-url", srv.URL + "/api/"}, strings.NewReader(request), &out, "test"); err != nil {
				t.Errorf("run: %v %s", err, out.String())
			}
		}()
	}
	wg.Wait()
	if got := posts.Load(); got != 1 {
		t.Fatalf("posts=%d, want 1", got)
	}
}

func TestRetryCannotChangeTextWhileReusingDigest(t *testing.T) {
	var posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth.test" {
			_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"U1"}`)
			return
		}
		posts.Add(1)
		_, _ = io.WriteString(w, `{"ok":true,"channel":"C1","ts":"1700000001.000001"}`)
	}))
	defer srv.Close()
	allowTestHost(strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	path := sendTestStore(t)
	db := openDB(t, path)
	_, err := db.Exec(`insert into brief_send_ledger(client_message_id,attempt_id,payload_digest,team_id,self_id,conversation_id,authorization_id,dispatched_at,state,code,updated_at) values(?,?,?,?,?,?,?,?,'rejected','rate-paused','now')`, "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", sendTextDigest("hello"), "T1", "U1", "C1", "old-authorization", 1700000000000)
	if err != nil {
		t.Fatal(err)
	}
	request := `{"team_id":"T1","self_id":"U1","conversation_id":"C1","thread_ts":null,"attempt_id":"22222222-2222-4222-8222-222222222222","client_message_id":"11111111-1111-4111-8111-111111111111","authorization_id":"33333333-3333-4333-8333-333333333333","dispatched_at":1700000000000,"payload_digest":"` + sendTextDigest("hello") + `","text":"different"}`
	var out bytes.Buffer
	_ = RunWithInput(context.Background(), []string{"send", "--db", path, "--request-stdin", "--api-url", srv.URL + "/api/"}, strings.NewReader(request), &out, "test")
	if posts.Load() != 0 {
		t.Fatalf("changed text posted %d times: %s", posts.Load(), out.String())
	}
}

func TestReplyNeedsProviderThreadIdentityBeforeAcknowledgement(t *testing.T) {
	for _, message := range []string{``, `,"message":{}`, `,"message":{"user":"U1","ts":"1700000001.000001","client_msg_id":"11111111-1111-4111-8111-111111111111"}`} {
		t.Run(message, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/auth.test" {
					_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"U1"}`)
					return
				}
				_, _ = io.WriteString(w, `{"ok":true,"channel":"C1","ts":"1700000001.000001"`+message+`}`)
			}))
			defer srv.Close()
			allowTestHost(strings.TrimPrefix(srv.URL, "http://"))
			t.Setenv("SLACK_TOKEN", "xoxc-good")
			t.Setenv("SLACK_COOKIE", "xoxd-good")
			path := sendTestStore(t)
			request := `{"team_id":"T1","self_id":"U1","conversation_id":"C1","thread_ts":"1700000000.000001","attempt_id":"22222222-2222-4222-8222-222222222222","client_message_id":"11111111-1111-4111-8111-111111111111","authorization_id":"33333333-3333-4333-8333-333333333333","dispatched_at":1700000000000,"payload_digest":"` + sendTextDigest("hello") + `","text":"hello"}`
			var out bytes.Buffer
			if err := RunWithInput(context.Background(), []string{"send", "--db", path, "--request-stdin", "--api-url", srv.URL + "/api/"}, strings.NewReader(request), &out, "test"); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(out.String(), `"state":"uncertain"`) {
				t.Fatalf("unverified reply acknowledged: %s", out.String())
			}
		})
	}
}

func TestTopLevelReceiptCanPrecedeFullMessageData(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth.test" {
			_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"U1"}`)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true,"channel":"C1","ts":"1700000001.000001"}`)
	}))
	defer srv.Close()
	allowTestHost(strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	path := sendTestStore(t)
	request := `{"team_id":"T1","self_id":"U1","conversation_id":"C1","thread_ts":null,"attempt_id":"22222222-2222-4222-8222-222222222222","client_message_id":"11111111-1111-4111-8111-111111111111","authorization_id":"33333333-3333-4333-8333-333333333333","dispatched_at":1700000000000,"payload_digest":"` + sendTextDigest("hello") + `","text":"hello"}`
	var out bytes.Buffer
	if err := RunWithInput(context.Background(), []string{"send", "--db", path, "--request-stdin", "--api-url", srv.URL + "/api/"}, strings.NewReader(request), &out, "test"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"state":"acknowledged"`) {
		t.Fatalf("missing top-level receipt: %s", out.String())
	}
	db := openDB(t, path)
	var raw sql.NullString
	if err := db.QueryRow(`select raw_message from brief_send_ledger`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if raw.Valid {
		t.Fatalf("missing provider message should remain unpublished: %s", raw.String)
	}
}

func TestSendAuthorizationIsDurableAndPostedOnce(t *testing.T) {
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth.test" {
			_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"U1"}`)
			return
		}
		posts++
		if r.URL.Path != "/api/chat.postMessage" {
			t.Errorf("method: %s", r.URL.Path)
		}
		_ = r.ParseForm()
		if r.Form.Get("channel") != "C1" || r.Form.Get("client_msg_id") != "11111111-1111-4111-8111-111111111111" || r.Form.Get("reply_broadcast") != "false" || r.Form.Get("link_names") != "false" || r.Form.Get("unfurl_links") != "false" || r.Form.Get("unfurl_media") != "false" {
			t.Errorf("form lacks fixed send options")
		}
		_, _ = io.WriteString(w, `{"ok":true,"channel":"C1","ts":"1700000001.000001","message":{"type":"message","user":"U1","text":"hello","ts":"1700000001.000001","client_msg_id":"11111111-1111-4111-8111-111111111111"}}`)
	}))
	defer server.Close()
	allowTestHost(strings.TrimPrefix(server.URL, "http://"))
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	dbPath := filepath.Join(t.TempDir(), "slacrawl.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsureSchema(context.Background(), st.DB()); err != nil {
		t.Fatal(err)
	}
	_, err = st.DB().Exec(`insert into brief_self(id,team_id,user_id,updated_at) values (1,'T1','U1','now')`)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	request := `{"team_id":"T1","self_id":"U1","conversation_id":"C1","thread_ts":null,"attempt_id":"22222222-2222-4222-8222-222222222222","client_message_id":"11111111-1111-4111-8111-111111111111","authorization_id":"33333333-3333-4333-8333-333333333333","dispatched_at":1700000000000,"payload_digest":"` + sendTextDigest("hello") + `","text":"hello"}`
	for i := 0; i < 2; i++ {
		var out bytes.Buffer
		err = RunWithInput(context.Background(), []string{"send", "--db", dbPath, "--request-stdin", "--api-url", server.URL + "/api/"}, strings.NewReader(request), &out, "test")
		if err != nil {
			t.Fatalf("run %d: %v %s", i, err, out.String())
		}
		var result map[string]any
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		if err := json.Unmarshal([]byte(lines[len(lines)-1]), &result); err != nil {
			t.Fatal(err)
		}
		send := result["send"].(map[string]any)
		if send["state"] != "acknowledged" {
			t.Fatalf("run %d result: %v", i, result)
		}
	}
	if posts != 1 {
		t.Fatalf("posts=%d, want 1", posts)
	}
}

func TestSendStdinBound(t *testing.T) {
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	var out bytes.Buffer
	err := RunWithInput(context.Background(), []string{"send", "--db", filepath.Join(t.TempDir(), "slacrawl.db"), "--request-stdin"}, strings.NewReader(strings.Repeat("x", 256*1024+1)), &out, "test")
	if err == nil || strings.Contains(out.String(), strings.Repeat("x", 16)) {
		t.Fatalf("bound/redaction failed: %v", err)
	}
}
