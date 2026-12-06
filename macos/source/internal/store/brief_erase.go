package store

// Brief fork (erase-helper-cached-records): a message Brief erased from this
// store is never stored again, and its erase removes every row that held it.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"

	"modernc.org/sqlite"

	"github.com/openclaw/slacrawl/internal/store/storedb"
)

// Every connection the fork opens deletes securely: SQLite zeroes a deleted
// or replaced row's bytes and freed pages, so an edit or a sync's rewrite of a
// row never leaves its old text in free space for an erase to miss.
func init() {
	sqlite.RegisterConnectionHook(func(conn sqlite.ExecQuerierContext, _ string) error {
		_, err := conn.ExecContext(context.Background(), `pragma secure_delete = on`, []driver.NamedValue{})
		return err
	})
}

// BriefErasuresSchema is the Brief extension table (extension version 5,
// internal/brief/schema.go) naming each message Brief erased. It holds the
// identity only, never content.
const BriefErasuresSchema = `
create table if not exists brief_erasures (
  channel_id text not null,
  ts text not null,
  erased_at text not null,
  primary key (channel_id, ts)
);
`

// MessageErased is the one check every write of a message, its files,
// mentions, events, search row, channel preview or a Brief sweep hit makes
// before storing (channel_id, ts). A store without the Brief extension (an
// upstream store) has erased nothing.
func MessageErased(ctx context.Context, q storedb.DBTX, channelID, ts string) (bool, error) {
	var erased bool
	err := q.QueryRowContext(ctx, `select exists (select 1 from brief_erasures where channel_id = ? and ts = ?)`, channelID, ts).Scan(&erased)
	if err != nil && strings.Contains(err.Error(), "no such table: brief_erasures") {
		return false, nil
	}
	return erased, err
}

// withoutErasedLatest drops a channel's `latest` message preview
// (conversations.info) when that message was erased, so a later channel write
// does not store its text again. Raw JSON that is not an object is kept as is.
func withoutErasedLatest(ctx context.Context, q storedb.DBTX, channelID, raw string) (string, error) {
	if !strings.Contains(raw, `"latest"`) {
		return raw, nil
	}
	var ts sql.NullString
	if err := q.QueryRowContext(ctx, `select case when json_valid(?) then json_extract(?, '$.latest.ts') end`, raw, raw).Scan(&ts); err != nil {
		return "", err
	}
	if !ts.Valid {
		return raw, nil
	}
	erased, err := MessageErased(ctx, q, channelID, ts.String)
	if err != nil || !erased {
		return raw, err
	}
	var kept string
	err = q.QueryRowContext(ctx, `select json_remove(?, '$.latest')`, raw).Scan(&kept)
	return kept, err
}

// ErasedMessage is what EraseMessageRows removed.
type ErasedMessage struct {
	Deleted bool  // any row held the message
	rowID   int64 // its messages rowid (= message_fts rowid), 0 when absent
}

// EraseMessageRows deletes one message and every upstream row derived from
// it, inside the caller's write transaction (BEGIN IMMEDIATE, secure_delete):
// the search row first (it is found by the message's rowid), then edit
// history, files, mentions, embedding jobs, the message row itself and its
// thread work keys. The message row is never updated first: its BEFORE UPDATE
// trigger would copy the old body into message_event_heads.
func EraseMessageRows(ctx context.Context, q storedb.DBTX, workspaceID, channelID, ts string) (ErasedMessage, error) {
	var out ErasedMessage
	err := q.QueryRowContext(ctx, `select rowid from messages where channel_id = ? and ts = ?`, channelID, ts).Scan(&out.rowID)
	if err != nil && err != sql.ErrNoRows {
		return out, err
	}
	run := func(query string, args ...any) error {
		result, err := q.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		out.Deleted = out.Deleted || n > 0
		return err
	}
	if out.rowID != 0 {
		if err := run(`delete from message_fts where rowid = ?`, out.rowID); err != nil {
			return out, err
		}
	}
	for _, query := range []string{
		`delete from message_events where channel_id = ? and ts = ?`,
		`delete from message_event_heads where channel_id = ? and ts = ?`,
		`delete from message_files where channel_id = ? and ts = ?`,
		`delete from message_mentions where channel_id = ? and ts = ?`,
		`delete from embedding_jobs where channel_id = ? and ts = ?`,
		`delete from messages where channel_id = ? and ts = ?`,
	} {
		if err := run(query, channelID, ts); err != nil {
			return out, err
		}
	}
	keys, err := threadKeys(ctx, q, workspaceID, channelID, ts)
	if err != nil {
		return out, err
	}
	out.Deleted = out.Deleted || keys > 0
	return out, retireThreadWork(ctx, q, workspaceID, channelID, ts)
}

// Remaining counts the upstream rows that still hold the message, read in the
// same transaction after EraseMessageRows; the erase commits only at zero.
func (e ErasedMessage) Remaining(ctx context.Context, q storedb.DBTX, workspaceID, channelID, ts string) (int, error) {
	var n int
	if err := q.QueryRowContext(ctx, `select
  (select count(*) from messages where channel_id = ?1 and ts = ?2)
+ (select count(*) from message_events where channel_id = ?1 and ts = ?2)
+ (select count(*) from message_event_heads where channel_id = ?1 and ts = ?2)
+ (select count(*) from message_files where channel_id = ?1 and ts = ?2)
+ (select count(*) from message_mentions where channel_id = ?1 and ts = ?2)
+ (select count(*) from embedding_jobs where channel_id = ?1 and ts = ?2)
+ (select count(*) from message_fts where ?3 <> 0 and rowid = ?3)`, channelID, ts, e.rowID).Scan(&n); err != nil {
		return 0, err
	}
	keys, err := threadKeys(ctx, q, workspaceID, channelID, ts)
	return n + keys, err
}

// threadKeys counts the message's thread work keys, the ones retireThreadWork
// deletes.
func threadKeys(ctx context.Context, q storedb.DBTX, workspaceID, channelID, ts string) (int, error) {
	var n int
	err := q.QueryRowContext(ctx, `select count(*) from sync_state
where (source_name in ('api-user', 'mcp') and entity_type = ? and entity_id = ?)
   or (source_name = 'api-user' and entity_type = 'thread_skip' and entity_id = ?)`,
		ThreadPendingEntityType, threadWorkKey(ThreadWork{WorkspaceID: workspaceID, ChannelID: channelID, TS: ts}), workspaceID+"|"+channelID+"|"+ts).Scan(&n)
	return n, err
}

// PrepareSecureErase makes the store safe to erase from, once. A store that
// older builds wrote without secure delete can hold an old version of any row
// in a page's free space or a freed page, and an FTS5 index keeps a deleted
// term in its older segments until they merge. So the first erase rebuilds
// the search index from its own content, VACUUMs (rewriting every page),
// repairs the index's rowid alignment if VACUUM changed message rowids, and
// then turns on FTS5 secure-delete, which also marks the store as scrubbed:
// from then on every connection deletes securely and every index delete
// removes the term in place. Runs outside a transaction (VACUUM cannot run in
// one) on the caller's connection. Reports whether it scrubbed now.
func PrepareSecureErase(ctx context.Context, conn *sql.Conn) (bool, error) {
	var secure int
	if err := conn.QueryRowContext(ctx, `select count(*) from message_fts_config where k = 'secure-delete' and v = 1`).Scan(&secure); err != nil {
		return false, err
	}
	if secure > 0 {
		return false, nil
	}
	if _, err := conn.ExecContext(ctx, `insert into message_fts (message_fts) values ('rebuild')`); err != nil {
		return false, err
	}
	if _, err := conn.ExecContext(ctx, `vacuum`); err != nil {
		return false, err
	}
	aligned, err := searchIndexRowsAligned(ctx, conn)
	if err != nil {
		return false, err
	}
	if !aligned {
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		if err := rebuildSearchIndexesInTransaction(ctx, tx); err != nil {
			_ = tx.Rollback()
			return false, err
		}
		if err := tx.Commit(); err != nil {
			return false, err
		}
		if _, err := conn.ExecContext(ctx, `insert into message_fts (message_fts) values ('rebuild')`); err != nil {
			return false, err
		}
	}
	if _, err := conn.ExecContext(ctx, `insert into message_fts (message_fts, rank) values ('secure-delete', 1)`); err != nil {
		return false, err
	}
	return true, nil
}
