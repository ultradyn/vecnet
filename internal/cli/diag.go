package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

func (a *app) cmdDiag(args []string) error {
	if len(args) == 0 || args[0] != "mcp" {
		return usageErr("usage: vecnet diag mcp [--peer ID] [--method M] [--limit N] [--follow]")
	}
	o, err := parseFlags("diag mcp", args[1:], map[string]flagKind{"peer": strFlag, "method": strFlag, "limit": strFlag, "follow": boolFlag})
	if err != nil {
		return err
	}
	if len(o.pos) != 0 {
		return usageErr("diag mcp takes no positional arguments")
	}
	q := url.Values{}
	for _, k := range []string{"peer", "method", "limit"} {
		if s := o.str(k); s != "" {
			q.Set(k, s)
		}
	}
	pageLimit := 100
	if s := o.str("limit"); s != "" {
		n, e := strconv.Atoi(s)
		if e != nil || n < 1 || n > 1000 {
			return usageErr("--limit must be between 1 and 1000")
		}
		pageLimit = n
	}
	c, _, _, err := a.connect()
	if err != nil {
		return err
	}
	return (&diagReader{a: a, c: c, query: q, limit: pageLimit, follow: o.has("follow"), now: time.Now, sleep: sleepCtx}).run()
}

// diagReader is one run of `diag mcp`. Tests replace now and sleep.
type diagReader struct {
	a      *app
	c      *client
	query  url.Values
	limit  int // records in a full page
	follow bool
	now    func() time.Time
	sleep  func(context.Context, time.Duration) bool
}

func (d *diagReader) run() error {
	outage := reconnectStatus{out: d.a.stderr, name: "diag mcp", now: d.now}
	var after uint64 // the last record printed, and its time
	var afterTime string
	var ring string
	continuing := false
	failures := 0
	for {
		var page struct {
			Records []struct {
				Sequence uint64         `json:"sequence"`
				Time     string         `json:"time"`
				Kind     string         `json:"kind"`
				Fields   map[string]any `json:"fields"`
			} `json:"records"`
			Ring string `json:"ring"` // empty from an older hub
		}
		// An older hub does not name its ring. It is asked for the last record
		// again: when that is not first on the page, all that the hub has is new,
		// because it restarted or has dropped that record.
		from, asked, again := after, d.limit, ring == "" && after > 0
		if again {
			from, asked = after-1, min(d.limit+1, 1000)
		}
		if continuing {
			d.query.Set("after", strconv.FormatUint(from, 10))
		}
		d.query.Set("limit", strconv.Itoa(asked))
		if err := d.c.do(d.a.ctx, http.MethodGet, "/v1/diag/mcp", d.query, nil, &page); err != nil {
			if d.a.ctx.Err() != nil && d.follow {
				return nil
			}
			if !d.follow || !hubAway(err) {
				return err
			}
			failures++
			outage.failed(errDetail(err))
			if !d.sleep(d.a.ctx, reconnectDelay(failures)) {
				return nil
			}
			continue
		}
		outage.live()
		failures = 0
		if page.Ring != ring {
			// The hub restarted and counts from 1 again: its records up to
			// after are not on this page. Without one the page is complete.
			ring = page.Ring
			if after > 0 {
				after = 0
				continue
			}
		}
		full := len(page.Records) == asked
		if again {
			if len(page.Records) == 0 || page.Records[0].Sequence != after || page.Records[0].Time != afterTime {
				after = 0
				continue
			}
			page.Records = page.Records[1:]
		}
		continuing = true
		for _, rec := range page.Records {
			if rec.Sequence > after {
				after, afterTime = rec.Sequence, rec.Time
			}
			if d.a.json {
				if err := json.NewEncoder(d.a.stdout).Encode(rec); err != nil {
					return err
				}
			} else {
				fields, _ := json.Marshal(rec.Fields)
				// A field can hold a name that an OAuth client chose.
				if _, err := fmt.Fprintln(d.a.stdout, displayText(fmt.Sprintf("%s %s %s", rec.Time, rec.Kind, fields))); err != nil {
					return err
				}
			}
		}
		if !d.follow {
			return nil
		}
		// Drain full pages immediately before returning to the polling interval.
		if full {
			continue
		}
		if !d.sleep(d.a.ctx, time.Second) {
			return nil
		}
	}
}

// hubAway reports an error that a restarting hub, or the proxy before it,
// gives for a while.
func hubAway(err error) bool {
	var hub *hubError
	if errors.As(err, &hub) {
		return hub.Status == http.StatusBadGateway || hub.Status == http.StatusServiceUnavailable || hub.Status == http.StatusGatewayTimeout
	}
	var network *netError
	return errors.As(err, &network)
}
