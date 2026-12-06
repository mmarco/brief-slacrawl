package slackapi

// Brief fork: walks of named conversations only (add-slack-source, D115).
// Upstream Sync lists every channel (conversations.list) and every member
// (users.list); Brief must never enumerate the workspace, so SyncNamed resolves
// each conversation it is given with conversations.info, walks it with the
// upstream history engine, and fetches users.info only for users seen.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/slack-go/slack"

	"github.com/openclaw/slacrawl/internal/admission"
	"github.com/openclaw/slacrawl/internal/store"
)

// NamedConversation is one conversation Brief imports, with the oldest Slack
// timestamp this walk reaches (the window start, or the last mark less the
// catch-up overlap, which Brief computes).
//
// Until, when set, is an exclusive upper bound for the history walk: Brief
// passes the oldest message it already holds to resume a first walk below it.
// Thread replies of the parents walked are still read whole.
type NamedConversation struct {
	ID    string `json:"id"`
	Since string `json:"since"`
	Until string `json:"until,omitempty"`
}

// PageFunc is told, after each history or replies page a walk wrote, the
// conversation and the messages written in it so far in this run.
type PageFunc func(conversationID string, messages int)

// installPageHook routes the client's per-page notes to page, summing per
// conversation, and returns a function that removes it.
func (c *Client) installPageHook(page PageFunc) func() {
	if page == nil {
		return func() {}
	}
	var mu sync.Mutex
	totals := map[string]int{}
	c.pageHook = func(channelID string, written int) {
		mu.Lock()
		totals[channelID] += max(written, 0)
		n := totals[channelID]
		mu.Unlock()
		page(channelID, n)
	}
	return func() { c.pageHook = nil }
}

// notePage reports one written page to the installed hook, if any.
func (c *Client) notePage(channelID string, written int) {
	if c.pageHook != nil {
		c.pageHook(channelID, written)
	}
}

// NamedProgress is reported after each conversation and each user refresh.
type NamedProgress struct {
	Phase          string // "conversation" | "thread" | "users"
	ConversationID string
	// ThreadTS names the thread of a "thread" progress that carries a ConversationError:
	// from SyncThreadReplies, or (0.2.4) from a SyncNamed walk that went on past it.
	ThreadTS    string
	Done, Total int
	// Err is ErrNamedNotFound (unavailable), a *ConversationError (Slack refused it; the
	// walk went on), or nil.
	Err error
}

// NamedSyncOptions configures SyncNamed.
type NamedSyncOptions struct {
	Conversations []NamedConversation
	// UserRefreshAge refreshes a seen user's profile when older than this.
	UserRefreshAge time.Duration
	Progress       func(NamedProgress)
	// Page is told after every history and replies page (a heartbeat per
	// Slack request inside a conversation's walk).
	Page PageFunc
}

// ErrNamedNotFound marks a conversation Slack no longer shows the user (left,
// deleted or never a member). It is reported, never treated as deletion.
var ErrNamedNotFound = errors.New("conversation-unavailable")

// ConversationError is Slack refusing one conversation's (or one thread's) own
// request with an error that says nothing about the session, the pace, the
// network or the store: restricted_action, team_access_not_granted,
// ekm_access_denied and the like. SyncNamed and SyncThreadReplies report it
// (NamedProgress.Err) and go on with the next conversation or thread, so one
// refused conversation never blocks the ones after it. Code is Slack's error
// string only, never message text, a token or a cookie.
type ConversationError struct {
	Code string
}

func (e *ConversationError) Error() string { return "conversation-error: " + e.Code }

// runLevelSlackCodes are Slack errors about the session or Slack itself, not
// one conversation: they still end the whole run, as every non-Slack error
// does (a rate pause, the network, the store, a cancellation).
var runLevelSlackCodes = map[string]bool{
	// The session.
	"invalid_auth": true, "not_authed": true, "account_inactive": true, "token_revoked": true, "token_expired": true,
	"not_allowed_token_type": true, "no_permission": true, "two_factor_setup_required": true, "org_login_required": true,
	"user_is_bot": true, "team_added_to_org": true,
	// Slack itself, or the pace.
	"ratelimited": true, "rate_limited": true, "fatal_error": true, "internal_error": true, "service_unavailable": true,
	"request_timeout": true, "invalid_arg_name": true, "invalid_array_arg": true, "invalid_charset": true,
	"invalid_form_data": true, "invalid_post_type": true, "missing_post_type": true, "method_deprecated": true,
	"deprecated_endpoint": true, "unknown_method": true,
}

// conversationErrorCode returns Slack's error code when err is a refusal of
// one conversation's or thread's own request (ConversationError), else "": a
// cancelled run, an error without a Slack code (rate pause, network, store,
// a malformed page) or a run-level code ends the run as before.
func conversationErrorCode(ctx context.Context, err error) string {
	if err == nil || ctx.Err() != nil {
		return ""
	}
	code := channelSkipReason(err)
	if code == "" || runLevelSlackCodes[code] || len(code) > 64 {
		return ""
	}
	for _, r := range code {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return ""
		}
	}
	return code
}

// SyncNamed walks exactly the named conversations with the user's session.
func (c *Client) SyncNamed(ctx context.Context, st *store.Store, opts NamedSyncOptions) (string, error) {
	token := c.tokens.User
	if token == "" {
		return "", errors.New("SLACK_TOKEN is required")
	}
	c.dmPolicy = admission.Include
	auth, err := c.authTest(ctx, token)
	if err != nil {
		return "", err
	}
	workspaceID, err := authenticatedWorkspaceID(auth, "")
	if err != nil {
		return "", err
	}
	now := c.now()
	if err := st.UpsertWorkspace(ctx, store.Workspace{
		ID: workspaceID, Name: auth.Team, EnterpriseID: auth.EnterpriseID,
		RawJSON: store.MarshalRaw(auth), UpdatedAt: now,
	}); err != nil {
		return "", err
	}
	report := func(p NamedProgress) {
		if opts.Progress != nil {
			opts.Progress(p)
		}
	}
	defer c.installPageHook(opts.Page)()
	userByID := map[string]slack.User{}
	lookupUser := func(id string) {
		if id == "" {
			return
		}
		if _, ok := userByID[id]; ok {
			return
		}
		if user, err := c.userInfo(ctx, token, id); err == nil {
			userByID[id] = *user
		}
	}
	skips := newThreadSkipTracker()
	source := channelSyncSource{token: token, sourceName: SourceUser, sourceRank: 1, skipMissingScope: true, threadSkip: skips}
	for i, named := range opts.Conversations {
		if err := ctx.Err(); err != nil {
			return workspaceID, err
		}
		channel, err := c.conversationInfoWithToken(ctx, token, named.ID)
		if err != nil {
			if code := channelSkipReason(err); code == "channel_not_found" || code == "not_in_channel" {
				report(NamedProgress{Phase: "conversation", ConversationID: named.ID, Done: i + 1, Total: len(opts.Conversations), Err: ErrNamedNotFound})
				continue
			}
			if code := conversationErrorCode(ctx, err); code != "" {
				skips.RecordOmission()
				report(NamedProgress{Phase: "conversation", ConversationID: named.ID, Done: i + 1, Total: len(opts.Conversations), Err: &ConversationError{Code: code}})
				continue
			}
			return workspaceID, err
		}
		if channel.IsIM {
			lookupUser(channel.User)
		}
		if channel.IsMpIM || channel.IsIM {
			channel.Name = dmChannelName(*channel, userByID)
		}
		since := strings.TrimSpace(named.Since)
		if since != "" {
			if _, err := normalizeBriefSince(since); err != nil {
				return workspaceID, fmt.Errorf("conversation %s: %w", named.ID, err)
			}
		}
		walk := source
		// A thread Slack refuses inside this walk is reported (`thread_error`) and the walk
		// goes on; Done counts the conversations finished before this one.
		walk.threadError = func(threadTS, code string) {
			report(NamedProgress{Phase: "thread", ConversationID: named.ID, ThreadTS: threadTS, Done: i, Total: len(opts.Conversations), Err: &ConversationError{Code: code}})
		}
		walk.until = strings.TrimSpace(named.Until)
		if walk.until != "" {
			if _, err := normalizeBriefSince(walk.until); err != nil {
				return workspaceID, fmt.Errorf("conversation %s: until: %w", named.ID, err)
			}
		}
		if err := c.syncChannelsWithSource(ctx, st, workspaceID, []slack.Channel{*channel},
			SyncOptions{Since: since, ordinarySync: true, Concurrency: 1}, now, true, walk); err != nil {
			// Slack refused this conversation's history: what the walk committed stays, the
			// conversation is reported, and the next one is walked. (A refused thread no longer
			// gets here: it is a `thread_error` and the walk goes on, 0.2.4.)
			if code := conversationErrorCode(ctx, err); code != "" {
				skips.RecordOmission()
				report(NamedProgress{Phase: "conversation", ConversationID: named.ID, Done: i + 1, Total: len(opts.Conversations), Err: &ConversationError{Code: code}})
				continue
			}
			return workspaceID, err
		}
		report(NamedProgress{Phase: "conversation", ConversationID: named.ID, Done: i + 1, Total: len(opts.Conversations)})
	}
	ids := make([]string, 0, len(opts.Conversations))
	for _, named := range opts.Conversations {
		ids = append(ids, named.ID)
	}
	stale, err := st.BriefUsersToRefresh(ctx, workspaceID, ids, auth.UserID, now.Add(-opts.UserRefreshAge))
	if err != nil {
		return workspaceID, err
	}
	for i, id := range stale {
		if err := ctx.Err(); err != nil {
			return workspaceID, err
		}
		user, err := c.userInfo(ctx, token, id)
		if err != nil {
			// A profile Slack will not show (gone, or refused for this user alone) is skipped.
			if channelSkipReason(err) == "user_not_found" || conversationErrorCode(ctx, err) != "" {
				continue
			}
			return workspaceID, err
		}
		if _, err := c.skipUserCollision(ctx, st, workspaceID, *user, now); err != nil {
			return workspaceID, err
		}
		report(NamedProgress{Phase: "users", Done: i + 1, Total: len(stale)})
	}
	if err := st.PublishAPIThreadCoverage(ctx, store.APIThreadCoveragePublication{
		FullEligible: !skips.Skipped() && !skips.Omitted(),
	}); err != nil {
		return workspaceID, err
	}
	return workspaceID, st.SetSyncState(ctx, SourceUser, "workspace", workspaceID, now.Format(time.RFC3339))
}

func normalizeBriefSince(since string) (string, error) {
	if _, err := apiHistoryTimestampLike(since); err != nil {
		return "", fmt.Errorf("since %q is not a Slack timestamp", since)
	}
	return since, nil
}

// apiHistoryTimestampLike accepts Slack's "<seconds>.<micros>" form.
func apiHistoryTimestampLike(ts string) (string, error) {
	whole, frac, ok := strings.Cut(ts, ".")
	if whole == "" || strings.Trim(whole, "0123456789") != "" || (ok && strings.Trim(frac, "0123456789") != "") {
		return "", errors.New("bad timestamp")
	}
	return ts, nil
}

func (c *Client) conversationInfoWithToken(ctx context.Context, token, channelID string) (*slack.Channel, error) {
	return retry(ctx, c.sleep, 3, func() (*slack.Channel, error) {
		values := url.Values{"channel": {channelID}, "include_locale": {"false"}, "include_num_members": {"true"}}
		var response struct {
			Channel slack.Channel `json:"channel"`
			slack.SlackResponse
		}
		if _, err := c.postSlackForm(ctx, token, "conversations.info", values, &response); err != nil {
			return nil, err
		}
		if err := nativeResponseSuccess("conversations.info", response.SlackResponse); err != nil {
			return nil, err
		}
		if response.Channel.ID != channelID {
			return nil, fmt.Errorf("conversations.info returned another conversation")
		}
		return &response.Channel, nil
	})
}

func (c *Client) userInfo(ctx context.Context, token, userID string) (*slack.User, error) {
	return retry(ctx, c.sleep, 3, func() (*slack.User, error) {
		var response struct {
			User slack.User `json:"user"`
			slack.SlackResponse
		}
		if _, err := c.postSlackForm(ctx, token, "users.info", url.Values{"user": {userID}}, &response); err != nil {
			return nil, err
		}
		if err := nativeResponseSuccess("users.info", response.SlackResponse); err != nil {
			return nil, err
		}
		return &response.User, nil
	})
}

// NamedThread is one thread Brief asks for: its conversation, its parent ts
// and the oldest reply ts to read (empty reads the whole thread).
type NamedThread struct {
	Conversation string `json:"conversation"`
	ThreadTS     string `json:"thread_ts"`
	Since        string `json:"since"`
}

// ThreadRepliesOptions configures SyncThreadReplies.
type ThreadRepliesOptions struct {
	Threads        []NamedThread
	UserRefreshAge time.Duration
	// Progress reports each thread (Phase "thread", ConversationID set) and
	// each user refresh (Phase "users").
	Progress func(NamedProgress)
	// Page is told after every replies page (a heartbeat per Slack request).
	Page PageFunc
}

// ThreadRepliesResult counts what SyncThreadReplies wrote.
type ThreadRepliesResult struct {
	WorkspaceID string
	Threads     int
	Unavailable int
	// Failed counts threads Slack refused (ConversationError), each reported.
	Failed   int
	Messages int
}

// SyncThreadReplies reads conversations.replies for exactly the named threads,
// from each one's Since, and stores the messages through the same write path
// as the history walk's thread sync, so they read as ordinary messages with
// thread_ts. A conversation not yet in the store is resolved once with
// conversations.info; users seen are refreshed with users.info as SyncNamed
// does. Nothing is listed and nothing is written to Slack.
func (c *Client) SyncThreadReplies(ctx context.Context, st *store.Store, opts ThreadRepliesOptions) (ThreadRepliesResult, error) {
	result := ThreadRepliesResult{}
	token := c.tokens.User
	if token == "" {
		return result, errors.New("SLACK_TOKEN is required")
	}
	for _, t := range opts.Threads {
		if t.Conversation == "" {
			return result, errors.New("thread without a conversation")
		}
		if _, err := apiHistoryTimestampLike(t.ThreadTS); err != nil || t.ThreadTS == "" {
			return result, fmt.Errorf("thread_ts %q is not a Slack timestamp", t.ThreadTS)
		}
		if t.Since != "" {
			if _, err := normalizeBriefSince(t.Since); err != nil {
				return result, err
			}
		}
	}
	auth, err := c.authTest(ctx, token)
	if err != nil {
		return result, err
	}
	workspaceID, err := authenticatedWorkspaceID(auth, "")
	if err != nil {
		return result, err
	}
	result.WorkspaceID = workspaceID
	defer c.installPageHook(opts.Page)()
	now := c.now()
	if err := st.UpsertWorkspace(ctx, store.Workspace{
		ID: workspaceID, Name: auth.Team, EnterpriseID: auth.EnterpriseID,
		RawJSON: store.MarshalRaw(auth), UpdatedAt: now,
	}); err != nil {
		return result, err
	}
	report := func(p NamedProgress) {
		if opts.Progress != nil {
			opts.Progress(p)
		}
	}
	known := map[string]bool{}
	unavailable := map[string]bool{}
	// Conversations whose conversations.info Slack refused: each of their threads is reported with that code.
	refused := map[string]string{}
	userByID := map[string]slack.User{}
	touched := []string{}
	ensureConversation := func(id string) (bool, error) {
		if known[id] {
			return true, nil
		}
		if unavailable[id] || refused[id] != "" {
			return false, nil
		}
		var n int
		if err := st.DB().QueryRowContext(ctx, `select count(*) from channels where id = ?`, id).Scan(&n); err != nil {
			return false, err
		}
		if n == 0 {
			channel, err := c.conversationInfoWithToken(ctx, token, id)
			if err != nil {
				if code := channelSkipReason(err); code == "channel_not_found" || code == "not_in_channel" {
					unavailable[id] = true
					return false, nil
				}
				if code := conversationErrorCode(ctx, err); code != "" {
					refused[id] = code
					return false, nil
				}
				return false, err
			}
			if channel.IsIM && channel.User != "" {
				if user, err := c.userInfo(ctx, token, channel.User); err == nil {
					userByID[user.ID] = *user
				}
			}
			if channel.IsMpIM || channel.IsIM {
				channel.Name = dmChannelName(*channel, userByID)
			}
			skipped, err := c.skipChannelCollision(ctx, st, workspaceID, *channel, now)
			if err != nil {
				return false, err
			}
			if skipped {
				unavailable[id] = true
				return false, nil
			}
		}
		known[id] = true
		touched = append(touched, id)
		return true, nil
	}
	for i, t := range opts.Threads {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		ok, err := ensureConversation(t.Conversation)
		if err != nil {
			return result, err
		}
		if !ok {
			if code := refused[t.Conversation]; code != "" {
				result.Failed++
				report(NamedProgress{Phase: "thread", ConversationID: t.Conversation, ThreadTS: t.ThreadTS, Done: i + 1, Total: len(opts.Threads), Err: &ConversationError{Code: code}})
				continue
			}
			result.Unavailable++
			report(NamedProgress{Phase: "thread", ConversationID: t.Conversation, Done: i + 1, Total: len(opts.Threads), Err: ErrNamedNotFound})
			continue
		}
		n, err := c.syncThreadSince(ctx, st, workspaceID, t, now)
		if err != nil {
			if code := channelSkipReason(err); code == "thread_not_found" || code == "channel_not_found" || code == "not_in_channel" {
				result.Unavailable++
				report(NamedProgress{Phase: "thread", ConversationID: t.Conversation, Done: i + 1, Total: len(opts.Threads), Err: ErrNamedNotFound})
				continue
			}
			// Slack refused this thread's replies: the pages it wrote stay, the thread is reported,
			// and the next thread is read.
			if code := conversationErrorCode(ctx, err); code != "" {
				result.Failed++
				report(NamedProgress{Phase: "thread", ConversationID: t.Conversation, ThreadTS: t.ThreadTS, Done: i + 1, Total: len(opts.Threads), Err: &ConversationError{Code: code}})
				continue
			}
			return result, err
		}
		result.Threads++
		result.Messages += n
		report(NamedProgress{Phase: "thread", ConversationID: t.Conversation, Done: i + 1, Total: len(opts.Threads)})
	}
	stale, err := st.BriefUsersToRefresh(ctx, workspaceID, touched, auth.UserID, now.Add(-opts.UserRefreshAge))
	if err != nil {
		return result, err
	}
	for i, id := range stale {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		user, ok := userByID[id]
		if !ok {
			fetched, err := c.userInfo(ctx, token, id)
			if err != nil {
				if channelSkipReason(err) == "user_not_found" || conversationErrorCode(ctx, err) != "" {
					continue
				}
				return result, err
			}
			user = *fetched
		}
		if _, err := c.skipUserCollision(ctx, st, workspaceID, user, now); err != nil {
			return result, err
		}
		report(NamedProgress{Phase: "users", Done: i + 1, Total: len(stale)})
	}
	return result, nil
}

// syncThreadSince pages conversations.replies for one thread from t.Since and
// writes each page as syncThread does. It returns the messages written.
func (c *Client) syncThreadSince(ctx context.Context, st *store.Store, workspaceID string, t NamedThread, now time.Time) (int, error) {
	cursor := ""
	seen := map[string]bool{}
	written := 0
	for {
		resp, err := c.getConversationReplies(ctx, &slack.GetConversationRepliesParameters{
			ChannelID: t.Conversation,
			Timestamp: t.ThreadTS,
			Cursor:    cursor,
			Oldest:    t.Since,
			Inclusive: t.Since != "",
			Limit:     200,
		}, nil)
		if err != nil {
			return written, err
		}
		if err := validateMessagePage(resp.Messages, t.Conversation); err != nil {
			return written, fmt.Errorf("channel %s replies: %w", t.Conversation, err)
		}
		batch := store.WriteBatch{Messages: make([]store.MessageWrite, 0, len(resp.Messages))}
		for _, rawMsg := range resp.Messages {
			msg := rawMsg.Message
			if msg.Channel == "" {
				msg.Channel = t.Conversation
			}
			batch.Messages = append(batch.Messages, store.MessageWrite{
				Message:                toStoreMessage(workspaceID, msg, SourceUser, 1, rawMsg.RawPayload, now),
				Mentions:               toStoreMentions(msg),
				SkipWorkspaceCollision: true,
			})
		}
		page := 0
		if len(batch.Messages) > 0 {
			res, err := st.ApplyWriteBatch(ctx, batch)
			if err != nil {
				return written, err
			}
			page = len(batch.Messages) - len(res.CollisionsSkipped)
			written += page
			for _, skip := range res.CollisionsSkipped {
				c.skipMessageCollision(skip.Err, workspaceID, skip.ChannelID, skip.TS)
			}
		}
		c.notePage(t.Conversation, page)
		if resp.NextCursor == "" {
			if resp.HasMore {
				return written, errors.New("conversations.replies returned has_more without a continuation cursor")
			}
			return written, nil
		}
		if seen[resp.NextCursor] {
			return written, errors.New("conversations.replies repeated cursor")
		}
		seen[resp.NextCursor] = true
		cursor = resp.NextCursor
	}
}
