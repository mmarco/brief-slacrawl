package brief

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"time"
)

type countEntry struct {
	ID           string `json:"id"`
	LastRead     string `json:"last_read"`
	Latest       string `json:"latest"`
	MentionCount int    `json:"mention_count"`
	HasUnreads   bool   `json:"has_unreads"`
}

// threadCounts is client.counts' threads section: whether any followed
// thread has unread replies, and per-channel unread and mention counts.
type threadCounts struct {
	HasUnreads            bool                       `json:"has_unreads"`
	MentionCount          int                        `json:"mention_count"`
	UnreadCountByChannel  map[string]json.RawMessage `json:"unread_count_by_channel"`
	MentionCountByChannel map[string]json.RawMessage `json:"mention_count_by_channel"`
}

type countsResponse struct {
	Channels []countEntry  `json:"channels"`
	MPIMs    []countEntry  `json:"mpims"`
	IMs      []countEntry  `json:"ims"`
	Threads  *threadCounts `json:"threads"`
}

// CountsResult summarizes one client.counts read.
type CountsResult struct {
	Conversations     int  `json:"conversations"`
	Unread            int  `json:"unread"`
	ThreadsHasUnreads bool `json:"threads_has_unreads"`
	ThreadChannels    int  `json:"thread_channels"`
}

// Counts reads client.counts (every conversation the user is in, with
// last_read and latest, and the threads section) and replaces brief_counts,
// brief_thread_counts and brief_thread_counts_by_channel. Brief uses it once
// a minute to decide which selected conversations and threads changed.
// It reports one `counts` progress event: conversations read and how many hold unread messages.
func Counts(ctx context.Context, api *API, db *sql.DB, now time.Time, progress Progress) (CountsResult, error) {
	var resp countsResponse
	if err := api.Call(ctx, "client.counts", url.Values{"thread_counts_by_channel": {"true"}, "org_wide_aware": {"true"}}, &resp); err != nil {
		return CountsResult{}, err
	}
	result, err := storeCounts(ctx, db, resp, now)
	if err == nil {
		progress.report("counts", map[string]any{"conversations": result.Conversations, "unread": result.Unread})
	}
	return result, err
}

// countValue reads a per-channel count: a number, or an object carrying one.
func countValue(raw json.RawMessage) int {
	var n float64
	if json.Unmarshal(raw, &n) == nil {
		return int(n)
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) == nil {
		for _, k := range []string{"count", "unread_count", "mention_count"} {
			if v, ok := obj[k].(float64); ok {
				return int(v)
			}
		}
	}
	return 0
}

func storeCounts(ctx context.Context, db *sql.DB, resp countsResponse, now time.Time) (CountsResult, error) {
	stamp := now.UTC().Format(time.RFC3339Nano)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return CountsResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `delete from brief_counts`); err != nil {
		return CountsResult{}, err
	}
	result := CountsResult{}
	for kind, list := range map[string][]countEntry{"channel": resp.Channels, "mpim": resp.MPIMs, "im": resp.IMs} {
		for _, e := range list {
			if e.ID == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `insert or replace into brief_counts (conversation_id, kind, last_read, latest, mention_count, has_unreads, updated_at)
values (?, ?, ?, ?, ?, ?, ?)`, e.ID, kind, e.LastRead, e.Latest, e.MentionCount, boolInt(e.HasUnreads), stamp); err != nil {
				return CountsResult{}, err
			}
			result.Conversations++
			if e.HasUnreads {
				result.Unread++
			}
		}
	}
	threads := resp.Threads
	if threads == nil {
		threads = &threadCounts{}
	}
	if _, err := tx.ExecContext(ctx, `insert or replace into brief_thread_counts (id, has_unreads, mention_count, updated_at) values (1, ?, ?, ?)`,
		boolInt(threads.HasUnreads), threads.MentionCount, stamp); err != nil {
		return CountsResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `delete from brief_thread_counts_by_channel`); err != nil {
		return CountsResult{}, err
	}
	byChannel := map[string][2]int{}
	for id, raw := range threads.UnreadCountByChannel {
		c := byChannel[id]
		c[0] = countValue(raw)
		byChannel[id] = c
	}
	for id, raw := range threads.MentionCountByChannel {
		c := byChannel[id]
		c[1] = countValue(raw)
		byChannel[id] = c
	}
	for id, c := range byChannel {
		if id == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, `insert into brief_thread_counts_by_channel (conversation_id, unread_count, mention_count, updated_at) values (?, ?, ?, ?)`,
			id, c[0], c[1], stamp); err != nil {
			return CountsResult{}, err
		}
		result.ThreadChannels++
	}
	result.ThreadsHasUnreads = threads.HasUnreads
	return result, tx.Commit()
}
