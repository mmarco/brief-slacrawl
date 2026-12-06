# Brief's slacrawl fork

This private fork of [openclaw/slacrawl](https://github.com/openclaw/slacrawl)
is the Slack helper of [Brief](https://briefapp.local) (openspec change
`add-slack-source`, decision D115). Brief pins a `brief-v*` release by sha256
in its `slacrawl.lock.json` and reads `slacrawl.db` read-only.

What the fork adds, on branch `brief`:

- Cookie authentication with the user's own web session (`SLACK_TOKEN` =
  `xoxc-…`, `SLACK_COOKIE` = the `d` cookie), read from the environment only.
- Walks of named conversations only (`--conversations-file`), with no
  `conversations.list` or `users.list`; `users.info` for users seen.
- Read pace: one request in flight, per-class requests per minute,
  `Retry-After` × 2, exit `rate-paused` after two consecutive 429s.
  Explicit sends use one POST per durable authorization and never retry automatically.
- `slacrawl brief <command>`: `init-store` (offline, no session; for Brief's
  schema capture and fixtures), `auth-test`, `auth-signout`, `boot`
  (`client.userBoot`, `users.channelSections.list`), `counts`
  (`client.counts`), `suggest` (`search.messages`), `sync
  --conversations-file`, `files-fetch --file --output`, `threads`
  (`subscriptions.thread.getView`), `replies --threads-file`
  (`conversations.replies`) and `sweep --conversations-file`
  (`search.messages`; see "Thread commands" below), and `erase-message`
  (offline, no session; see "Local message erase (0.2.6)"). They write `brief_*`
  tables versioned by `brief_ext` (`internal/brief/schema.go`), print one JSON
  event per line on stdout (`start`, `progress`, `rate_limited`,
  `conversation_error` and `thread_error` (0.2.3; `thread_error` from `sync`
  too since 0.2.4), `done`, `error` with a
  stable `code`) and exit 0, 2 (usage), 3 (invalid-auth),
  4 (rate-paused), 5 (offline) or 1.
- Flags Brief passes: `--db`, `--rpm-history`, `--rpm-files`, `--rpm-search`,
  `--rpm-meta`, `--conversations-file` (`sync`: `[{"id","since","until"?}]`; `sweep`:
  `[{"conversation","after_ts"}]`), `--threads-file`, `--until-ts`,
  `--max-pages`, `--file`, `--output`, `--since-days`, `--user-refresh-hours`,
  and for `erase-message` only `--team`, `--conversation`, `--ts`.
- A compiled-in allowlist of Slack methods (reads, `auth.signout`, and the dedicated `chat.postMessage` send path):
  `auth.test`, `auth.signout`, `conversations.info`, `conversations.history`,
  `conversations.replies`, `users.info`, `client.counts`, `client.userBoot`,
  `users.channelSections.list`, `search.messages`,
  `subscriptions.thread.getView`. `subscriptions.thread.mark`, `.add` and
  `.remove` are writes and are refused (`TestTransportRefusesMethodsOutsideAllowlist`).

## Store extension versions

`brief_ext.version` is 5 (`ExtVersion`, `internal/brief/schema.go`). An older
store is upgraded in place by creating the missing tables; a newer one is
refused (`ext-too-new`).

| Version | Adds |
| --- | --- |
| 1 | `brief_self`, `brief_catalog`, `brief_sections`, `brief_section_members`, `brief_prefs`, `brief_counts`, `brief_suggestions` |
| 2 | `brief_threads`, `brief_sweep_hits`, `brief_sweep_state` (thread commands below) |
| 3 | `brief_thread_counts`, `brief_thread_counts_by_channel` (`counts` below) |
| 4 | `brief_send_ledger`: immutable client/digest/target identity, dispatch authorization, outcome, native receipt and optional provider message |
| 5 | `brief_erasures (channel_id, ts, erased_at)`: messages `erase-message` erased, which no write path stores again (`store.BriefErasuresSchema`) |

## Local message erase (0.2.6)

`slacrawl brief erase-message --db <owned.db> --team <T> --conversation <C> --ts <ts>`
erases one message from the store for Brief's Delete from Brief
(openspec change `erase-helper-cached-records`). It is offline: it is
dispatched before the session check, reads no `SLACK_TOKEN`/`SLACK_COOKIE`,
builds no client and makes no request. `--team` and `--conversation` must
match `^[A-Z0-9]{2,40}$`, `--ts` must be a Slack timestamp and `--db` an
existing file (it never creates a store); `--team` must equal
`brief_self.team_id`, and a held message of another workspace is refused.

In one `BEGIN IMMEDIATE` transaction with `PRAGMA secure_delete=ON` and FTS5
`secure-delete` on `message_fts`, it deletes the message's search row (by the
message rowid, before the message row; the message row is never updated
first, because the `BEFORE UPDATE` trigger would copy its body into
`message_event_heads`), `message_events`, `message_event_heads`,
`message_files`, `message_mentions`, `embedding_jobs`, the `messages` row, its
thread work keys in `sync_state`, its `brief_sweep_hits` row and the channel's
`raw_json.latest` preview when that preview is this message; it sets
`brief_send_ledger.raw_message` to NULL, keeping every receipt field; and it
records `(channel_id, ts)` in `brief_erasures`. It re-reads every holder inside
the transaction and rolls back with `erase-incomplete` unless none remains.
After commit it tries one `PRAGMA wal_checkpoint(TRUNCATE)`.

Once per store, before its first erase, it scrubs what older non-secure writes
left: an `UPDATE` of a row (an edit, a sync's rewrite) left the old version in
the page's free space, and FTS5 keeps a deleted term in older segments until
they merge. The scrub rebuilds the search index from its own content, runs
`VACUUM`, repairs the index's rowid alignment if `VACUUM` moved message rowids,
and turns FTS5 `secure-delete` on, which also marks the store as scrubbed (a
one-time cost proportional to the store). From 0.2.6 every connection the fork
opens sets `secure_delete=ON` (a modernc connection hook), so later writes
leave no old version behind.

Every write path checks `brief_erasures` first (`store.MessageErased`, next to
the upsert): message upserts and deletion markers from `sync`, `replies`
and every other store writer store nothing for an erased `(channel_id, ts)`
(nor its files, mentions, events or search row), a channel write drops an
erased `latest` preview, `sweep` keeps no hit for an erased reply, and
`send-status` hydration keeps an erased receipt's `raw_message` NULL.

Output is the usual framing, one `done` event:
`{"event":"done","erase":{"erased":true|false,"remaining":0,"checkpoint":"truncated"|"busy"}}`.
`erased:false` means nothing held the message; the erasure is still recorded.
`checkpoint:"busy"` means a reader (Brief's read-only connection) held the WAL.
Failures are `error` events with fixed codes and never carry text: `usage`
(exit 2), `identity-mismatch`, `erase-incomplete`, `ext-too-new` or `failed`
(exit 1).

## Explicit text sending (0.2.5)

`brief send --db <owned.db> --request-stdin` accepts at most 256 KiB JSON:
`team_id`, `self_id`, `conversation_id`, nullable canonical `thread_ts`,
`attempt_id`, `client_message_id`, `authorization_id`, millisecond `dispatched_at`,
`payload_digest` (SHA-256 of UTF-8 `text`) and `text` (at most 40,000 code points).
The current session and held/remote self identity are verified. One durable atomic
claim authorizes one `chat.postMessage`; no transport/429/5xx retry is performed.
Broad mention parsing, broadcasts and unfurls are disabled. Credentials and text
never enter argv or status events. Replay returns the held outcome or uncertainty.
Definite rejection may be retried only with a new authorization and the same immutable
client/text/target; uncertain resend requires a new client ID at Brief's user boundary.

`brief send-status --db <owned.db> --request-stdin` takes that exact team/self/
conversation/thread/client identity, optional native `ts` and `dispatched_at`.
It returns a local receipt first, or scans at most three 50-message pages from
dispatch minus one minute through plus five minutes, matching identity rather than
text. A miss is inconclusive. Optional `hydrate:true` fetches native provider data
for an already confirmed receipt, with the same bounds. Submitted text never fills
missing provider data. A verified top-level receipt may precede its body; a reply
requires provider-verified thread identity. Each send HTTP request has a 30-second deadline.

Read commands `boot`, `counts`, `suggest`, `sync`, `threads`, `replies` and `sweep`
accept `--yield-file <private marker>`. Between complete requests the marker emits
`yielded` and exits zero without `done`; committed store work remains held and an
unfinished walk is never reported complete. Brief owns full account-operation
serialization, send spacing and fair acquisition turns.

## `slacrawl brief sync --conversations-file <path>`

The file is `[{"id":"C…","since":"<ts or empty>","until":"<ts>"}]`
(`until` optional). For each conversation: `conversations.info`, then
`conversations.history` (class history, 200 per page, by cursor, newest
first) from the walk's upper bound down to `since`, and `conversations.replies` for every
thread parent on each page (whole threads). Afterwards `users.info` for users
seen (`--user-refresh-hours`).

- **`since`** (Slack ts): the oldest message the walk reaches. Empty means
  the whole available history.
- **`until`** (Slack ts, optional, exclusive upper bound): the history walk
  requests `latest=until` and `inclusive=0`, so no top-level message at or
  after `until` is read or written. It lets Brief resume a first walk below
  the oldest message it already holds. Thread replies of the parents walked
  are still read whole, so a reply newer than `until` can be written with
  its older parent. A walk with `until` never records slacrawl's own
  history completion. Absent or empty `until` = the walk's normal upper
  bound (now).
- A missing `id`, or a `since`/`until` that is not a Slack timestamp
  (`<digits>.<digits>`), is a usage error (exit 2) before any request.

Events, in order per conversation:

- `progress {"phase":"page","conversation_id":"<id>","messages":<n>}` after
  every history page and every replies page: one per Slack history/replies
  request, so a long walk is never silent (Brief's stall timer). `messages`
  is the number of message writes in this conversation so far in this run;
  it never goes down. A thread parent is written once from history and again
  with its replies, so it counts twice.
- `progress {"phase":"conversation","conversation_id","done","total"[,"unavailable":true]}`
  after the conversation (unchanged).
- `conversation_error {"conversation_id","code","done","total"}` (0.2.3) in
  place of that progress event when Slack refused the conversation's own
  request: its `conversations.info` or a history page answered a Slack error
  that is not run-level (see "Refused conversations and threads" below).
  `code` is Slack's error string (`restricted_action`,
  `team_access_not_granted`, `ekm_access_denied`, …); the pages committed
  before it stay, and the walk goes on with the next conversation. (In
  0.2.3 a refused thread's `conversations.replies` also ended its
  conversation this way; since 0.2.4 it is a `thread_error`, below.)
- `thread_error {"conversation_id","thread_ts","code","done","total"}`
  (0.2.4), the same fields and code rule as `replies`' `thread_error`, when
  Slack refused one thread's `conversations.replies` inside the walk with a
  conversation-level code. The thread is skipped (its replies are not
  stored; the parent from history is), and the walk goes on with the page,
  the conversation's other threads and its later pages; the conversation
  then ends with its usual `progress` event. `done` counts the conversations
  finished before this one and `total` the conversations in the file. A
  run-level code from a thread still ends the run.
- `progress {"phase":"users","done","total"}` per user refresh (unchanged). A
  profile Slack refuses with a conversation-level code is skipped, like
  `user_not_found`.
- `done {"workspace_id","conversations"}` (unchanged).

`replies` emits the same `page` event after every `conversations.replies`
page. `threads` keeps its own `page` event (`{"phase":"page","done","threads"}`,
no `conversation_id`).

## `slacrawl brief counts`

One `client.counts` (class meta, `thread_counts_by_channel=true`,
`org_wide_aware=true`). Every run replaces, in one transaction:

- `brief_counts`: one row per conversation the user is in:
  `conversation_id`, `kind` (`channel` | `im` | `mpim`), `last_read`,
  `latest`, `mention_count`, `has_unreads` (0/1), `updated_at`.
- `brief_thread_counts` (ext 3): exactly one row, `id = 1`, from the
  response's `threads` section: `has_unreads` (0/1), `mention_count`,
  `updated_at`. A response without a `threads` section is stored as
  `has_unreads = 0`, `mention_count = 0`.
- `brief_thread_counts_by_channel` (ext 3): one row per conversation named in
  `threads.unread_count_by_channel` or `threads.mention_count_by_channel`:
  `conversation_id`, `unread_count`, `mention_count` (0 when the other map
  omits it), `updated_at`. No `threads` section means no rows.

Slack keeps these at zero once the user has read the thread replies, so they
say only "followed threads have unread replies, and in which channels". They
carry no thread ts; `threads` (below) names the threads.

Events: `done {counts:{conversations, unread, threads_has_unreads, thread_channels}}`.

## Thread commands (store extension version 2)

Every command below takes `--db` and the pace flags, prints `start` first and
`done` or `error` last, and exits 0, 2 (usage), 3 (invalid-auth),
4 (rate-paused), 5 (offline) or 1, like the others. None stores text from the
thread view or from search.

### `slacrawl brief threads [--until-ts <ts>] [--max-pages N]`

Reads the followed-threads view (`subscriptions.thread.getView`, class meta),
newest reply first. Slack returns 10 threads per page whatever `limit` is
asked; the next page is `current_ts` = the oldest `latest_reply` of the
previous page. Stops when a thread's `latest_reply` is at or before
`--until-ts`, when `has_more` is false, when `current_ts` would not move back,
or after `--max-pages` (default and maximum 10).

- Table `brief_threads` (upsert on `(conversation_id, thread_ts)`):
  `conversation_id`, `thread_ts`, `latest_reply`, `last_read`,
  `reply_count` (integer), `subscribed` (0/1), `seen_at` (RFC 3339). The
  view's `latest_replies[]` and the root's text are never decoded.
- Events: `progress {phase:"page", done:<page>, threads:<rows so far>}` per
  page; `done {threads:{pages, threads, newest_latest_reply, reached}}`.
  `reached` is false only when the page cap (or a stalled `current_ts`)
  stopped the walk before `--until-ts` or the end of the view.

### `slacrawl brief replies --threads-file <path>`

The file is `[{"conversation":"C…","thread_ts":"<parent ts>","since":"<ts or empty>"}]`.
For each thread, `conversations.replies` (class history) with
`oldest=since`, `inclusive=1` (no `oldest` when `since` is empty), paged by
cursor, written through the same message write path as `sync`'s thread walk:
upstream's `messages` (with `thread_ts`, `parent_user_id`, mentions,
`message_files`). Slack returns the thread's parent on every call, whatever
`oldest` is, so the parent row is refreshed too (`reply_count`,
`latest_reply`, `last_read` in its raw JSON). A conversation missing from
`channels` is resolved once with `conversations.info` (and `users.info` for a
DM's user). Afterwards `users.info` refreshes users seen in the touched
conversations, as `sync` does (`--user-refresh-hours`). It runs `auth.test`
first for the workspace id. No listing method is called.

- Events: `progress {phase:"page", conversation_id, messages}` after every
  replies page (the heartbeat; see `sync`);
  `progress {phase:"thread", conversation_id, done, total[, unavailable:true]}`
  per thread (`thread_not_found`, `channel_not_found`, `not_in_channel` are
  `unavailable`, never an error and never deletion);
  `thread_error {conversation_id, thread_ts, code, done, total}` (0.2.3) in
  place of it when Slack refused the thread's replies, or its
  conversation's `conversations.info` (asked once per conversation), with a
  conversation-level code; the next thread is read;
  `progress {phase:"users", done, total}`;
  `done {workspace_id, replies:{threads, unavailable, failed, messages}}`
  (`failed`, 0.2.3: the threads reported by `thread_error`).
- A thread without a conversation or with a malformed `thread_ts`/`since` is
  a usage error before any request.

### `slacrawl brief sweep --conversations-file <path> [--max-pages N]`

The file is `[{"conversation":"C…|G…|D…","after_ts":"<ts or empty>"}]`. For
each conversation, one `search.messages` query (class search):
`is:thread <scope> after:<UTC date of after_ts minus one day>`,
`sort=timestamp`, `sort_dir=desc`, `count=100`, paged until a hit is at or
before `after_ts`, the last page, or `--max-pages` (default and maximum 5).
The scope comes from `brief_catalog` (written by `boot`), else the stored
`channels` row, else a `C` prefix:

| Kind | Scope |
| --- | --- |
| channel, private channel, group DM (mpim) | `in:<#ID>` |
| DM (im) | `in:<@USER>` (the DM's other user) |

From each hit only `(conversation_id, thread_ts, reply_ts)` is kept, where
`thread_ts` is the `thread_ts=` parameter of the hit's permalink (search
returns no `thread_ts` field). Thread parents (no `thread_ts=`), hits at or
before `after_ts` and hits from any other conversation are dropped; no text,
user or file is decoded.

- Table `brief_sweep_hits` (upsert on `(conversation_id, reply_ts)`):
  `conversation_id`, `reply_ts`, `thread_ts`, `seen_at`.
- Table `brief_sweep_state` (one row per conversation): `conversation_id`,
  `status` (`ok` | `unsupported` | `error`), `error_code` (unsupported:
  `kind-unknown`, `dm-user-unknown`, `scope-ignored` = page 1 held only other
  conversations' hits; error: Slack's error string), `newest_hit_ts` (the
  newest kept reply ts ever seen; never moves back), `pages`, `swept_at`.
- A Slack error on one conversation's query marks it `error` and the sweep
  goes on; invalid auth, a rate pause and network failures end the command.
- Events: `progress {phase:"conversation", conversation_id, status, hits,
  discarded, pages[, reason]}` per conversation;
  `done {sweep:{conversations, ok, unsupported, errors, hits, pages}}`.

Brief then reads the threads it needs (from `brief_threads` whose
`latest_reply` passed its mark, and from `brief_sweep_hits`) with `replies`.

## Refused conversations and threads (0.2.3, 0.2.4)

A Slack error is **run-level** when it is about the session or Slack itself:
`invalid_auth`, `not_authed`, `account_inactive`, `token_revoked`,
`token_expired`, `not_allowed_token_type`, `no_permission`,
`two_factor_setup_required`, `org_login_required`, `user_is_bot`,
`team_added_to_org`, `ratelimited`, `rate_limited`, `fatal_error`,
`internal_error`, `service_unavailable`, `request_timeout` and the
request-shape errors (`runLevelSlackCodes`,
`internal/slackapi/brief_named.go`). Every error without a Slack code is
run-level too: a rate pause (two 429s), the network, the store, a malformed
page, a cancellation. A run-level error ends the command with its `error`
event and exit status, as before.

Any other Slack error code returned for one conversation's or thread's own
request is **conversation-level** (`ConversationError`): `sync` reports
`conversation_error` and walks the next conversation, `replies` reports
`thread_error` and reads the next thread. Before 0.2.3 both ended the run,
so in Brief's stable plan order one refused conversation blocked every
conversation after it. Since 0.2.4 a thread refused inside `sync`'s walk is
a `thread_error` too (recorded as a `thread_skip` sync state with the code,
and an omission, so full thread coverage is not claimed), and the walk of
its conversation goes on; in 0.2.3 it ended the conversation's walk as a
`conversation_error`, losing its later pages and threads. Unlike
`missing_scope`/`not_in_channel`/`channel_not_found` on a thread, it never
skips the channel's other threads. `not_in_channel`, `channel_not_found`,
`thread_not_found` and history's `missing_scope` keep their own handling
(`unavailable`, or a skipped channel). The code must match
`[a-z0-9_.-]{1,64}`, else the error is run-level: an event never carries
anything but ids and Slack's code. `sweep` already went on past a
conversation's Slack error (`brief_sweep_state.status = error`) and is
unchanged. The store and its extension (3) are unchanged.

Release: push a `brief-vX.Y.Z` tag; `.github/workflows/brief-release.yml`
publishes `slacrawl_X.Y.Z-brief_universal_darwin_all.tar.gz` and
`checksums.txt`. Local build: `scripts/brief-release.sh brief-vX.Y.Z`.
