package brief

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"time"
)

// ThreadsMaxPages caps one walk of the followed-threads view. Slack returns
// ten threads per page whatever limit is asked for.
const ThreadsMaxPages = 10

type threadsViewResponse struct {
	HasMore bool `json:"has_more"`
	Threads []struct {
		RootMsg struct {
			Channel     string `json:"channel"`
			TS          string `json:"ts"`
			ThreadTS    string `json:"thread_ts"`
			LatestReply string `json:"latest_reply"`
			LastRead    string `json:"last_read"`
			ReplyCount  int    `json:"reply_count"`
			Subscribed  bool   `json:"subscribed"`
		} `json:"root_msg"`
		// latest_replies[] carries message bodies; it is deliberately not decoded.
	} `json:"threads"`
}

// ThreadsResult summarizes one walk of the followed-threads view.
type ThreadsResult struct {
	Pages             int    `json:"pages"`
	Threads           int    `json:"threads"`
	NewestLatestReply string `json:"newest_latest_reply"`
	// Reached is true when the walk reached --until-ts or the end of the view;
	// false means it stopped at the page cap and older threads may have moved.
	Reached bool `json:"reached"`
}

func nowSlackTS(t time.Time) string { return fmt.Sprintf("%d.%06d", t.Unix(), t.Nanosecond()/1000) }

// tsLess compares two Slack timestamps numerically ("<seconds>.<micros>").
func tsLess(a, b string) bool {
	pa, pb := padTS(a), padTS(b)
	return pa < pb
}

func padTS(ts string) string {
	whole, frac := ts, ""
	for i := 0; i < len(ts); i++ {
		if ts[i] == '.' {
			whole, frac = ts[:i], ts[i+1:]
			break
		}
	}
	for len(whole) < 12 {
		whole = "0" + whole
	}
	for len(frac) < 6 {
		frac += "0"
	}
	return whole + "." + frac
}

// Threads reads subscriptions.thread.getView (the Slack client's Threads view:
// threads the user follows, newest reply first) and upserts brief_threads. It
// pages with current_ts = the oldest latest_reply of the previous page and
// stops when a thread's latest_reply is at or before untilTS, when the view
// has no more, or after maxPages. It stores no message text.
func Threads(ctx context.Context, api *API, db *sql.DB, untilTS string, maxPages int, now time.Time, progress func(page, threads int)) (ThreadsResult, error) {
	if maxPages <= 0 || maxPages > ThreadsMaxPages {
		maxPages = ThreadsMaxPages
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	result := ThreadsResult{}
	current := nowSlackTS(now)
	for page := 1; page <= maxPages; page++ {
		var resp threadsViewResponse
		values := url.Values{"current_ts": {current}, "limit": {"10"}, "org_wide_aware": {"true"}}
		if err := api.Call(ctx, "subscriptions.thread.getView", values, &resp); err != nil {
			return result, err
		}
		result.Pages = page
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return result, err
		}
		oldest := ""
		reached := false
		for _, t := range resp.Threads {
			r := t.RootMsg
			threadTS := r.ThreadTS
			if threadTS == "" {
				threadTS = r.TS
			}
			if r.Channel == "" || threadTS == "" || r.LatestReply == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `insert into brief_threads (conversation_id, thread_ts, latest_reply, last_read, reply_count, subscribed, seen_at)
values (?, ?, ?, ?, ?, ?, ?)
on conflict (conversation_id, thread_ts) do update set latest_reply = excluded.latest_reply, last_read = excluded.last_read,
  reply_count = excluded.reply_count, subscribed = excluded.subscribed, seen_at = excluded.seen_at`,
				r.Channel, threadTS, r.LatestReply, r.LastRead, r.ReplyCount, boolInt(r.Subscribed), stamp); err != nil {
				_ = tx.Rollback()
				return result, err
			}
			result.Threads++
			if result.NewestLatestReply == "" || tsLess(result.NewestLatestReply, r.LatestReply) {
				result.NewestLatestReply = r.LatestReply
			}
			if oldest == "" || tsLess(r.LatestReply, oldest) {
				oldest = r.LatestReply
			}
			if untilTS != "" && !tsLess(untilTS, r.LatestReply) {
				reached = true
			}
		}
		if err := tx.Commit(); err != nil {
			return result, err
		}
		if progress != nil {
			progress(page, result.Threads)
		}
		if reached || !resp.HasMore || oldest == "" {
			result.Reached = true
			return result, nil
		}
		// The view must move strictly backwards, or the walk would repeat.
		if !tsLess(oldest, current) {
			return result, nil
		}
		current = oldest
	}
	return result, nil
}
