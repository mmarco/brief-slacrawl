package brief

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const maxSendInput = 256 * 1024

var sendUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[1-8][0-9a-fA-F]{3}-[89abAB][0-9a-fA-F]{3}-[0-9a-fA-F]{12}$`)
var sendID = regexp.MustCompile(`^[A-Z0-9]{2,40}$`)
var sendDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

type SendRequest struct {
	TeamID          string  `json:"team_id"`
	SelfID          string  `json:"self_id"`
	ConversationID  string  `json:"conversation_id"`
	ThreadTS        *string `json:"thread_ts"`
	AttemptID       string  `json:"attempt_id"`
	ClientMessageID string  `json:"client_message_id"`
	AuthorizationID string  `json:"authorization_id"`
	DispatchedAt    int64   `json:"dispatched_at"`
	PayloadDigest   string  `json:"payload_digest"`
	Text            string  `json:"text"`
}

type SendReceipt struct {
	TeamID          string  `json:"team_id"`
	SelfID          string  `json:"self_id"`
	ConversationID  string  `json:"conversation_id"`
	ThreadTS        *string `json:"thread_ts"`
	TS              string  `json:"ts"`
	ClientMessageID string  `json:"client_message_id"`
}

type SendResult struct {
	State      string       `json:"state"`
	Receipt    *SendReceipt `json:"receipt,omitempty"`
	Code       string       `json:"code,omitempty"`
	RetryAfter *int64       `json:"retry_after,omitempty"`
}

func readBoundedJSON(r io.Reader, target any) error {
	raw, err := io.ReadAll(io.LimitReader(r, maxSendInput+1))
	if err != nil || len(raw) > maxSendInput {
		return fmt.Errorf("%s: request too large", CodeUsage)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(target) != nil {
		return fmt.Errorf("%s: invalid request", CodeUsage)
	}
	var extra any
	if decoder.Decode(&extra) != io.EOF {
		return fmt.Errorf("%s: extra request data", CodeUsage)
	}
	return nil
}

func readSendRequest(r io.Reader) (SendRequest, error) {
	var input SendRequest
	if err := readBoundedJSON(r, &input); err != nil {
		return input, err
	}
	if !sendID.MatchString(input.TeamID) || !sendID.MatchString(input.SelfID) || !sendID.MatchString(input.ConversationID) || !sendUUID.MatchString(input.AttemptID) || !sendUUID.MatchString(input.ClientMessageID) || !sendUUID.MatchString(input.AuthorizationID) || !sendDigest.MatchString(input.PayloadDigest) || input.DispatchedAt <= 0 || strings.TrimSpace(input.Text) == "" || utf8.RuneCountInString(input.Text) > 40000 || (input.ThreadTS != nil && !validTS(*input.ThreadTS)) || input.PayloadDigest != digestSendText(input.Text) {
		return input, fmt.Errorf("%s: invalid send fields", CodeUsage)
	}
	return input, nil
}

func digestSendText(text string) string {
	hash := sha256.Sum256([]byte(text))
	return fmt.Sprintf("%x", hash)
}

func verifySendIdentity(ctx context.Context, db *sql.DB, team, self string) bool {
	var heldTeam, heldSelf string
	if db.QueryRowContext(ctx, `select team_id,user_id from brief_self where id=1`).Scan(&heldTeam, &heldSelf) != nil {
		return false
	}
	return heldTeam == team && heldSelf == self
}

func verifyRemoteSendIdentity(ctx context.Context, api *API, team, self string) string {
	checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var auth struct {
		TeamID string `json:"team_id"`
		UserID string `json:"user_id"`
	}
	if err := api.Call(checkCtx, "auth.test", nil, &auth); err != nil {
		return Classify(err)
	}
	if auth.TeamID != team || auth.UserID != self {
		return "identity-mismatch"
	}
	return ""
}

type sendLedgerRow struct {
	digest, team, self, conversation, thread, authorization, state, code, ts, raw string
	retry                                                                         sql.NullInt64
}

func readSendLedger(ctx context.Context, db *sql.DB, clientID string) (*sendLedgerRow, error) {
	var row sendLedgerRow
	err := db.QueryRowContext(ctx, `select payload_digest,team_id,self_id,conversation_id,coalesce(thread_ts,''),authorization_id,state,code,coalesce(ts,''),coalesce(raw_message,''),retry_after from brief_send_ledger where client_message_id=?`, clientID).Scan(&row.digest, &row.team, &row.self, &row.conversation, &row.thread, &row.authorization, &row.state, &row.code, &row.ts, &row.raw, &row.retry)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func receiptFor(team, self, conversation string, thread *string, ts, clientID string) *SendReceipt {
	return &SendReceipt{TeamID: team, SelfID: self, ConversationID: conversation, ThreadTS: thread, TS: ts, ClientMessageID: clientID}
}

func Send(ctx context.Context, api *API, db *sql.DB, input SendRequest) SendResult {
	reject := func(code string) SendResult { return SendResult{State: "rejected", Code: code} }
	uncertain := func(code string) SendResult { return SendResult{State: "uncertain", Code: code} }
	if input.PayloadDigest != digestSendText(input.Text) {
		return reject("identity-mismatch")
	}
	if !verifySendIdentity(ctx, db, input.TeamID, input.SelfID) {
		return reject("identity-mismatch")
	}
	row, err := readSendLedger(ctx, db, input.ClientMessageID)
	if err != nil {
		return uncertain("ledger-unavailable")
	}
	thread := ""
	if input.ThreadTS != nil {
		thread = *input.ThreadTS
	}
	if row != nil {
		if row.digest != input.PayloadDigest || row.team != input.TeamID || row.self != input.SelfID || row.conversation != input.ConversationID || row.thread != thread {
			return reject("identity-mismatch")
		}
		if row.state == "acknowledged" {
			return SendResult{State: "acknowledged", Receipt: receiptFor(input.TeamID, input.SelfID, input.ConversationID, input.ThreadTS, row.ts, input.ClientMessageID)}
		}
		if row.state != "rejected" {
			return uncertain("previous-dispatch")
		}
		if row.authorization == input.AuthorizationID {
			return reject(row.code)
		}
	}
	if code := verifyRemoteSendIdentity(ctx, api, input.TeamID, input.SelfID); code != "" {
		return reject(code)
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	if row == nil {
		_, err = db.ExecContext(ctx, `insert into brief_send_ledger(client_message_id,attempt_id,payload_digest,team_id,self_id,conversation_id,thread_ts,authorization_id,dispatched_at,state,updated_at) values(?,?,?,?,?,?,?,?,?,'dispatching',?)`, input.ClientMessageID, input.AttemptID, input.PayloadDigest, input.TeamID, input.SelfID, input.ConversationID, input.ThreadTS, input.AuthorizationID, input.DispatchedAt, stamp)
	} else {
		var claimed sql.Result
		claimed, err = db.ExecContext(ctx, `update brief_send_ledger set authorization_id=?,dispatched_at=?,state='dispatching',code='',retry_after=null,updated_at=? where client_message_id=? and state='rejected' and authorization_id=?`, input.AuthorizationID, input.DispatchedAt, stamp, input.ClientMessageID, row.authorization)
		if err == nil {
			var affected int64
			affected, err = claimed.RowsAffected()
			if err == nil && affected != 1 {
				current, readErr := readSendLedger(ctx, db, input.ClientMessageID)
				if readErr != nil {
					return uncertain("ledger-unavailable")
				}
				if current != nil && current.state == "acknowledged" && validTS(current.ts) {
					return SendResult{State: "acknowledged", Receipt: receiptFor(input.TeamID, input.SelfID, input.ConversationID, input.ThreadTS, current.ts, input.ClientMessageID)}
				}
				return uncertain("previous-dispatch")
			}
		}
	}
	if err != nil {
		return uncertain("ledger-unavailable")
	}
	result, raw := postSend(ctx, api, input)
	if result.State == "acknowledged" {
		var rawValue any
		if len(raw) > 0 {
			rawValue = string(raw)
		}
		if _, err = db.ExecContext(ctx, `update brief_send_ledger set state='acknowledged',ts=?,raw_message=?,updated_at=? where client_message_id=? and authorization_id=?`, result.Receipt.TS, rawValue, time.Now().UTC().Format(time.RFC3339Nano), input.ClientMessageID, input.AuthorizationID); err != nil {
			return uncertain("receipt-unavailable")
		}
	} else {
		var deadline any
		if result.RetryAfter != nil {
			deadline = *result.RetryAfter
		}
		if _, err = db.ExecContext(ctx, `update brief_send_ledger set state=?,code=?,retry_after=?,updated_at=? where client_message_id=? and authorization_id=?`, result.State, result.Code, deadline, time.Now().UTC().Format(time.RFC3339Nano), input.ClientMessageID, input.AuthorizationID); err != nil {
			return uncertain("ledger-unavailable")
		}
	}
	return result
}

func postSend(ctx context.Context, api *API, input SendRequest) (SendResult, json.RawMessage) {
	uncertain := func(code string) (SendResult, json.RawMessage) {
		return SendResult{State: "uncertain", Code: code}, nil
	}
	values := url.Values{}
	values.Set("token", api.Token)
	values.Set("channel", input.ConversationID)
	values.Set("text", input.Text)
	values.Set("client_msg_id", input.ClientMessageID)
	values.Set("reply_broadcast", "false")
	values.Set("link_names", "false")
	values.Set("parse", "none")
	values.Set("unfurl_links", "false")
	values.Set("unfurl_media", "false")
	if input.ThreadTS != nil {
		values.Set("thread_ts", *input.ThreadTS)
	}
	base := api.BaseURL
	if base == "" {
		base = DefaultAPIURL
	}
	httpCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(httpCtx, http.MethodPost, base+"chat.postMessage", strings.NewReader(values.Encode()))
	if err != nil {
		return uncertain("request-unavailable")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := api.HTTP.Do(req)
	if err != nil {
		return uncertain("transport-unknown")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		wait := retryAfter(resp)
		deadline := time.Now().Add(wait).UnixMilli()
		return SendResult{State: "rejected", Code: "rate-paused", RetryAfter: &deadline}, nil
	}
	if resp.StatusCode >= 500 {
		return uncertain("server-unknown")
	}
	if resp.StatusCode != 200 {
		return uncertain("http-unknown")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024+1))
	if err != nil || len(body) > 1024*1024 {
		return uncertain("response-unknown")
	}
	var response struct {
		OK      bool            `json:"ok"`
		Error   string          `json:"error"`
		Channel string          `json:"channel"`
		TS      string          `json:"ts"`
		Message json.RawMessage `json:"message"`
	}
	if json.Unmarshal(body, &response) != nil {
		return uncertain("response-unknown")
	}
	if !response.OK {
		known := map[string]string{"invalid_auth": "invalid-auth", "not_authed": "invalid-auth", "channel_not_found": "not-found", "not_in_channel": "forbidden", "missing_scope": "forbidden", "is_archived": "forbidden", "msg_too_long": "message-too-long", "invalid_arguments": "invalid-arguments", "ratelimited": "rate-paused"}
		if code, ok := known[response.Error]; ok {
			return SendResult{State: "rejected", Code: code}, nil
		}
		return uncertain("provider-unknown")
	}
	if response.Channel != input.ConversationID || !validTS(response.TS) {
		return uncertain("acknowledgement-invalid")
	}
	if bytes.Equal(response.Message, []byte("null")) {
		response.Message = nil
	}
	if input.ThreadTS != nil && len(response.Message) == 0 {
		return uncertain("acknowledgement-invalid")
	}
	if len(response.Message) > 0 {
		var message struct {
			User            string `json:"user"`
			TS              string `json:"ts"`
			ThreadTS        string `json:"thread_ts"`
			ClientMessageID string `json:"client_msg_id"`
		}
		if json.Unmarshal(response.Message, &message) != nil {
			return uncertain("acknowledgement-invalid")
		}
		if message.User != "" && message.User != input.SelfID || message.TS != "" && message.TS != response.TS || message.ClientMessageID != "" && message.ClientMessageID != input.ClientMessageID {
			return uncertain("acknowledgement-invalid")
		}
		if input.ThreadTS != nil && message.ThreadTS != *input.ThreadTS {
			return uncertain("acknowledgement-invalid")
		}
		if input.ThreadTS == nil && message.ThreadTS != "" && message.ThreadTS != response.TS {
			return uncertain("acknowledgement-invalid")
		}
	}
	return SendResult{State: "acknowledged", Receipt: receiptFor(input.TeamID, input.SelfID, input.ConversationID, input.ThreadTS, response.TS, input.ClientMessageID)}, response.Message
}

func millisToSlackTS(ms int64) string { return fmt.Sprintf("%d.%06d", ms/1000, (ms%1000)*1000) }
func slackTSToMillis(ts string) int64 {
	sec, _, _ := strings.Cut(ts, ".")
	n, _ := strconv.ParseInt(sec, 10, 64)
	return n * 1000
}
