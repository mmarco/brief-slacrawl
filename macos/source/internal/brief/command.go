package brief

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/openclaw/slacrawl/internal/admission"
	"github.com/openclaw/slacrawl/internal/config"
	"github.com/openclaw/slacrawl/internal/slackapi"
	"github.com/openclaw/slacrawl/internal/store"
)

// ExitError carries the process exit status of a brief command whose failure
// was already reported as an "error" event on stdout.
type ExitError struct {
	Status int
	Code   string
}

func (e *ExitError) Error() string { return e.Code }

// Exit statuses Brief reads beside the error event.
var exitStatus = map[string]int{
	CodeUsage: 2, CodeInvalidAuth: 3, CodeRatePaused: 4, CodeOffline: 5,
}

// Commands are the only `slacrawl brief` subcommands; Brief pins the same list
// (SLACRAWL_COMMANDS in src/connectors/slack/slacrawl-client.ts).
var Commands = []string{"init-store", "auth-test", "auth-signout", "boot", "counts", "suggest", "sync", "files-fetch", "threads", "replies", "sweep", "send", "send-status", "erase-message", "emoji", "emoji-fetch", "react", "reaction-status"}

type emitter struct {
	w   io.Writer
	enc *json.Encoder
}

func newEmitter(w io.Writer) *emitter { return &emitter{w: w, enc: json.NewEncoder(w)} }

// emit writes one event per line. encoding/json escapes U+2028 and U+2029, so
// no value can split an event.
func (e *emitter) emit(event string, fields map[string]any) {
	out := map[string]any{"event": event}
	for k, v := range fields {
		out[k] = v
	}
	_ = e.enc.Encode(out)
}

// catalogProgress turns a catalog read's counts into `progress` events.
func catalogProgress(ev *emitter) Progress {
	return func(phase string, fields map[string]any) {
		out := map[string]any{"phase": phase}
		for k, v := range fields {
			out[k] = v
		}
		ev.emit("progress", out)
	}
}

// pageEvent is the heartbeat of `sync` and `replies`: one progress event per
// history or replies page, so a long conversation is never silent.
func pageEvent(ev *emitter) slackapi.PageFunc {
	return func(conversationID string, messages int) {
		ev.emit("progress", map[string]any{"phase": "page", "conversation_id": conversationID, "messages": messages})
	}
}

// namedProgress turns `sync` and `replies` progress into events. A conversation
// or thread Slack refused (slackapi.ConversationError) is a `conversation_error`
// or `thread_error` event in place of its progress event: the run goes on, and
// the event carries ids and Slack's error code only, never text or the session.
func namedProgress(ev *emitter) func(slackapi.NamedProgress) {
	return func(p slackapi.NamedProgress) {
		var refused *slackapi.ConversationError
		if errors.As(p.Err, &refused) {
			fields := map[string]any{"conversation_id": p.ConversationID, "code": refused.Code, "done": p.Done, "total": p.Total}
			if p.Phase == "thread" {
				fields["thread_ts"] = p.ThreadTS
				ev.emit("thread_error", fields)
				return
			}
			ev.emit("conversation_error", fields)
			return
		}
		fields := map[string]any{"phase": p.Phase, "done": p.Done, "total": p.Total}
		if p.ConversationID != "" {
			fields["conversation_id"] = p.ConversationID
		}
		if errors.Is(p.Err, slackapi.ErrNamedNotFound) {
			fields["unavailable"] = true
		}
		ev.emit("progress", fields)
	}
}

// Run executes `slacrawl brief <command> [flags]`. The session comes only from
// SLACK_TOKEN and SLACK_COOKIE; a token on the command line is refused.
func Run(ctx context.Context, args []string, stdout io.Writer, version string) error {
	return RunWithInput(ctx, args, os.Stdin, stdout, version)
}

// RunWithInput makes the bounded request stream injectable in tests. Only the
// dedicated send and reaction commands read it; all legacy commands ignore stdin.
func RunWithInput(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer, version string) error {
	ev := newEmitter(stdout)
	fail := func(err error) error {
		if errors.Is(err, ErrYieldRequested) {
			ev.emit("yielded", nil)
			return nil
		}
		code := Classify(err)
		if errors.Is(err, errIdentityMismatch) || errors.Is(err, errEraseIncomplete) {
			code = err.Error()
		}
		if strings.HasPrefix(err.Error(), CodeUsage+":") {
			code = CodeUsage
		}
		if strings.HasPrefix(err.Error(), CodeExtTooNew+":") {
			code = CodeExtTooNew
		}
		ev.emit("error", map[string]any{"code": code})
		status, ok := exitStatus[code]
		if !ok {
			status = 1
		}
		return &ExitError{Status: status, Code: code}
	}
	if len(args) == 0 {
		return fail(fmt.Errorf("%s: missing command", CodeUsage))
	}
	command := args[0]
	known := false
	for _, c := range Commands {
		known = known || c == command
	}
	if !known {
		return fail(fmt.Errorf("%s: unknown command", CodeUsage))
	}
	for _, a := range args[1:] {
		if strings.Contains(a, "xoxc-") || strings.Contains(a, "xoxd-") || strings.Contains(a, "xoxp-") {
			return fail(fmt.Errorf("%s: credentials are read from the environment only", CodeUsage))
		}
	}
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dbPath := fs.String("db", "", "slacrawl.db path")
	apiURL := fs.String("api-url", "", "")
	rpmHistory := fs.Int("rpm-history", 20, "history and replies per minute")
	rpmFiles := fs.Int("rpm-files", 10, "file downloads per minute")
	rpmSearch := fs.Int("rpm-search", 10, "searches per minute")
	rpmMeta := fs.Int("rpm-meta", 30, "other requests per minute")
	conversationsFile := fs.String("conversations-file", "", "JSON list of {id, since}")
	userRefreshHours := fs.Int("user-refresh-hours", 168, "refresh a seen profile older than this")
	sinceDays := fs.Int("since-days", 365, "suggestion search span")
	fileID := fs.String("file", "", "file id")
	output := fs.String("output", "", "absolute output path")
	untilTS := fs.String("until-ts", "", "threads: stop at a thread whose latest reply is at or before this ts")
	maxPages := fs.Int("max-pages", 0, "threads, sweep: page cap (0 = the command's default)")
	threadsFile := fs.String("threads-file", "", "replies: JSON list of {conversation, thread_ts, since}")
	requestStdin := fs.Bool("request-stdin", false, "send request on stdin")
	yieldFile := fs.String("yield-file", "", "private read-yield signal")
	emojiOut := fs.String("out", "", "emoji-fetch: absolute staging directory")
	namesFile := fs.String("names-file", "", "emoji-fetch: JSON list of emoji names")
	eraseTeam := fs.String("team", "", "erase-message: team id")
	eraseConversation := fs.String("conversation", "", "erase-message: conversation id")
	eraseTS := fs.String("ts", "", "erase-message: message ts")
	if err := fs.Parse(args[1:]); err != nil {
		return fail(fmt.Errorf("%s: %v", CodeUsage, err))
	}
	if (command == "send" || command == "send-status" || command == "react" || command == "reaction-status") != *requestStdin {
		return fail(fmt.Errorf("%s: --request-stdin is required only for send and reaction commands", CodeUsage))
	}
	if *yieldFile != "" && command != "sync" && command != "replies" && command != "threads" && command != "sweep" && command != "boot" && command != "counts" && command != "suggest" && command != "emoji-fetch" {
		return fail(fmt.Errorf("%s: --yield-file is only for read commands", CodeUsage))
	}
	if command != "erase-message" && (*eraseTeam != "" || *eraseConversation != "" || *eraseTS != "") {
		return fail(fmt.Errorf("%s: --team, --conversation and --ts are only for erase-message", CodeUsage))
	}
	if command != "emoji-fetch" && (*emojiOut != "" || *namesFile != "") {
		return fail(fmt.Errorf("%s: --out and --names-file are only for emoji-fetch", CodeUsage))
	}
	if command == "emoji-fetch" {
		// Downloads public emoji images. It uses no session: the requests carry
		// no token and no cookie, and go only to EmojiHost.
		if *dbPath == "" || *emojiOut == "" || *namesFile == "" || *yieldFile == "" {
			return fail(fmt.Errorf("%s: emoji-fetch needs --db, --out, --names-file and --yield-file", CodeUsage))
		}
		raw, err := os.ReadFile(*namesFile)
		if err != nil {
			return fail(fmt.Errorf("%s: %v", CodeUsage, err))
		}
		var names []string
		if err := json.Unmarshal(raw, &names); err != nil {
			return fail(fmt.Errorf("%s: names file is not a JSON list", CodeUsage))
		}
		if info, err := os.Stat(*dbPath); err != nil || !info.Mode().IsRegular() {
			return fail(fmt.Errorf("%s: --db is not a store", CodeUsage))
		}
		st, err := store.Open(*dbPath)
		if err != nil {
			return fail(err)
		}
		defer func() { _ = st.Close() }()
		if err := EnsureSchema(ctx, st.DB()); err != nil {
			return fail(err)
		}
		ev.emit("start", map[string]any{"command": command, "version": version, "ext_version": ExtVersion})
		yielded, err := FetchEmoji(ctx, st.DB(), EmojiFetchOptions{
			Names: names, OutDir: *emojiOut, YieldFile: *yieldFile,
			UserAgent: "Brief (slacrawl-fork/" + version + ")",
			Line:      func(l EmojiImage) { ev.emit("emoji_image", map[string]any{"emoji_image": l}) },
		})
		if err != nil {
			return fail(err)
		}
		ev.emit("done", map[string]any{"emoji_fetch": map[string]any{"yielded": yielded}})
		return nil
	}
	if command == "erase-message" {
		// Offline: erases one message from this store (Delete from Brief).
		// Needs no session, builds no client and makes no request.
		if *dbPath == "" || !sendID.MatchString(*eraseTeam) || !sendID.MatchString(*eraseConversation) || !validTS(*eraseTS) {
			return fail(fmt.Errorf("%s: erase-message needs --db, --team, --conversation and --ts", CodeUsage))
		}
		if info, err := os.Stat(*dbPath); err != nil || !info.Mode().IsRegular() {
			return fail(fmt.Errorf("%s: --db is not a store", CodeUsage))
		}
		st, err := store.Open(*dbPath)
		if err != nil {
			return fail(err)
		}
		defer func() { _ = st.Close() }()
		if err := EnsureSchema(ctx, st.DB()); err != nil {
			return fail(err)
		}
		result, err := EraseMessage(ctx, st.DB(), *eraseTeam, *eraseConversation, *eraseTS, time.Now())
		if err != nil {
			return fail(err)
		}
		ev.emit("done", map[string]any{"erase": result})
		return nil
	}
	if command == "init-store" {
		// Offline: creates upstream's schema and the brief_* tables, for Brief's
		// schema capture and fixtures. Needs no session and makes no request.
		if *dbPath == "" {
			return fail(fmt.Errorf("%s: --db is required", CodeUsage))
		}
		st, err := store.Open(*dbPath)
		if err != nil {
			return fail(err)
		}
		defer func() { _ = st.Close() }()
		if err := EnsureSchema(ctx, st.DB()); err != nil {
			return fail(err)
		}
		ev.emit("done", map[string]any{"ext_version": ExtVersion})
		return nil
	}
	session := Session{Token: os.Getenv("SLACK_TOKEN"), Cookie: os.Getenv("SLACK_COOKIE")}
	if session.Token == "" || session.Cookie == "" {
		return fail(fmt.Errorf("%s: SLACK_TOKEN and SLACK_COOKIE are required", CodeUsage))
	}
	base := DefaultAPIURL
	if *apiURL != "" {
		u, err := url.Parse(*apiURL)
		if err != nil {
			return fail(fmt.Errorf("%s: bad --api-url", CodeUsage))
		}
		allowTestHost(u.Host)
		base = strings.TrimSuffix(*apiURL, "/") + "/"
	}
	transport := &Transport{
		Session:   session,
		UserAgent: "Brief (slacrawl-fork/" + version + ")",
		Budgets:   Budgets{ClassHistory: *rpmHistory, ClassFiles: *rpmFiles, ClassSearch: *rpmSearch, ClassMeta: *rpmMeta},
		OnRateLimited: func(method string, wait time.Duration) {
			ev.emit("rate_limited", map[string]any{"method": method, "wait_s": int(wait.Seconds())})
		},
	}
	transport.YieldFile = *yieldFile
	client := &http.Client{Transport: transport, Timeout: 0}
	api := &API{BaseURL: base, Token: session.Token, HTTP: &http.Client{Transport: transport, Timeout: 60 * time.Second}}
	now := time.Now()

	openStore := func() (*store.Store, error) {
		if *dbPath == "" {
			return nil, fmt.Errorf("%s: --db is required", CodeUsage)
		}
		st, err := store.Open(*dbPath)
		if err != nil {
			return nil, err
		}
		if err := EnsureSchema(ctx, st.DB()); err != nil {
			_ = st.Close()
			return nil, err
		}
		return st, nil
	}
	ev.emit("start", map[string]any{"command": command, "version": version, "ext_version": ExtVersion})

	switch command {
	case "auth-test":
		var auth struct {
			URL          string `json:"url"`
			Team         string `json:"team"`
			User         string `json:"user"`
			TeamID       string `json:"team_id"`
			UserID       string `json:"user_id"`
			EnterpriseID string `json:"enterprise_id"`
		}
		if err := api.Call(ctx, "auth.test", nil, &auth); err != nil {
			return fail(err)
		}
		ev.emit("done", map[string]any{"team_id": auth.TeamID, "team": auth.Team, "user_id": auth.UserID, "user": auth.User, "url": auth.URL, "enterprise_id": auth.EnterpriseID})
		return nil
	case "auth-signout":
		if err := api.Call(ctx, "auth.signout", nil, nil); err != nil {
			return fail(err)
		}
		ev.emit("done", nil)
		return nil
	}

	st, err := openStore()
	if err != nil {
		return fail(err)
	}
	defer func() { _ = st.Close() }()
	switch command {
	case "send":
		input, err := readSendRequest(stdin)
		if err != nil {
			return fail(err)
		}
		result := Send(ctx, api, st.DB(), input)
		ev.emit("done", map[string]any{"send": result})
	case "send-status":
		input, err := readStatusRequest(stdin)
		if err != nil {
			return fail(err)
		}
		result := SendStatus(ctx, api, st.DB(), input)
		ev.emit("done", map[string]any{"send_status": result})
	case "react":
		input, err := readReactRequest(stdin, true)
		if err != nil {
			return fail(err)
		}
		ev.emit("done", map[string]any{"react": React(ctx, api, st.DB(), input)})
	case "reaction-status":
		input, err := readReactRequest(stdin, false)
		if err != nil {
			return fail(err)
		}
		ev.emit("done", map[string]any{"reaction_status": ReactionStatus(ctx, api, st.DB(), input)})
	case "boot":
		result, err := Boot(ctx, api, st.DB(), now, catalogProgress(ev))
		if err != nil {
			return fail(err)
		}
		ev.emit("done", map[string]any{"boot": result})
	case "counts":
		result, err := Counts(ctx, api, st.DB(), now, catalogProgress(ev))
		if err != nil {
			return fail(err)
		}
		ev.emit("done", map[string]any{"counts": result})
	case "suggest":
		var userID string
		if err := st.DB().QueryRowContext(ctx, `select user_id from brief_self where id = 1`).Scan(&userID); err != nil {
			return fail(fmt.Errorf("%s: run boot first", CodeUsage))
		}
		result, err := Suggest(ctx, api, st.DB(), userID, now.AddDate(0, 0, -*sinceDays), now, catalogProgress(ev))
		if err != nil {
			return fail(err)
		}
		ev.emit("done", map[string]any{"suggest": result})
	case "sync":
		if *conversationsFile == "" {
			return fail(fmt.Errorf("%s: --conversations-file is required", CodeUsage))
		}
		raw, err := os.ReadFile(*conversationsFile)
		if err != nil {
			return fail(fmt.Errorf("%s: %v", CodeUsage, err))
		}
		var named []slackapi.NamedConversation
		if err := json.Unmarshal(raw, &named); err != nil {
			return fail(fmt.Errorf("%s: conversations file is not a JSON list", CodeUsage))
		}
		for _, c := range named {
			since, until := strings.TrimSpace(c.Since), strings.TrimSpace(c.Until)
			if c.ID == "" || (since != "" && !validTS(since)) || (until != "" && !validTS(until)) {
				return fail(fmt.Errorf("%s: each conversation needs an id and optional since/until Slack timestamps", CodeUsage))
			}
		}
		sc := slackapi.NewWithOptions(config.Tokens{User: session.Token}, base, client).WithDMPolicy(admission.Include)
		workspaceID, err := sc.SyncNamed(ctx, st, slackapi.NamedSyncOptions{
			Conversations:  named,
			UserRefreshAge: time.Duration(*userRefreshHours) * time.Hour,
			Page:           pageEvent(ev),
			Progress:       namedProgress(ev),
		})
		if err != nil {
			if errors.Is(err, ErrYieldRequested) {
				ev.emit("yielded", map[string]any{"workspace_id": workspaceID})
				return nil
			}
			return fail(err)
		}
		ev.emit("done", map[string]any{"workspace_id": workspaceID, "conversations": len(named)})
	case "threads":
		if *untilTS != "" && !validTS(*untilTS) {
			return fail(fmt.Errorf("%s: --until-ts is not a Slack timestamp", CodeUsage))
		}
		result, err := Threads(ctx, api, st.DB(), *untilTS, *maxPages, now, func(page, threads int) {
			ev.emit("progress", map[string]any{"phase": "page", "done": page, "threads": threads})
		})
		if err != nil {
			if errors.Is(err, ErrYieldRequested) {
				ev.emit("yielded", nil)
				return nil
			}
			return fail(err)
		}
		ev.emit("done", map[string]any{"threads": result})
	case "replies":
		if *threadsFile == "" {
			return fail(fmt.Errorf("%s: --threads-file is required", CodeUsage))
		}
		raw, err := os.ReadFile(*threadsFile)
		if err != nil {
			return fail(fmt.Errorf("%s: %v", CodeUsage, err))
		}
		var threads []slackapi.NamedThread
		if err := json.Unmarshal(raw, &threads); err != nil {
			return fail(fmt.Errorf("%s: threads file is not a JSON list", CodeUsage))
		}
		for _, t := range threads {
			if t.Conversation == "" || !validTS(t.ThreadTS) || (t.Since != "" && !validTS(t.Since)) {
				return fail(fmt.Errorf("%s: each thread needs a conversation, a thread_ts and an optional since", CodeUsage))
			}
		}
		sc := slackapi.NewWithOptions(config.Tokens{User: session.Token}, base, client).WithDMPolicy(admission.Include)
		result, err := sc.SyncThreadReplies(ctx, st, slackapi.ThreadRepliesOptions{
			Threads:        threads,
			UserRefreshAge: time.Duration(*userRefreshHours) * time.Hour,
			Page:           pageEvent(ev),
			Progress:       namedProgress(ev),
		})
		if err != nil {
			if errors.Is(err, ErrYieldRequested) {
				ev.emit("yielded", map[string]any{"workspace_id": result.WorkspaceID})
				return nil
			}
			return fail(err)
		}
		ev.emit("done", map[string]any{"workspace_id": result.WorkspaceID, "replies": map[string]any{
			"threads": result.Threads, "unavailable": result.Unavailable, "failed": result.Failed, "messages": result.Messages}})
	case "sweep":
		if *conversationsFile == "" {
			return fail(fmt.Errorf("%s: --conversations-file is required", CodeUsage))
		}
		raw, err := os.ReadFile(*conversationsFile)
		if err != nil {
			return fail(fmt.Errorf("%s: %v", CodeUsage, err))
		}
		var list []SweepConversation
		if err := json.Unmarshal(raw, &list); err != nil {
			return fail(fmt.Errorf("%s: conversations file is not a JSON list", CodeUsage))
		}
		for _, c := range list {
			if c.Conversation == "" || (c.AfterTS != "" && !validTS(c.AfterTS)) {
				return fail(fmt.Errorf("%s: each entry needs a conversation and an optional after_ts", CodeUsage))
			}
		}
		result, err := Sweep(ctx, api, st.DB(), list, *maxPages, now, func(o SweepOutcome) {
			fields := map[string]any{"phase": "conversation", "conversation_id": o.ConversationID, "status": o.Status,
				"hits": o.Hits, "discarded": o.Discarded, "pages": o.Pages}
			if o.Code != "" {
				fields["reason"] = o.Code
			}
			ev.emit("progress", fields)
		})
		if err != nil {
			if errors.Is(err, ErrYieldRequested) {
				ev.emit("yielded", nil)
				return nil
			}
			return fail(err)
		}
		ev.emit("done", map[string]any{"sweep": result})
	case "emoji":
		result, err := ListEmoji(ctx, api, st.DB(), now)
		if err != nil {
			return fail(err)
		}
		ev.emit("progress", map[string]any{"phase": "emoji", "listed": result.Listed})
		ev.emit("done", map[string]any{"emoji": result})
	case "files-fetch":
		result, err := FetchFile(ctx, client, st.DB(), *fileID, *output)
		if err != nil {
			return fail(err)
		}
		ev.emit("done", map[string]any{"file": result})
	}
	return nil
}
