package brief

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/openclaw/slacrawl/internal/store"
)

// SweepMaxPages caps the pages one conversation's sweep may read (100 hits each).
const SweepMaxPages = 5

// SweepConversation is one entry of the sweep's --conversations-file.
type SweepConversation struct {
	Conversation string `json:"conversation"`
	AfterTS      string `json:"after_ts"`
}

// SweepResult summarizes a sweep.
type SweepResult struct {
	Conversations int `json:"conversations"`
	OK            int `json:"ok"`
	Unsupported   int `json:"unsupported"`
	Errors        int `json:"errors"`
	Hits          int `json:"hits"`
	Pages         int `json:"pages"`
}

// SweepOutcome is one conversation's result, reported as a progress event.
type SweepOutcome struct {
	ConversationID string
	Status         string // ok | unsupported | error
	Code           string
	Hits           int
	Discarded      int
	Pages          int
}

type sweepSearchResponse struct {
	Messages struct {
		Matches []struct {
			TS        string `json:"ts"`
			Permalink string `json:"permalink"`
			Channel   struct {
				ID string `json:"id"`
			} `json:"channel"`
			// text, user, files and blocks are deliberately not decoded.
		} `json:"matches"`
		Paging struct {
			Pages int `json:"pages"`
		} `json:"paging"`
	} `json:"messages"`
}

// sweepScope returns the search modifier that limits a query to one
// conversation, or a reason it cannot be scoped.
func sweepScope(ctx context.Context, db *sql.DB, id string) (string, string, error) {
	var kind, user string
	err := db.QueryRowContext(ctx, `select kind, user_id from brief_catalog where conversation_id = ?`, id).Scan(&kind, &user)
	if errors.Is(err, sql.ErrNoRows) {
		err = db.QueryRowContext(ctx, `select case kind when 'public_channel' then 'channel' when 'private_channel' then 'private' else kind end,
coalesce(json_extract(raw_json, '$.user'), '') from channels where id = ?`, id).Scan(&kind, &user)
	}
	if errors.Is(err, sql.ErrNoRows) {
		if strings.HasPrefix(id, "C") {
			kind = "channel"
		} else {
			return "", "kind-unknown", nil
		}
	} else if err != nil {
		return "", "", err
	}
	switch kind {
	case "channel", "private", "mpim":
		return "in:<#" + id + ">", "", nil
	case "im":
		if user == "" {
			return "", "dm-user-unknown", nil
		}
		return "in:<@" + user + ">", "", nil
	}
	return "", "kind-unknown", nil
}

func validTS(ts string) bool {
	whole, frac, ok := strings.Cut(ts, ".")
	return whole != "" && strings.Trim(whole, "0123456789") == "" && ok && frac != "" && strings.Trim(frac, "0123456789") == ""
}

// afterDate is the search `after:` date for a Slack timestamp: the UTC day
// before it, because `after:` excludes its own date and is read in the
// user's time zone.
func afterDate(ts string) string {
	whole, _, _ := strings.Cut(ts, ".")
	sec, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return ""
	}
	return time.Unix(sec, 0).UTC().AddDate(0, 0, -1).Format("2006-01-02")
}

// threadOfPermalink returns the parent ts a reply's permalink names, or "".
func threadOfPermalink(link string) string {
	u, err := url.Parse(link)
	if err != nil {
		return ""
	}
	ts := u.Query().Get("thread_ts")
	if !validTS(ts) {
		return ""
	}
	return ts
}

// Sweep searches, per conversation, for thread messages newer than its
// after_ts (`is:thread in:<conversation> after:<date>`, newest first) and
// keeps only (conversation, thread_ts, reply ts) of the replies, in
// brief_sweep_hits, plus one brief_sweep_state row per conversation. A hit
// from any other conversation is discarded; a query Slack does not scope (only
// other conversations' hits) is reported unsupported. No text is stored.
func Sweep(ctx context.Context, api *API, db *sql.DB, list []SweepConversation, maxPages int, now time.Time, report func(SweepOutcome)) (SweepResult, error) {
	if maxPages <= 0 || maxPages > SweepMaxPages {
		maxPages = SweepMaxPages
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	result := SweepResult{Conversations: len(list)}
	saveState := func(o SweepOutcome, newest string) error {
		_, err := db.ExecContext(ctx, `insert into brief_sweep_state (conversation_id, status, error_code, newest_hit_ts, pages, swept_at)
values (?, ?, ?, ?, ?, ?)
on conflict (conversation_id) do update set status = excluded.status, error_code = excluded.error_code,
  newest_hit_ts = case when excluded.newest_hit_ts > brief_sweep_state.newest_hit_ts then excluded.newest_hit_ts else brief_sweep_state.newest_hit_ts end,
  pages = excluded.pages, swept_at = excluded.swept_at`, o.ConversationID, o.Status, o.Code, newest, o.Pages, stamp)
		return err
	}
	for _, item := range list {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		o := SweepOutcome{ConversationID: item.Conversation, Status: "ok"}
		after := strings.TrimSpace(item.AfterTS)
		if after != "" && !validTS(after) {
			return result, errors.New(CodeUsage + ": after_ts is not a Slack timestamp")
		}
		scope, reason, err := sweepScope(ctx, db, item.Conversation)
		if err != nil {
			return result, err
		}
		newest := ""
		if scope == "" {
			o.Status, o.Code = "unsupported", reason
		} else {
			query := "is:thread " + scope
			if after != "" {
				query += " after:" + afterDate(after)
			}
			for page := 1; page <= maxPages; page++ {
				var resp sweepSearchResponse
				values := url.Values{"query": {query}, "count": {"100"}, "page": {strconv.Itoa(page)}, "sort": {"timestamp"}, "sort_dir": {"desc"}, "highlight": {"false"}}
				if err := api.Call(ctx, "search.messages", values, &resp); err != nil {
					var se *SlackError
					if !errors.As(err, &se) || invalidAuthCodes[se.Code] {
						return result, err
					}
					o.Status, o.Code = "error", se.Code
					break
				}
				o.Pages = page
				result.Pages++
				matches := resp.Messages.Matches
				older := false
				for _, m := range matches {
					if m.Channel.ID != item.Conversation {
						o.Discarded++
						continue
					}
					if !validTS(m.TS) || (after != "" && !tsLess(after, m.TS)) {
						older = older || validTS(m.TS)
						continue
					}
					parent := threadOfPermalink(m.Permalink)
					if parent == "" || parent == m.TS {
						continue // a thread parent, not a reply
					}
					erased, err := store.MessageErased(ctx, db, item.Conversation, m.TS)
					if err != nil {
						return result, err
					}
					if erased {
						continue // Brief erased this reply; replies would store it again
					}
					if _, err := db.ExecContext(ctx, `insert into brief_sweep_hits (conversation_id, reply_ts, thread_ts, seen_at) values (?, ?, ?, ?)
on conflict (conversation_id, reply_ts) do update set thread_ts = excluded.thread_ts, seen_at = excluded.seen_at`,
						item.Conversation, m.TS, parent, stamp); err != nil {
						return result, err
					}
					o.Hits++
					if newest == "" || tsLess(newest, m.TS) {
						newest = m.TS
					}
				}
				if page == 1 && len(matches) > 0 && o.Discarded == len(matches) {
					// Slack ignored the scope: every hit is another conversation's.
					o.Status, o.Code = "unsupported", "scope-ignored"
					break
				}
				if older || len(matches) == 0 || page >= resp.Messages.Paging.Pages {
					break
				}
			}
		}
		if err := saveState(o, newest); err != nil {
			return result, err
		}
		switch o.Status {
		case "ok":
			result.OK++
		case "unsupported":
			result.Unsupported++
		default:
			result.Errors++
		}
		result.Hits += o.Hits
		if report != nil {
			report(o)
		}
	}
	return result, nil
}
