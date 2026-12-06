package brief

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/openclaw/slacrawl/internal/store"
)

// ExtVersion is the version of the brief_* tables, separate from upstream's
// user_version so an upstream merge and a fork change are detected apart.
// Brief pins it as SLACK_EXT_VERSION (src/connectors/slack/schema.ts).
//
// Version history:
//
//	1  brief_self, brief_catalog, brief_sections, brief_section_members,
//	   brief_prefs, brief_counts, brief_suggestions.
//	2  brief_threads (the followed-threads view), brief_sweep_hits and
//	   brief_sweep_state (the per-conversation thread-reply search sweep).
//	3  brief_thread_counts and brief_thread_counts_by_channel (client.counts'
//	   threads section, replaced on every counts run).
//	4  durable send authorization and acknowledgement ledger.
//	5  brief_erasures: messages Brief erased (`erase-message`), which no write
//	   path stores again (store.BriefErasuresSchema).
//	6  brief_emoji: the workspace's custom emoji list (`emoji`), a name with
//	   either its image address or the name it is an alias of.
//	7  reaction operations (`react`, `reaction-status`): no new table; they
//	   replace the `reactions` array in a held message's raw_json.
const ExtVersion = 7

const extSchema = `
create table if not exists brief_ext (
  id integer primary key check (id = 1),
  version integer not null
);
create table if not exists brief_self (
  id integer primary key check (id = 1),
  team_id text not null,
  team_name text not null default '',
  team_domain text not null default '',
  team_url text not null default '',
  enterprise_id text not null default '',
  user_id text not null,
  user_name text not null default '',
  updated_at text not null
);
create table if not exists brief_catalog (
  conversation_id text primary key,
  kind text not null check (kind in ('channel','private','im','mpim')),
  name text not null default '',
  user_id text not null default '',
  is_member integer not null default 0,
  is_archived integer not null default 0,
  starred integer not null default 0,
  muted integer not null default 0,
  priority real,
  member_count integer,
  updated_at text not null
);
create table if not exists brief_sections (
  section_id text primary key,
  name text not null default '',
  emoji text not null default '',
  type text not null default '',
  position integer not null,
  updated_at text not null
);
create table if not exists brief_section_members (
  section_id text not null,
  conversation_id text not null,
  primary key (section_id, conversation_id)
);
create table if not exists brief_prefs (
  key text primary key,
  value text not null
);
create table if not exists brief_counts (
  conversation_id text primary key,
  kind text not null check (kind in ('channel','im','mpim')),
  last_read text not null default '',
  latest text not null default '',
  mention_count integer not null default 0,
  has_unreads integer not null default 0,
  updated_at text not null
);
create table if not exists brief_thread_counts (
  id integer primary key check (id = 1),
  has_unreads integer not null default 0,
  mention_count integer not null default 0,
  updated_at text not null
);
create table if not exists brief_thread_counts_by_channel (
  conversation_id text primary key,
  unread_count integer not null default 0,
  mention_count integer not null default 0,
  updated_at text not null
);
create table if not exists brief_threads (
  conversation_id text not null,
  thread_ts text not null,
  latest_reply text not null default '',
  last_read text not null default '',
  reply_count integer not null default 0,
  subscribed integer not null default 0,
  seen_at text not null,
  primary key (conversation_id, thread_ts)
);
create table if not exists brief_sweep_hits (
  conversation_id text not null,
  reply_ts text not null,
  thread_ts text not null,
  seen_at text not null,
  primary key (conversation_id, reply_ts)
);
create table if not exists brief_sweep_state (
  conversation_id text primary key,
  status text not null check (status in ('ok','unsupported','error')),
  error_code text not null default '',
  newest_hit_ts text not null default '',
  pages integer not null default 0,
  swept_at text not null
);
create table if not exists brief_suggestions (
  conversation_id text primary key,
  from_me integer not null default 0,
  mentions integer not null default 0,
  last_ts text not null default '',
  updated_at text not null
);
create table if not exists brief_emoji (
  team_id text not null,
  name text not null,
  url text,
  alias_for text,
  updated_at text not null,
  primary key (team_id, name),
  check ((url is null) <> (alias_for is null))
);
create table if not exists brief_send_ledger (
  client_message_id text primary key,
  attempt_id text not null,
  payload_digest text not null,
  team_id text not null,
  self_id text not null,
  conversation_id text not null,
  thread_ts text,
  authorization_id text not null,
  dispatched_at integer not null,
  state text not null check (state in ('dispatching','acknowledged','rejected','uncertain')),
  code text not null default '',
  retry_after integer,
  ts text,
  raw_message text,
  updated_at text not null
);
`

// EnsureSchema creates the brief_* tables and records ExtVersion. It refuses a
// store whose extension is newer than this binary.
func EnsureSchema(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, extSchema+store.BriefErasuresSchema); err != nil {
		return err
	}
	var version int
	err := db.QueryRowContext(ctx, `select version from brief_ext where id = 1`).Scan(&version)
	switch {
	case err == sql.ErrNoRows:
		_, err = db.ExecContext(ctx, `insert into brief_ext (id, version) values (1, ?)`, ExtVersion)
		return err
	case err != nil:
		return err
	case version > ExtVersion:
		return fmt.Errorf("%s: store extension %d is newer than %d", CodeExtTooNew, version, ExtVersion)
	case version < ExtVersion:
		_, err = db.ExecContext(ctx, `update brief_ext set version = ? where id = 1`, ExtVersion)
		return err
	}
	return nil
}
