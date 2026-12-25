-- LedgerForge v2 schema. PostgreSQL is the only required dependency.
-- Every tenant-owned row carries workspace_id and is protected by row-level security.

CREATE SCHEMA IF NOT EXISTS lf;

CREATE TABLE lf.workspaces (
    id          text PRIMARY KEY,
    name        text NOT NULL,
    halted_at   timestamptz,
    halted_by   text,
    halt_reason text,
    metadata    jsonb NOT NULL DEFAULT '{}',
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE lf.assets (
    workspace_id text NOT NULL REFERENCES lf.workspaces(id),
    code         text NOT NULL CHECK (code ~ '^[A-Z][A-Z0-9_.]{1,23}$'),
    scale        smallint NOT NULL CHECK (scale BETWEEN 0 AND 18),
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, code)
);

CREATE TABLE lf.ledgers (
    id           text PRIMARY KEY,
    workspace_id text NOT NULL REFERENCES lf.workspaces(id),
    name         text NOT NULL,
    description  text NOT NULL DEFAULT '',
    metadata     jsonb NOT NULL DEFAULT '{}',
    created_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, id)
);

-- Counters only grow for posted_*; held_* rise with holds and fall with captures and releases.
-- available = posted_credits - posted_debits - held_debits, and must stay >= floor after a debit.
-- floor NULL means unbounded (external or settlement accounts).
CREATE TABLE lf.accounts (
    id             text PRIMARY KEY,
    workspace_id   text NOT NULL,
    ledger_id      text NOT NULL,
    asset          text NOT NULL,
    name           text NOT NULL,
    code           text,
    kind           text NOT NULL CHECK (kind IN ('asset','liability','equity','revenue','expense')),
    floor          numeric(60,0) DEFAULT 0,
    posted_debits  numeric(60,0) NOT NULL DEFAULT 0 CHECK (posted_debits >= 0),
    posted_credits numeric(60,0) NOT NULL DEFAULT 0 CHECK (posted_credits >= 0),
    held_debits    numeric(60,0) NOT NULL DEFAULT 0 CHECK (held_debits >= 0),
    held_credits   numeric(60,0) NOT NULL DEFAULT 0 CHECK (held_credits >= 0),
    version        bigint NOT NULL DEFAULT 0,
    status         text NOT NULL DEFAULT 'open' CHECK (status IN ('open','frozen','closed')),
    metadata       jsonb NOT NULL DEFAULT '{}',
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, id),
    UNIQUE (workspace_id, code),
    FOREIGN KEY (workspace_id, ledger_id) REFERENCES lf.ledgers(workspace_id, id),
    FOREIGN KEY (workspace_id, asset) REFERENCES lf.assets(workspace_id, code)
);
CREATE INDEX accounts_by_ledger ON lf.accounts (workspace_id, ledger_id, id);

CREATE TABLE lf.principals (
    id            text PRIMARY KEY,
    workspace_id  text NOT NULL REFERENCES lf.workspaces(id),
    kind          text NOT NULL CHECK (kind IN ('agent','service','human')),
    name          text NOT NULL,
    external_id   text,
    parent_id     text,
    root_id       text NOT NULL,
    depth         smallint NOT NULL DEFAULT 0 CHECK (depth BETWEEN 0 AND 8),
    scopes        text[] NOT NULL DEFAULT '{}',
    status        text NOT NULL DEFAULT 'active' CHECK (status IN ('active','frozen','revoked')),
    frozen_by     text,
    frozen_reason text,
    frozen_at     timestamptz,
    metadata      jsonb NOT NULL DEFAULT '{}',
    created_at    timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, id),
    UNIQUE (workspace_id, kind, external_id),
    FOREIGN KEY (workspace_id, parent_id) REFERENCES lf.principals(workspace_id, id),
    CHECK ((parent_id IS NULL) = (root_id = id))
);
CREATE INDEX principals_by_parent ON lf.principals (workspace_id, parent_id);

CREATE TABLE lf.api_keys (
    id           text PRIMARY KEY,
    workspace_id text NOT NULL,
    principal_id text NOT NULL,
    name         text NOT NULL,
    secret_hash  bytea NOT NULL,
    hint         text NOT NULL,
    expires_at   timestamptz,
    revoked_at   timestamptz,
    last_used_at timestamptz,
    created_at   timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (workspace_id, principal_id) REFERENCES lf.principals(workspace_id, id)
);
CREATE INDEX api_keys_by_principal ON lf.api_keys (workspace_id, principal_id);

CREATE TABLE lf.policies (
    principal_id text PRIMARY KEY,
    workspace_id text NOT NULL,
    version      bigint NOT NULL,
    document     jsonb NOT NULL,
    updated_by   text NOT NULL,
    updated_at   timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (workspace_id, principal_id) REFERENCES lf.principals(workspace_id, id)
);

-- One row per charged principal, asset and window. window_start is UTC; 'lifetime' uses the epoch.
CREATE TABLE lf.policy_usage (
    workspace_id text NOT NULL,
    principal_id text NOT NULL,
    asset        text NOT NULL,
    window_kind  text NOT NULL CHECK (window_kind IN ('hour','day','lifetime')),
    window_start timestamptz NOT NULL,
    used         numeric(60,0) NOT NULL DEFAULT 0 CHECK (used >= 0),
    transfers    bigint NOT NULL DEFAULT 0 CHECK (transfers >= 0),
    PRIMARY KEY (workspace_id, principal_id, asset, window_kind, window_start),
    FOREIGN KEY (workspace_id, principal_id) REFERENCES lf.principals(workspace_id, id)
);

CREATE TABLE lf.transfers (
    id             text PRIMARY KEY,
    workspace_id   text NOT NULL REFERENCES lf.workspaces(id),
    reference      text NOT NULL CHECK (length(reference) BETWEEN 1 AND 200),
    fingerprint    bytea NOT NULL,
    kind           text NOT NULL CHECK (kind IN ('transfer','reversal')),
    mode           text NOT NULL CHECK (mode IN ('post','hold')),
    status         text NOT NULL CHECK (status IN
                     ('scheduled','awaiting_approval','held','posted','released','rejected','expired','failed')),
    reverses_id    text,
    description    text NOT NULL DEFAULT '',
    initiated_by   text NOT NULL,
    admission_id   text,
    intent         jsonb,
    intent_hash    text,
    failure_code   text,
    effective_at   timestamptz NOT NULL,
    execute_at     timestamptz,
    expires_at     timestamptz,
    settled_at     timestamptz,
    -- Worker bookkeeping after a malfunction, not part of the transfer's history.
    failed_attempts int NOT NULL DEFAULT 0,
    next_attempt_at timestamptz,
    metadata       jsonb NOT NULL DEFAULT '{}',
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, id),
    UNIQUE (workspace_id, reference),
    FOREIGN KEY (workspace_id, reverses_id) REFERENCES lf.transfers(workspace_id, id),
    FOREIGN KEY (workspace_id, initiated_by) REFERENCES lf.principals(workspace_id, id),
    CHECK ((kind = 'reversal') = (reverses_id IS NOT NULL))
);
CREATE INDEX transfers_recent ON lf.transfers (workspace_id, id DESC);
CREATE INDEX transfers_by_status ON lf.transfers (workspace_id, status, id DESC);
CREATE INDEX transfers_by_initiator ON lf.transfers (workspace_id, initiated_by, id DESC);
-- The worker reads the head of each workspace's queue, where a failed transfer moves back to its next attempt.
CREATE INDEX transfers_due ON lf.transfers (workspace_id, (COALESCE(next_attempt_at, execute_at))) WHERE status = 'scheduled';
CREATE INDEX transfers_expiring ON lf.transfers (workspace_id, (COALESCE(next_attempt_at, expires_at))) WHERE status IN ('held','awaiting_approval');

-- A leg pairs one debit with one equal credit, so an unbalanced transfer cannot be expressed.
CREATE TABLE lf.transfer_legs (
    workspace_id           text NOT NULL,
    transfer_id            text NOT NULL,
    leg_no                 int NOT NULL CHECK (leg_no >= 0),
    source_account_id      text NOT NULL,
    destination_account_id text NOT NULL,
    asset                  text NOT NULL,
    amount                 numeric(60,0) NOT NULL CHECK (amount > 0),
    captured               numeric(60,0) NOT NULL DEFAULT 0 CHECK (captured >= 0),
    released               numeric(60,0) NOT NULL DEFAULT 0 CHECK (released >= 0),
    reversed               numeric(60,0) NOT NULL DEFAULT 0 CHECK (reversed >= 0),
    PRIMARY KEY (transfer_id, leg_no),
    FOREIGN KEY (workspace_id, transfer_id) REFERENCES lf.transfers(workspace_id, id),
    FOREIGN KEY (workspace_id, source_account_id) REFERENCES lf.accounts(workspace_id, id),
    FOREIGN KEY (workspace_id, destination_account_id) REFERENCES lf.accounts(workspace_id, id),
    CHECK (source_account_id <> destination_account_id),
    CHECK (captured + released <= amount),
    CHECK (reversed <= captured)
);
CREATE INDEX legs_by_source ON lf.transfer_legs (workspace_id, source_account_id, transfer_id DESC);
CREATE INDEX legs_by_destination ON lf.transfer_legs (workspace_id, destination_account_id, transfer_id DESC);

-- One row per capture that carried a reference, so a retried partial capture is recognised.
CREATE TABLE lf.captures (
    workspace_id text NOT NULL,
    transfer_id  text NOT NULL,
    reference    text NOT NULL CHECK (length(reference) BETWEEN 1 AND 200),
    fingerprint  bytea NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (transfer_id, reference),
    FOREIGN KEY (workspace_id, transfer_id) REFERENCES lf.transfers(workspace_id, id)
);

-- Append-only. Each row changes exactly one account counter by amount.
-- Replaying SUM(amount) per account, bucket and side must equal the stored counters.
-- Negative amounts exist only in the 'held' bucket (capture or release of a hold).
CREATE TABLE lf.entries (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    workspace_id  text NOT NULL,
    transfer_id   text NOT NULL,
    leg_no        int NOT NULL,
    account_id    text NOT NULL,
    bucket        text NOT NULL CHECK (bucket IN ('posted','held')),
    side          text NOT NULL CHECK (side IN ('debit','credit')),
    amount        numeric(60,0) NOT NULL CHECK (amount <> 0 AND (bucket = 'held' OR amount > 0)),
    effective_at  timestamptz NOT NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (transfer_id, leg_no) REFERENCES lf.transfer_legs(transfer_id, leg_no),
    FOREIGN KEY (workspace_id, account_id) REFERENCES lf.accounts(workspace_id, id)
);
CREATE INDEX entries_by_account ON lf.entries (workspace_id, account_id, id DESC);
CREATE INDEX entries_by_transfer ON lf.entries (workspace_id, transfer_id, id);

CREATE TABLE lf.admissions (
    id             text PRIMARY KEY,
    workspace_id   text NOT NULL,
    principal_id   text NOT NULL,
    transfer_id    text,
    reference      text NOT NULL,
    decision       text NOT NULL CHECK (decision IN ('allowed','approval_required','denied')),
    code           text,
    details        jsonb NOT NULL DEFAULT '{}',
    policy_version bigint NOT NULL DEFAULT 0,
    created_at     timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, id),
    FOREIGN KEY (workspace_id, principal_id) REFERENCES lf.principals(workspace_id, id)
);
CREATE INDEX admissions_by_principal ON lf.admissions (workspace_id, principal_id, id DESC);

-- Exactly what was charged to each principal in the delegation path, so releases are precise.
CREATE TABLE lf.admission_charges (
    workspace_id text NOT NULL,
    admission_id text NOT NULL,
    principal_id text NOT NULL,
    asset        text NOT NULL,
    amount       numeric(60,0) NOT NULL CHECK (amount > 0),
    released     numeric(60,0) NOT NULL DEFAULT 0 CHECK (released >= 0 AND released <= amount),
    transfers    int NOT NULL CHECK (transfers > 0),
    hour_start   timestamptz NOT NULL,
    day_start    timestamptz NOT NULL,
    PRIMARY KEY (admission_id, principal_id, asset),
    FOREIGN KEY (workspace_id, admission_id) REFERENCES lf.admissions(workspace_id, id)
);

CREATE TABLE lf.approvals (
    id              text PRIMARY KEY,
    workspace_id    text NOT NULL,
    transfer_id     text NOT NULL UNIQUE,
    admission_id    text NOT NULL,
    requested_by    text NOT NULL,
    status          text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','approved','rejected','expired','canceled')),
    trigger         jsonb NOT NULL DEFAULT '{}',
    expires_at      timestamptz,
    decided_by      text,
    decided_at      timestamptz,
    decision_reason text,
    created_at      timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (workspace_id, transfer_id) REFERENCES lf.transfers(workspace_id, id),
    FOREIGN KEY (workspace_id, admission_id) REFERENCES lf.admissions(workspace_id, id),
    FOREIGN KEY (workspace_id, requested_by) REFERENCES lf.principals(workspace_id, id),
    CHECK (decided_by IS NULL OR decided_by <> requested_by)
);
CREATE INDEX approvals_inbox ON lf.approvals (workspace_id, status, id DESC);
CREATE INDEX approvals_expiring ON lf.approvals (workspace_id, expires_at) WHERE status = 'pending';

-- Append-only journal of every state change. payload is json, not jsonb, because the
-- exact stored bytes are what the audit chain hashes. The sealer alone sets seq and hashes.
CREATE TABLE lf.events (
    id           text PRIMARY KEY,
    workspace_id text NOT NULL REFERENCES lf.workspaces(id),
    type         text NOT NULL,
    subject_type text NOT NULL,
    subject_id   text NOT NULL,
    actor_id     text NOT NULL,
    payload      json NOT NULL,
    occurred_at  timestamptz NOT NULL,
    -- Order of writing. Changes to one row wait for each other, so theirs is the order in which
    -- they happened, whatever the clocks of the servers say. Events are sealed in this order.
    pos          bigint GENERATED ALWAYS AS IDENTITY,
    seq          bigint,
    prev_hash    bytea,
    hash         bytea,
    UNIQUE (workspace_id, seq),
    CHECK ((seq IS NULL) = (hash IS NULL) AND (seq IS NULL) = (prev_hash IS NULL))
);
CREATE INDEX events_unsealed ON lf.events (workspace_id, pos) WHERE seq IS NULL;
CREATE INDEX events_recent ON lf.events (workspace_id, id DESC);
CREATE INDEX events_by_subject ON lf.events (workspace_id, subject_type, subject_id, id);

CREATE TABLE lf.chain_heads (
    workspace_id text PRIMARY KEY REFERENCES lf.workspaces(id),
    seq          bigint NOT NULL,
    hash         bytea NOT NULL
);

-- Workspaces whose chain a running sealer found changed, with the chain head it remembered.
-- Every sealer honours a stop, and only `ledgerforge audit resume` removes it.
CREATE TABLE lf.sealing_stops (
    workspace_id    text PRIMARY KEY REFERENCES lf.workspaces(id),
    problem         text NOT NULL,
    remembered_seq  bigint NOT NULL,
    remembered_hash bytea NOT NULL,
    stopped_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE lf.checkpoints (
    workspace_id text NOT NULL REFERENCES lf.workspaces(id),
    from_seq     bigint NOT NULL,
    to_seq       bigint NOT NULL,
    merkle_root  bytea NOT NULL,
    head_hash    bytea NOT NULL,
    key_id       text,
    signature    bytea,
    created_at   timestamptz NOT NULL,
    PRIMARY KEY (workspace_id, to_seq),
    CHECK (from_seq <= to_seq)
);

CREATE TABLE lf.webhook_endpoints (
    id           text PRIMARY KEY,
    workspace_id text NOT NULL REFERENCES lf.workspaces(id),
    url          text NOT NULL,
    secret       text NOT NULL,
    event_types  text[] NOT NULL DEFAULT '{}',
    enabled      boolean NOT NULL DEFAULT true,
    created_at   timestamptz NOT NULL DEFAULT now(),
    UNIQUE (workspace_id, id)
);

CREATE TABLE lf.webhook_deliveries (
    id              text PRIMARY KEY,
    workspace_id    text NOT NULL,
    endpoint_id     text NOT NULL,
    event_id        text NOT NULL REFERENCES lf.events(id),
    status          text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','delivered','failed')),
    attempts        int NOT NULL DEFAULT 0,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    response_status int,
    last_error      text,
    delivered_at    timestamptz,
    created_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (endpoint_id, event_id),
    FOREIGN KEY (workspace_id, endpoint_id) REFERENCES lf.webhook_endpoints(workspace_id, id)
);
CREATE INDEX deliveries_due ON lf.webhook_deliveries (next_attempt_at) WHERE status = 'pending';

-- Fan events out to webhook endpoints inside the writing transaction (transactional outbox):
-- an event that commits always has its deliveries, and one that rolls back never does.
CREATE FUNCTION lf.enqueue_webhooks() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO lf.webhook_deliveries (id, workspace_id, endpoint_id, event_id)
    SELECT 'whd_' || substr(NEW.id, 5) || '_' || substr(w.id, 5), NEW.workspace_id, w.id, NEW.id
    FROM lf.webhook_endpoints w
    WHERE w.workspace_id = NEW.workspace_id AND w.enabled
      AND (cardinality(w.event_types) = 0 OR NEW.type = ANY (w.event_types));
    RETURN NULL;
END $$;
CREATE TRIGGER events_enqueue_webhooks AFTER INSERT ON lf.events
    FOR EACH ROW EXECUTE FUNCTION lf.enqueue_webhooks();

-- Immutability guards.
CREATE FUNCTION lf.forbid_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% on %.% is not allowed: rows are append-only', TG_OP, TG_TABLE_SCHEMA, TG_TABLE_NAME
        USING ERRCODE = 'integrity_constraint_violation';
END $$;
CREATE TRIGGER entries_append_only BEFORE UPDATE OR DELETE ON lf.entries
    FOR EACH ROW EXECUTE FUNCTION lf.forbid_change();
CREATE TRIGGER captures_append_only BEFORE UPDATE OR DELETE ON lf.captures
    FOR EACH ROW EXECUTE FUNCTION lf.forbid_change();
CREATE TRIGGER checkpoints_append_only BEFORE UPDATE OR DELETE ON lf.checkpoints
    FOR EACH ROW EXECUTE FUNCTION lf.forbid_change();
CREATE TRIGGER events_no_delete BEFORE DELETE ON lf.events
    FOR EACH ROW EXECUTE FUNCTION lf.forbid_change();

CREATE FUNCTION lf.guard_event_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF OLD.seq IS NOT NULL
       OR (NEW.id, NEW.workspace_id, NEW.type, NEW.subject_type, NEW.subject_id, NEW.actor_id, NEW.payload::text, NEW.occurred_at, NEW.pos)
          IS DISTINCT FROM
          (OLD.id, OLD.workspace_id, OLD.type, OLD.subject_type, OLD.subject_id, OLD.actor_id, OLD.payload::text, OLD.occurred_at, OLD.pos)
    THEN
        RAISE EXCEPTION 'events may only be sealed once and never edited'
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER events_seal_only BEFORE UPDATE ON lf.events
    FOR EACH ROW EXECUTE FUNCTION lf.guard_event_update();

CREATE FUNCTION lf.guard_transfer_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (NEW.id, NEW.workspace_id, NEW.reference, NEW.fingerprint, NEW.kind, NEW.mode, NEW.reverses_id, NEW.initiated_by, NEW.intent, NEW.intent_hash, NEW.created_at)
       IS DISTINCT FROM
       (OLD.id, OLD.workspace_id, OLD.reference, OLD.fingerprint, OLD.kind, OLD.mode, OLD.reverses_id, OLD.initiated_by, OLD.intent, OLD.intent_hash, OLD.created_at)
       OR (OLD.status IN ('released','rejected','expired','failed') AND NEW.status <> OLD.status)
       OR (OLD.status = 'posted' AND NEW.status <> 'posted')
    THEN
        RAISE EXCEPTION 'transfer % is immutable in this field or state', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER transfers_guard BEFORE UPDATE ON lf.transfers
    FOR EACH ROW EXECUTE FUNCTION lf.guard_transfer_update();
CREATE TRIGGER transfers_no_delete BEFORE DELETE ON lf.transfers
    FOR EACH ROW EXECUTE FUNCTION lf.forbid_change();

CREATE FUNCTION lf.guard_principal_update() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF (NEW.id, NEW.workspace_id, NEW.kind, NEW.parent_id, NEW.root_id, NEW.depth)
       IS DISTINCT FROM (OLD.id, OLD.workspace_id, OLD.kind, OLD.parent_id, OLD.root_id, OLD.depth)
       OR (OLD.status = 'revoked' AND NEW.status <> 'revoked')
    THEN
        RAISE EXCEPTION 'principal % ancestry and revocation are immutable', OLD.id
            USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER principals_guard BEFORE UPDATE ON lf.principals
    FOR EACH ROW EXECUTE FUNCTION lf.guard_principal_update();

-- Tenant isolation. Request transactions run as lf_tenant with lf.workspace_id set,
-- so a query that forgets its workspace filter still cannot see another tenant.
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'lf_tenant') THEN
        CREATE ROLE lf_tenant NOLOGIN NOBYPASSRLS;
    END IF;
    EXECUTE format('GRANT lf_tenant TO %I', current_user);
END $$;
GRANT USAGE ON SCHEMA lf TO lf_tenant;
GRANT SELECT, INSERT, UPDATE ON ALL TABLES IN SCHEMA lf TO lf_tenant;
GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA lf TO lf_tenant;
GRANT DELETE ON lf.policies TO lf_tenant;
REVOKE INSERT ON lf.workspaces FROM lf_tenant;
REVOKE UPDATE ON lf.entries, lf.captures, lf.checkpoints, lf.chain_heads, lf.sealing_stops FROM lf_tenant;
REVOKE INSERT ON lf.checkpoints, lf.chain_heads, lf.sealing_stops FROM lf_tenant;
-- Only the sealer, which does not run as lf_tenant, may set seq, prev_hash and hash.
REVOKE INSERT, UPDATE ON lf.events FROM lf_tenant;
GRANT INSERT (id, workspace_id, type, subject_type, subject_id, actor_id, payload, occurred_at) ON lf.events TO lf_tenant;

DO $$
DECLARE t text;
BEGIN
    FOR t IN SELECT tablename FROM pg_tables WHERE schemaname = 'lf' LOOP
        EXECUTE format('ALTER TABLE lf.%I ENABLE ROW LEVEL SECURITY', t);
        EXECUTE format(
            'CREATE POLICY tenant_isolation ON lf.%I TO lf_tenant USING (%I = current_setting(''lf.workspace_id'', true)) WITH CHECK (%I = current_setting(''lf.workspace_id'', true))',
            t,
            CASE WHEN t = 'workspaces' THEN 'id' ELSE 'workspace_id' END,
            CASE WHEN t = 'workspaces' THEN 'id' ELSE 'workspace_id' END);
    END LOOP;
END $$;
