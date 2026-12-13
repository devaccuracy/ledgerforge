-- Copyright 2026 LedgerForge Contributors.
--
-- Licensed under the Apache License, Version 2.0 (the "License");
-- you may not use this file except in compliance with the License.
-- You may obtain a copy of the License at
--
--     http://www.apache.org/licenses/LICENSE-2.0
--
-- Unless required by applicable law or agreed to in writing, software
-- distributed under the License is distributed on an "AS IS" BASIS,
-- WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
-- See the License for the specific language governing permissions and
-- limitations under the License.

-- +migrate Up
ALTER TABLE ledgerforge.key_policies ADD COLUMN frozen BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE ledgerforge.key_policies ADD COLUMN frozen_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE ledgerforge.key_policies ADD COLUMN frozen_by TEXT NOT NULL DEFAULT '';
ALTER TABLE ledgerforge.key_policies ADD COLUMN frozen_at TIMESTAMPTZ;

ALTER TABLE ledgerforge.policy_rules ADD COLUMN hourly_limit NUMERIC CHECK (hourly_limit >= 0 AND hourly_limit = trunc(hourly_limit));
ALTER TABLE ledgerforge.policy_rules ADD COLUMN lifetime_limit NUMERIC CHECK (lifetime_limit >= 0 AND lifetime_limit = trunc(lifetime_limit));
ALTER TABLE ledgerforge.policy_rules ADD COLUMN max_txns_per_hour INT CHECK (max_txns_per_hour >= 0);
ALTER TABLE ledgerforge.policy_rules ADD COLUMN max_txns_per_day INT CHECK (max_txns_per_day >= 0);
ALTER TABLE ledgerforge.policy_rules ADD COLUMN approval_ttl_seconds INT CHECK (approval_ttl_seconds > 0);

ALTER TABLE ledgerforge.policy_usage ADD COLUMN txn_count INT NOT NULL DEFAULT 0 CHECK (txn_count >= 0);

CREATE TABLE ledgerforge.policy_usage_hourly (
 api_key_id TEXT NOT NULL,
 currency TEXT NOT NULL,
 precision NUMERIC NOT NULL,
 hour_bucket TIMESTAMPTZ NOT NULL,
 used NUMERIC NOT NULL DEFAULT 0 CHECK (used >= 0 AND used = trunc(used)),
 txn_count INT NOT NULL DEFAULT 0 CHECK (txn_count >= 0),
 PRIMARY KEY (api_key_id, currency, precision, hour_bucket)
);

CREATE TABLE ledgerforge.policy_usage_lifetime (
 api_key_id TEXT NOT NULL,
 currency TEXT NOT NULL,
 precision NUMERIC NOT NULL,
 used NUMERIC NOT NULL DEFAULT 0 CHECK (used >= 0 AND used = trunc(used)),
 txn_count INT NOT NULL DEFAULT 0 CHECK (txn_count >= 0),
 PRIMARY KEY (api_key_id, currency, precision)
);

ALTER TABLE ledgerforge.policy_admissions ADD COLUMN rationale TEXT NOT NULL DEFAULT '';
ALTER TABLE ledgerforge.policy_admissions ADD COLUMN task_id TEXT NOT NULL DEFAULT '';
ALTER TABLE ledgerforge.policy_admissions ADD COLUMN trace_id TEXT NOT NULL DEFAULT '';
ALTER TABLE ledgerforge.policy_admissions ADD COLUMN intent_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE ledgerforge.policy_admissions ADD COLUMN decision_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE ledgerforge.policy_admissions ADD COLUMN expires_at TIMESTAMPTZ;

ALTER TABLE ledgerforge.policy_admission_budgets ADD COLUMN hour_bucket TIMESTAMPTZ;

-- +migrate StatementBegin
CREATE OR REPLACE FUNCTION ledgerforge.release_policy_budgets(target_admission TEXT, target_currency TEXT, target_precision NUMERIC, delta NUMERIC) RETURNS VOID AS $$
DECLARE budget RECORD;
BEGIN
 FOR budget IN SELECT * FROM ledgerforge.policy_admission_budgets
  WHERE admission_id=target_admission AND currency=target_currency AND precision=target_precision ORDER BY api_key_id
 LOOP
  PERFORM 1 FROM ledgerforge.policy_usage WHERE api_key_id=budget.api_key_id AND currency=budget.currency
   AND precision=budget.precision AND day=budget.day FOR UPDATE;
  UPDATE ledgerforge.policy_usage SET used=GREATEST(0, used-delta) WHERE api_key_id=budget.api_key_id AND currency=budget.currency
   AND precision=budget.precision AND day=budget.day;

  IF budget.hour_bucket IS NOT NULL THEN
   PERFORM 1 FROM ledgerforge.policy_usage_hourly WHERE api_key_id=budget.api_key_id AND currency=budget.currency
    AND precision=budget.precision AND hour_bucket=budget.hour_bucket FOR UPDATE;
   UPDATE ledgerforge.policy_usage_hourly SET used=GREATEST(0, used-delta) WHERE api_key_id=budget.api_key_id AND currency=budget.currency
    AND precision=budget.precision AND hour_bucket=budget.hour_bucket;
  END IF;

  PERFORM 1 FROM ledgerforge.policy_usage_lifetime WHERE api_key_id=budget.api_key_id AND currency=budget.currency
   AND precision=budget.precision FOR UPDATE;
  UPDATE ledgerforge.policy_usage_lifetime SET used=GREATEST(0, used-delta) WHERE api_key_id=budget.api_key_id AND currency=budget.currency
   AND precision=budget.precision;
 END LOOP;
END;
$$ LANGUAGE plpgsql;
-- +migrate StatementEnd

ALTER TABLE ledgerforge.transactions DROP CONSTRAINT IF EXISTS transaction_chain_complete;
ALTER TABLE ledgerforge.transactions ADD CONSTRAINT transaction_chain_complete CHECK (
    (chain_seq IS NULL AND chain_prev_hash IS NULL AND chain_hash IS NULL AND chain_version IS NULL)
    OR (chain_seq IS NOT NULL AND chain_seq > 0 AND COALESCE(chain_version, 1) IN (1, 2, 3, 4)
        AND chain_prev_hash IS NOT NULL AND chain_prev_hash ~ '^[0-9a-f]{64}$'
        AND chain_hash IS NOT NULL AND chain_hash ~ '^[0-9a-f]{64}$')
) NOT VALID;

-- +migrate Down
ALTER TABLE ledgerforge.transactions DROP CONSTRAINT IF EXISTS transaction_chain_complete;
ALTER TABLE ledgerforge.transactions ADD CONSTRAINT transaction_chain_complete CHECK (
    (chain_seq IS NULL AND chain_prev_hash IS NULL AND chain_hash IS NULL AND chain_version IS NULL)
    OR (chain_seq IS NOT NULL AND chain_seq > 0 AND COALESCE(chain_version, 1) IN (1, 2, 3)
        AND chain_prev_hash IS NOT NULL AND chain_prev_hash ~ '^[0-9a-f]{64}$'
        AND chain_hash IS NOT NULL AND chain_hash ~ '^[0-9a-f]{64}$')
) NOT VALID;

-- +migrate StatementBegin
CREATE OR REPLACE FUNCTION ledgerforge.release_policy_budgets(target_admission TEXT, target_currency TEXT, target_precision NUMERIC, delta NUMERIC) RETURNS VOID AS $$
DECLARE budget RECORD;
BEGIN
 FOR budget IN SELECT * FROM ledgerforge.policy_admission_budgets
  WHERE admission_id=target_admission AND currency=target_currency AND precision=target_precision ORDER BY api_key_id
 LOOP
  PERFORM 1 FROM ledgerforge.policy_usage WHERE api_key_id=budget.api_key_id AND currency=budget.currency
   AND precision=budget.precision AND day=budget.day FOR UPDATE;
  UPDATE ledgerforge.policy_usage SET used=used-delta WHERE api_key_id=budget.api_key_id AND currency=budget.currency
   AND precision=budget.precision AND day=budget.day;
 END LOOP;
END;
$$ LANGUAGE plpgsql;
-- +migrate StatementEnd

ALTER TABLE ledgerforge.policy_admission_budgets DROP COLUMN hour_bucket;
ALTER TABLE ledgerforge.policy_admissions DROP COLUMN expires_at;
ALTER TABLE ledgerforge.policy_admissions DROP COLUMN decision_reason;
ALTER TABLE ledgerforge.policy_admissions DROP COLUMN intent_hash;
ALTER TABLE ledgerforge.policy_admissions DROP COLUMN trace_id;
ALTER TABLE ledgerforge.policy_admissions DROP COLUMN task_id;
ALTER TABLE ledgerforge.policy_admissions DROP COLUMN rationale;
DROP TABLE ledgerforge.policy_usage_lifetime;
DROP TABLE ledgerforge.policy_usage_hourly;
ALTER TABLE ledgerforge.policy_usage DROP COLUMN txn_count;
ALTER TABLE ledgerforge.policy_rules DROP COLUMN approval_ttl_seconds;
ALTER TABLE ledgerforge.policy_rules DROP COLUMN max_txns_per_day;
ALTER TABLE ledgerforge.policy_rules DROP COLUMN max_txns_per_hour;
ALTER TABLE ledgerforge.policy_rules DROP COLUMN lifetime_limit;
ALTER TABLE ledgerforge.policy_rules DROP COLUMN hourly_limit;
ALTER TABLE ledgerforge.key_policies DROP COLUMN frozen_at;
ALTER TABLE ledgerforge.key_policies DROP COLUMN frozen_by;
ALTER TABLE ledgerforge.key_policies DROP COLUMN frozen_reason;
ALTER TABLE ledgerforge.key_policies DROP COLUMN frozen;
