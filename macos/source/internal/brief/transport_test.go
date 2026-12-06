package brief

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
	// slept records every wait the transport asked for.
	slept []time.Duration
}

func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }

func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.slept = append(c.slept, d)
	c.now = c.now.Add(d)
	return nil
}

func newTestTransport(t *testing.T, handler http.HandlerFunc) (*Transport, *httptest.Server, *fakeClock) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	allowTestHost(u.Host)
	clock := &fakeClock{now: time.Unix(1_700_000_000, 0)}
	tr := &Transport{
		Session:   Session{Token: "xoxc-test", Cookie: "xoxd-abc%2Fdef"},
		UserAgent: "Brief/test slacrawl-fork/test",
		Budgets:   Budgets{ClassHistory: 40, ClassFiles: 20, ClassMeta: 30},
		Sleep:     clock.Sleep,
		Now:       clock.Now,
	}
	return tr, srv, clock
}

func post(t *testing.T, client *http.Client, base, method string) (*http.Response, error) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, base+"/api/"+method, strings.NewReader("token=xoxc-test"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	return resp, err
}

func TestTransportAddsCookieAndUserAgent(t *testing.T) {
	var gotCookie, gotUA string
	tr, srv, _ := newTestTransport(t, func(w http.ResponseWriter, r *http.Request) {
		gotCookie, gotUA = r.Header.Get("Cookie"), r.Header.Get("User-Agent")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	if _, err := post(t, &http.Client{Transport: tr}, srv.URL, "auth.test"); err != nil {
		t.Fatal(err)
	}
	if gotCookie != "d=xoxd-abc%2Fdef" {
		t.Fatalf("cookie = %q", gotCookie)
	}
	if gotUA != "Brief/test slacrawl-fork/test" {
		t.Fatalf("user agent = %q", gotUA)
	}
}

func TestTransportRefusesMethodsOutsideAllowlist(t *testing.T) {
	called := false
	tr, srv, _ := newTestTransport(t, func(w http.ResponseWriter, r *http.Request) { called = true })
	for _, method := range []string{"conversations.list", "users.list", "conversations.mark", "conversations.join",
		"subscriptions.thread.mark", "subscriptions.thread.add", "subscriptions.thread.remove", "emoji.adminList", "emoji.add", "emoji.remove",
		"chat.update", "chat.delete", "reactions.list", "chat.postEphemeral"} {
		_, err := post(t, &http.Client{Transport: tr}, srv.URL, method)
		if !errors.Is(err, ErrMethodNotAllowed) {
			t.Fatalf("%s: err = %v, want method-not-allowed", method, err)
		}
	}
	if called {
		t.Fatal("a refused method reached the server")
	}
	for _, method := range []string{"emoji.list", "reactions.add", "reactions.remove", "reactions.get"} {
		if _, err := post(t, &http.Client{Transport: tr}, srv.URL, method); err != nil {
			t.Fatalf("%s should be allowed: %v", method, err)
		}
	}
}

// Reaction writes share the send class (one explicit dispatch, no 429 retry);
// the read-back shares send-status' read class.
func TestReactionMethodsUseSendAndReadClasses(t *testing.T) {
	for method, want := range map[string]Class{"reactions.add": ClassSend, "reactions.remove": ClassSend, "reactions.get": ClassHistory} {
		if got, ok := allowedMethods[method]; !ok || got != want {
			t.Fatalf("%s class = %q (%v), want %q", method, got, ok, want)
		}
	}
}

func TestTransportRefusesOtherHosts(t *testing.T) {
	tr := &Transport{}
	for _, raw := range []string{"https://example.com/api/auth.test", "http://slack.com/api/auth.test", "https://slack.com.evil.io/api/auth.test"} {
		req, _ := http.NewRequest(http.MethodPost, raw, nil)
		if _, err := tr.RoundTrip(req); !errors.Is(err, ErrHostNotAllowed) {
			t.Fatalf("%s: err = %v", raw, err)
		}
	}
	for _, host := range []string{"slack.com", "acme.slack.com", "files.slack.com", "edgeapi.slack.com:443"} {
		if !IsSlackHost(host) {
			t.Fatalf("%s should be a Slack host", host)
		}
	}
}

func TestTransportSpacesRequestsByClass(t *testing.T) {
	tr, srv, clock := newTestTransport(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"ok":true}`) })
	client := &http.Client{Transport: tr}
	for i := 0; i < 3; i++ {
		if _, err := post(t, client, srv.URL, "conversations.history"); err != nil {
			t.Fatal(err)
		}
	}
	// 40/min → 1.5 s between history requests; the first request does not wait.
	if len(clock.slept) != 2 || clock.slept[0] != 1500*time.Millisecond || clock.slept[1] != 1500*time.Millisecond {
		t.Fatalf("slept = %v", clock.slept)
	}
}

func TestTransportWaitsTwiceRetryAfterThenPauses(t *testing.T) {
	calls := 0
	tr, srv, clock := newTestTransport(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	client := &http.Client{Transport: tr}
	if _, err := post(t, client, srv.URL, "conversations.history"); err != nil {
		t.Fatal(err)
	}
	if calls != 2 || clock.slept[len(clock.slept)-1] < 14*time.Second {
		t.Fatalf("calls = %d slept = %v", calls, clock.slept)
	}

	tr2, srv2, _ := newTestTransport(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	var limited []time.Duration
	tr2.OnRateLimited = func(_ string, d time.Duration) { limited = append(limited, d) }
	if _, err := post(t, &http.Client{Transport: tr2}, srv2.URL, "conversations.history"); !errors.Is(err, ErrRatePaused) {
		t.Fatalf("err = %v, want rate-paused", err)
	}
	if len(limited) != 2 || limited[0] != 6*time.Second {
		t.Fatalf("limited = %v", limited)
	}
}

func TestTransportFilesCarryBearerAndCookie(t *testing.T) {
	var auth, cookie string
	tr, srv, _ := newTestTransport(t, func(w http.ResponseWriter, r *http.Request) {
		auth, cookie = r.Header.Get("Authorization"), r.Header.Get("Cookie")
		_, _ = io.WriteString(w, "bytes")
	})
	resp, err := (&http.Client{Transport: tr}).Get(srv.URL + "/files-pri/T1-F1/download/a.png")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if auth != "Bearer xoxc-test" || cookie != "d=xoxd-abc%2Fdef" {
		t.Fatalf("auth=%q cookie=%q", auth, cookie)
	}
}

func TestTransportOneRequestInFlight(t *testing.T) {
	var mu sync.Mutex
	inFlight, maxInFlight := 0, 0
	tr, srv, _ := newTestTransport(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
		mu.Lock()
		inFlight--
		mu.Unlock()
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	client := &http.Client{Transport: tr}
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); _, _ = post(t, client, srv.URL, "users.info") }()
	}
	wg.Wait()
	if maxInFlight != 1 {
		t.Fatalf("max in flight = %d", maxInFlight)
	}
}

// The allowlist is exactly the reviewed methods; erase-message (0.2.6) added
// none, since it never contacts Slack. emoji (0.2.8) added emoji.list.
// react and reaction-status (0.2.9) added reactions.add, .remove and .get.
func TestAllowedMethodsAreExactlyTheReviewedOnes(t *testing.T) {
	got := AllowedMethods()
	sort.Strings(got)
	want := []string{"auth.signout", "auth.test", "chat.postMessage", "client.counts", "client.userBoot",
		"conversations.history", "conversations.info", "conversations.replies", "emoji.list", "reactions.add", "reactions.get", "reactions.remove",
		"search.messages", "subscriptions.thread.getView", "users.channelSections.list", "users.info"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("allowlist = %v", got)
	}
}
