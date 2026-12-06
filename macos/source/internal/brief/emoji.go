package brief

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// EmojiHost is the only host `emoji-fetch` may ask: Slack's public emoji image
// host. No Web API call and no file download may use it (Transport refuses it).
const EmojiHost = "emoji.slack-edge.com"

// EmojiMaxBytes bounds one emoji image. A larger body is cut off and reported.
const EmojiMaxBytes = 2 * 1024 * 1024

// emojiInterval spaces request starts: at most 120 images a minute.
const emojiInterval = 500 * time.Millisecond

// emojiUnreachableLimit ends a batch after this many tries in a row could not
// reach the host, so an offline Mac does not walk the whole batch.
const emojiUnreachableLimit = 3

// EmojiResult is the `emoji` command's result.
type EmojiResult struct {
	Listed int `json:"listed"`
}

// ListEmoji reads the workspace's custom emoji list with one emoji.list call
// and replaces the workspace's rows in one transaction. A name Slack no longer
// lists is deleted here; Brief keeps its own lasting record.
func ListEmoji(ctx context.Context, api *API, db *sql.DB, now time.Time) (EmojiResult, error) {
	var teamID string
	if err := db.QueryRowContext(ctx, `select team_id from brief_self where id = 1`).Scan(&teamID); err != nil {
		return EmojiResult{}, fmt.Errorf("%s: run boot first", CodeUsage)
	}
	var answer struct {
		Emoji map[string]string `json:"emoji"`
	}
	if err := api.Call(ctx, "emoji.list", nil, &answer); err != nil {
		return EmojiResult{}, err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return EmojiResult{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `delete from brief_emoji where team_id = ?`, teamID); err != nil {
		return EmojiResult{}, err
	}
	stamp := now.UTC().Format(time.RFC3339)
	listed := 0
	for name, value := range answer.Emoji {
		if name == "" || len(name) > 400 || value == "" {
			continue
		}
		var address, alias any
		if target, ok := strings.CutPrefix(value, "alias:"); ok {
			if target == "" {
				continue
			}
			alias = target
		} else {
			address = value
		}
		if _, err := tx.ExecContext(ctx, `insert into brief_emoji (team_id, name, url, alias_for, updated_at) values (?, ?, ?, ?, ?)`,
			teamID, name, address, alias, stamp); err != nil {
			return EmojiResult{}, err
		}
		listed++
	}
	if err := tx.Commit(); err != nil {
		return EmojiResult{}, err
	}
	return EmojiResult{Listed: listed}, nil
}

// Outcomes of one emoji image, a fixed set with no free text.
const (
	EmojiOK              = "ok"
	EmojiTooLarge        = "too-large"
	EmojiHTTPError       = "http-error"
	EmojiRedirectRefused = "redirect-refused" // the address or a redirect names another host
	EmojiUnreachable     = "unreachable"
	EmojiNotListed       = "not-listed"
)

// EmojiImage is one `emoji_image` line. File is set only for "ok": the staged
// file's name inside --out, the sha256 of the image address.
type EmojiImage struct {
	Name    string `json:"name"`
	Outcome string `json:"outcome"`
	File    string `json:"file,omitempty"`
}

// EmojiFetchOptions configures FetchEmoji.
type EmojiFetchOptions struct {
	Names     []string
	OutDir    string
	YieldFile string
	UserAgent string
	Sleep     func(context.Context, time.Duration) error
	Line      func(EmojiImage)
}

// emojiURLAllowed reports whether u is an HTTPS address on the emoji host with
// no user info. Tests may add an httptest host through allowTestHost.
func emojiURLAllowed(u *url.URL) bool {
	if u == nil || u.User != nil {
		return false
	}
	if testHost(u.Host) {
		return true
	}
	if u.Scheme != "https" {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")) == EmojiHost
}

var errEmojiRedirect = errors.New("emoji-redirect-refused")

// emojiClient is separate from Transport on purpose: it never adds the session
// cookie or token, and it follows no redirect to another host.
func emojiClient() *http.Client {
	return &http.Client{
		Timeout: 60 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 || !emojiURLAllowed(req.URL) {
				return errEmojiRedirect
			}
			return nil
		},
	}
}

// FetchEmoji downloads the image of each named emoji into OutDir as
// "<sha256 of the address>.part", renamed without ".part" when complete. It
// takes names only: each address comes from brief_emoji. One request is in
// flight, starts are spaced by emojiInterval, and the yield file is checked
// between images. It reports whether it ended early for the yield file.
func FetchEmoji(ctx context.Context, db *sql.DB, o EmojiFetchOptions) (bool, error) {
	if o.OutDir == "" || !filepath.IsAbs(o.OutDir) {
		return false, fmt.Errorf("%s: an absolute --out is required", CodeUsage)
	}
	sleep := o.Sleep
	if sleep == nil {
		sleep = (&Transport{}).sleep
	}
	line := o.Line
	if line == nil {
		line = func(EmojiImage) {}
	}
	client := emojiClient()
	var lastStart time.Time
	unreachable := 0
	for _, name := range o.Names {
		if yieldRequested(o.YieldFile) {
			return true, nil
		}
		var address sql.NullString
		err := db.QueryRowContext(ctx, `select url from brief_emoji where name = ? limit 1`, name).Scan(&address)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !address.Valid) {
			line(EmojiImage{Name: name, Outcome: EmojiNotListed})
			continue
		}
		if err != nil {
			return false, err
		}
		u, err := url.Parse(address.String)
		if err != nil || !emojiURLAllowed(u) {
			line(EmojiImage{Name: name, Outcome: EmojiRedirectRefused})
			continue
		}
		if !lastStart.IsZero() {
			if wait := emojiInterval - time.Since(lastStart); wait > 0 {
				if err := sleep(ctx, wait); err != nil {
					return false, err
				}
			}
		}
		lastStart = time.Now()
		file := hashOf(address.String)
		outcome := fetchEmojiImage(ctx, client, u, o.UserAgent, filepath.Join(o.OutDir, file))
		if outcome == EmojiOK {
			line(EmojiImage{Name: name, Outcome: outcome, File: file})
		} else {
			line(EmojiImage{Name: name, Outcome: outcome})
		}
		if outcome != EmojiUnreachable {
			unreachable = 0
			continue
		}
		if unreachable++; unreachable >= emojiUnreachableLimit {
			return false, nil
		}
	}
	return false, nil
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func fetchEmojiImage(ctx context.Context, client *http.Client, u *url.URL, userAgent, output string) string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return EmojiHTTPError
	}
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errEmojiRedirect) {
			return EmojiRedirectRefused
		}
		return EmojiUnreachable
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		// The host is busy or failing: not a fault of this image.
		return EmojiUnreachable
	case resp.StatusCode != http.StatusOK:
		return EmojiHTTPError
	}
	part := output + ".part"
	_ = os.Remove(part)
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return EmojiHTTPError
	}
	n, copyErr := io.Copy(f, io.LimitReader(resp.Body, EmojiMaxBytes+1))
	closeErr := errors.Join(f.Sync(), f.Close())
	switch {
	case copyErr != nil:
		_ = os.Remove(part)
		return EmojiUnreachable
	case n > EmojiMaxBytes:
		_ = os.Remove(part)
		return EmojiTooLarge
	case n == 0 || closeErr != nil:
		_ = os.Remove(part)
		return EmojiHTTPError
	}
	if err := os.Rename(part, output); err != nil {
		_ = os.Remove(part)
		return EmojiHTTPError
	}
	return EmojiOK
}
