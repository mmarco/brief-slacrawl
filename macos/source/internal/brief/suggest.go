package brief

import (
	"context"
	"database/sql"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// SuggestPages caps each search at Slack's ten-page window.
const SuggestPages = 10

type searchResponse struct {
	Messages struct {
		Total   int `json:"total"`
		Matches []struct {
			TS      string `json:"ts"`
			Channel struct {
				ID string `json:"id"`
			} `json:"channel"`
		} `json:"matches"`
		Paging struct {
			Pages int `json:"pages"`
		} `json:"paging"`
	} `json:"messages"`
}

// SuggestResult summarizes the two suggestion searches.
type SuggestResult struct {
	FromMeTotal   int `json:"from_me_total"`
	MentionsTotal int `json:"mentions_total"`
	Conversations int `json:"conversations"`
}

type tally struct {
	fromMe, mentions int
	last             string
}

// Suggest searches the user's own messages and their @mentions since a date
// and stores, per conversation, how many of each the first ten pages held.
// Brief ranks the channel picker with it; it never decides Inbox.
//
// It reports `suggest` progress: the oldest message time either search has
// reached (unix seconds), at most once a second, then the conversations it
// suggests.
func Suggest(ctx context.Context, api *API, db *sql.DB, userID string, since time.Time, now time.Time, progress Progress) (SuggestResult, error) {
	after := since.UTC().Format("2006-01-02")
	tallies := map[string]*tally{}
	reached := ""
	var reportedAt time.Time
	reach := func(ts string) {
		if ts == "" || (reached != "" && ts >= reached) {
			return
		}
		reached = ts
		if t := time.Now(); reportedAt.IsZero() || t.Sub(reportedAt) >= time.Second {
			reportedAt = t
			progress.report("suggest", map[string]any{"reached_ts": strings.SplitN(reached, ".", 2)[0]})
		}
	}
	run := func(query string, add func(*tally)) (int, error) {
		total := 0
		for page := 1; page <= SuggestPages; page++ {
			var resp searchResponse
			values := url.Values{"query": {query}, "count": {"100"}, "page": {strconv.Itoa(page)}, "sort": {"timestamp"}, "sort_dir": {"desc"}}
			if err := api.Call(ctx, "search.messages", values, &resp); err != nil {
				return total, err
			}
			total = resp.Messages.Total
			for _, m := range resp.Messages.Matches {
				if m.Channel.ID == "" {
					continue
				}
				t := tallies[m.Channel.ID]
				if t == nil {
					t = &tally{}
					tallies[m.Channel.ID] = t
				}
				add(t)
				if m.TS > t.last {
					t.last = m.TS
				}
			}
			// The oldest match on the page is how far back this search has reached.
			oldest := ""
			for _, m := range resp.Messages.Matches {
				if m.TS != "" && (oldest == "" || m.TS < oldest) {
					oldest = m.TS
				}
			}
			reach(oldest)
			if page >= resp.Messages.Paging.Pages {
				break
			}
		}
		return total, nil
	}
	fromMe, err := run("from:<@"+userID+"> after:"+after, func(t *tally) { t.fromMe++ })
	if err != nil {
		return SuggestResult{}, err
	}
	mentions, err := run("<@"+userID+"> after:"+after, func(t *tally) { t.mentions++ })
	if err != nil {
		return SuggestResult{}, err
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return SuggestResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `delete from brief_suggestions`); err != nil {
		return SuggestResult{}, err
	}
	for id, t := range tallies {
		if _, err := tx.ExecContext(ctx, `insert into brief_suggestions (conversation_id, from_me, mentions, last_ts, updated_at) values (?, ?, ?, ?, ?)`,
			id, t.fromMe, t.mentions, t.last, stamp); err != nil {
			return SuggestResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return SuggestResult{}, err
	}
	progress.report("suggest", map[string]any{"suggested": len(tallies)})
	return SuggestResult{FromMeTotal: fromMe, MentionsTotal: mentions, Conversations: len(tallies)}, nil
}
