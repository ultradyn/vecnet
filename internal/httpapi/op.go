package httpapi

import (
	"bytes"
	"io"
	"net/http"
	"strconv"

	"github.com/XertroV/vecnet/internal/hub"
	"github.com/XertroV/vecnet/internal/ids"
	"github.com/XertroV/vecnet/internal/opapi"
)

// opRoutes lives under the existing operator-only authentication boundary.
func (s *server) opRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /v1/admin/inbox", s.opInbox)
	mux.HandleFunc("POST /v1/admin/threads/{id}/read", s.opMarkThreadRead)
	mux.HandleFunc("POST /v1/admin/inbox/read", s.opMarkAllRead)
	mux.HandleFunc("GET /v1/admin/thread-stats", s.opThreadStats)
	mux.HandleFunc("POST /v1/admin/threads/{id}/archive", s.opArchiveThread(true))
	mux.HandleFunc("POST /v1/admin/threads/{id}/unarchive", s.opArchiveThread(false))
	mux.HandleFunc("GET /v1/admin/threads", s.opThreads)
	mux.HandleFunc("GET /v1/admin/threads/{id}", s.opThread)
	mux.HandleFunc("GET /v1/admin/threads/{id}/deliveries", s.opMatrix)
	mux.HandleFunc("GET /v1/admin/peers", s.opPeers)
	mux.HandleFunc("GET /v1/admin/loop-cuts", s.opLoopCuts)
	mux.HandleFunc("GET /v1/admin/delivery-health", s.opDeliveryHealth)
	mux.HandleFunc("GET /v1/admin/activity", s.opActivity)
	mux.HandleFunc("GET /v1/admin/activity-stats", s.opActivityStats)
}

func opResult(w http.ResponseWriter, value any, err error) {
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func opInvalid(field, message string) *hub.APIError {
	e := hub.E(http.StatusUnprocessableEntity, "invalid_value", message)
	e.Details["field"] = field
	return e
}

func (s *server) opInbox(w http.ResponseWriter, r *http.Request) {
	limit, err := queryLimit(r)
	if err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	before := q.Get("before")
	if q.Has("before") && !ids.Is(ids.Dly, before) {
		writeError(w, opInvalid("before", "before must be a dly_ id"))
		return
	}
	value, err := s.op.Inbox(r.Context(), callerFrom(r.Context()), opapi.InboxQuery{Limit: limit, Before: before, UnreadOnly: q.Get("unread") == "1"})
	opResult(w, value, err)
}

// opMarkThreadRead is POST /v1/admin/threads/{id}/read?through=<msg_id>&
// unlisted_through=<dly_id>: 200 {marked}. The bounds are in the query because
// a hub up to v0.2.8 refuses a body, and leaves the query alone: it marks the
// whole thread.
func (s *server) opMarkThreadRead(w http.ResponseWriter, r *http.Request) {
	if err := readNoBody(r); err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	if q.Has("through") && !ids.Is(ids.Msg, q.Get("through")) {
		writeError(w, opInvalid("through", "through must be a msg_ id"))
		return
	}
	if q.Has("unlisted_through") && !ids.Is(ids.Dly, q.Get("unlisted_through")) {
		writeError(w, opInvalid("unlisted_through", "unlisted_through must be a dly_ id"))
		return
	}
	value, err := s.op.MarkThreadRead(r.Context(), callerFrom(r.Context()), r.PathValue("id"),
		opapi.ReadThreadQuery{Through: q.Get("through"), UnlistedThrough: q.Get("unlisted_through")})
	opResult(w, value, err)
}

// opMarkAllRead is POST /v1/admin/inbox/read {"sender"?, "until"?, "before_seq"?}:
// 200 {marked, more, until, before_seq}. Echo both bounds while more.
func (s *server) opMarkAllRead(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, err)
		return
	}
	var q opapi.ReadAllQuery
	if len(bytes.TrimSpace(raw)) > 0 {
		top, err := decodeObject(raw, []string{"sender", "until", "before_seq"}, nil)
		if err != nil {
			writeError(w, err)
			return
		}
		if q.Sender, err = stringField(top, "sender"); err != nil {
			writeError(w, err)
			return
		}
		if q.Until, err = stringField(top, "until"); err != nil {
			writeError(w, err)
			return
		}
		if q.BeforeSeq, err = stringField(top, "before_seq"); err != nil {
			writeError(w, err)
			return
		}
		if _, has := top["before_seq"]; has && q.BeforeSeq == "" {
			writeError(w, opInvalid("before_seq", "before_seq must be a nonnegative decimal integer string"))
			return
		}
		if _, has := top["sender"]; has && !ids.Is(ids.Peer, q.Sender) {
			writeError(w, opInvalid("sender", "sender must be a peer_ id"))
			return
		}
	}
	value, err := s.op.MarkAllRead(r.Context(), callerFrom(r.Context()), q)
	opResult(w, value, err)
}

func (s *server) opThreads(w http.ResponseWriter, r *http.Request) {
	limit, err := queryLimit(r)
	if err != nil {
		writeError(w, err)
		return
	}
	q := r.URL.Query()
	participant := q.Get("participant")
	if q.Has("participant") && !ids.Is(ids.Peer, participant) {
		writeError(w, opInvalid("participant", "participant must be a peer_ id"))
		return
	}
	exclude := q.Get("exclude_participant")
	if q.Has("exclude_participant") && !ids.Is(ids.Peer, exclude) {
		writeError(w, opInvalid("exclude_participant", "exclude_participant must be a peer_ id"))
		return
	}
	var archived *bool
	if q.Has("archived") {
		v := q.Get("archived")
		if v != "true" && v != "false" {
			writeError(w, opInvalid("archived", "archived must be true or false"))
			return
		}
		b := v == "true"
		archived = &b
	}
	value, err := s.op.Threads(r.Context(), opapi.ThreadQuery{Participant: participant, ExcludeParticipant: exclude, Cursor: q.Get("cursor"), Limit: limit, Archived: archived, Q: q.Get("q")})
	opResult(w, value, err)
}

func (s *server) opArchiveThread(archived bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := readNoBody(r); err != nil {
			writeError(w, err)
			return
		}
		if err := s.Hub.SetThreadArchived(r.Context(), r.PathValue("id"), archived); err != nil {
			writeError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *server) opThreadStats(w http.ResponseWriter, r *http.Request) {
	value, err := s.op.ThreadStats(r.Context())
	opResult(w, value, err)
}

func (s *server) opThread(w http.ResponseWriter, r *http.Request) {
	value, err := s.op.Thread(r.Context(), callerFrom(r.Context()), r.PathValue("id"))
	opResult(w, value, err)
}

func (s *server) opMatrix(w http.ResponseWriter, r *http.Request) {
	limit, err := queryLimit(r)
	if err != nil {
		writeError(w, err)
		return
	}
	value, err := s.op.Matrix(r.Context(), r.PathValue("id"), r.URL.Query().Get("after"), limit)
	opResult(w, value, err)
}

// The HTTP projection adds runtime status without changing the shared operator
// DTOs used by the TUI. Remove MarshalJSON methods from the embedded aliases so
// the explicit peer/status fields participate in encoding; collection fields
// have already been normalized by the operator reader (scopes retain theirs).
func (s *server) opPeers(w http.ResponseWriter, r *http.Request) {
	peers, err := s.op.Peers(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	statuses, err := s.Hub.RuntimeStatuses(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	type plainPeer opapi.Peer
	type plainRow opapi.PeerRow
	type runtimePeer struct {
		plainPeer
		RuntimeStatus *hub.RuntimeStatus `json:"runtime_status,omitempty"`
	}
	type runtimeRow struct {
		plainRow
		Peer runtimePeer `json:"peer"`
	}
	rows := make([]runtimeRow, 0, len(peers))
	for _, row := range peers {
		rows = append(rows, runtimeRow{plainRow: plainRow(row), Peer: runtimePeer{plainPeer: plainPeer(row.Peer), RuntimeStatus: statuses[row.Peer.PeerID]}})
	}
	opResult(w, struct {
		Peers []runtimeRow `json:"peers"`
	}{rows}, nil)
}

func (s *server) opLoopCuts(w http.ResponseWriter, r *http.Request) {
	hours := 24
	q := r.URL.Query()
	if q.Has("hours") {
		n, err := strconv.Atoi(q.Get("hours"))
		if err != nil || n < 1 || n > 168 {
			writeError(w, opInvalid("hours", "hours must be between 1 and 168"))
			return
		}
		hours = n
	}
	value, err := s.op.LoopCuts(r.Context(), hours)
	opResult(w, value, err)
}

func (s *server) opDeliveryHealth(w http.ResponseWriter, r *http.Request) {
	value, err := s.op.DeliveryHealth(r.Context())
	opResult(w, value, err)
}

func (s *server) opActivityStats(w http.ResponseWriter, r *http.Request) {
	value, err := s.op.ActivityStats(r.Context())
	opResult(w, value, err)
}

// Outside authentication and body limiting so failures cannot be cached either.
func activityStatsNoStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/admin/activity-stats" {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}
