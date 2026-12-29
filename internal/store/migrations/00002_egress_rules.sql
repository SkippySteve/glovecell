-- +goose Up
-- Broad web rules a person added for one cell (Ask mode): a path pattern on
-- one host, a whole host or a wildcard domain (internal/egressrules). The
-- grant column holds the normalized rule; scope_id is its ID, which depends
-- only on what the rule allows.
CREATE TABLE egress_rules (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    workspace_uid text        NOT NULL,
    workspace     text        NOT NULL DEFAULT '',
    scope_id      text        NOT NULL,
    kind          text        NOT NULL CHECK (kind IN ('path', 'domain', 'wildcard')),
    host          text        NOT NULL,
    grant_json    jsonb       NOT NULL,
    created_by    text        NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    expires_at    timestamptz,
    revoked_by    text,
    revoked_at    timestamptz,
    revoke_reason text        NOT NULL DEFAULT ''
);
-- At most one unrevoked rule per scope: adding the same scope again replaces
-- its expiry.
CREATE UNIQUE INDEX egress_rules_active_scope ON egress_rules (workspace_uid, scope_id) WHERE revoked_at IS NULL;
CREATE INDEX egress_rules_workspace ON egress_rules (workspace_uid, id DESC);

-- +goose Down
DROP TABLE egress_rules;
