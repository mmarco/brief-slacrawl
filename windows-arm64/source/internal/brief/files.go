package brief

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/openclaw/slacrawl/internal/fsutil"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

var errFileGone = errors.New("file-gone")

// FileResult describes one downloaded file.
type FileResult struct {
	FileID string `json:"file_id"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// FetchFile downloads one file of an imported message to output, a path Brief
// chose inside its own temp directory. Bytes stream to "<output>.part" and are
// renamed into place only when complete; nothing is cached in the store.
func FetchFile(ctx context.Context, client *http.Client, db *sql.DB, fileID, output string) (FileResult, error) {
	if fileID == "" || output == "" || !filepath.IsAbs(output) {
		return FileResult{}, fmt.Errorf("%s: --file and an absolute --output are required", CodeUsage)
	}
	var download, private, mode string
	err := db.QueryRowContext(ctx, `select coalesce(url_private_download,''), coalesce(url_private,''), coalesce(mode,'')
from message_files where file_id = ? and deleted_at is null order by updated_at desc limit 1`, fileID).Scan(&download, &private, &mode)
	if errors.Is(err, sql.ErrNoRows) {
		return FileResult{}, fmt.Errorf("%w: file not in store", errFileGone)
	}
	if err != nil {
		return FileResult{}, err
	}
	source := download
	if source == "" {
		source = private
	}
	if source == "" || mode == "external" || mode == "tombstone" || mode == "hidden_by_limit" {
		return FileResult{}, fmt.Errorf("%w: no downloadable bytes", errFileGone)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source, nil)
	if err != nil {
		return FileResult{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return FileResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		return FileResult{}, fmt.Errorf("%w: HTTP %d", errFileGone, resp.StatusCode)
	case resp.StatusCode == http.StatusForbidden:
		return FileResult{}, &SlackError{Method: "file", Code: "not_in_channel"}
	case resp.StatusCode != http.StatusOK:
		return FileResult{}, fmt.Errorf("file: HTTP %d", resp.StatusCode)
	}
	// Slack answers a lost session on a file URL with its HTML sign-in page.
	if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(ct, "text/html") && !strings.HasSuffix(strings.ToLower(source), ".html") {
		return FileResult{}, &SlackError{Method: "file", Code: "invalid_auth"}
	}
	part := output + ".part"
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return FileResult{}, err
	}
	if err := fsutil.SetPrivateFileMode(f, 0o600); err != nil {
		_ = f.Close()
		_ = os.Remove(part)
		return FileResult{}, err
	}
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(f, hash), resp.Body)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
		_ = os.Remove(part)
		return FileResult{}, err
	}
	if err := os.Rename(part, output); err != nil {
		_ = os.Remove(part)
		return FileResult{}, err
	}
	return FileResult{FileID: fileID, Size: n, SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
}
