package brief

import (
	"context"
	"database/sql"
	"net/url"
	"strconv"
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
func Suggest(ctx context.Context, api *API, db *sql.DB, userID string, since time.Time, now time.Time) (SuggestResult, error) {
	after := since.UTC().Format("2006-01-02")
	tallies := map[string]*tally{}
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
	return SuggestResult{FromMeTotal: fromMe, MentionsTotal: mentions, Conversations: len(tallies)}, tx.Commit()
}
