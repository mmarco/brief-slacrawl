package brief

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/openclaw/slacrawl/internal/store"
)

type StatusRequest struct {
	TeamID          string  `json:"team_id"`
	SelfID          string  `json:"self_id"`
	ConversationID  string  `json:"conversation_id"`
	ThreadTS        *string `json:"thread_ts"`
	ClientMessageID string  `json:"client_message_id"`
	TS              *string `json:"ts"`
	DispatchedAt    int64   `json:"dispatched_at"`
	Hydrate         bool    `json:"hydrate,omitempty"`
}

type StatusResult struct {
	State   string       `json:"state"`
	Receipt *SendReceipt `json:"receipt,omitempty"`
	Code    string       `json:"code,omitempty"`
}

func readStatusRequest(r io.Reader) (StatusRequest, error) {
	var input StatusRequest
	if err := readBoundedJSON(r, &input); err != nil {
		return input, err
	}
	if !sendID.MatchString(input.TeamID) || !sendID.MatchString(input.SelfID) || !sendID.MatchString(input.ConversationID) || !sendUUID.MatchString(input.ClientMessageID) || input.DispatchedAt <= 0 || (input.ThreadTS != nil && !validTS(*input.ThreadTS)) || (input.TS != nil && !validTS(*input.TS)) {
		return input, fmt.Errorf("%s: invalid status fields", CodeUsage)
	}
	return input, nil
}

// SendStatus never posts. A local receipt is authoritative; a bounded exact-ID
// lookup may recover a lost acknowledgement. A miss remains inconclusive.
func SendStatus(ctx context.Context, api *API, db *sql.DB, input StatusRequest) StatusResult {
	unavailable := func(code string) StatusResult { return StatusResult{State: "unavailable", Code: code} }
	if !verifySendIdentity(ctx, db, input.TeamID, input.SelfID) {
		return unavailable("identity-mismatch")
	}
	row, err := readSendLedger(ctx, db, input.ClientMessageID)
	if err != nil {
		return unavailable("ledger-unavailable")
	}
	thread := ""
	if input.ThreadTS != nil {
		thread = *input.ThreadTS
	}
	var known *SendReceipt
	if row != nil {
		if row.team != input.TeamID || row.self != input.SelfID || row.conversation != input.ConversationID || row.thread != thread {
			return unavailable("identity-mismatch")
		}
		if row.state == "acknowledged" && validTS(row.ts) {
			known = receiptFor(input.TeamID, input.SelfID, input.ConversationID, input.ThreadTS, row.ts, input.ClientMessageID)
			if !input.Hydrate {
				return StatusResult{State: "confirmed", Receipt: known}
			}
		}
	}
	if code := verifyRemoteSendIdentity(ctx, api, input.TeamID, input.SelfID); code != "" {
		return unavailable(code)
	}
	oldest := millisToSlackTS(input.DispatchedAt - 60_000)
	latest := millisToSlackTS(input.DispatchedAt + 300_000)
	cursor := ""
	method := "conversations.history"
	if input.ThreadTS != nil {
		method = "conversations.replies"
	}
	for page := 0; page < 3; page++ {
		values := url.Values{"channel": {input.ConversationID}, "limit": {"50"}, "oldest": {oldest}, "latest": {latest}, "inclusive": {"true"}}
		if input.ThreadTS != nil {
			values.Set("ts", *input.ThreadTS)
		}
		if cursor != "" {
			values.Set("cursor", cursor)
		}
		var response struct {
			Messages         []json.RawMessage `json:"messages"`
			HasMore          bool              `json:"has_more"`
			ResponseMetadata struct {
				NextCursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := api.Call(checkCtx, method, values, &response)
		cancel()
		if err != nil {
			return unavailable(Classify(err))
		}
		for _, raw := range response.Messages {
			var message struct {
				TS              string `json:"ts"`
				User            string `json:"user"`
				ClientMessageID string `json:"client_msg_id"`
				ThreadTS        string `json:"thread_ts"`
				DeletedTS       string `json:"deleted_ts"`
			}
			if json.Unmarshal(raw, &message) != nil {
				continue
			}
			if message.ClientMessageID != input.ClientMessageID || message.User != input.SelfID || !validTS(message.TS) || message.DeletedTS != "" {
				continue
			}
			if input.TS != nil && message.TS != *input.TS {
				continue
			}
			if slackTSToMillis(message.TS) < input.DispatchedAt-60_000 || slackTSToMillis(message.TS) > input.DispatchedAt+300_000 {
				continue
			}
			if input.ThreadTS != nil {
				if message.ThreadTS != *input.ThreadTS {
					continue
				}
			} else if message.ThreadTS != "" && message.ThreadTS != message.TS {
				continue
			}
			receipt := receiptFor(input.TeamID, input.SelfID, input.ConversationID, input.ThreadTS, message.TS, input.ClientMessageID)
			// A receipt of an erased message keeps its identity, never its body.
			body := sql.NullString{String: string(raw), Valid: true}
			if erased, err := store.MessageErased(ctx, db, input.ConversationID, message.TS); err != nil {
				return unavailable("ledger-unavailable")
			} else if erased {
				body = sql.NullString{}
			}
			if row == nil {
				_, err = db.ExecContext(ctx, `insert into brief_send_ledger(client_message_id,attempt_id,payload_digest,team_id,self_id,conversation_id,thread_ts,authorization_id,dispatched_at,state,ts,raw_message,updated_at) values(?,?,?,?,?,?,?,?,?,'acknowledged',?,?,?)`, input.ClientMessageID, "", "", input.TeamID, input.SelfID, input.ConversationID, input.ThreadTS, "", input.DispatchedAt, message.TS, body, time.Now().UTC().Format(time.RFC3339Nano))
			} else {
				_, err = db.ExecContext(ctx, `update brief_send_ledger set state='acknowledged',ts=?,raw_message=?,updated_at=? where client_message_id=?`, message.TS, body, time.Now().UTC().Format(time.RFC3339Nano), input.ClientMessageID)
			}
			if err != nil {
				return unavailable("ledger-unavailable")
			}
			return StatusResult{State: "confirmed", Receipt: receipt}
		}
		cursor = strings.TrimSpace(response.ResponseMetadata.NextCursor)
		if !response.HasMore || cursor == "" {
			break
		}
	}
	if known != nil {
		return StatusResult{State: "confirmed", Receipt: known}
	}
	return StatusResult{State: "not-found"}
}
