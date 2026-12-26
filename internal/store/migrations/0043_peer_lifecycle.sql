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
WHERE action IN ('peer_add', 'peer_create', 'peer_disable', 'peer_enable', 'peer_archive', 'peer_unarchive', 'rotate', 'dot_link_consume')
  AND json_type(target_ids, '$[0]') = 'text'
GROUP BY 1, 2, 3;

CREATE TABLE last_archive_0043 (peer_id TEXT PRIMARY KEY, at TEXT NOT NULL, id INT NOT NULL) STRICT;
INSERT INTO last_archive_0043
SELECT peer_id, max(last_at), max(last_id) FROM peer_changes_0043 WHERE action = 'peer_archive' GROUP BY peer_id;

-- An older hub let a principal enable its peer after the operator had archived it.
-- That stop holds again, unless the operator enabled the peer too.
CREATE TABLE stopped_0043 (peer_id TEXT PRIMARY KEY) STRICT;
INSERT INTO stopped_0043
SELECT p.peer_id FROM peers p JOIN last_archive_0043 a ON a.peer_id = p.peer_id
WHERE p.archived_at IS NOT NULL AND p.disabled = 0
  AND EXISTS (SELECT 1 FROM peer_changes_0043 c WHERE c.peer_id = p.peer_id
              AND c.action = 'peer_enable' AND c.actor = p.created_by AND c.last_id > a.id)
  AND NOT EXISTS (SELECT 1 FROM peer_changes_0043 c WHERE c.peer_id = p.peer_id
                  AND c.action = 'peer_enable' AND c.actor IS NOT p.created_by AND c.last_id > a.id);
UPDATE peers SET disabled = 1 WHERE peer_id IN (SELECT peer_id FROM stopped_0043);
INSERT INTO audit(at, actor, action, target_ids, detail)
SELECT strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), 'hub', 'peer_disable', json_array(peer_id), '{"reason":"archived"}'
FROM stopped_0043 ORDER BY peer_id;

-- Only a stop that was the principal's own, and is the peer's latest change, is
-- the principal's. What the audit log does not tell is the operator's.
UPDATE peers SET disabled_by = coalesce((
    SELECT CASE WHEN c.action = 'peer_disable' AND c.actor = peers.created_by THEN c.actor END
    FROM peer_changes_0043 c
    WHERE c.peer_id = peers.peer_id AND c.action IN ('peer_disable', 'peer_enable', 'peer_archive', 'peer_unarchive')
    ORDER BY c.last_id DESC LIMIT 1), 'operator')
WHERE disabled = 1;

-- Unarchive used to blank enrolled_at. The idle sweep leaves a peer alone while
-- it knows no time of it, so a peer without any keeps none: its date stays unknown.
-- The sweep goes by the latest time, so for the others these only put it off.
UPDATE peers SET enrolled_at = added.at, unarchived_at = coalesce(unarchived_at, (
        SELECT max(c.last_at) FROM peer_changes_0043 c
        WHERE c.peer_id = peers.peer_id AND c.action = 'peer_unarchive'),
    strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
FROM (SELECT peer_id, min(first_at) AS at FROM peer_changes_0043
      WHERE action IN ('peer_add', 'peer_create') GROUP BY peer_id) AS added
WHERE peers.enrolled_at = '' AND added.peer_id = peers.peer_id
  AND (peers.last_seen != '' OR peers.unarchived_at != '');

-- Archive used to leave a peer's OAuth binding and unused codes, but it revoked every
-- token. So a login from before the archive that has no unrevoked token was not used
-- since, and it ends here. One that has such a token can be in use, but only if the
-- peer was enabled after the archive: older hubs exchanged a code of a stopped peer.
CREATE TABLE ended_logins_0043 (prn_id TEXT PRIMARY KEY, peer_id TEXT NOT NULL) STRICT;
INSERT INTO ended_logins_0043(prn_id, peer_id)
SELECT o.prn_id, o.peer_id FROM oauth_principals o JOIN peers p ON p.peer_id = o.peer_id
LEFT JOIN last_archive_0043 a ON a.peer_id = p.peer_id
WHERE o.created_at <= coalesce(p.archived_at, a.at)
  AND (o.prn_id NOT IN (SELECT principal_id FROM oauth_tokens WHERE revoked_at IS NULL)
    OR p.peer_id IN (SELECT peer_id FROM stopped_0043)
    OR p.disabled = 1 AND NOT EXISTS (
      SELECT 1 FROM peer_changes_0043 c WHERE c.peer_id = p.peer_id AND c.action = 'peer_enable' AND c.last_id > a.id));

UPDATE oauth_tokens SET revoked_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE revoked_at IS NULL AND principal_id IN (SELECT prn_id FROM ended_logins_0043);
UPDATE oauth_codes SET used_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE used_at IS NULL AND principal_id IN (SELECT prn_id FROM ended_logins_0043);
UPDATE oauth_principals SET peer_id = NULL WHERE prn_id IN (SELECT prn_id FROM ended_logins_0043);
INSERT INTO audit(at, actor, action, target_ids)
SELECT strftime('%Y-%m-%dT%H:%M:%fZ', 'now'), 'hub', 'oauth_principal_retire', json_array(peer_id, prn_id)
FROM ended_logins_0043 ORDER BY prn_id;

-- An archive and a link code used to leave what the peer's bearer had subscribed.
-- Both, like a rotation, revoke every bearer of the peer. So the one that subscribed
-- is gone unless a bearer that is as old as the last subscribe still works. A
-- subscription that the operator has resumed since stays: that was a decision. A
-- rotation paused them at once, so after one, what is not paused was resumed. A
-- resume after an archive or a link code shows only in an audit row, which hubs up
-- to 0.2.8 did not write: such a subscription is paused once more. So is one that was
-- resumed before the latest archive or used link code. Those can find no bearer to
-- revoke, so the revoked bearers alone do not tell when the latest was.
CREATE TABLE resumed_0043 (sub_id TEXT PRIMARY KEY, at TEXT NOT NULL) STRICT;
INSERT INTO resumed_0043
SELECT json_extract(target_ids, '$[0]'), max(at) FROM audit
WHERE action = 'subscription_resume' AND json_type(target_ids, '$[0]') = 'text' AND json_extract(detail, '$.reason') = 'credential_rotated'
GROUP BY 1;
UPDATE event_subscriptions SET paused_reason = 'credential_rotated', updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE principal_kind = 'vecnet' AND principal_id = peer_id AND coalesce(paused_reason, '') NOT IN ('operator', 'credential_rotated')
  AND NOT EXISTS (SELECT 1 FROM credentials c WHERE c.subject_id = event_subscriptions.principal_id AND c.revoked_at IS NULL
                  AND c.created_at <= coalesce(last_refresh_at, event_subscriptions.created_at))
  AND NOT EXISTS (SELECT 1 FROM peer_changes_0043 r WHERE r.peer_id = event_subscriptions.principal_id AND r.action = 'rotate'
                  AND r.last_at >= (SELECT max(c.revoked_at) FROM credentials c WHERE c.subject_id = r.peer_id))
  AND NOT EXISTS (SELECT 1 FROM resumed_0043 r WHERE r.sub_id = event_subscriptions.sub_id
                  AND r.at > (SELECT max(c.revoked_at) FROM credentials c WHERE c.subject_id = event_subscriptions.principal_id)
                  AND NOT EXISTS (SELECT 1 FROM peer_changes_0043 c WHERE c.peer_id = event_subscriptions.principal_id
                                  AND c.action IN ('peer_archive', 'dot_link_consume') AND c.last_at >= r.at));

DROP TABLE resumed_0043;
DROP TABLE ended_logins_0043;
DROP TABLE stopped_0043;
DROP TABLE last_archive_0043;
DROP TABLE peer_changes_0043;

-- An older hub, after a rollback, stops and starts peers without disabled_by. A
-- principal's name left there would be believed later and let it undo the operator's
-- stop, so it goes. This hub never keeps that name while it changes the state.
CREATE TRIGGER peers_disabled_by_outdated AFTER UPDATE OF disabled, archived_at ON peers
WHEN NEW.disabled_by IS OLD.disabled_by AND NEW.disabled_by != 'operator'
 AND (NEW.disabled != OLD.disabled OR NEW.archived_at IS NOT OLD.archived_at) BEGIN
    UPDATE peers SET disabled_by = NULL WHERE peer_id = NEW.peer_id;
END;
