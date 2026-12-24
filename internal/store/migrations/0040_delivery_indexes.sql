-- History is kept indefinitely by default, so these jobs must not read it.
-- Open work per thread: the push claim's ordering check and cursor acks. Keep
-- thr_id second: with (recipient, event_seq) the ordering check would read all
-- of a recipient's open threads for each candidate.
CREATE INDEX deliveries_open ON deliveries(recipient, thr_id, event_seq)
 WHERE state IN ('queued','pushed');
-- The held sweep and idle reports look for held rows peer by peer.
CREATE INDEX deliveries_held ON deliveries(recipient) WHERE held=1 AND state='queued';
-- The threads-per-hour limit runs inside the send transaction.
CREATE INDEX threads_creator ON threads(created_by, created_at);
