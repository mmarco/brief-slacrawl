package brief

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"sort"
	"strings"
	"time"
)

// bootResponse is the part of client.userBoot the fork keeps. Slack's web
// client calls it at startup; Brief calls it at sign-in and at most every 6 h.
type bootResponse struct {
	Self struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"self"`
	Team struct {
		ID           string `json:"id"`
		Name         string `json:"name"`
		Domain       string `json:"domain"`
		URL          string `json:"url"`
		EnterpriseID string `json:"enterprise_id"`
	} `json:"team"`
	Channels         []bootConversation         `json:"channels"`
	IMs              []bootConversation         `json:"ims"`
	Starred          []string                   `json:"starred"`
	ChannelsPriority map[string]float64         `json:"channels_priority"`
	Prefs            map[string]json.RawMessage `json:"prefs"`
	HasMoreMPDMs     bool                       `json:"has_more_mpdms"`
}

type bootConversation struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	User       string `json:"user"`
	IsChannel  bool   `json:"is_channel"`
	IsGroup    bool   `json:"is_group"`
	IsIM       bool   `json:"is_im"`
	IsMPIM     bool   `json:"is_mpim"`
	IsPrivate  bool   `json:"is_private"`
	IsArchived bool   `json:"is_archived"`
	IsMember   *bool  `json:"is_member"`
	NumMembers *int   `json:"num_members"`
}

func (c bootConversation) kind() string {
	switch {
	case c.IsIM:
		return "im"
	case c.IsMPIM:
		return "mpim"
	case c.IsPrivate || c.IsGroup:
		return "private"
	default:
		return "channel"
	}
}

type sectionsResponse struct {
	Sections []struct {
		ID       string `json:"channel_section_id"`
		Name     string `json:"name"`
		Type     string `json:"type"`
		Emoji    string `json:"emoji"`
		Channels struct {
			IDs []string `json:"channel_ids"`
		} `json:"channel_ids_page"`
	} `json:"channel_sections"`
	Cursor string `json:"cursor"`
}

// BootResult summarizes what boot stored.
type BootResult struct {
	TeamID        string `json:"team_id"`
	UserID        string `json:"user_id"`
	Conversations int    `json:"conversations"`
	Starred       int    `json:"starred"`
	Muted         int    `json:"muted"`
	Sections      int    `json:"sections"`
	VIPs          int    `json:"vips"`
	MPDMsComplete bool   `json:"mpdms_complete"`
}

// stringList reads a pref that Slack stores either as a comma-separated
// string or as a JSON array of strings.
func stringList(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return compact(list)
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return compact(strings.Split(s, ","))
	}
	return nil
}

func compact(in []string) []string {
	out := in[:0]
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// mutedConversations reads mutes from all_notifications_prefs (a JSON string
// whose channels map holds muted flags) and the older muted_channels pref.
func mutedConversations(prefs map[string]json.RawMessage) map[string]bool {
	muted := map[string]bool{}
	for _, id := range stringList(prefs["muted_channels"]) {
		muted[id] = true
	}
	var encoded string
	if json.Unmarshal(prefs["all_notifications_prefs"], &encoded) == nil && encoded != "" {
		var all struct {
			Channels map[string]struct {
				Muted bool `json:"muted"`
			} `json:"channels"`
		}
		if json.Unmarshal([]byte(encoded), &all) == nil {
			for id, p := range all.Channels {
				if p.Muted {
					muted[id] = true
				}
			}
		}
	}
	return muted
}

// Progress reports a catalog read's counts to Brief as a `progress` event:
// phase names, counts and a reached timestamp only, never names or ids
// (Brief's sign-in dialog, show-import-progress D7). Nil reports nothing.
type Progress func(phase string, fields map[string]any)

func (p Progress) report(phase string, fields map[string]any) {
	if p != nil {
		p(phase, fields)
	}
}

// Boot reads client.userBoot and users.channelSections.list and replaces the
// catalog, sections and prefs. Group DMs not returned are kept while Slack says
// more exist (has_more_mpdms), so a partial list never drops one. userBoot
// returns the whole list at once, so it reports one `catalog` progress event.
func Boot(ctx context.Context, api *API, db *sql.DB, now time.Time, progress Progress) (BootResult, error) {
	var boot bootResponse
	if err := api.Call(ctx, "client.userBoot", url.Values{"_x_reason": {"initial-data"}, "version": {"5"}}, &boot); err != nil {
		return BootResult{}, err
	}
	channels, direct := 0, 0
	for _, c := range append(append([]bootConversation{}, boot.Channels...), boot.IMs...) {
		if c.ID == "" {
			continue
		}
		if k := c.kind(); k == "im" || k == "mpim" {
			direct++
		} else {
			channels++
		}
	}
	progress.report("catalog", map[string]any{"channels": channels, "direct_messages": direct})
	var sections []sectionRow
	cursor := ""
	for page := 0; page < 20; page++ {
		values := url.Values{}
		if cursor != "" {
			values.Set("cursor", cursor)
		}
		var resp sectionsResponse
		if err := api.Call(ctx, "users.channelSections.list", values, &resp); err != nil {
			return BootResult{}, err
		}
		for _, s := range resp.Sections {
			sections = append(sections, sectionRow{id: s.ID, name: s.Name, typ: s.Type, emoji: s.Emoji, members: s.Channels.IDs})
		}
		if resp.Cursor == "" || resp.Cursor == cursor {
			break
		}
		cursor = resp.Cursor
	}
	return storeBoot(ctx, db, boot, sections, now)
}

type sectionRow struct {
	id, name, typ, emoji string
	members              []string
}

func storeBoot(ctx context.Context, db *sql.DB, boot bootResponse, sections []sectionRow, now time.Time) (BootResult, error) {
	stamp := now.UTC().Format(time.RFC3339Nano)
	starred := map[string]bool{}
	for _, id := range boot.Starred {
		starred[id] = true
	}
	muted := mutedConversations(boot.Prefs)
	vips := stringList(boot.Prefs["vip_users"])
	sort.Strings(vips)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return BootResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `insert into brief_self (id, team_id, team_name, team_domain, team_url, enterprise_id, user_id, user_name, updated_at)
values (1, ?, ?, ?, ?, ?, ?, ?, ?)
on conflict(id) do update set team_id=excluded.team_id, team_name=excluded.team_name, team_domain=excluded.team_domain,
  team_url=excluded.team_url, enterprise_id=excluded.enterprise_id, user_id=excluded.user_id, user_name=excluded.user_name, updated_at=excluded.updated_at`,
		boot.Team.ID, boot.Team.Name, boot.Team.Domain, boot.Team.URL, boot.Team.EnterpriseID, boot.Self.ID, boot.Self.Name, stamp); err != nil {
		return BootResult{}, err
	}
	keepMPIMs := ""
	if boot.HasMoreMPDMs {
		keepMPIMs = " where kind <> 'mpim'"
	}
	if _, err := tx.ExecContext(ctx, `delete from brief_catalog`+keepMPIMs); err != nil {
		return BootResult{}, err
	}
	all := append(append([]bootConversation{}, boot.Channels...), boot.IMs...)
	for _, c := range all {
		if c.ID == "" {
			continue
		}
		member := 1
		if c.IsMember != nil && !*c.IsMember && !c.IsIM && !c.IsMPIM {
			member = 0
		}
		var priority any
		if p, ok := boot.ChannelsPriority[c.ID]; ok {
			priority = p
		}
		var members any
		if c.NumMembers != nil {
			members = *c.NumMembers
		}
		if _, err := tx.ExecContext(ctx, `insert into brief_catalog (conversation_id, kind, name, user_id, is_member, is_archived, starred, muted, priority, member_count, updated_at)
values (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
on conflict(conversation_id) do update set kind=excluded.kind, name=excluded.name, user_id=excluded.user_id, is_member=excluded.is_member,
  is_archived=excluded.is_archived, starred=excluded.starred, muted=excluded.muted, priority=excluded.priority,
  member_count=excluded.member_count, updated_at=excluded.updated_at`,
			c.ID, c.kind(), c.Name, c.User, member, boolInt(c.IsArchived), boolInt(starred[c.ID]), boolInt(muted[c.ID]), priority, members, stamp); err != nil {
			return BootResult{}, err
		}
	}
	if _, err := tx.ExecContext(ctx, `delete from brief_section_members`); err != nil {
		return BootResult{}, err
	}
	if _, err := tx.ExecContext(ctx, `delete from brief_sections`); err != nil {
		return BootResult{}, err
	}
	for i, s := range sections {
		if _, err := tx.ExecContext(ctx, `insert or replace into brief_sections (section_id, name, emoji, type, position, updated_at) values (?, ?, ?, ?, ?, ?)`,
			s.id, s.name, s.emoji, s.typ, i, stamp); err != nil {
			return BootResult{}, err
		}
		for _, id := range s.members {
			if _, err := tx.ExecContext(ctx, `insert or ignore into brief_section_members (section_id, conversation_id) values (?, ?)`, s.id, id); err != nil {
				return BootResult{}, err
			}
		}
	}
	vipJSON, _ := json.Marshal(vips)
	if _, err := tx.ExecContext(ctx, `insert into brief_prefs (key, value) values ('vip_users', ?) on conflict(key) do update set value = excluded.value`, string(vipJSON)); err != nil {
		return BootResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return BootResult{}, err
	}
	mutedCount := 0
	for _, c := range all {
		if muted[c.ID] {
			mutedCount++
		}
	}
	return BootResult{
		TeamID: boot.Team.ID, UserID: boot.Self.ID, Conversations: len(all), Starred: len(boot.Starred),
		Muted: mutedCount, Sections: len(sections), VIPs: len(vips), MPDMsComplete: !boot.HasMoreMPDMs,
	}, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
