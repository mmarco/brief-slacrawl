package brief

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestYieldOnlyBetweenCompleteReadRequests(t *testing.T) {
	calls := 0
	marker := filepath.Join(t.TempDir(), "work.yield")
	tr, srv, _ := newTestTransport(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	tr.YieldFile = marker
	client := &http.Client{Transport: tr}
	if _, err := post(t, client, srv.URL, "conversations.history"); err != nil {
		t.Fatal(err)
	}
	if _, err := post(t, client, srv.URL, "conversations.history"); !errors.Is(err, ErrYieldRequested) {
		t.Fatalf("err=%v", err)
	}
	if calls != 1 {
		t.Fatalf("requests=%d", calls)
	}
}

func TestSyncReportsYieldWithoutDone(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "work.yield")
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/api/auth.test" {
			t.Errorf("unexpected request %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"ok":true,"team_id":"T1","user_id":"U1"}`)
		_ = os.WriteFile(marker, nil, 0o600)
	}))
	defer srv.Close()
	allowTestHost(strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	path := sendTestStore(t)
	named := filepath.Join(t.TempDir(), "named.json")
	if err := os.WriteFile(named, []byte(`[{"id":"C1","since":""}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := RunWithInput(context.Background(), []string{"sync", "--db", path, "--conversations-file", named, "--yield-file", marker, "--api-url", srv.URL + "/api/", "--rpm-history", "6000", "--rpm-meta", "6000"}, strings.NewReader(""), &out, "test")
	if err != nil || calls != 1 || !strings.Contains(out.String(), `"event":"yielded"`) || strings.Contains(out.String(), `"event":"done"`) {
		t.Fatalf("err=%v calls=%d events=%s", err, calls, out.String())
	}
}

func TestCatalogCommandsYieldAtReadBoundary(t *testing.T) {
	t.Setenv("SLACK_TOKEN", "xoxc-good")
	t.Setenv("SLACK_COOKIE", "xoxd-good")
	for _, command := range []string{"boot", "counts", "suggest"} {
		t.Run(command, func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "read.yield")
			if err := os.WriteFile(marker, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			path := sendTestStore(t)
			var out bytes.Buffer
			err := RunWithInput(context.Background(), []string{command, "--db", path, "--yield-file", marker}, strings.NewReader(""), &out, "test")
			if err != nil || !strings.Contains(out.String(), `"event":"yielded"`) || strings.Contains(out.String(), `"event":"done"`) {
				t.Fatalf("err=%v events=%s", err, out.String())
			}
		})
	}
}
