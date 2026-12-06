package brief

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openclaw/slacrawl/internal/store"
)

func sendTestStore(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "slacrawl.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsureSchema(context.Background(), st.DB()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`insert into brief_self(id,team_id,user_id,updated_at) values(1,'T1','U1','now')`); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	return path
}

func TestSendStatusReceiptBeforeNetworkAndExactIdentity(t *testing.T) {
	dbPath := sendTestStore(t)
	db := openDB(t, dbPath)
	_, err := db.Exec(`insert into brief_send_ledger(client_message_id,attempt_id,payload_digest,team_id,self_id,conversation_id,authorization_id,dispatched_at,state,ts,raw_message,updated_at) values(?,?,?,?,?,?,?,?,'acknowledged',?,?,'now')`, "11111111-1111-4111-8111-111111111111", "attempt", "digest", "T1", "U1", "C1", "authorization", 1700000000000, "1700000001.000001", `{"user":"U1","ts":"1700000001.000001"}`)
	if err != nil {
		t.Fatal(err)
	}
	api := &API{Token: "xoxc-good", HTTP: http.DefaultClient, BaseURL: "http://127.0.0.1:1/api/"}
	result := SendStatus(context.Background(), api, db, StatusRequest{TeamID: "T1", SelfID: "U1", ConversationID: "C1", ClientMessageID: "11111111-1111-4111-8111-111111111111", DispatchedAt: 1700000000000})
	if result.State != "confirmed" || result.Receipt.TS != "1700000001.000001" {
		t.Fatalf("result=%+v", result)
	}
	bad := SendStatus(context.Background(), api, db, StatusRequest{TeamID: "T1", SelfID: "U1", ConversationID: "C2", ClientMessageID: "11111111-1111-4111-8111-111111111111", DispatchedAt: 1700000000000})
	if bad.State != "unavailable" {
		t.Fatalf("cross-conversation=%+v", bad)
	}
}

func TestHydrateConfirmedReceiptReadsProviderBodyWithoutPosting(t *testing.T) {
	pages := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth.test" {
			_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"U1"}`)
			return
		}
		if r.URL.Path != "/api/conversations.history" {
			t.Errorf("unexpected method %s", r.URL.Path)
		}
		pages++
		_, _ = io.WriteString(w, `{"ok":true,"messages":[{"type":"message","ts":"1700000001.000001","thread_ts":"1700000001.000001","user":"U1","client_msg_id":"11111111-1111-4111-8111-111111111111","text":"provider body"}]}`)
	}))
	defer srv.Close()
	allowTestHost(strings.TrimPrefix(srv.URL, "http://"))
	path := sendTestStore(t)
	db := openDB(t, path)
	_, err := db.Exec(`insert into brief_send_ledger(client_message_id,attempt_id,payload_digest,team_id,self_id,conversation_id,authorization_id,dispatched_at,state,ts,updated_at) values(?,?,?,?,?,?,?,?,'acknowledged',?,'now')`, "11111111-1111-4111-8111-111111111111", "attempt", "digest", "T1", "U1", "C1", "authorization", 1700000000000, "1700000001.000001")
	if err != nil {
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
	if err != nil || result.State != "confirmed" || pages != 1 || !strings.Contains(row.raw, "provider body") {
		t.Fatalf("result=%+v pages=%d err=%v row=%+v", result, pages, err, row)
	}
}

func TestSendStatusLookupBoundAndInconclusiveMiss(t *testing.T) {
	pages := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth.test" {
			_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"U1"}`)
			return
		}
		pages++
		_ = r.ParseForm()
		if r.URL.Path != "/api/conversations.history" || r.Form.Get("channel") != "C1" || r.Form.Get("limit") != "50" {
			t.Errorf("request=%s %v", r.URL.Path, r.Form)
		}
		_, _ = io.WriteString(w, `{"ok":true,"has_more":true,"response_metadata":{"next_cursor":"page-`+string(rune('0'+pages))+`"},"messages":[{"ts":"1700000001.000001","user":"U2","client_msg_id":"11111111-1111-4111-8111-111111111111"}]}`)
	}))
	defer srv.Close()
	allowTestHost(strings.TrimPrefix(srv.URL, "http://"))
	dbPath := sendTestStore(t)
	db := openDB(t, dbPath)
	transport := &Transport{Session: Session{Token: "xoxc-good", Cookie: "xoxd-good"}, Budgets: Budgets{ClassHistory: 6000}}
	api := &API{Token: "xoxc-good", HTTP: &http.Client{Transport: transport}, BaseURL: srv.URL + "/api/"}
	result := SendStatus(context.Background(), api, db, StatusRequest{TeamID: "T1", SelfID: "U1", ConversationID: "C1", ClientMessageID: "11111111-1111-4111-8111-111111111111", DispatchedAt: 1700000000000})
	if result.State != "not-found" || pages != 3 {
		t.Fatalf("result=%+v pages=%d", result, pages)
	}
}

func TestSendDoesNotRetryRateLimitOrAmbiguousServerFailure(t *testing.T) {
	for _, status := range []int{429, 500} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			posts := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/auth.test" {
					_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"U1"}`)
					return
				}
				posts++
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(status)
			}))
			defer srv.Close()
			allowTestHost(strings.TrimPrefix(srv.URL, "http://"))
			t.Setenv("SLACK_TOKEN", "xoxc-good")
			t.Setenv("SLACK_COOKIE", "xoxd-good")
			path := sendTestStore(t)
			var out bytes.Buffer
			request := `{"team_id":"T1","self_id":"U1","conversation_id":"C1","thread_ts":null,"attempt_id":"22222222-2222-4222-8222-222222222222","client_message_id":"11111111-1111-4111-8111-111111111111","authorization_id":"33333333-3333-4333-8333-333333333333","dispatched_at":1700000000000,"payload_digest":"` + sendTextDigest("hello") + `","text":"hello"}`
			err := RunWithInput(context.Background(), []string{"send", "--db", path, "--request-stdin", "--api-url", srv.URL + "/api/"}, strings.NewReader(request), &out, "test")
			if err != nil || posts != 1 {
				t.Fatalf("err=%v posts=%d events=%s", err, posts, out.String())
			}
			if status == 429 && !strings.Contains(out.String(), `"state":"rejected"`) {
				t.Fatalf("rate result=%s", out.String())
			}
			if status == 500 && !strings.Contains(out.String(), `"state":"uncertain"`) {
				t.Fatalf("server result=%s", out.String())
			}
		})
	}
}
