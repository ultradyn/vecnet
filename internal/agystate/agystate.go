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
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"github.com/XertroV/vecnet/internal/localapi"
)

const updatedLayout = "2006-01-02 15:04:05.999999999Z07:00"

// ErrFormat means the database exists but is not in a known format.
var ErrFormat = errors.New(localapi.TextUnsupportedVersion)

// Row is what agy records about one conversation.
type Row struct {
	Title, Status string
	Updated       time.Time // last_modified_time; zero if absent
}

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
	var updated sql.NullString
	err = db.QueryRowContext(ctx, `SELECT title, status, CAST(last_modified_time AS TEXT) FROM conversation_summaries WHERE conversation_id = ?`,
		conversationID).Scan(&r.Title, &r.Status, &updated)
	if isSQLiteCode(err, 1) {
		// Older databases or fixtures without last_modified_time still keep title and status.
		err = db.QueryRowContext(ctx, `SELECT title, status FROM conversation_summaries WHERE conversation_id = ?`,
			conversationID).Scan(&r.Title, &r.Status)
	}
	if isSQLiteCode(err, 1) || isSQLiteCode(err, 26) { // no such table or column; not a database
		return Row{}, ErrFormat
	}
	if err != nil {
		return Row{}, fmt.Errorf("agystate: %w", err)
	}
	if updated.Valid && updated.String != "" {
		if t, err := time.Parse(updatedLayout, updated.String); err == nil {
			r.Updated = t.UTC()
		}
	}
	return r, nil
}

func isSQLiteCode(err error, code int) bool {
	var coded interface{ Code() int }
	return errors.As(err, &coded) && coded.Code()&255 == code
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
