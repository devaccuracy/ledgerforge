/** Minor units as a decimal string: with scale 2, "1250" is 12.50. */
export type Amount = string;
/** RFC 3339 time. */
export type Time = string;
export type Metadata = Record<string, unknown>;

export type Scope =
  | "*" | "ledger:read" | "ledger:write" | "transfers:read" | "transfers:write"
  | "agents:read" | "agents:delegate" | "agents:manage" | "approvals:read" | "approvals:decide"
  | "audit:read" | "webhooks:manage";

export type ErrorCode =
  | "invalid_request" | "unauthenticated" | "forbidden" | "not_found" | "conflict" | "rate_limited"
  | "payload_too_large" | "internal" | "unavailable" | "insufficient_funds" | "asset_mismatch"
  | "account_not_open" | "reference_conflict" | "version_conflict" | "invalid_state" | "capture_exceeds_hold"
  | "reversal_exceeds_posted" | "policy_denied" | "policy_frozen" | "policy_workspace_halted"
  | "policy_asset_not_allowed" | "policy_account_not_allowed" | "policy_intent_required"
  | "policy_max_transfer_exceeded" | "policy_hourly_limit_exceeded" | "policy_daily_limit_exceeded"
  | "policy_lifetime_limit_exceeded" | "policy_velocity_exceeded" | "policy_approval_pending"
  | "policy_self_approval" | "policy_exceeds_parent" | "scope_exceeds_parent"
  | (string & {}); // newer servers may add codes

export interface Page<T> { data: T[]; next_cursor: string }
export interface ListParams { limit?: number; cursor?: string }

export interface Ledger { id: string; name: string; description: string; metadata: Metadata; created_at: Time }
export interface CreateLedger { name: string; description?: string; metadata?: Metadata }

export type AccountKind = "asset" | "liability" | "equity" | "revenue" | "expense";
export type AccountStatus = "open" | "frozen" | "closed";
export interface Balances {
  posted_debits: Amount; posted_credits: Amount; held_debits: Amount; held_credits: Amount;
  balance: Amount; available: Amount;
}
export interface Account {
  id: string; ledger_id: string; asset: string; name: string; code?: string; kind: AccountKind;
  status: AccountStatus;
  /** Lowest `available` a debit may leave; null means unbounded. */
  floor: Amount | null;
  balances: Balances; version: number; metadata: Metadata; created_at: Time; updated_at: Time;
}
export interface CreateAccount {
  ledger_id: string; asset: string; name: string; code?: string; kind?: AccountKind;
  floor?: Amount; unbounded?: boolean; metadata?: Metadata;
}
export interface UpdateAccount {
  name?: string; status?: AccountStatus; floor?: Amount; unbounded?: boolean; metadata?: Metadata;
}
export interface AccountFilter extends ListParams { ledger_id?: string; asset?: string; code?: string; search?: string }
export interface Entry {
  id: number; transfer_id: string; leg_no: number; account_id: string; bucket: "posted" | "held";
  side: "debit" | "credit"; amount: Amount; effective_at: Time; created_at: Time;
}

export type TransferStatus =
  | "scheduled" | "awaiting_approval" | "held" | "posted" | "released" | "rejected" | "expired" | "failed";
export type TransferMode = "post" | "hold";
/** Stated by the agent, not verified. */
export interface Intent { rationale?: string; task_id?: string; trace_id?: string }
export interface LegInput { source: string; destination: string; asset: string; amount: Amount }
export interface Leg extends LegInput { captured: Amount; released: Amount; reversed: Amount }
export interface Transfer {
  id: string; reference: string; kind: "transfer" | "reversal"; mode: TransferMode; status: TransferStatus;
  reverses_id?: string; description: string; legs: Leg[]; initiated_by: string; admission_id?: string;
  approval_id?: string; intent?: Intent; intent_hash?: string; failure_code?: string; effective_at: Time;
  execute_at?: Time; expires_at?: Time; settled_at?: Time; metadata: Metadata; created_at: Time; updated_at: Time;
}
interface TransferOptions {
  /** Your unique name for the transfer. It makes creation safe to retry. */
  reference: string;
  description?: string; mode?: TransferMode; effective_at?: Time; execute_at?: Time; expires_at?: Time;
  intent?: Intent; metadata?: Metadata;
}
/** One movement, or several legs that succeed or fail together. */
export type CreateTransfer = TransferOptions & (
  | (LegInput & { legs?: never })
  | { legs: LegInput[]; source?: never; destination?: never; asset?: never; amount?: never }
);
export type HoldTransfer = CreateTransfer & { mode?: "hold" };
export interface LegAmount { leg: number; amount: Amount }
/** `keep_open` requires a `reference`, which is unique per transfer and makes the capture safe to repeat. */
export type CaptureTransfer =
  | { reference?: string; legs?: LegAmount[]; keep_open?: false }
  | { reference: string; legs?: LegAmount[]; keep_open: boolean };
export interface ReverseTransfer {
  reference: string; description?: string; legs?: LegAmount[]; intent?: Intent; metadata?: Metadata;
}
export interface TransferFilter extends ListParams {
  status?: TransferStatus; account_id?: string; initiated_by?: string; search?: string; since?: Time; until?: Time;
}
export type Decision = "allowed" | "approval_required" | "denied";
/** `not_evaluated`: the preview failed before policy was consulted. `code` is "approval_required" with that decision. */
export interface PolicyOutcome { decision: Decision | "not_evaluated"; code?: ErrorCode | "approval_required"; message?: string; details?: Record<string, unknown> }
export interface AccountEffect { account_id: string; asset: string; before: Balances; after: Balances }
export interface Preview {
  would_succeed: boolean; status?: TransferStatus;
  error?: { code: ErrorCode; message: string; details?: Record<string, unknown> };
  policy: PolicyOutcome; effects: AccountEffect[] | null;
}

export type PrincipalKind = "agent" | "service" | "human";
export interface Principal {
  id: string; kind: PrincipalKind; name: string; external_id?: string; parent_id?: string; root_id: string;
  depth: number; scopes: Scope[]; status: "active" | "frozen" | "revoked"; frozen_by?: string;
  frozen_reason?: string; frozen_at?: Time; metadata: Metadata; created_at: Time;
}
export interface CreateAgent {
  name: string; kind?: PrincipalKind; external_id?: string; parent_id?: string; scopes?: Scope[];
  policy?: PolicyDocument; metadata?: Metadata;
}
export interface AgentFilter extends ListParams { kind?: PrincipalKind; parent_id?: string; root_id?: string }
export interface APIKey {
  id: string; principal_id: string; name: string; hint: string;
  /** Only in the response that creates the key. */
  secret?: string;
  expires_at?: Time; revoked_at?: Time; last_used_at?: Time; created_at: Time;
}
export interface CreateKey { name: string; expires_at?: Time }

/** Limits for one asset. A missing limit is unlimited; "0" is a real limit. */
export interface Rule {
  asset: string; max_transfer?: Amount; hourly_limit?: Amount; daily_limit?: Amount; lifetime_limit?: Amount;
  max_transfers_per_hour?: number; max_transfers_per_day?: number; approval_above?: Amount; approval_ttl_seconds?: number;
}
export interface PolicyDocument {
  rules: Rule[]; deny_all?: boolean; source_accounts?: string[]; destination_accounts?: string[];
  source_ledgers?: string[]; destination_ledgers?: string[]; require_intent?: boolean;
}
/** The version a change is based on; 0 if no policy exists. Otherwise it is refused with `version_conflict`. */
export interface PolicyVersion { expected_version?: number }
export interface PutPolicy extends PolicyDocument, PolicyVersion {}
export interface Policy { principal_id: string; version: number; document: PolicyDocument; updated_by: string; updated_at: Time }
export interface BudgetWindow {
  principal_id: string; asset: string; window: "hour" | "day" | "lifetime"; limit?: Amount; used: Amount;
  remaining?: Amount; transfer_limit?: number; transfers_used: number; resets_at?: Time;
}
export interface EffectivePolicy {
  principal_id: string; unrestricted: boolean; document: PolicyDocument; inherited_from: string[]; frozen: boolean;
  frozen_at_principal?: string; budgets: BudgetWindow[];
}
export interface Me {
  workspace_id: string; operator: boolean; key_id?: string; principal: Principal | null; effective_policy: EffectivePolicy | null;
}

export type ApprovalStatus = "pending" | "approved" | "rejected" | "expired" | "canceled";
export interface Approval {
  id: string; transfer_id: string; admission_id: string; requested_by: string; status: ApprovalStatus;
  trigger: Record<string, unknown>; expires_at?: Time; decided_by?: string; decided_at?: Time;
  decision_reason?: string; created_at: Time; transfer?: Transfer;
}
export interface ApprovalFilter extends ListParams { status?: ApprovalStatus; requested_by?: string }

export interface LedgerEvent {
  id: string; type: string; subject_type: string; subject_id: string; actor_id: string; payload: unknown;
  occurred_at: Time; seq?: number; prev_hash?: string; hash?: string;
}
export interface EventFilter extends ListParams { type?: string; subject_id?: string; actor_id?: string }
export interface Checkpoint {
  workspace_id: string; from_seq: number; to_seq: number; merkle_root: string; head_hash: string;
  key_id?: string; signature?: string; created_at: Time;
}
export interface Receipt {
  version: string; workspace_id: string; event: LedgerEvent;
  /** The exact bytes that were hashed; `event.payload` may have been reformatted. */
  event_payload: string;
  proof: { side: "left" | "right"; hash: string }[]; checkpoint: Checkpoint;
}
export interface WebhookEvent { id: string; type: string; subject_id: string; actor_id: string; occurred_at: Time; data: unknown }
