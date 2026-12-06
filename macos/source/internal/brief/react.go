package brief

// `brief react` and `brief reaction-status` (0.2.9, Brief change
// add-emoji-reactions-and-picker, D3): add or remove the signed-in user's own
// emoji reaction on one message, and read that message's reactions back into
// its mirror row. The request comes only on stdin; the emoji name, the token and
// the cookie never enter arguments or events.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// ReactRequest names one message (conversation, ts), one emoji by its Slack
// name and one action. It never names another user, a list of messages or a
// list of emoji.
type ReactRequest struct {
	TeamID          string
	SelfID          string
	ConversationID  string
	MessageTS       string
	Name            string
	Action          string
	RequestID       string
	AuthorizationID string
}

// reactWire is the stdin JSON. Pointers tell an absent field from an empty one:
// an empty value is always refused.
type reactWire struct {
	TeamID          *string `json:"team_id"`
	SelfID          *string `json:"self_id"`
	ConversationID  *string `json:"conversation_id"`
	MessageTS       *string `json:"message_ts"`
	Name            *string `json:"name"`
	Action          *string `json:"action"`
	RequestID       *string `json:"request_id"`
	AuthorizationID *string `json:"authorization_id"`
}

// Mirror states of a confirmed `react` and of a `reaction-status` read.
const (
	MirrorFresh  = "fresh"  // the read-back succeeded and the mirror row holds its reactions
	MirrorAbsent = "absent" // the read-back succeeded; the store holds no row for the message
	MirrorStale  = "stale"  // the read-back or the mirror write failed; the row is not current
)

// ReactResult is the `react` object of the done event. Mirror is set only when
// State is confirmed.
type ReactResult struct {
	State      string `json:"state"`
	Code       string `json:"code,omitempty"`
	RetryAfter *int64 `json:"retry_after,omitempty"`
	Mirror     string `json:"mirror,omitempty"`
}

// ReactionStatusResult is the `reaction_status` object of the done event.
// Mirror is fresh or absent when State is read, and empty when unavailable.
type ReactionStatusResult struct {
	State  string `json:"state"`
	Mirror string `json:"mirror,omitempty"`
}

// reactBudget bounds each step of one run, so that `react` (auth.test, the
// write, the read-back with its mirror write) ends inside Brief's 45-second
// deadline (SLACK_SEND_DEADLINE_MS) with room for the store open. The mirror
// write waits for the store's write lock only inside the read budget.
var reactBudget = struct{ Auth, Write, Read time.Duration }{8 * time.Second, 12 * time.Second, 10 * time.Second}

// readReactRequest strictly decodes the request. For `react` (write) every
// field is required. For `reaction-status` the name, action and both ids may be
// absent, so the caller can resend the write's request or send only the target.
func readReactRequest(r io.Reader, write bool) (ReactRequest, error) {
	var wire reactWire
	if err := readBoundedJSON(r, &wire); err != nil {
		return ReactRequest{}, err
	}
	invalid := fmt.Errorf("%s: invalid reaction fields", CodeUsage)
	value := func(p *string, required bool, valid func(string) bool) (string, bool) {
		if p == nil {
			return "", !required
		}
		return *p, valid(*p)
	}
	var input ReactRequest
	checks := []struct {
		target   *string
		field    *string
		required bool
		valid    func(string) bool
	}{
		{&input.TeamID, wire.TeamID, true, sendID.MatchString},
		{&input.SelfID, wire.SelfID, true, sendID.MatchString},
		{&input.ConversationID, wire.ConversationID, true, sendID.MatchString},
		{&input.MessageTS, wire.MessageTS, true, validTS},
		{&input.Name, wire.Name, write, validReactionName},
		{&input.Action, wire.Action, write, func(s string) bool { return s == "add" || s == "remove" }},
		{&input.RequestID, wire.RequestID, write, sendUUID.MatchString},
		{&input.AuthorizationID, wire.AuthorizationID, write, sendUUID.MatchString},
	}
	for _, c := range checks {
		v, ok := value(c.field, c.required, c.valid)
		if !ok {
			return ReactRequest{}, invalid
		}
		*c.target = v
	}
	return input, nil
}

// validReactionName accepts one Slack emoji name, optionally with a skin-tone
// suffix as Slack stores it ("+1::skin-tone-3"). Letters of any script, digits
// and _ + - ' . are allowed; a colon elsewhere, a comma, a space or a control
// character is refused, so no value can name a list or another field.
func validReactionName(name string) bool {
	base := name
	if i := strings.Index(name, "::"); i >= 0 {
		base = name[:i]
		tone := name[i+2:]
		if len(tone) != len("skin-tone-2") || !strings.HasPrefix(tone, "skin-tone-") || tone[len(tone)-1] < '2' || tone[len(tone)-1] > '6' {
			return false
		}
	}
	if base == "" || !utf8.ValidString(base) || utf8.RuneCountInString(base) > 100 {
		return false
	}
	for _, r := range base {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("_+-'.", r) {
			return false
		}
	}
	return true
}

// confirmedCodes are Slack errors that mean the wanted state already holds.
var confirmedCodes = map[string]string{"add": "already_reacted", "remove": "no_reaction"}

// uncertainCodes are Slack errors after which part of the write may have run.
var uncertainCodes = map[string]bool{"fatal_error": true, "internal_error": true}

// React verifies the identity like Send, makes one reactions.add or
// reactions.remove and, when confirmed, reads the message's reactions back into
// its mirror row. A failed read-back still reports confirmed, with mirror
// stale: the write happened, and the caller reads again with reaction-status.
func React(ctx context.Context, api *API, db *sql.DB, input ReactRequest) ReactResult {
	if !verifySendIdentity(ctx, db, input.TeamID, input.SelfID) {
		return ReactResult{State: "rejected", Code: "identity-mismatch"}
	}
	if code := verifyReactIdentity(ctx, api, input); code != "" {
		return ReactResult{State: "rejected", Code: code}
	}
	result := postReaction(ctx, api, input)
	if result.State == "confirmed" {
		mirror, err := refreshReactions(ctx, api, db, input)
		if err != nil {
			mirror = MirrorStale
		}
		result.Mirror = mirror
	}
	return result
}

// ReactionStatus makes no write: it verifies the identity, calls only
// reactions.get and writes the mirror row.
func ReactionStatus(ctx context.Context, api *API, db *sql.DB, input ReactRequest) ReactionStatusResult {
	unavailable := ReactionStatusResult{State: "unavailable"}
	if !verifySendIdentity(ctx, db, input.TeamID, input.SelfID) {
		return unavailable
	}
	if code := verifyReactIdentity(ctx, api, input); code != "" {
		return unavailable
	}
	mirror, err := refreshReactions(ctx, api, db, input)
	if err != nil {
		return unavailable
	}
	return ReactionStatusResult{State: "read", Mirror: mirror}
}

// verifyReactIdentity is send's auth.test check inside the auth budget.
func verifyReactIdentity(ctx context.Context, api *API, input ReactRequest) string {
	authCtx, cancel := context.WithTimeout(ctx, reactBudget.Auth)
	defer cancel()
	return verifyRemoteSendIdentity(authCtx, api, input.TeamID, input.SelfID)
}

// postReaction makes the one write. It is never retried: the transport passes a
// 429 of the send class through, and nothing here calls it again.
func postReaction(ctx context.Context, api *API, input ReactRequest) ReactResult {
	uncertain := ReactResult{State: "uncertain"}
	method := "reactions." + input.Action
	values := url.Values{}
	values.Set("token", api.Token)
	values.Set("channel", input.ConversationID)
	values.Set("timestamp", input.MessageTS)
	values.Set("name", input.Name)
	base := api.BaseURL
	if base == "" {
		base = DefaultAPIURL
	}
	httpCtx, cancel := context.WithTimeout(ctx, reactBudget.Write)
	defer cancel()
	req, err := http.NewRequestWithContext(httpCtx, http.MethodPost, base+method, strings.NewReader(values.Encode()))
	if err != nil {
		return ReactResult{State: "rejected", Code: "request-unavailable"}
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := api.HTTP.Do(req)
	if err != nil {
		if errors.Is(err, ErrMethodNotAllowed) || errors.Is(err, ErrHostNotAllowed) {
			return ReactResult{State: "rejected", Code: CodeNotAllowed}
		}
		return uncertain
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusTooManyRequests {
		result := ReactResult{State: "rejected", Code: "ratelimited"}
		if s, ok := slackRetryAfter(resp); ok {
			result.RetryAfter = &s
		}
		return result
	}
	if resp.StatusCode != http.StatusOK {
		return uncertain
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024+1))
	if err != nil || len(body) > 1024*1024 {
		return uncertain
	}
	var answer struct {
		OK    *bool  `json:"ok"`
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &answer) != nil || answer.OK == nil {
		return uncertain
	}
	if *answer.OK || answer.Error == confirmedCodes[input.Action] {
		return ReactResult{State: "confirmed"}
	}
	if uncertainCodes[answer.Error] || !slackCodePattern(answer.Error) {
		return uncertain
	}
	result := ReactResult{State: "rejected", Code: answer.Error}
	if answer.Error == "ratelimited" {
		if s, ok := slackRetryAfter(resp); ok {
			result.RetryAfter = &s
		}
	}
	return result
}

// slackCodePattern is the shape of a Slack error string ([a-z0-9_.-]{1,64}),
// the only free value a reaction result may carry.
func slackCodePattern(code string) bool {
	if code == "" || len(code) > 64 {
		return false
	}
	for _, r := range code {
		if !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9') && r != '_' && r != '.' && r != '-' {
			return false
		}
	}
	return true
}

// slackRetryAfter is the Retry-After header in seconds, when Slack sent one.
func slackRetryAfter(resp *http.Response) (int64, bool) {
	s, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("Retry-After")), 10, 64)
	if err != nil || s < 0 {
		return 0, false
	}
	return s, true
}

// refreshReactions reads the message's reactions (reactions.get, full=true) and
// replaces the `reactions` array inside the raw_json of its mirror row. No other
// field or column changes; no reactions remove the key, as history shows such a
// message. A message the store does not hold is not written (absent). The read
// and the mirror write share reactBudget.Read; any failure is an error.
func refreshReactions(ctx context.Context, api *API, db *sql.DB, input ReactRequest) (string, error) {
	values := url.Values{"channel": {input.ConversationID}, "timestamp": {input.MessageTS}, "full": {"true"}}
	var answer struct {
		Channel string `json:"channel"`
		Message struct {
			TS        string          `json:"ts"`
			Reactions json.RawMessage `json:"reactions"`
		} `json:"message"`
	}
	readCtx, cancel := context.WithTimeout(ctx, reactBudget.Read)
	defer cancel()
	if err := api.Call(readCtx, "reactions.get", values, &answer); err != nil {
		return "", err
	}
	if answer.Message.TS != input.MessageTS || (answer.Channel != "" && answer.Channel != input.ConversationID) {
		return "", errors.New("reactions.get: another message")
	}
	var reactions any // nil removes the key
	if raw := bytes.TrimSpace(answer.Message.Reactions); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		var list []json.RawMessage
		if err := json.Unmarshal(raw, &list); err != nil {
			return "", errors.New("reactions.get: reactions is not a list")
		}
		if len(list) > 0 {
			compact, err := json.Marshal(list)
			if err != nil {
				return "", err
			}
			reactions = string(compact)
		}
	}
	return writeMirrorReactions(readCtx, db, input, reactions)
}

// writeMirrorReactions runs the mirror update on one connection whose
// busy_timeout is the time left in ctx (at most the store's 5 s), so a sync
// that holds the write lock cannot keep the run past its budget.
func writeMirrorReactions(ctx context.Context, db *sql.DB, input ReactRequest, reactions any) (string, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return "", errors.New("mirror write: no deadline")
	}
	wait := time.Until(deadline).Milliseconds()
	if wait <= 0 {
		return "", context.DeadlineExceeded
	}
	wait = min(wait, 5000)
	conn, err := db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer func() {
		_, _ = conn.ExecContext(context.Background(), `pragma busy_timeout = 5000`)
		_ = conn.Close()
	}()
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`pragma busy_timeout = %d`, wait)); err != nil {
		return "", err
	}
	res, err := conn.ExecContext(ctx, `update messages
set raw_json = case when ?1 is null then json_remove(raw_json, '$.reactions') else json_set(raw_json, '$.reactions', json(?1)) end
where channel_id = ?2 and ts = ?3 and workspace_id = ?4 and json_valid(raw_json)`,
		reactions, input.ConversationID, input.MessageTS, input.TeamID)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n == 1 {
		return MirrorFresh, nil
	}
	var held int
	if err := conn.QueryRowContext(ctx, `select count(*) from messages where channel_id = ? and ts = ? and workspace_id = ?`, input.ConversationID, input.MessageTS, input.TeamID).Scan(&held); err != nil {
		return "", err
	}
	if held > 0 {
		return "", errors.New("mirror write: raw_json is not JSON")
	}
	return MirrorAbsent, nil
}
