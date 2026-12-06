package brief

// `brief erase-message` (0.2.6, erase-helper-cached-records): Delete from
// Brief erases one message from the workspace's own store. Offline: it reads
// no session and builds no client.

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/openclaw/slacrawl/internal/store"
)

// Fixed error codes of erase-message; they never carry message text.
const (
	codeIdentityMismatch = "identity-mismatch"
	codeEraseIncomplete  = "erase-incomplete"
)

var (
	errIdentityMismatch = errors.New(codeIdentityMismatch)
	errEraseIncomplete  = errors.New(codeEraseIncomplete)
)

// EraseResult is the `erase` object of the done event. Erased is false when
// nothing held the message (it is still recorded, so no later walk stores it);
// Remaining is always 0 on success, since any holder left aborts the erase.
// Checkpoint is "busy" when a reader (Brief's) held the WAL.
type EraseResult struct {
	Erased     bool   `json:"erased"`
	Remaining  int    `json:"remaining"`
	Checkpoint string `json:"checkpoint"`
}

// EraseMessage deletes the message (conversation, ts) of team and every row
// that holds it, and records it in brief_erasures, in one BEGIN IMMEDIATE
// transaction with secure_delete on (the database and, persistently, the FTS5
// index), so the deleted bytes and freed pages are zeroed and the index drops
// the message's terms in place. Every holder is re-read inside the transaction; any
// left rolls the whole erase back. Send receipts keep their identity and lose
// only the provider body. After commit one TRUNCATE checkpoint is tried.
func EraseMessage(ctx context.Context, db *sql.DB, team, conversation, ts string, now time.Time) (EraseResult, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return EraseResult{}, err
	}
	defer func() { _ = conn.Close() }()

	var heldTeam string
	if err := conn.QueryRowContext(ctx, `select team_id from brief_self where id = 1`).Scan(&heldTeam); err != nil || heldTeam != team {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return EraseResult{}, err
		}
		return EraseResult{}, errIdentityMismatch
	}
	// Once per store: scrub what older, non-secure writes left behind and
	// turn on FTS5 secure-delete (store.PrepareSecureErase).
	if _, err := store.PrepareSecureErase(ctx, conn); err != nil {
		return EraseResult{}, err
	}
	if _, err := conn.ExecContext(ctx, `pragma secure_delete = on`); err != nil {
		return EraseResult{}, err
	}
	if _, err := conn.ExecContext(ctx, `begin immediate`); err != nil {
		return EraseResult{}, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `rollback`)
		}
	}()

	var otherTeam int
	if err := conn.QueryRowContext(ctx, `select count(*) from messages where channel_id = ? and ts = ? and workspace_id <> ?`, conversation, ts, team).Scan(&otherTeam); err != nil {
		return EraseResult{}, err
	}
	if otherTeam > 0 {
		return EraseResult{}, errIdentityMismatch
	}
	erased, err := store.EraseMessageRows(ctx, conn, team, conversation, ts)
	if err != nil {
		return EraseResult{}, err
	}
	stamp := now.UTC().Format(time.RFC3339Nano)
	result := EraseResult{Erased: erased.Deleted}
	for _, step := range []struct {
		query string
		args  []any
	}{
		{`delete from brief_sweep_hits where conversation_id = ? and reply_ts = ?`, []any{conversation, ts}},
		{`update brief_send_ledger set raw_message = null, updated_at = ? where conversation_id = ? and ts = ? and raw_message is not null`, []any{stamp, conversation, ts}},
		{`update channels set raw_json = json_remove(raw_json, '$.latest'), updated_at = ?
where id = ? and (case when json_valid(raw_json) then json_extract(raw_json, '$.latest.ts') end) = ?`, []any{stamp, conversation, ts}},
	} {
		res, err := conn.ExecContext(ctx, step.query, step.args...)
		if err != nil {
			return EraseResult{}, err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return EraseResult{}, err
		}
		result.Erased = result.Erased || n > 0
	}
	if _, err := conn.ExecContext(ctx, `insert into brief_erasures (channel_id, ts, erased_at) values (?, ?, ?) on conflict (channel_id, ts) do nothing`, conversation, ts, stamp); err != nil {
		return EraseResult{}, err
	}

	remaining, err := erased.Remaining(ctx, conn, team, conversation, ts)
	if err != nil {
		return EraseResult{}, err
	}
	var briefHolders, recorded int
	if err := conn.QueryRowContext(ctx, `select
  (select count(*) from brief_sweep_hits where conversation_id = ?1 and reply_ts = ?2)
+ (select count(*) from brief_send_ledger where conversation_id = ?1 and ts = ?2 and raw_message is not null)
+ (select count(*) from channels where id = ?1 and (case when json_valid(raw_json) then json_extract(raw_json, '$.latest.ts') end) = ?2),
  (select count(*) from brief_erasures where channel_id = ?1 and ts = ?2)`, conversation, ts).Scan(&briefHolders, &recorded); err != nil {
		return EraseResult{}, err
	}
	if remaining+briefHolders != 0 || recorded != 1 {
		return EraseResult{}, errEraseIncomplete
	}
	if _, err := conn.ExecContext(ctx, `commit`); err != nil {
		return EraseResult{}, err
	}
	committed = true

	// One try, no waiting: Brief's read-only connection may hold a snapshot.
	result.Checkpoint = "busy"
	var busy, logFrames, checkpointed int
	if err := conn.QueryRowContext(ctx, `pragma wal_checkpoint(TRUNCATE)`).Scan(&busy, &logFrames, &checkpointed); err == nil && busy == 0 {
		result.Checkpoint = "truncated"
	}
	return result, nil
}
