package brief

import (
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestBriefCountsStoresThreadsSectionAndReplacesIt(t *testing.T) {
	var run atomic.Int32
	bodies := []string{
		`{"ok":true,"channels":[{"id":"C1","last_read":"1700000100.000100","latest":"1700000200.000100","mention_count":0,"has_unreads":true}],"ims":[],"mpims":[],
"threads":{"has_unreads":true,"mention_count":1,"unread_count_by_channel":{"C1":2,"C2":1},"mention_count_by_channel":{"C1":1}}}`,
		`{"ok":true,"channels":[],"ims":[],"mpims":[],
"threads":{"has_unreads":true,"mention_count":0,"unread_count_by_channel":{"C3":{"count":4}},"mention_count_by_channel":{}}}`,
		`{"ok":true,"channels":[],"ims":[],"mpims":[]}`,
	}
	f, _ := newFakeSlackWith(t, func(method string, form url.Values, w http.ResponseWriter) bool {
		if method != "client.counts" {
			return false
		}
		_, _ = io.WriteString(w, bodies[run.Add(1)-1])
		return true
	})
	dbPath := filepath.Join(t.TempDir(), "slacrawl.db")

	res := runBrief(t, f, "xoxc-good", "counts", "--db", dbPath)
	got := last(res)["counts"].(map[string]any)
	if res.err != nil || got["threads_has_unreads"] != true || got["thread_channels"] != float64(2) {
		t.Fatalf("first run: %v %v", res.err, res.events)
	}
	db := openDB(t, dbPath)
	if n := count(t, db, `select count(*) from brief_thread_counts where id = 1 and has_unreads = 1 and mention_count = 1`); n != 1 {
		t.Fatal("threads section not stored")
	}
	if n := count(t, db, `select count(*) from brief_thread_counts_by_channel where conversation_id = 'C1' and unread_count = 2 and mention_count = 1`); n != 1 {
		t.Fatal("C1 counts missing")
	}
	if n := count(t, db, `select count(*) from brief_thread_counts_by_channel where conversation_id = 'C2' and unread_count = 1 and mention_count = 0`); n != 1 {
		t.Fatal("C2 counts missing")
	}

	// The next run replaces the section, rows included.
	res = runBrief(t, f, "xoxc-good", "counts", "--db", dbPath)
	if res.err != nil {
		t.Fatal(res.err, res.events)
	}
	if n := count(t, db, `select count(*) from brief_thread_counts_by_channel`); n != 1 {
		t.Fatalf("rows after replace = %d", n)
	}
	if n := count(t, db, `select unread_count from brief_thread_counts_by_channel where conversation_id = 'C3'`); n != 4 {
		t.Fatalf("object-valued count = %d", n)
	}
	if n := count(t, db, `select mention_count from brief_thread_counts where id = 1`); n != 0 {
		t.Fatal("thread mention count not replaced")
	}

	// No threads section: nothing unread, no rows.
	res = runBrief(t, f, "xoxc-good", "counts", "--db", dbPath)
	got = last(res)["counts"].(map[string]any)
	if res.err != nil || got["threads_has_unreads"] != false || got["thread_channels"] != float64(0) {
		t.Fatalf("absent section: %v %v", res.err, res.events)
	}
	if n := count(t, db, `select count(*) from brief_thread_counts where id = 1 and has_unreads = 0 and mention_count = 0`); n != 1 {
		t.Fatal("absent section should read as no unreads")
	}
	if n := count(t, db, `select count(*) from brief_thread_counts_by_channel`); n != 0 {
		t.Fatal("absent section left rows")
	}
	if n := count(t, db, `select version from brief_ext`); n != ExtVersion {
		t.Fatalf("ext version = %d", n)
	}
}
