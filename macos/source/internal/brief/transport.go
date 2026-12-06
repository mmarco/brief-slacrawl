// Package brief holds the Brief fork's additions to slacrawl: cookie
// authentication with the user's own web session, a fixed request pace, a
// compiled-in allowlist of Slack methods and the `slacrawl brief` commands.
// Brief (openspec change add-slack-source, D115) reads slacrawl.db read-only;
// everything Slack-specific stays in this fork.
package brief

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Class groups Slack requests that share one per-minute budget.
type Class string

const (
	ClassHistory Class = "history" // conversations.history, conversations.replies
	ClassFiles   Class = "files"   // file downloads
	ClassSearch  Class = "search"  // search.messages
	ClassMeta    Class = "meta"    // auth, info, counts, boot, sections
	ClassSend    Class = "send"    // one explicit chat.postMessage or reaction dispatch
)

// allowedMethods is every Slack Web API method the fork may call.
// chat.postMessage writes a message; reactions.add and reactions.remove write
// the user's own reaction on one message; auth.signout ends only Brief's
// session.
var allowedMethods = map[string]Class{
	"auth.test":                  ClassMeta,
	"auth.signout":               ClassMeta,
	"chat.postMessage":           ClassSend,
	"conversations.info":         ClassMeta,
	"conversations.history":      ClassHistory,
	"conversations.replies":      ClassHistory,
	"users.info":                 ClassMeta,
	"client.counts":              ClassMeta,
	"client.userBoot":            ClassMeta,
	"users.channelSections.list": ClassMeta,
	"search.messages":            ClassSearch,
	// The workspace's custom emoji list: names, image addresses and aliases.
	// It is the one workspace-wide listing the fork makes (Brief change
	// add-slack-custom-emoji-images). emoji.adminList stays refused.
	"emoji.list": ClassMeta,
	// The client's Threads view: a read. The probe of 2026-10-04 showed it
	// changes no read state (docs/validation/slack-thread-probe.md in Brief).
	// subscriptions.thread.mark/add/remove are writes and stay refused.
	"subscriptions.thread.getView": ClassMeta,
	// `react` and `reaction-status` (Brief change add-emoji-reactions-and-picker):
	// the writes add or remove the user's own reaction on one named message and
	// share chat.postMessage's class (one dispatch, a 429 passed through, never
	// retried); the read-back of that one message shares send-status' read
	// class. reactions.list stays refused.
	"reactions.add":    ClassSend,
	"reactions.remove": ClassSend,
	"reactions.get":    ClassHistory,
}

// AllowedMethods lists the allowlist, for tests and `slacrawl brief methods`.
func AllowedMethods() []string {
	out := make([]string, 0, len(allowedMethods))
	for m := range allowedMethods {
		out = append(out, m)
	}
	return out
}

var (
	// ErrRatePaused means Slack rate-limited two consecutive requests; the
	// caller stops and Brief pauses the workspace (D119).
	ErrRatePaused = errors.New("rate-paused")
	// ErrMethodNotAllowed means a request named a Slack method outside the allowlist.
	ErrMethodNotAllowed = errors.New("method-not-allowed")
	// ErrHostNotAllowed means a request went to a host that is not Slack's.
	ErrHostNotAllowed = errors.New("host-not-allowed")
	ErrYieldRequested = errors.New("yield-requested")
)

// Budgets is requests per minute for each class. A missing or zero class
// falls back to meta's budget, and a zero meta budget means 30.
type Budgets map[Class]int

func (b Budgets) interval(c Class) time.Duration {
	rpm := b[c]
	if rpm <= 0 {
		rpm = b[ClassMeta]
	}
	if rpm <= 0 {
		rpm = 30
	}
	return time.Minute / time.Duration(rpm)
}

// Session is the user's own web session: the xoxc token and the d cookie.
type Session struct {
	Token  string
	Cookie string
}

// Transport adds the session cookie and Brief's User-Agent to every request,
// refuses non-Slack hosts and non-allowlisted methods, keeps one request in
// flight, spaces requests by class budget and handles 429s (D119).
type Transport struct {
	Base      http.RoundTripper
	Session   Session
	UserAgent string
	Budgets   Budgets
	// OnRateLimited is told each 429 and the wait chosen (twice Retry-After).
	OnRateLimited func(method string, wait time.Duration)

	Sleep     func(context.Context, time.Duration) error
	Now       func() time.Time
	YieldFile string

	flight      sync.Mutex
	mu          sync.Mutex
	last        map[Class]time.Time
	consecutive int
}

// IsSlackHost reports whether host is slack.com or a subdomain of it.
func IsSlackHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if i := strings.LastIndexByte(host, ':'); i >= 0 && !strings.Contains(host[i:], "]") {
		host = host[:i]
	}
	return host == "slack.com" || strings.HasSuffix(host, ".slack.com")
}

// MethodOf returns the Web API method of an /api/<method> path, else "".
func MethodOf(path string) string {
	i := strings.Index(path, "/api/")
	if i < 0 {
		return ""
	}
	return strings.Trim(path[i+len("/api/"):], "/")
}

func (t *Transport) classify(req *http.Request) (Class, string, error) {
	if req.URL.Scheme != "https" && !testHost(req.URL.Host) {
		return "", "", ErrHostNotAllowed
	}
	if !IsSlackHost(req.URL.Host) && !testHost(req.URL.Host) {
		return "", "", ErrHostNotAllowed
	}
	if method := MethodOf(req.URL.Path); method != "" {
		class, ok := allowedMethods[method]
		if !ok {
			return "", method, fmt.Errorf("%w: %s", ErrMethodNotAllowed, method)
		}
		return class, method, nil
	}
	if req.Method != http.MethodGet {
		return "", "", fmt.Errorf("%w: %s %s", ErrMethodNotAllowed, req.Method, req.URL.Path)
	}
	return ClassFiles, "file", nil
}

// testHost lets unit tests point the transport at an httptest server. It is
// set only by tests in this package and by the brief commands' --api-url,
// which Brief never passes.
var testHosts sync.Map

func allowTestHost(host string) { testHosts.Store(host, true) }

func testHost(host string) bool { _, ok := testHosts.Load(host); return ok }

func (t *Transport) sleep(ctx context.Context, d time.Duration) error {
	if t.Sleep != nil {
		return t.Sleep(ctx, d)
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (t *Transport) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *Transport) wait(ctx context.Context, class Class) error {
	t.mu.Lock()
	if t.last == nil {
		t.last = map[Class]time.Time{}
	}
	prev, seen := t.last[class]
	t.mu.Unlock()
	if seen {
		if d := prev.Add(t.Budgets.interval(class)).Sub(t.now()); d > 0 {
			if err := t.sleep(ctx, d); err != nil {
				return err
			}
		}
	}
	t.mu.Lock()
	t.last[class] = t.now()
	t.mu.Unlock()
	return nil
}

func retryAfter(resp *http.Response) time.Duration {
	if s, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("Retry-After")), 10, 64); err == nil && s >= 0 {
		return time.Duration(s) * time.Second
	}
	return 30 * time.Second
}

// RoundTrip implements http.RoundTripper.
func (t *Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	class, method, err := t.classify(req)
	if err != nil {
		return nil, err
	}
	ctx := req.Context()
	if class != ClassSend && yieldRequested(t.YieldFile) {
		return nil, ErrYieldRequested
	}
	t.flight.Lock()
	release := sync.OnceFunc(t.flight.Unlock)
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	for {
		if err := t.wait(ctx, class); err != nil {
			release()
			return nil, err
		}
		attempt := req.Clone(ctx)
		if req.GetBody != nil {
			body, err := req.GetBody()
			if err != nil {
				release()
				return nil, err
			}
			attempt.Body = body
		}
		if t.Session.Cookie != "" {
			attempt.Header.Set("Cookie", "d="+t.Session.Cookie)
		}
		if class == ClassFiles && t.Session.Token != "" {
			attempt.Header.Set("Authorization", "Bearer "+t.Session.Token)
		}
		if t.UserAgent != "" {
			attempt.Header.Set("User-Agent", t.UserAgent)
		}
		resp, err := base.RoundTrip(attempt)
		if err != nil {
			release()
			return nil, err
		}
		if resp.StatusCode != http.StatusTooManyRequests || class == ClassSend {
			t.mu.Lock()
			t.consecutive = 0
			t.mu.Unlock()
			resp.Body = &releasingBody{ReadCloser: resp.Body, release: release}
			return resp, nil
		}
		wait := 2 * retryAfter(resp)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		_ = resp.Body.Close()
		t.mu.Lock()
		t.consecutive++
		paused := t.consecutive >= 2
		t.mu.Unlock()
		if t.OnRateLimited != nil {
			t.OnRateLimited(method, wait)
		}
		if paused {
			release()
			return nil, ErrRatePaused
		}
		if err := t.sleep(ctx, wait); err != nil {
			release()
			return nil, err
		}
	}
}

// releasingBody frees the one-request-in-flight slot when the body is closed.
type releasingBody struct {
	io.ReadCloser
	release func()
}

func (b *releasingBody) Close() error {
	err := b.ReadCloser.Close()
	b.release()
	return err
}
