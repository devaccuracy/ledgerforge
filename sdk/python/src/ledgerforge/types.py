"""Wire types of the LedgerForge v2 API. Requests and responses are plain dictionaries."""

from __future__ import annotations

from typing import Any, Generic, Literal, NotRequired, TypedDict, TypeVar

Amount = str  # minor units: with scale 2, "1250" is 12.50
Time = str  # RFC 3339
Metadata = dict[str, Any]

Scope = Literal[
    "*", "ledger:read", "ledger:write", "transfers:read", "transfers:write", "agents:read",
    "agents:delegate", "agents:manage", "approvals:read", "approvals:decide", "audit:read",
    "webhooks:manage",
]
AccountKind = Literal["asset", "liability", "equity", "revenue", "expense"]
AccountStatus = Literal["open", "frozen", "closed"]
TransferStatus = Literal[
    "scheduled", "awaiting_approval", "held", "posted", "released", "rejected", "expired", "failed",
]
TransferMode = Literal["post", "hold"]
Decision = Literal["allowed", "approval_required", "denied"]
PrincipalKind = Literal["agent", "service", "human"]
ApprovalStatus = Literal["pending", "approved", "rejected", "expired", "canceled"]

T = TypeVar("T")


class Page(TypedDict, Generic[T]):
    data: list[T]
    next_cursor: str


class Ledger(TypedDict):
    id: str
    name: str
    description: str
    metadata: Metadata
    created_at: Time


class CreateLedger(TypedDict):
    name: str
    description: NotRequired[str]
    metadata: NotRequired[Metadata]


class Balances(TypedDict):
    posted_debits: Amount
    posted_credits: Amount
    held_debits: Amount
    held_credits: Amount
    balance: Amount
    available: Amount


class Account(TypedDict):
    id: str
    ledger_id: str
    asset: str
    name: str
    code: NotRequired[str]
    kind: AccountKind
    status: AccountStatus
    floor: Amount | None
    balances: Balances
    version: int
    metadata: Metadata
    created_at: Time
    updated_at: Time


class CreateAccount(TypedDict):
    ledger_id: str
    asset: str
    name: str
    code: NotRequired[str]
    kind: NotRequired[AccountKind]
    floor: NotRequired[Amount]
    unbounded: NotRequired[bool]
    metadata: NotRequired[Metadata]


class UpdateAccount(TypedDict):
    name: NotRequired[str]
    status: NotRequired[AccountStatus]
    floor: NotRequired[Amount]
    unbounded: NotRequired[bool]
    metadata: NotRequired[Metadata]


class Entry(TypedDict):
    id: int
    transfer_id: str
    leg_no: int
    account_id: str
    bucket: Literal["posted", "held"]
    side: Literal["debit", "credit"]
    amount: Amount
    effective_at: Time
    created_at: Time


class Intent(TypedDict):
    """Stated by the agent, not verified."""

    rationale: NotRequired[str]
    task_id: NotRequired[str]
    trace_id: NotRequired[str]


class LegInput(TypedDict):
    source: str
    destination: str
    asset: str
    amount: Amount


class Leg(LegInput):
    captured: Amount
    released: Amount
    reversed: Amount


class Transfer(TypedDict):
    id: str
    reference: str
    kind: Literal["transfer", "reversal"]
    mode: TransferMode
    status: TransferStatus
    reverses_id: NotRequired[str]
    description: str
    legs: list[Leg]
    initiated_by: str
    admission_id: NotRequired[str]
    approval_id: NotRequired[str]
    intent: NotRequired[Intent]
    intent_hash: NotRequired[str]
    failure_code: NotRequired[str]
    effective_at: Time
    execute_at: NotRequired[Time]
    expires_at: NotRequired[Time]
    settled_at: NotRequired[Time]
    metadata: Metadata
    created_at: Time
    updated_at: Time


class CreateTransfer(TypedDict):
    """Give either legs, or source, destination, asset and amount."""

    reference: str
    description: NotRequired[str]
    mode: NotRequired[TransferMode]
    effective_at: NotRequired[Time]
    execute_at: NotRequired[Time]
    expires_at: NotRequired[Time]
    intent: NotRequired[Intent]
    metadata: NotRequired[Metadata]
    source: NotRequired[str]
    destination: NotRequired[str]
    asset: NotRequired[str]
    amount: NotRequired[Amount]
    legs: NotRequired[list[LegInput]]


class LegAmount(TypedDict):
    leg: int
    amount: Amount


class CaptureTransfer(TypedDict):
    """keep_open requires a reference, which is unique per transfer and makes the capture safe to repeat."""

    reference: NotRequired[str]
    legs: NotRequired[list[LegAmount]]
    keep_open: NotRequired[bool]


class ReverseTransfer(TypedDict):
    reference: str
    description: NotRequired[str]
    legs: NotRequired[list[LegAmount]]
    intent: NotRequired[Intent]
    metadata: NotRequired[Metadata]


class PolicyOutcome(TypedDict):
    decision: Decision | Literal["not_evaluated"]  # not_evaluated: the preview failed before policy was consulted
    code: NotRequired[str]  # an error code, or "approval_required"
    message: NotRequired[str]
    details: NotRequired[dict[str, Any]]


class AccountEffect(TypedDict):
    account_id: str
    asset: str
    before: Balances
    after: Balances


class Preview(TypedDict):
    would_succeed: bool
    status: NotRequired[TransferStatus]
    error: NotRequired[dict[str, Any]]
    policy: PolicyOutcome
    effects: list[AccountEffect] | None


class Principal(TypedDict):
    id: str
    kind: PrincipalKind
    name: str
    external_id: NotRequired[str]
    parent_id: NotRequired[str]
    root_id: str
    depth: int
    scopes: list[Scope]
    status: Literal["active", "frozen", "revoked"]
    frozen_by: NotRequired[str]
    frozen_reason: NotRequired[str]
    frozen_at: NotRequired[Time]
    metadata: Metadata
    created_at: Time


class CreateAgent(TypedDict):
    name: str
    kind: NotRequired[PrincipalKind]
    external_id: NotRequired[str]
    parent_id: NotRequired[str]
    scopes: NotRequired[list[Scope]]
    policy: NotRequired[PolicyDocument]
    metadata: NotRequired[Metadata]


class APIKey(TypedDict):
    id: str
    principal_id: str
    name: str
    hint: str
    secret: NotRequired[str]  # only in the response that creates the key
    expires_at: NotRequired[Time]
    revoked_at: NotRequired[Time]
    last_used_at: NotRequired[Time]
    created_at: Time


class CreateKey(TypedDict):
    name: str
    expires_at: NotRequired[Time]


class Rule(TypedDict):
    """Limits for one asset. A missing limit is unlimited; "0" is a real limit."""

    asset: str
    max_transfer: NotRequired[Amount]
    hourly_limit: NotRequired[Amount]
    daily_limit: NotRequired[Amount]
    lifetime_limit: NotRequired[Amount]
    max_transfers_per_hour: NotRequired[int]
    max_transfers_per_day: NotRequired[int]
    approval_above: NotRequired[Amount]
    approval_ttl_seconds: NotRequired[int]


class PolicyDocument(TypedDict):
    rules: list[Rule]
    deny_all: NotRequired[bool]
    source_accounts: NotRequired[list[str]]
    destination_accounts: NotRequired[list[str]]
    source_ledgers: NotRequired[list[str]]
    destination_ledgers: NotRequired[list[str]]
    require_intent: NotRequired[bool]


class PutPolicy(PolicyDocument):
    # The version the change is based on; 0 if no policy exists. Otherwise it is refused with version_conflict.
    expected_version: NotRequired[int]


class Policy(TypedDict):
    principal_id: str
    version: int
    document: PolicyDocument
    updated_by: str
    updated_at: Time


class BudgetWindow(TypedDict):
    principal_id: str
    asset: str
    window: Literal["hour", "day", "lifetime"]
    limit: NotRequired[Amount]
    used: Amount
    remaining: NotRequired[Amount]
    transfer_limit: NotRequired[int]
    transfers_used: int
    resets_at: NotRequired[Time]


class EffectivePolicy(TypedDict):
    principal_id: str
    unrestricted: bool
    document: PolicyDocument
    inherited_from: list[str]
    frozen: bool
    frozen_at_principal: NotRequired[str]
    budgets: list[BudgetWindow]


class Me(TypedDict):
    workspace_id: str
    operator: bool
    key_id: NotRequired[str]
    principal: Principal | None
    effective_policy: EffectivePolicy | None


class Approval(TypedDict):
    id: str
    transfer_id: str
    admission_id: str
    requested_by: str
    status: ApprovalStatus
    trigger: dict[str, Any]
    expires_at: NotRequired[Time]
    decided_by: NotRequired[str]
    decided_at: NotRequired[Time]
    decision_reason: NotRequired[str]
    created_at: Time
    transfer: NotRequired[Transfer]


class LedgerEvent(TypedDict):
    id: str
    type: str
    subject_type: str
    subject_id: str
    actor_id: str
    payload: Any
    occurred_at: Time
    seq: NotRequired[int]
    prev_hash: NotRequired[str]
    hash: NotRequired[str]


class Checkpoint(TypedDict):
    workspace_id: str
    from_seq: int
    to_seq: int
    merkle_root: str
    head_hash: str
    key_id: NotRequired[str]
    signature: NotRequired[str]
    created_at: Time


class ProofStep(TypedDict):
    side: Literal["left", "right"]
    hash: str


class Receipt(TypedDict):
    version: str
    workspace_id: str
    event: LedgerEvent
    event_payload: str  # the exact text that was hashed
    proof: list[ProofStep]
    checkpoint: Checkpoint


class WebhookEvent(TypedDict):
    id: str
    type: str
    subject_id: str
    actor_id: str
    occurred_at: Time
    data: Any


class ListParams(TypedDict, total=False):
    limit: int
    cursor: str


class AccountFilter(ListParams, total=False):
    ledger_id: str
    asset: str
    code: str
    search: str


class TransferFilter(ListParams, total=False):
    status: TransferStatus
    account_id: str
    initiated_by: str
    search: str
    since: Time
    until: Time


class AgentFilter(ListParams, total=False):
    kind: PrincipalKind
    parent_id: str
    root_id: str


class ApprovalFilter(ListParams, total=False):
    status: ApprovalStatus
    requested_by: str


class EventFilter(ListParams, total=False):
    type: str
    subject_id: str
    actor_id: str
