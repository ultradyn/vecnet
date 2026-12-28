// Package agystate reads what agy records about its conversations. The format is
// agy's own and can change with any version. Only the local hub may import this
// package, because the driver is large.
package agystate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"github.com/XertroV/vecnet/internal/localapi"
)

// ErrFormat means the database exists but is not in a known format.
var ErrFormat = errors.New(localapi.TextUnsupportedVersion)

// Row is what agy records about one conversation.
type Row struct{ Title, Status string }

// Read reads the row of a conversation from the database in agy's data directory.
// It waits at most 100 ms for a lock. It leaves no file behind there, unless agy
// closes the database between the look for the -wal file and the open: then an empty
// one stays, and reads fail until agy opens the database again.
func Read(ctx context.Context, dataDir, conversationID string) (Row, error) {
	path := filepath.Join(dataDir, "conversation_summaries.db")
	params := "mode=ro&_pragma=busy_timeout(100)"
	if _, err := os.Stat(path + "-wal"); err == nil {
		params += "&readonly_shm=1" // without it SQLite makes a -shm file that is missing
	} else {
		params += "&immutable=1" // without it SQLite makes both files
	}
	db, err := sql.Open("sqlite", dsn(path, params))
	if err != nil {
		return Row{}, fmt.Errorf("agystate: %w", err)
	}
	defer db.Close()
	var r Row
	err = db.QueryRowContext(ctx, `SELECT title, status FROM conversation_summaries WHERE conversation_id = ?`,
		conversationID).Scan(&r.Title, &r.Status)
	var coded interface{ Code() int }
	if errors.As(err, &coded) && (coded.Code()&255 == 1 || coded.Code()&255 == 26) { // no such table or column; not a database
		return Row{}, ErrFormat
	}
	if err != nil {
		return Row{}, fmt.Errorf("agystate: %w", err)
	}
	return r, nil
}

// dsn escapes what would end the path of a file: URI.
func dsn(path, params string) string {
	return "file:" + strings.NewReplacer("%", "%25", "?", "%3f", "#", "%23").Replace(path) + "?" + params
}

// State translates the status of a row.
func State(status string) localapi.State {
	switch status {
	case "CASCADE_RUN_STATUS_RUNNING":
		return localapi.StateWorking
	case "CASCADE_RUN_STATUS_IDLE":
		return localapi.StateIdle
	}
	return localapi.StateUnknown
}
