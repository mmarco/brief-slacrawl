package brief

import (
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// progressOf returns the run's progress events of one phase, in order.
func progressOf(res runResult, phase string) []map[string]any {
	var out []map[string]any
	for _, ev := range res.events {
		if ev["event"] == "progress" && ev["phase"] == phase {
			out = append(out, ev)
		}
	}
	return out
}

// phaseIndex is the position of the run's first progress event of one phase, or -1.
func phaseIndex(res runResult, phase string) int {
	for i, e := range res.events {
		if e["event"] == "progress" && e["phase"] == phase {
			return i
		}
	}
	return -1
}

func TestBootEmitsCatalogProgress(t *testing.T) {
	f := newFakeSlack(t)
	res := runBrief(t, f, "xoxc-good", "boot", "--db", filepath.Join(t.TempDir(), "slacrawl.db"))
	got := progressOf(res, "catalog")
	if res.err != nil || len(got) != 1 {
		t.Fatalf("catalog progress = %v (%v)", got, res.err)
	}
	// The fixture holds two channels (C1, C2), one DM (D1) and one group DM (G1).
	if got[0]["channels"] != float64(2) || got[0]["direct_messages"] != float64(2) {
		t.Fatalf("catalog counts = %v", got[0])
	}
	if at := phaseIndex(res, "catalog"); at < 0 || at > len(res.events)-2 || last(res)["event"] != "done" {
		t.Fatalf("progress must come before done: %v", res.events)
	}
}

func TestCountsEmitsProgress(t *testing.T) {
	f := newFakeSlack(t)
	res := runBrief(t, f, "xoxc-good", "counts", "--db", filepath.Join(t.TempDir(), "slacrawl.db"))
	got := progressOf(res, "counts")
	if res.err != nil || len(got) != 1 || got[0]["conversations"] != float64(3) || got[0]["unread"] != float64(2) {
		t.Fatalf("counts progress = %v (%v)", got, res.err)
	}
}

func TestSuggestEmitsReachedAndSuggested(t *testing.T) {
	f := newFakeSlack(t)
	dbPath := filepath.Join(t.TempDir(), "slacrawl.db")
	if res := runBrief(t, f, "xoxc-good", "boot", "--db", dbPath); res.err != nil {
		t.Fatal(res.err)
	}
	res := runBrief(t, f, "xoxc-good", "suggest", "--db", dbPath)
	got := progressOf(res, "suggest")
	if res.err != nil || len(got) < 2 {
		t.Fatalf("suggest progress = %v (%v)", got, res.err)
	}
	// The searches run newest first; the oldest match reached is the fixture's 1700000200.
	if got[0]["reached_ts"] != "1700000200" {
		t.Fatalf("first reached = %v", got[0])
	}
	final := got[len(got)-1]
	if final["suggested"] != float64(2) {
		t.Fatalf("final suggest = %v", final)
	}
}

func TestProgressCarriesNoIdentifiers(t *testing.T) {
	f := newFakeSlack(t)
	dbPath := filepath.Join(t.TempDir(), "slacrawl.db")
	allowed := map[string][]string{
		"catalog": {"channels", "direct_messages", "event", "phase"},
		"counts":  {"conversations", "event", "phase", "unread"},
		"suggest": {"event", "phase", "reached_ts", "suggested"},
	}
	for _, cmd := range []string{"boot", "counts", "suggest"} {
		res := runBrief(t, f, "xoxc-good", cmd, "--db", dbPath)
		for _, ev := range res.events {
			phase, _ := ev["phase"].(string)
			keys, ok := allowed[phase]
			if ev["event"] != "progress" || !ok {
				continue
			}
			var have []string
			for k := range ev {
				have = append(have, k)
			}
			sort.Strings(have)
			want := map[string]bool{}
			for _, k := range keys {
				want[k] = true
			}
			for _, k := range have {
				if !want[k] {
					t.Fatalf("%s progress carries %q: %v", cmd, k, ev)
				}
			}
			for k, v := range ev {
				if s, isString := v.(string); isString && k != "event" && k != "phase" && k != "reached_ts" {
					t.Fatalf("%s progress carries text %q=%q", cmd, k, s)
				}
				if k == "reached_ts" && strings.ContainsAny(v.(string), "CDGU") {
					t.Fatalf("reached_ts is not a timestamp: %v", v)
				}
			}
		}
	}
}
