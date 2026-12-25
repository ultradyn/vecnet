-- Who stopped a disabled peer: 'operator', or the id of the principal that
-- created it. NULL counts as the operator.
ALTER TABLE peers ADD COLUMN disabled_by TEXT;

-- Everything below comes from the peers' own audit rows. They are read once: a
-- hub can have hundreds of thousands, and this holds the write lock.
CREATE TABLE peer_changes_0043 (
    peer_id  TEXT NOT NULL,
    action   TEXT NOT NULL,
    actor    TEXT NOT NULL,
    first_at TEXT NOT NULL,
    last_at  TEXT NOT NULL,
    last_id  INT  NOT NULL,
    PRIMARY KEY (peer_id, action, actor)
) STRICT;
INSERT INTO peer_changes_0043
SELECT json_extract(target_ids, '$[0]') AS peer_id, action, actor, min(at), max(at), max(id) FROM audit
WHERE action IN ('peer_add', 'peer_create', 'peer_disable', 'peer_enable', 'peer_archive', 'peer_unarchive')
  AND json_type(target_ids, '$[0]') = 'text'
GROUP BY 1, 2, 3;

-- Only a stop that was the principal's own, and is the peer's latest change, is
-- the principal's. What the audit log does not tell is the operator's.
UPDATE peers SET disabled_by = coalesce((
    SELECT CASE WHEN c.action = 'peer_disable' AND c.actor = peers.created_by THEN c.actor END
    FROM peer_changes_0043 c
    WHERE c.peer_id = peers.peer_id AND c.action NOT IN ('peer_add', 'peer_create')
    ORDER BY c.last_id DESC LIMIT 1), 'operator')
WHERE disabled = 1;

-- Unarchive used to blank enrolled_at. The idle sweep leaves a peer alone while
-- it knows no time of it, so a peer that had none starts its idle time now: with
-- old dates only, the next sweep would archive it.
UPDATE peers SET enrolled_at = added.at, unarchived_at = coalesce(unarchived_at,
    CASE WHEN last_seen != '' THEN (
        SELECT max(c.last_at) FROM peer_changes_0043 c
        WHERE c.peer_id = peers.peer_id AND c.action = 'peer_unarchive') END,
    strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
FROM (SELECT peer_id, min(first_at) AS at FROM peer_changes_0043
      WHERE action IN ('peer_add', 'peer_create') GROUP BY peer_id) AS added
WHERE peers.enrolled_at = '' AND added.peer_id = peers.peer_id;

-- Archive used to leave a peer's OAuth binding and unused codes. They end here
-- where the login is older than the archive and the peer is still archived or
-- disabled. A peer in use keeps its login, and so does one that was enabled while
-- archived and linked since.
CREATE TABLE ended_logins_0043 (prn_id TEXT PRIMARY KEY, peer_id TEXT NOT NULL) STRICT;
INSERT INTO ended_logins_0043(prn_id, peer_id)
SELECT o.prn_id, o.peer_id FROM oauth_principals o JOIN peers p ON p.peer_id = o.peer_id
WHERE (p.archived_at IS NOT NULL OR p.disabled = 1) AND o.created_at <= coalesce(p.archived_at, (
    SELECT max(c.last_at) FROM peer_changes_0043 c WHERE c.peer_id = p.peer_id AND c.action = 'peer_archive'));

UPDATE oauth_tokens SET revoked_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE revoked_at IS NULL AND principal_id IN (SELECT prn_id FROM ended_logins_0043);
UPDATE oauth_codes SET used_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE used_at IS NULL AND principal_id IN (SELECT prn_id FROM ended_logins_0043);
UPDATE oauth_principals SET peer_id = NULL WHERE prn_id IN (SELECT prn_id FROM ended_logins_0043);
INSERT INTO audit(at, actor, action, target_ids)
SELECT strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), 'hub', 'oauth_principal_retire', json_array(peer_id, prn_id)
FROM ended_logins_0043 ORDER BY prn_id;

DROP TABLE ended_logins_0043;
DROP TABLE peer_changes_0043;
