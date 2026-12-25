package httpapi

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/XertroV/vecnet/internal/envelope"
	"github.com/XertroV/vecnet/internal/opapi"
)

// Machines that report their sessions (PROTOCOL §§2.12–2.13, 12). The two
// /v1/hosts/ routes are public to the auth middleware (isPublic) and check
// their own credential, which no other route knows.

func (s *server) hostRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/hosts/enrol", s.postHostEnrol)
	mux.HandleFunc("POST /v1/hosts/report", s.postHostReport)
	mux.HandleFunc("POST /v1/admin/hosts/invites", s.adminInviteHost)
	mux.HandleFunc("GET /v1/admin/hosts", s.adminListHosts)
	mux.HandleFunc("GET /v1/admin/hosts/{id}", s.adminGetHost)
	mux.HandleFunc("DELETE /v1/admin/hosts/{id}", s.adminRevokeHost)
}

// postHostEnrol is POST /v1/hosts/enrol {"token", "label"}, with no bearer: it
// exchanges a host invite for 200 {"host_id", "secret"}, once
// (Hub.RedeemHostInvite).
func (s *server) postHostEnrol(w http.ResponseWriter, r *http.Request) {
	top, err := readObject(r, []string{"token", "label"}, []string{"token", "label"})
	if err != nil {
		writeError(w, err)
		return
	}
	token, err := stringField(top, "token")
	if err != nil {
		writeError(w, err)
		return
	}
	label, err := stringField(top, "label")
	if err != nil {
		writeError(w, err)
		return
	}
	id, secret, err := s.Hub.RedeemHostInvite(r.Context(), token, label)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]string{"host_id": id, "secret": secret})
}

// postHostReport is POST /v1/hosts/report, an opapi.HostReport with a host
// credential: 204. The credential and the rate come before the body, so a
// refused report costs one read of the database at most.
func (s *server) postHostReport(w http.ResponseWriter, r *http.Request) {
	id, err := s.Hub.AuthenticateHost(r.Context(), bearer(r))
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.Hub.TakeHostReport(id); err != nil {
		writeError(w, err)
		return
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, err)
		return
	}
	// Unknown fields are ignored, because the machine may run a newer release.
	// The JSON error is dropped, because it can quote the report.
	invalid := &envelope.SchemaError{Path: "", Message: "body must be a host report"}
	var body *struct { // stays nil for null
		opapi.HostReport
		// Hides HostReport's. An empty session is 3 bytes of JSON and 160 bytes
		// decoded, so the sessions are counted before they are decoded.
		Sessions []json.RawMessage `json:"sessions"`
	}
	if json.Unmarshal(raw, &body) != nil || body == nil {
		writeError(w, invalid)
		return
	}
	report := body.HostReport
	// One above the limit is enough for ReportHost to refuse the report.
	report.Sessions = make([]opapi.HostSession, min(len(body.Sessions), opapi.MaxHostSessions+1))
	for i := range report.Sessions {
		if json.Unmarshal(body.Sessions[i], &report.Sessions[i]) != nil {
			writeError(w, invalid)
			return
		}
	}
	if err := s.Hub.ReportHost(r.Context(), id, report); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// adminInviteHost is POST /v1/admin/hosts/invites {"ttl_seconds"?}: 201
// opapi.HostInvite, whose token is shown only here.
func (s *server) adminInviteHost(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, err)
		return
	}
	var ttl time.Duration // 0 is the hub's default
	if len(bytes.TrimSpace(raw)) > 0 {
		top, err := decodeObject(raw, []string{"ttl_seconds"}, nil)
		if err != nil {
			writeError(w, err)
			return
		}
		if ttl, err = ttlField(top, "ttl_seconds"); err != nil {
			writeError(w, err)
			return
		}
	}
	inv, err := s.Hub.CreateHostInvite(r.Context(), ttl)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, inv)
}

// hostsNow is the "now" of a host answer. Take it before the hosts are read:
// of two answers the page keeps the one with the later now, so a stamp made
// after the read could let older hosts replace newer ones.
func (s *server) hostsNow() string { return envelope.FormatTime(s.Hub.Now()) }

// adminListHosts is GET /v1/admin/hosts: 200 {"now", "hosts"}, without the
// revoked ones. It writes one host at a time: a report is up to 256 KiB, and all
// of them in one buffer can be too much for a small hub.
func (s *server) adminListHosts(w http.ResponseWriter, r *http.Request) {
	now := s.hostsNow()
	hosts, err := s.Hub.Hosts(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	out := json.NewEncoder(w)
	out.SetEscapeHTML(false) // titles and paths are the machine's, and an escape takes six bytes
	between := `{"now":"` + now + `","hosts":[`
	for _, host := range hosts {
		if _, err := io.WriteString(w, between); err != nil {
			return // the reader has gone
		}
		if err := out.Encode(plainHost(host)); err != nil {
			return
		}
		between = ","
	}
	if len(hosts) > 0 {
		between = ""
	}
	_, _ = io.WriteString(w, between+"]}\n")
}

// plainHost is a Host without its MarshalJSON, which escapes < > & whatever the
// encoder is told. The hub's own copies have no null list.
type plainHost opapi.Host

// adminGetHost is GET /v1/admin/hosts/{id}: 200 {"now", "host"}; an unknown or
// revoked id is 404 unknown_host.
func (s *server) adminGetHost(w http.ResponseWriter, r *http.Request) {
	now := s.hostsNow()
	host, err := s.Hub.HostByID(r.Context(), r.PathValue("id"))
	opResult(w, struct {
		Now  string     `json:"now"`
		Host opapi.Host `json:"host"`
	}{now, host}, err)
}

// adminRevokeHost is DELETE /v1/admin/hosts/{id}, no body: 204; 404
// unknown_host when the id is unknown or already revoked.
func (s *server) adminRevokeHost(w http.ResponseWriter, r *http.Request) {
	if err := readNoBody(r); err != nil {
		writeError(w, err)
		return
	}
	if err := s.Hub.RevokeHost(r.Context(), r.PathValue("id")); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
