package brief

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/slack-go/slack"
)

// DefaultAPIURL is Slack's Web API base.
const DefaultAPIURL = "https://slack.com/api/"

// API calls Slack Web API methods with the user's session through Transport.
type API struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// SlackError is a Slack response with ok=false; Code is Slack's error string.
type SlackError struct {
	Method string
	Code   string
}

func (e *SlackError) Error() string { return e.Method + ": " + e.Code }

// Call posts values to method and decodes the JSON response into target. The
// token travels in the form body, as Slack's web client sends it.
func (a *API) Call(ctx context.Context, method string, values url.Values, target any) error {
	if values == nil {
		values = url.Values{}
	}
	values.Set("token", a.Token)
	base := a.BaseURL
	if base == "" {
		base = DefaultAPIURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+method, strings.NewReader(values.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: HTTP %d", method, resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var envelope struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("%s: malformed response", method)
	}
	if !envelope.OK {
		return &SlackError{Method: method, Code: envelope.Error}
	}
	if target == nil {
		return nil
	}
	if err := json.Unmarshal(body, target); err != nil {
		return fmt.Errorf("%s: malformed response", method)
	}
	return nil
}

// Error codes Brief maps (src/connectors/slack/slacrawl-client.ts).
const (
	CodeInvalidAuth = "invalid-auth"
	CodeRatePaused  = "rate-paused"
	CodeOffline     = "offline"
	CodeNotFound    = "not-found"
	CodeForbidden   = "forbidden"
	CodeFileGone    = "file-gone"
	CodeNotAllowed  = "method-not-allowed"
	CodeUsage       = "usage"
	CodeFailed      = "failed"
	CodeExtTooNew   = "ext-too-new"
)

var invalidAuthCodes = map[string]bool{
	"invalid_auth": true, "not_authed": true, "token_revoked": true, "token_expired": true,
	"account_inactive": true,
}

// slackCode digs Slack's error string out of either error shape the fork
// produces: brief.SlackError or upstream's wrapped slack.SlackErrorResponse.
func slackCode(err error) string {
	var se *SlackError
	if errors.As(err, &se) {
		return se.Code
	}
	var upstream slack.SlackErrorResponse
	if errors.As(err, &upstream) {
		return upstream.Err
	}
	return ""
}

// Classify maps an error to one of the stable codes above.
func Classify(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, ErrRatePaused) {
		return CodeRatePaused
	}
	if errors.Is(err, ErrMethodNotAllowed) || errors.Is(err, ErrHostNotAllowed) {
		return CodeNotAllowed
	}
	if errors.Is(err, errFileGone) {
		return CodeFileGone
	}
	code := slackCode(err)
	switch {
	case invalidAuthCodes[code]:
		return CodeInvalidAuth
	case code == "channel_not_found" || code == "user_not_found":
		return CodeNotFound
	case code == "file_not_found" || code == "file_deleted":
		return CodeFileGone
	case code == "not_in_channel" || code == "missing_scope":
		return CodeForbidden
	}
	var netErr net.Error
	var opErr *net.OpError
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) || errors.As(err, &opErr) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return CodeOffline
	}
	return CodeFailed
}
