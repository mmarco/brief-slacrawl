package store

// Brief fork (add-slack-source): which users the named walk must look up.

import (
	"context"
	"strings"
	"time"
)

// BriefUsersToRefresh returns the users seen in the given conversations
// (senders, thread parents, user mentions, DM counterparts) plus self whose
// profile is missing or older than staleBefore, oldest first.
func (s *Store) BriefUsersToRefresh(ctx context.Context, workspaceID string, channelIDs []string, selfID string, staleBefore time.Time) ([]string, error) {
	if len(channelIDs) == 0 && selfID == "" {
		return nil, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(channelIDs)), ",")
	if placeholders == "" {
		placeholders = "NULL"
	}
	ids := make([]any, 0, len(channelIDs))
	for _, id := range channelIDs {
		ids = append(ids, id)
	}
	var args []any
	for i := 0; i < 3; i++ {
		args = append(args, ids...)
	}
	args = append(args, selfID, selfID)
	args = append(args, ids...)
	args = append(args, workspaceID, formatDBTime(staleBefore))
	rows, err := s.db.QueryContext(ctx, `
with seen(id) as (
  select user_id from messages where channel_id in (`+placeholders+`) and coalesce(user_id,'') <> ''
  union select parent_user_id from messages where channel_id in (`+placeholders+`) and coalesce(parent_user_id,'') <> ''
  union select target_id from message_mentions where channel_id in (`+placeholders+`) and mention_type = 'user'
  union select ? where ? <> ''
  union select json_extract(raw_json, '$.user') from channels
    where id in (`+placeholders+`) and kind = 'im' and coalesce(json_extract(raw_json, '$.user'),'') <> ''
)
select seen.id from seen left join users u on u.id = seen.id and u.workspace_id = ?
where seen.id is not null and seen.id <> '' and (u.id is null or julianday(u.updated_at) < julianday(?))
order by coalesce(u.updated_at, ''), seen.id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
