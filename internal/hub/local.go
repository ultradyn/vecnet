package hub

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/XertroV/vecnet/internal/auth"
	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/prefs"
	"github.com/XertroV/vecnet/internal/store"
)

// LocalRetention is how long a local hub keeps a message, and so also how long
// the message can be answered.
const LocalRetention = 30 * 24 * time.Hour

// The meta rows of a local hub's database.
const (
	metaHubMode      = "hub_mode"      // hubModeLocal; absent on a main hub
	metaLocalMachine = "local_machine" // the machine principal's id
	hubModeLocal     = "local"

	errMainDB  = "this database belongs to a main hub; move that hub's files to another directory, then start the local hub again"
	errLocalDB = "this database belongs to a local hub, which has no operator; choose another directory with --data-dir"
)

// LocalConfig is the Config of a local hub: one user's sessions on one machine
// and no operator. Its peers are never archived and never reported as unseen,
// because a local session can be away for weeks and come back.
func LocalConfig(dataDir string) Config {
	cfg := DefaultConfig()
	cfg.Local = true
	cfg.DataDir = dataDir
	cfg.PublicURL = "http://vecnet-local.invalid"
	cfg.ThreadsPerHour = 200
	off := func(v prefs.Value) prefs.Effective {
		return prefs.Effective{Value: v, Source: prefs.SourceFlag, Origin: "--local"}
	}
	cfg.PreferenceBootstrap = map[string]prefs.Effective{
		"agents.auto_archive_after":   off(prefs.Duration(0)),
		"presence.send_warning_after": off(prefs.Duration(0)),
		"threads.auto_archive_share":  off(prefs.Int(0)),
	}
	return cfg
}

// CheckMode keeps local and main databases apart. Call it after the store is
// open and before New, in both modes. A local hub marks an empty database as
// its own; a main hub only reads, so it calls again after New, in case a local
// hub took the database in between.
func CheckMode(ctx context.Context, db *store.DB, local bool) error {
	if !local {
		return refuseLocal(ctx, db)
	}
	return db.Tx(ctx, func(tx *sql.Tx) error {
		// New writes eventRetentionBootstrapKey: a main hub can serve before init
		// gives it its first principal.
		var marked, used bool
		if err := tx.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM meta WHERE key = ? AND value = ?),
				EXISTS (SELECT 1 FROM principals) OR EXISTS (SELECT 1 FROM meta WHERE key = ?)`,
			metaHubMode, hubModeLocal, eventRetentionBootstrapKey).Scan(&marked, &used); err != nil {
			return fmt.Errorf("hub: check mode: %w", err)
		}
		if marked {
			return nil
		}
		if used {
			return errors.New(errMainDB)
		}
		return insertMeta(ctx, tx, metaHubMode, hubModeLocal)
	})
}

// CheckModeReadOnly checks the hub mode on a read-only handle before opening
// the store or running migrations. A database without the meta or principals
// tables yet passes both modes.
func CheckModeReadOnly(ctx context.Context, db *store.DB, local bool) error {
	var hasMeta, hasPrincipals bool
	if err := db.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'meta'),
		EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'principals')`).Scan(&hasMeta, &hasPrincipals); err != nil {
		return fmt.Errorf("hub: check mode: %w", err)
	}
	if !local {
		if !hasMeta {
			return nil
		}
		return refuseLocal(ctx, db)
	}
	if hasMeta {
		var marked, bootstrap bool
		if err := db.QueryRowContext(ctx, `SELECT
			EXISTS (SELECT 1 FROM meta WHERE key = ? AND value = ?),
			EXISTS (SELECT 1 FROM meta WHERE key = ?)`,
			metaHubMode, hubModeLocal, eventRetentionBootstrapKey).Scan(&marked, &bootstrap); err != nil {
			return fmt.Errorf("hub: check mode: %w", err)
		}
		if marked {
			return nil
		}
		if bootstrap {
			return errors.New(errMainDB)
		}
	}
	if hasPrincipals {
		var used bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM principals)`).Scan(&used); err != nil {
			return fmt.Errorf("hub: check mode: %w", err)
		}
		if used {
			return errors.New(errMainDB)
		}
	}
	return nil
}

// refuseLocal is an error when the database has a local hub's mark.
func refuseLocal(ctx context.Context, q rowQuerier) error {
	var marked bool
	if err := q.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM meta WHERE key = ? AND value = ?)`, metaHubMode, hubModeLocal).Scan(&marked); err != nil {
		return fmt.Errorf("hub: check mode: %w", err)
	}
	if marked {
		return errors.New(errLocalDB)
	}
	return nil
}

func insertMeta(ctx context.Context, tx *sql.Tx, key, value string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO meta(key, value) VALUES (?, ?)`, key, value); err != nil {
		return fmt.Errorf("hub: set meta %s: %w", key, err)
	}
	return nil
}

// EnsureMachine creates the machine principal, which owns every local peer,
// once and returns its id. It has no credential until ReissueMachine.
func (h *Hub) EnsureMachine(ctx context.Context) (prnID string, err error) {
	err = h.DB.Tx(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, metaLocalMachine).Scan(&prnID)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("hub: find machine principal: %w", err)
		}
		prnID = ids.New(ids.Prn)
		if err := insertPrincipal(ctx, tx, prnID, "machine", h.nowStr()); err != nil {
			return err
		}
		return insertMeta(ctx, tx, metaLocalMachine, prnID)
	})
	if err != nil {
		return "", err
	}
	return prnID, nil
}

// ReissueMachine revokes the machine's credential, if it has one, and returns
// a new one, once. Peers and messages stay. Its audit row names "operator" as
// the actor, as every rotation's does, though a local hub has none.
func (h *Hub) ReissueMachine(ctx context.Context, prnID string) (secret string, err error) {
	return h.RotatePrincipal(ctx, prnID)
}

// InsertLocalPeer adds the peer of one local session inside tx. Unlike AddPeer
// it writes no directory event, which would go to every session's log.
func (h *Hub) InsertLocalPeer(ctx context.Context, tx *sql.Tx, prnID, name string) (peerID string, err error) {
	peerID = ids.New(ids.Peer)
	if err := h.insertPeer(ctx, tx, peerID, prnID, name, "session", h.nowStr()); err != nil {
		return "", err
	}
	return peerID, nil
}

// AcceptShownTx moves those of deliveries that wait for peerID to accepted and
// appends each sender's receipt. Unlike Ack it leaves earlier deliveries as
// they are. notify is the peers to notify after commit.
func (h *Hub) AcceptShownTx(ctx context.Context, tx *sql.Tx, peerID string, deliveries []string) (notify []string, err error) {
	if len(deliveries) == 0 {
		return nil, nil
	}
	args := []any{peerID}
	for _, d := range deliveries {
		args = append(args, d)
	}
	accepted, err := acceptWhere(ctx, tx, h.nowStr(), `recipient = ? AND dly_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(deliveries)), ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	return h.appendAccepted(ctx, tx, accepted)
}

// FullText returns the whole text of m: the hub moves a long text to the blob
// store and leaves a preview (applySpill). The caller must have checked already
// that c may read m; only a text in the blob store is checked again here.
func (h *Hub) FullText(ctx context.Context, c auth.Caller, m envelope.Message) (string, error) {
	if !m.Content.Truncated {
		return m.Content.Text, nil
	}
	if len(m.Attachments) == 0 {
		return "", fmt.Errorf("hub: message %s is cut but has no attachment with its full text", m.MessageID)
	}
	// The hub appends the full text last; a sender's own attachment may share its name.
	full := m.Attachments[len(m.Attachments)-1]
	f, _, err := h.ReadBlob(ctx, &c, "", full.SHA256)
	if err != nil {
		return "", err
	}
	defer f.Close()
	text, err := io.ReadAll(f)
	if err != nil {
		return "", fmt.Errorf("hub: read full text: %w", err)
	}
	if int64(len(text)) != full.Size {
		return "", fmt.Errorf("hub: read full text: %d bytes instead of %d", len(text), full.Size)
	}
	return string(text), nil
}
