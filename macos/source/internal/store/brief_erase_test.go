package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func erasedStore(t *testing.T, withTable bool) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()
	now := time.Now().UTC()
	require.NoError(t, s.UpsertWorkspace(ctx, Workspace{ID: "T1", Name: "team", RawJSON: "{}", UpdatedAt: now}))
	require.NoError(t, s.UpsertChannel(ctx, Channel{ID: "C1", WorkspaceID: "T1", Name: "eng", Kind: "public_channel", RawJSON: "{}", UpdatedAt: now}))
	if withTable {
		_, err = s.DB().ExecContext(ctx, BriefErasuresSchema)
		require.NoError(t, err)
		_, err = s.DB().ExecContext(ctx, `insert into brief_erasures (channel_id, ts, erased_at) values ('C1', '100.1', 'now')`)
		require.NoError(t, err)
	}
	return s
}

func erasedMessage(ts, text string) Message {
	return Message{
		ChannelID: "C1", TS: ts, WorkspaceID: "T1", UserID: "U1", Text: text, NormalizedText: text,
		SourceRank: 2, SourceName: "api-user", RawJSON: `{"text":"` + text + `"}`, UpdatedAt: time.Now().UTC(),
		Files: []MessageFile{{FileID: "F1", Name: text + ".txt", Title: text, PlainText: text, RawJSON: "{}"}},
	}
}

func countRows(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, s.DB().QueryRow(query, args...).Scan(&n))
	return n
}

func requireNothingStored(t *testing.T, s *Store, ts string) {
	t.Helper()
	for _, table := range []string{"messages", "message_events", "message_event_heads", "message_files", "message_mentions"} {
		require.Zero(t, countRows(t, s, `select count(*) from `+table+` where channel_id = 'C1' and ts = ?`, ts), table)
	}
	require.Zero(t, countRows(t, s, `select count(*) from message_fts where message_key = 'C1|' || ?`, ts))
}

func TestBriefErasureSkipsEveryMessageWrite(t *testing.T) {
	s := erasedStore(t, true)
	ctx := context.Background()
	mentions := []Mention{{Type: "user", TargetID: "U2", DisplayText: "secret"}}

	written, err := s.UpsertMessageByPriority(ctx, erasedMessage("100.1", "secret"), mentions)
	require.NoError(t, err)
	require.False(t, written)
	require.NoError(t, s.UpsertMessage(ctx, erasedMessage("100.1", "secret"), mentions))
	result, err := s.ApplyWriteBatch(ctx, WriteBatch{Messages: []MessageWrite{
		{Message: erasedMessage("100.1", "secret"), Mentions: mentions},
		{Message: erasedMessage("100.2", "kept"), Mentions: mentions},
	}})
	require.NoError(t, err)
	require.Equal(t, 1, result.MessagesWritten)
	deleted := erasedMessage("100.1", "secret")
	deleted.DeletedTS = "100.9"
	require.NoError(t, s.MarkMessageDeleted(ctx, deleted, mentions))
	requireNothingStored(t, s, "100.1")

	// A different message is stored as before.
	require.Equal(t, 1, countRows(t, s, `select count(*) from messages where channel_id = 'C1' and ts = '100.2'`))
	require.Equal(t, 1, countRows(t, s, `select count(*) from message_files where channel_id = 'C1' and ts = '100.2'`))
}

func TestBriefErasureDropsAnErasedChannelPreview(t *testing.T) {
	s := erasedStore(t, true)
	ctx := context.Background()
	now := time.Now().UTC()
	require.NoError(t, s.UpsertChannel(ctx, Channel{ID: "C1", WorkspaceID: "T1", Name: "eng", Kind: "public_channel",
		RawJSON: `{"id":"C1","latest":{"text":"secret","ts":"100.1"}}`, UpdatedAt: now}))
	require.Zero(t, countRows(t, s, `select count(*) from channels where raw_json like '%secret%'`))
	require.Equal(t, 1, countRows(t, s, `select count(*) from channels where json_extract(raw_json, '$.id') = 'C1'`))
	require.NoError(t, s.EnsureChannel(ctx, Channel{ID: "C2", WorkspaceID: "T1", Name: "two", Kind: "public_channel",
		RawJSON: `{"id":"C2","latest":{"text":"other","ts":"100.1"}}`, UpdatedAt: now}))
	require.Equal(t, 1, countRows(t, s, `select count(*) from channels where id = 'C2' and raw_json like '%other%'`), "only C1's 100.1 is erased")
	require.NoError(t, s.UpsertChannel(ctx, Channel{ID: "C1", WorkspaceID: "T1", Name: "eng", Kind: "public_channel",
		RawJSON: `{"id":"C1","latest":{"text":"newer","ts":"100.5"}}`, UpdatedAt: now}))
	require.Equal(t, 1, countRows(t, s, `select count(*) from channels where raw_json like '%newer%'`))
}

func TestBriefErasureCheckWithoutTheExtension(t *testing.T) {
	s := erasedStore(t, false)
	erased, err := MessageErased(context.Background(), s.DB(), "C1", "100.1")
	require.NoError(t, err)
	require.False(t, erased)
	require.NoError(t, s.UpsertMessage(context.Background(), erasedMessage("100.1", "plain"), nil))
	require.Equal(t, 1, countRows(t, s, `select count(*) from messages where ts = '100.1'`))
}

func TestBriefStoreConnectionsDeleteSecurely(t *testing.T) {
	s := erasedStore(t, false)
	var mode int
	require.NoError(t, s.DB().QueryRow(`pragma secure_delete`).Scan(&mode))
	require.Equal(t, 1, mode)
}

func TestPrepareSecureEraseScrubsOnceAndKeepsSearchAligned(t *testing.T) {
	s := erasedStore(t, false)
	ctx := context.Background()
	require.NoError(t, s.UpsertMessage(ctx, erasedMessage("100.1", "alpha"), nil))
	require.NoError(t, s.UpsertMessage(ctx, erasedMessage("100.2", "beta"), nil))
	conn, err := s.DB().Conn(ctx)
	require.NoError(t, err)
	scrubbed, err := PrepareSecureErase(ctx, conn)
	require.NoError(t, err)
	require.True(t, scrubbed)
	again, err := PrepareSecureErase(ctx, conn)
	require.NoError(t, err)
	require.False(t, again, "a scrubbed store is not scrubbed again")
	require.NoError(t, conn.Close())
	require.Equal(t, 1, countRows(t, s, `select count(*) from message_fts_config where k = 'secure-delete' and v = 1`))
	aligned, err := searchIndexRowsAligned(ctx, s.DB())
	require.NoError(t, err)
	require.True(t, aligned)
	results, err := s.Search(ctx, "", "beta", 10)
	require.NoError(t, err)
	require.Len(t, results, 1)
}
