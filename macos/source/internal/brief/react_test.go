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
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openclaw/slacrawl/internal/store"
)

const (
	reactTS      = "1700000100.000100"
	reactRawJSON = `{"type":"message","user":"U1ANA","text":"hello","ts":"1700000100.000100","blocks":[{"type":"rich_text"}],"reactions":[{"name":"tada","users":["U2DEV"],"count":1}]}`
	reactUpdated = "2026-01-01T00:00:00Z"
)

// reactStore is a store of workspace T0TEAM, user U0SELF, holding one mirror
// row (C1, reactTS) with one reaction.
func reactStore(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "slacrawl.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsureSchema(context.Background(), st.DB()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`insert into brief_self(id,team_id,user_id,updated_at) values(1,?,?,'now')`, teamID, selfID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB().Exec(`insert into messages(channel_id,ts,workspace_id,user_id,text,normalized_text,source_rank,source_name,raw_json,updated_at) values('C1',?,?,'U1ANA','hello','hello',1,'api',?,?)`, reactTS, teamID, reactRawJSON, reactUpdated); err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	return path
}

// reactServer is a fake Slack that answers auth.test itself and every other
// method through answer. It records each method and its form.
type reactServer struct {
	url   string
	mu    sync.Mutex
	calls []string
	forms []url.Values
}

func newReactServer(t *testing.T, answer func(method string, form url.Values, w http.ResponseWriter)) *reactServer {
	t.Helper()
	rs := &reactServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		method := strings.TrimPrefix(r.URL.Path, "/api/")
		rs.mu.Lock()
		rs.calls = append(rs.calls, method)
		rs.forms = append(rs.forms, r.Form)
		rs.mu.Unlock()
		if r.Form.Get("token") != "xoxc-good" || r.Header.Get("Cookie") != "d=xoxd-good" {
			t.Errorf("%s: session missing", method)
		}
		if method == "auth.test" {
			fmt.Fprintf(w, `{"ok":true,"team_id":%q,"user_id":%q}`, teamID, selfID)
			return
		}
		answer(method, r.Form, w)
	}))
	t.Cleanup(srv.Close)
	allowTestHost(strings.TrimPrefix(srv.URL, "http://"))
	rs.url = srv.URL + "/api/"
	return rs
}

func (rs *reactServer) count(method string) int {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	n := 0
	for _, c := range rs.calls {
		if c == method || method == "" {
			n++
		}
	}
	return n
}

func (rs *reactServer) form(method string) url.Values {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for i, c := range rs.calls {
		if c == method {
			return rs.forms[i]
		}
	}
	return nil
}

// reactRequest is a valid request JSON with overrides; a nil override drops the key.
func reactRequest(overrides map[string]any) string {
	request := map[string]any{
		"team_id": teamID, "self_id": selfID, "conversation_id": "C1", "message_ts": reactTS,
		"name": "partyparrot", "action": "add",
		"request_id":       "11111111-1111-4111-8111-111111111111",
		"authorization_id": "33333333-3333-4333-8333-333333333333",
	}
	for k, v := range overrides {
		if v == nil {
			delete(request, k)
			continue
		}
		request[k] = v
	}
	raw, _ := json.Marshal(request)
	return string(raw)
}

type reactRun struct {
	runResult
	stdout string
}

func runReact(t *testing.T, apiURL, command, request string) reactRun {
	t.Helper()
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	return runReactAt(t, reactStore(t), apiURL, command, request)
}

func runReactAt(t *testing.T, dbPath, apiURL, command, request string) reactRun {
	t.Helper()
	var out bytes.Buffer
	err := RunWithInput(context.Background(), []string{command, "--db", dbPath, "--request-stdin", "--api-url", apiURL}, strings.NewReader(request), &out, "test")
	var events []map[string]any
	sc := bufio.NewScanner(bytes.NewReader(out.Bytes()))
	for sc.Scan() {
		var ev map[string]any
		if json.Unmarshal(sc.Bytes(), &ev) != nil {
			t.Fatalf("malformed event line %q", sc.Text())
		}
		events = append(events, ev)
	}
	return reactRun{runResult: runResult{events: events, err: err}, stdout: out.String()}
}

func doneField(t *testing.T, run reactRun, field string) map[string]any {
	t.Helper()
	if run.err != nil || len(run.events) == 0 || last(run.runResult)["event"] != "done" {
		t.Fatalf("not done: %v %s", run.err, run.stdout)
	}
	value, ok := last(run.runResult)[field].(map[string]any)
	if !ok {
		t.Fatalf("done has no %s: %s", field, run.stdout)
	}
	return value
}

func mirrorRow(t *testing.T, dbPath string) map[string]string {
	t.Helper()
	db := openDB(t, dbPath)
	row := map[string]string{}
	var raw, text, normalized, user, updated, source string
	err := db.QueryRow(`select raw_json,text,normalized_text,user_id,updated_at,source_name from messages where channel_id='C1' and ts=?`, reactTS).Scan(&raw, &text, &normalized, &user, &updated, &source)
	if err != nil {
		t.Fatal(err)
	}
	row["raw_json"], row["text"], row["normalized_text"], row["user_id"], row["updated_at"], row["source_name"] = raw, text, normalized, user, updated, source
	return row
}

func jsonPath(t *testing.T, raw string, key string) any {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		t.Fatal(err)
	}
	return value[key]
}

func reactionsGetAnswer(reactions string) string {
	field := ""
	if reactions != "" {
		field = `,"reactions":` + reactions
	}
	return `{"ok":true,"type":"message","channel":"C1","message":{"type":"message","user":"U1ANA","text":"hello","ts":"` + reactTS + `"` + field + `}}`
}

const newReactions = `[{"name":"tada","users":["U2DEV"],"count":1},{"name":"partyparrot","users":["U0SELF"],"count":1}]`

func TestReactRefusesMalformedRequestsBeforeAnyCall(t *testing.T) {
	cases := map[string]string{
		"unknown field":         reactRequest(map[string]any{"user": "U9OTHER"}),
		"message_ts list":       reactRequest(map[string]any{"message_ts": []string{reactTS, "1700000200.000100"}}),
		"name list":             reactRequest(map[string]any{"name": []string{"partyparrot", "tada"}}),
		"name number":           reactRequest(map[string]any{"name": 1}),
		"message_ts number":     reactRequest(map[string]any{"message_ts": 1700000100.0001}),
		"name comma list":       reactRequest(map[string]any{"name": "partyparrot,tada"}),
		"name with space":       reactRequest(map[string]any{"name": "party parrot"}),
		"name with colons":      reactRequest(map[string]any{"name": ":partyparrot:"}),
		"empty name":            reactRequest(map[string]any{"name": ""}),
		"empty conversation":    reactRequest(map[string]any{"conversation_id": ""}),
		"empty team":            reactRequest(map[string]any{"team_id": ""}),
		"missing self":          reactRequest(map[string]any{"self_id": nil}),
		"bad message_ts":        reactRequest(map[string]any{"message_ts": "yesterday"}),
		"action toggle":         reactRequest(map[string]any{"action": "toggle"}),
		"empty action":          reactRequest(map[string]any{"action": ""}),
		"bad request_id":        reactRequest(map[string]any{"request_id": "r1"}),
		"empty authorization":   reactRequest(map[string]any{"authorization_id": ""}),
		"two requests":          reactRequest(nil) + reactRequest(nil),
		"not an object":         `[` + reactRequest(nil) + `]`,
		"users list for others": reactRequest(map[string]any{"users": []string{"U2DEV"}}),
	}
	for _, command := range []string{"react", "reaction-status"} {
		for name, request := range cases {
			t.Run(command+"/"+name, func(t *testing.T) {
				rs := newReactServer(t, func(method string, _ url.Values, w http.ResponseWriter) {
					_, _ = io.WriteString(w, `{"ok":true}`)
				})
				run := runReact(t, rs.url, command, request)
				var exit *ExitError
				if !errors.As(run.err, &exit) || exit.Status != 2 || last(run.runResult)["code"] != CodeUsage {
					t.Fatalf("not refused as usage: %v %s", run.err, run.stdout)
				}
				if n := rs.count(""); n != 0 {
					t.Fatalf("%d calls before refusal", n)
				}
				if strings.Contains(run.stdout, "partyparrot") {
					t.Fatalf("emoji name in output: %s", run.stdout)
				}
			})
		}
	}
}

func TestReactNeedsRequestStdinAndEnvironmentSession(t *testing.T) {
	dbPath := reactStore(t)
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	for _, command := range []string{"react", "reaction-status"} {
		var out bytes.Buffer
		err := RunWithInput(context.Background(), []string{command, "--db", dbPath}, strings.NewReader(reactRequest(nil)), &out, "test")
		var exit *ExitError
		if !errors.As(err, &exit) || exit.Status != 2 {
			t.Fatalf("%s without --request-stdin: %v %s", command, err, out.String())
		}
	}
	t.Setenv("SLACK_TOKEN", "")
	var out bytes.Buffer
	err := RunWithInput(context.Background(), []string{"react", "--db", dbPath, "--request-stdin"}, strings.NewReader(reactRequest(nil)), &out, "test")
	var exit *ExitError
	if !errors.As(err, &exit) || exit.Status != 2 {
		t.Fatalf("react without session: %v %s", err, out.String())
	}
}

func TestReactOutcomes(t *testing.T) {
	type answer struct {
		status     int
		retryAfter string
		body       string
		drop       bool
	}
	slackError := func(code string) answer { return answer{status: 200, body: `{"ok":false,"error":"` + code + `"}`} }
	rejected := func(code string) map[string]any { return map[string]any{"state": "rejected", "code": code} }
	confirmed := map[string]any{"state": "confirmed", "mirror": "fresh"}
	uncertain := map[string]any{"state": "uncertain"}
	cases := []struct {
		name   string
		action string
		answer answer
		want   map[string]any
	}{
		{"add ok", "add", answer{status: 200, body: `{"ok":true}`}, confirmed},
		{"remove ok", "remove", answer{status: 200, body: `{"ok":true}`}, confirmed},
		{"add already_reacted", "add", slackError("already_reacted"), confirmed},
		{"remove no_reaction", "remove", slackError("no_reaction"), confirmed},
		{"add no_reaction", "add", slackError("no_reaction"), rejected("no_reaction")},
		{"remove already_reacted", "remove", slackError("already_reacted"), rejected("already_reacted")},
		{"too_many_reactions", "add", slackError("too_many_reactions"), rejected("too_many_reactions")},
		{"too_many_emoji", "add", slackError("too_many_emoji"), rejected("too_many_emoji")},
		{"invalid_name", "add", slackError("invalid_name"), rejected("invalid_name")},
		{"message_not_found", "add", slackError("message_not_found"), rejected("message_not_found")},
		{"channel_not_found", "remove", slackError("channel_not_found"), rejected("channel_not_found")},
		{"is_archived", "add", slackError("is_archived"), rejected("is_archived")},
		{"not_in_channel", "add", slackError("not_in_channel"), rejected("not_in_channel")},
		{"not_reactable", "add", slackError("not_reactable"), rejected("not_reactable")},
		{"ratelimited 429 with retry-after", "add", answer{status: 429, retryAfter: "7", body: `{"ok":false,"error":"ratelimited"}`}, map[string]any{"state": "rejected", "code": "ratelimited", "retry_after": float64(7)}},
		{"ratelimited without retry-after", "add", slackError("ratelimited"), rejected("ratelimited")},
		{"server error", "add", answer{status: 500, body: `oops`}, uncertain},
		{"malformed body", "add", answer{status: 200, body: `{"ok":`}, uncertain},
		{"fatal_error", "add", slackError("fatal_error"), uncertain},
		{"internal_error", "remove", slackError("internal_error"), uncertain},
		{"connection lost after request", "add", answer{drop: true}, uncertain},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rs := newReactServer(t, func(method string, form url.Values, w http.ResponseWriter) {
				switch method {
				case "reactions.add", "reactions.remove":
					a := tc.answer
					if a.drop {
						conn, _, err := w.(http.Hijacker).Hijack()
						if err == nil {
							_ = conn.Close()
						}
						return
					}
					if a.retryAfter != "" {
						w.Header().Set("Retry-After", a.retryAfter)
					}
					w.WriteHeader(a.status)
					_, _ = io.WriteString(w, a.body)
				case "reactions.get":
					_, _ = io.WriteString(w, reactionsGetAnswer(newReactions))
				default:
					t.Errorf("unexpected method %s", method)
				}
			})
			run := runReact(t, rs.url, "react", reactRequest(map[string]any{"action": tc.action}))
			got := doneField(t, run, "react")
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("result = %v, want %v", got, tc.want)
			}
			write := "reactions." + tc.action
			if n := rs.count(write); n != 1 {
				t.Fatalf("%s calls = %d, want exactly 1", write, n)
			}
			other := map[string]string{"add": "reactions.remove", "remove": "reactions.add"}[tc.action]
			if n := rs.count(other); n != 0 {
				t.Fatalf("%s called %d times", other, n)
			}
			form := rs.form(write)
			if form.Get("channel") != "C1" || form.Get("timestamp") != reactTS || form.Get("name") != "partyparrot" || len(form["name"]) != 1 {
				t.Fatalf("write form = %v", form)
			}
			for key := range form {
				if key != "channel" && key != "timestamp" && key != "name" && key != "token" {
					t.Fatalf("write form carries %s", key)
				}
			}
			wantGets := 0
			if tc.want["state"] == "confirmed" {
				wantGets = 1
			}
			if n := rs.count("reactions.get"); n != wantGets {
				t.Fatalf("reactions.get calls = %d, want %d", n, wantGets)
			}
			if strings.Contains(run.stdout, "partyparrot") || strings.Contains(run.stdout, "xoxc") || strings.Contains(run.stdout, "xoxd") {
				t.Fatalf("name or credential in output: %s", run.stdout)
			}
		})
	}
}

func TestReactConfirmedReplacesMirrorReactions(t *testing.T) {
	rs := newReactServer(t, func(method string, form url.Values, w http.ResponseWriter) {
		switch method {
		case "reactions.add":
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "reactions.get":
			_, _ = io.WriteString(w, reactionsGetAnswer(newReactions))
		default:
			t.Errorf("unexpected method %s", method)
		}
	})
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	dbPath := reactStore(t)
	before := mirrorRow(t, dbPath)
	run := runReactAt(t, dbPath, rs.url, "react", reactRequest(nil))
	if got := doneField(t, run, "react"); !reflect.DeepEqual(got, map[string]any{"state": "confirmed", "mirror": "fresh"}) {
		t.Fatalf("result = %v", got)
	}
	get := rs.form("reactions.get")
	if get.Get("channel") != "C1" || get.Get("timestamp") != reactTS || get.Get("full") != "true" {
		t.Fatalf("reactions.get form = %v", get)
	}
	after := mirrorRow(t, dbPath)
	var want any
	_ = json.Unmarshal([]byte(newReactions), &want)
	if got := jsonPath(t, after["raw_json"], "reactions"); !reflect.DeepEqual(got, want) {
		t.Fatalf("mirror reactions = %v", got)
	}
	for _, key := range []string{"type", "user", "text", "ts", "blocks"} {
		if !reflect.DeepEqual(jsonPath(t, after["raw_json"], key), jsonPath(t, before["raw_json"], key)) {
			t.Fatalf("raw_json %s changed", key)
		}
	}
	for _, column := range []string{"text", "normalized_text", "user_id", "updated_at", "source_name"} {
		if after[column] != before[column] {
			t.Fatalf("%s changed: %q -> %q", column, before[column], after[column])
		}
	}
}

func TestReactRemovingTheLastReactionDropsTheArray(t *testing.T) {
	rs := newReactServer(t, func(method string, form url.Values, w http.ResponseWriter) {
		switch method {
		case "reactions.remove":
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "reactions.get":
			_, _ = io.WriteString(w, reactionsGetAnswer(""))
		}
	})
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	dbPath := reactStore(t)
	run := runReactAt(t, dbPath, rs.url, "react", reactRequest(map[string]any{"name": "tada", "action": "remove"}))
	if got := doneField(t, run, "react"); !reflect.DeepEqual(got, map[string]any{"state": "confirmed", "mirror": "fresh"}) {
		t.Fatalf("result = %v", got)
	}
	raw := mirrorRow(t, dbPath)["raw_json"]
	if strings.Contains(raw, `"reactions"`) || jsonPath(t, raw, "text") != "hello" {
		t.Fatalf("raw_json = %s", raw)
	}
}

func TestReactConfirmedWhenReadBackFailsOrRowIsMissing(t *testing.T) {
	cases := map[string]string{
		"read refused":   `{"ok":false,"error":"message_not_found"}`,
		"read 500":       ``,
		"read malformed": `{"ok":true,"message":`,
		"other message":  `{"ok":true,"type":"message","channel":"C1","message":{"ts":"1700000999.000100","reactions":[{"name":"x","users":["U0SELF"],"count":1}]}}`,
		"not an array":   `{"ok":true,"type":"message","channel":"C1","message":{"ts":"` + reactTS + `","reactions":{"name":"x"}}}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			rs := newReactServer(t, func(method string, form url.Values, w http.ResponseWriter) {
				if method == "reactions.add" {
					_, _ = io.WriteString(w, `{"ok":true}`)
					return
				}
				if body == "" {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				_, _ = io.WriteString(w, body)
			})
			t.Setenv("SLACK_TOKEN", "xoxc-good")
			t.Setenv("SLACK_COOKIE", "xoxd-good")
			dbPath := reactStore(t)
			before := mirrorRow(t, dbPath)
			run := runReactAt(t, dbPath, rs.url, "react", reactRequest(nil))
			if got := doneField(t, run, "react"); !reflect.DeepEqual(got, map[string]any{"state": "confirmed", "mirror": "stale"}) {
				t.Fatalf("result = %v", got)
			}
			if after := mirrorRow(t, dbPath); after["raw_json"] != before["raw_json"] {
				t.Fatalf("mirror changed on a failed read-back: %s", after["raw_json"])
			}
		})
	}
	t.Run("row not held", func(t *testing.T) {
		rs := newReactServer(t, func(method string, form url.Values, w http.ResponseWriter) {
			if method == "reactions.add" {
				_, _ = io.WriteString(w, `{"ok":true}`)
				return
			}
			_, _ = io.WriteString(w, reactionsGetAnswer(newReactions))
		})
		t.Setenv("SLACK_TOKEN", "xoxc-good")
		t.Setenv("SLACK_COOKIE", "xoxd-good")
		dbPath := reactStore(t)
		db := openDB(t, dbPath)
		if _, err := db.Exec(`delete from messages`); err != nil {
			t.Fatal(err)
		}
		run := runReactAt(t, dbPath, rs.url, "react", reactRequest(nil))
		if got := doneField(t, run, "react"); !reflect.DeepEqual(got, map[string]any{"state": "confirmed", "mirror": "absent"}) {
			t.Fatalf("result = %v", got)
		}
		if n := count(t, db, `select count(*) from messages`); n != 0 {
			t.Fatalf("mirror write created %d rows", n)
		}
	})
}

func TestReactIdentityMismatchIsNotDispatched(t *testing.T) {
	rs := newReactServer(t, func(method string, form url.Values, w http.ResponseWriter) {
		t.Errorf("unexpected method %s", method)
	})
	run := runReact(t, rs.url, "react", reactRequest(map[string]any{"self_id": "U9OTHER"}))
	if got := doneField(t, run, "react"); !reflect.DeepEqual(got, map[string]any{"state": "rejected", "code": "identity-mismatch"}) {
		t.Fatalf("result = %v", got)
	}
	if n := rs.count(""); n != 0 {
		t.Fatalf("%d calls after a held identity mismatch", n)
	}
	status := runReact(t, rs.url, "reaction-status", reactRequest(map[string]any{"team_id": "T9OTHER"}))
	if got := doneField(t, status, "reaction_status"); !reflect.DeepEqual(got, map[string]any{"state": "unavailable"}) {
		t.Fatalf("status = %v", got)
	}
}

func TestReactRemoteIdentityMismatchIsNotDispatched(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/auth.test" {
			_, _ = io.WriteString(w, `{"ok":true,"team_id":"T0TEAM","user_id":"U9OTHER"}`)
			return
		}
		t.Errorf("unexpected %s", r.URL.Path)
	}))
	defer srv.Close()
	allowTestHost(strings.TrimPrefix(srv.URL, "http://"))
	run := runReact(t, srv.URL+"/api/", "react", reactRequest(nil))
	if got := doneField(t, run, "react"); !reflect.DeepEqual(got, map[string]any{"state": "rejected", "code": "identity-mismatch"}) {
		t.Fatalf("result = %v", got)
	}
}

func TestReactUnreachableBeforeDispatchIsRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	base := srv.URL + "/api/"
	allowTestHost(strings.TrimPrefix(srv.URL, "http://"))
	srv.Close()
	run := runReact(t, base, "react", reactRequest(nil))
	got := doneField(t, run, "react")
	if got["state"] != "rejected" || got["code"] != CodeOffline {
		t.Fatalf("result = %v", got)
	}
}

func TestReactionStatusMakesNoWriteCall(t *testing.T) {
	rs := newReactServer(t, func(method string, form url.Values, w http.ResponseWriter) {
		if method != "reactions.get" {
			t.Errorf("reaction-status called %s", method)
			_, _ = io.WriteString(w, `{"ok":false,"error":"refused_by_test"}`)
			return
		}
		_, _ = io.WriteString(w, reactionsGetAnswer(newReactions))
	})
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	for _, action := range []string{"add", "remove"} {
		dbPath := reactStore(t)
		run := runReactAt(t, dbPath, rs.url, "reaction-status", reactRequest(map[string]any{"action": action}))
		if got := doneField(t, run, "reaction_status"); !reflect.DeepEqual(got, map[string]any{"state": "read", "mirror": "fresh"}) {
			t.Fatalf("status = %v", got)
		}
		var want any
		_ = json.Unmarshal([]byte(newReactions), &want)
		if got := jsonPath(t, mirrorRow(t, dbPath)["raw_json"], "reactions"); !reflect.DeepEqual(got, want) {
			t.Fatalf("mirror reactions = %v", got)
		}
	}
	if rs.count("reactions.add")+rs.count("reactions.remove") != 0 || rs.count("reactions.get") != 2 {
		t.Fatalf("calls = %v", rs.calls)
	}
	// The read needs only the target: name, action and the ids may be left out.
	dbPath := reactStore(t)
	run := runReactAt(t, dbPath, rs.url, "reaction-status", reactRequest(map[string]any{"name": nil, "action": nil, "request_id": nil, "authorization_id": nil}))
	if got := doneField(t, run, "reaction_status"); got["state"] != "read" {
		t.Fatalf("status without write fields = %v", got)
	}
}

func TestReactionStatusUnavailableWhenTheReadFails(t *testing.T) {
	rs := newReactServer(t, func(method string, form url.Values, w http.ResponseWriter) {
		if method != "reactions.get" {
			t.Errorf("reaction-status called %s", method)
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	dbPath := reactStore(t)
	before := mirrorRow(t, dbPath)
	run := runReactAt(t, dbPath, rs.url, "reaction-status", reactRequest(nil))
	if got := doneField(t, run, "reaction_status"); !reflect.DeepEqual(got, map[string]any{"state": "unavailable"}) {
		t.Fatalf("status = %v", got)
	}
	if mirrorRow(t, dbPath)["raw_json"] != before["raw_json"] {
		t.Fatal("mirror changed on a failed read")
	}
}

func TestExtVersionIsSevenAndUpgradesExt6Store(t *testing.T) {
	if ExtVersion != 7 {
		t.Fatalf("ExtVersion = %d, want 7", ExtVersion)
	}
	path := reactStore(t)
	db := openDB(t, path)
	if _, err := db.Exec(`update brief_ext set version = 6`); err != nil {
		t.Fatal(err)
	}
	res := runOffline(t, "init-store", "--db", path)
	if res.err != nil || last(res)["ext_version"] != float64(7) {
		t.Fatalf("init-store: %v %v", res.err, res.events)
	}
	if n := count(t, db, `select version from brief_ext`); n != 7 {
		t.Fatalf("ext version = %d", n)
	}
	if n := count(t, db, `select count(*) from messages`) + count(t, db, `select count(*) from brief_self`); n != 2 {
		t.Fatal("upgrade lost rows")
	}
}

// withReactBudget shortens the step budgets for one test.
func withReactBudget(t *testing.T, auth, write, read time.Duration) {
	t.Helper()
	saved := reactBudget
	reactBudget.Auth, reactBudget.Write, reactBudget.Read = auth, write, read
	t.Cleanup(func() { reactBudget = saved })
}

// One react run (auth.test, the write, the read-back with its mirror write)
// fits the caller's 45 s deadline with room for the store open.
func TestReactBudgetFitsTheCallerDeadline(t *testing.T) {
	if total := reactBudget.Auth + reactBudget.Write + reactBudget.Read; total > 35*time.Second {
		t.Fatalf("react budget = %s, want at most 35s of the caller's 45s", total)
	}
	if reactBudget.Write <= 0 || reactBudget.Read <= 0 || reactBudget.Auth <= 0 {
		t.Fatalf("budget = %+v", reactBudget)
	}
}

func TestReactReadBackOverBudgetIsConfirmedStale(t *testing.T) {
	withReactBudget(t, 2*time.Second, 2*time.Second, 300*time.Millisecond)
	release := make(chan struct{})
	rs := newReactServer(t, func(method string, form url.Values, w http.ResponseWriter) {
		if method == "reactions.add" {
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		select { // the read-back never answers within its budget
		case <-release:
		case <-time.After(5 * time.Second):
		}
	})
	t.Cleanup(func() { close(release) }) // runs before the server closes
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	dbPath := reactStore(t)
	before := mirrorRow(t, dbPath)
	started := time.Now()
	run := runReactAt(t, dbPath, rs.url, "react", reactRequest(nil))
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("run took %s, over its budget", elapsed)
	}
	if got := doneField(t, run, "react"); !reflect.DeepEqual(got, map[string]any{"state": "confirmed", "mirror": "stale"}) {
		t.Fatalf("result = %v", got)
	}
	if mirrorRow(t, dbPath)["raw_json"] != before["raw_json"] {
		t.Fatal("mirror changed")
	}
}

func TestReactWriteOverBudgetIsUncertain(t *testing.T) {
	withReactBudget(t, 2*time.Second, 300*time.Millisecond, 2*time.Second)
	release := make(chan struct{})
	rs := newReactServer(t, func(method string, form url.Values, w http.ResponseWriter) {
		if method != "reactions.add" {
			t.Errorf("unexpected method %s", method)
		}
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
	})
	t.Cleanup(func() { close(release) }) // runs before the server closes
	started := time.Now()
	run := runReact(t, rs.url, "react", reactRequest(nil))
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("run took %s, over its budget", elapsed)
	}
	if got := doneField(t, run, "react"); !reflect.DeepEqual(got, map[string]any{"state": "uncertain"}) {
		t.Fatalf("result = %v", got)
	}
}

// A sync that holds the store's write lock makes the mirror write fail inside
// the read budget: the write happened, so the result is confirmed and stale.
func TestReactLockedMirrorWriteIsConfirmedStale(t *testing.T) {
	withReactBudget(t, 2*time.Second, 2*time.Second, 500*time.Millisecond)
	dbPath := reactStore(t)
	locker := openDB(t, dbPath)
	var lock *sql.Conn
	t.Cleanup(func() {
		if lock != nil {
			_, _ = lock.ExecContext(context.Background(), `rollback`)
			_ = lock.Close()
		}
	})
	rs := newReactServer(t, func(method string, form url.Values, w http.ResponseWriter) {
		switch method {
		case "reactions.add":
			_, _ = io.WriteString(w, `{"ok":true}`)
		case "reactions.get":
			conn, err := locker.Conn(context.Background())
			if err == nil {
				_, err = conn.ExecContext(context.Background(), `begin immediate`)
			}
			if err != nil {
				t.Errorf("lock: %v", err)
			}
			lock = conn
			_, _ = io.WriteString(w, reactionsGetAnswer(newReactions))
		}
	})
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	started := time.Now()
	run := runReactAt(t, dbPath, rs.url, "react", reactRequest(nil))
	if elapsed := time.Since(started); elapsed > 4*time.Second {
		t.Fatalf("run took %s, over its budget", elapsed)
	}
	if got := doneField(t, run, "react"); !reflect.DeepEqual(got, map[string]any{"state": "confirmed", "mirror": "stale"}) {
		t.Fatalf("result = %v", got)
	}
}

func TestReactionStatusReportsAbsentRow(t *testing.T) {
	rs := newReactServer(t, func(method string, form url.Values, w http.ResponseWriter) {
		if method != "reactions.get" {
			t.Errorf("reaction-status called %s", method)
		}
		_, _ = io.WriteString(w, reactionsGetAnswer(newReactions))
	})
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	dbPath := reactStore(t)
	db := openDB(t, dbPath)
	if _, err := db.Exec(`delete from messages`); err != nil {
		t.Fatal(err)
	}
	run := runReactAt(t, dbPath, rs.url, "reaction-status", reactRequest(nil))
	if got := doneField(t, run, "reaction_status"); !reflect.DeepEqual(got, map[string]any{"state": "read", "mirror": "absent"}) {
		t.Fatalf("status = %v", got)
	}
}
