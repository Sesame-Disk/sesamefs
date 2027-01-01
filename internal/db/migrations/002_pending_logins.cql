-- Logins in progress, shared by every backend: the OIDC state of a browser login
-- and the link that a desktop client polls. key_hash is the SHA-256 of the kind
-- and the secret that the client holds. request and result are sealed with a key
-- derived from that same secret, which is never stored. Rows expire by TTL.
CREATE TABLE IF NOT EXISTS pending_logins (
    key_hash TEXT PRIMARY KEY,
    request  BLOB,
    result   BLOB,
    claimed  BOOLEAN
) WITH default_time_to_live = 900;
