/*
Copyright 2026 LedgerForge Contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/devaccuracy/ledgerforge"
	"github.com/devaccuracy/ledgerforge/internal/filter"
	"github.com/devaccuracy/ledgerforge/internal/policy"
	"github.com/devaccuracy/ledgerforge/model"
)

const (
	maxFilterConditions = 20
	maxFilterValueItems = 100
	auditVerifyTimeout  = 30 * time.Second
)

type previewService interface {
	PreviewTransaction(context.Context, *model.Transaction) (*model.TransactionPreview, error)
	PreviewRefund(context.Context, string) (*model.TransactionPreview, error)
	PreviewBulkTransactions(context.Context, *model.BulkTransactionRequest) (*model.BulkTransactionPreview, error)
}

type filterService interface {
	GetAllTransactionsWithFilterAndOptions(context.Context, *filter.QueryFilterSet, *filter.QueryOptions, int, int) ([]model.Transaction, *int64, error)
	GetAllBalancesWithFilterAndOptions(context.Context, *filter.QueryFilterSet, *filter.QueryOptions, int, int) ([]model.Balance, *int64, error)
}

type auditStateService interface {
	GetChainState(context.Context) (*model.ChainState, error)
}

type auditVerifyService interface {
	VerifyChain(context.Context, func(int64)) (ledgerforge.ChainVerifyResult, error)
}

type previewTransferInput struct {
	SourceBalanceID      string         `json:"source_balance_id" jsonschema:"source balance ID"`
	DestinationBalanceID string         `json:"destination_balance_id" jsonschema:"destination balance ID"`
	AmountMinor          string         `json:"amount_minor" jsonschema:"positive integer amount in minor units; never use a floating-point amount"`
	Currency             string         `json:"currency" jsonschema:"ISO currency code"`
	CurrencyMultiplier   float64        `json:"currency_multiplier" jsonschema:"minor-unit multiplier, such as 100 for cents"`
	Reference            string         `json:"reference,omitempty" jsonschema:"optional idempotency reference to include in the dry-run projection"`
	Description          string         `json:"description,omitempty" jsonschema:"optional transfer description"`
	AllowOverdraft       bool           `json:"allow_overdraft,omitempty" jsonschema:"allow the source balance to overdraw"`
	Inflight             bool           `json:"inflight,omitempty" jsonschema:"project as an inflight reservation"`
	ProcessImmediately   bool           `json:"process_immediately,omitempty" jsonschema:"project synchronous processing"`
	EffectiveDate        *time.Time     `json:"effective_date,omitempty" jsonschema:"optional RFC3339 effective date"`
	ScheduledFor         *time.Time     `json:"scheduled_for,omitempty" jsonschema:"optional RFC3339 future processing time"`
	Metadata             map[string]any `json:"metadata,omitempty" jsonschema:"optional transfer metadata"`
}

type previewRefundInput struct {
	TransactionID string `json:"transaction_id" jsonschema:"applied transaction ID to preview refunding"`
}

type previewBulkTransfersInput struct {
	Transfers          []bulkTransferItem `json:"transfers" jsonschema:"one to 100 exact-amount transfers to dry-run"`
	Inflight           bool               `json:"inflight,omitempty" jsonschema:"project all transfers as inflight"`
	Atomic             bool               `json:"atomic,omitempty" jsonschema:"project atomic batch rollback behavior"`
	ProcessImmediately bool               `json:"process_immediately,omitempty" jsonschema:"project sequential cumulative application (skip_queue)"`
}

type filterConditionInput struct {
	Field    string `json:"field" jsonschema:"field name to filter on, such as status, currency, reference, source, destination, or created_at"`
	Operator string `json:"operator" jsonschema:"filter operator: eq, ne, gt, gte, lt, lte, in, between, like, ilike, isnull, or isnotnull"`
	Value    any    `json:"value,omitempty" jsonschema:"single comparison value for operators other than in, between, isnull, and isnotnull"`
	Values   []any  `json:"values,omitempty" jsonschema:"list of values for in or two-element bounds for between"`
}

type filterQueryInput struct {
	Filters         []filterConditionInput `json:"filters,omitempty" jsonschema:"structured filter conditions"`
	LogicalOperator string                 `json:"logical_operator,omitempty" jsonschema:"how multiple filters combine: and (default) or or"`
	SortBy          string                 `json:"sort_by,omitempty" jsonschema:"optional field to sort by"`
	SortOrder       string                 `json:"sort_order,omitempty" jsonschema:"sort direction: asc or desc (default desc)"`
	IncludeCount    bool                   `json:"include_count,omitempty" jsonschema:"include total matching record count"`
	Limit           int                    `json:"limit,omitempty" jsonschema:"maximum number of records to return; defaults to 20 and is capped at 100"`
	Offset          int                    `json:"offset,omitempty" jsonschema:"zero-based number of records to skip; defaults to 0"`
}

type getAuditStatusInput struct {
	Verify bool `json:"verify,omitempty" jsonschema:"when true, run full snapshot verification of the transaction hash chain"`
}

func (s *Server) registerExtraReadTools() {
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true, Title: "LedgerForge read"}
	mcp.AddTool(s.protocol, &mcp.Tool{
		Name:        "ledgerforge_preview_transfer",
		Description: "Dry-run an exact minor-unit transfer to inspect projected balances and spending-policy evaluation without changing ledger state.",
		Annotations: readOnly,
	}, identityWrap(s, "transactions", "read", s.previewTransfer))
	mcp.AddTool(s.protocol, &mcp.Tool{
		Name:        "ledgerforge_preview_refund",
		Description: "Dry-run a compensating refund for a transaction ID to inspect projected balances and policy evaluation without changing ledger state.",
		Annotations: readOnly,
	}, identityWrap(s, "transactions", "read", s.previewRefund))
	mcp.AddTool(s.protocol, &mcp.Tool{
		Name:        "ledgerforge_preview_bulk_transfers",
		Description: "Dry-run up to 100 exact-amount transfers to inspect projected balances and aggregate policy evaluation without changing ledger state.",
		Annotations: readOnly,
	}, identityWrap(s, "transactions", "read", s.previewBulkTransfers))
	mcp.AddTool(s.protocol, &mcp.Tool{
		Name:        "ledgerforge_filter_transactions",
		Description: "Query transactions using structured filters, sorting, and bounded pagination.",
		Annotations: readOnly,
	}, identityWrap(s, "transactions", "read", s.filterTransactions))
	mcp.AddTool(s.protocol, &mcp.Tool{
		Name:        "ledgerforge_filter_balances",
		Description: "Query balances using structured filters, sorting, and bounded pagination.",
		Annotations: readOnly,
	}, identityWrap(s, "balances", "read", s.filterBalances))
	mcp.AddTool(s.protocol, &mcp.Tool{
		Name:        "ledgerforge_get_audit_status",
		Description: "Retrieve cryptographic hash-chain audit state (last_seq, head_hash, genesis_hash, updated_at) and optionally verify the chain snapshot.",
		Annotations: readOnly,
	}, identityWrap(s, "ledgers", "read", s.getAuditStatus))
}

func (s *Server) previewTransfer(ctx context.Context, _ *mcp.CallToolRequest, input previewTransferInput) (map[string]any, error) {
	ctx, err := s.identityContext(ctx, "balances", "read")
	if err != nil {
		return nil, err
	}
	service, ok := s.service.(previewService)
	if !ok {
		return nil, fmt.Errorf("preview service unavailable")
	}
	transaction, err := transactionFromPreviewTransfer(input)
	if err != nil {
		return nil, err
	}
	preview, err := service.PreviewTransaction(ctx, transaction)
	if err != nil {
		return nil, err
	}
	return map[string]any{"preview": preview}, nil
}

func (s *Server) previewRefund(ctx context.Context, _ *mcp.CallToolRequest, input previewRefundInput) (map[string]any, error) {
	ctx, err := s.identityContext(ctx, "balances", "read")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(input.TransactionID) == "" {
		return nil, fmt.Errorf("transaction_id is required")
	}
	service, ok := s.service.(previewService)
	if !ok {
		return nil, fmt.Errorf("preview service unavailable")
	}
	preview, err := service.PreviewRefund(ctx, input.TransactionID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"preview": preview}, nil
}

func (s *Server) previewBulkTransfers(ctx context.Context, _ *mcp.CallToolRequest, input previewBulkTransfersInput) (map[string]any, error) {
	ctx, err := s.identityContext(ctx, "balances", "read")
	if err != nil {
		return nil, err
	}
	if len(input.Transfers) == 0 || len(input.Transfers) > maxPageSize {
		return nil, fmt.Errorf("transfers must contain between one and %d items", maxPageSize)
	}
	service, ok := s.service.(previewService)
	if !ok {
		return nil, fmt.Errorf("preview service unavailable")
	}
	transactions := make([]*model.Transaction, 0, len(input.Transfers))
	for index, transfer := range input.Transfers {
		transaction, err := transactionFromBulkTransfer(transfer, input.Inflight, input.ProcessImmediately)
		if err != nil {
			return nil, fmt.Errorf("transfer %d: %w", index+1, err)
		}
		transactions = append(transactions, transaction)
	}
	preview, err := service.PreviewBulkTransactions(ctx, &model.BulkTransactionRequest{
		Transactions: transactions,
		Inflight:     input.Inflight,
		Atomic:       input.Atomic,
		SkipQueue:    input.ProcessImmediately,
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"preview":           preview,
		"transaction_count": len(transactions),
	}, nil
}

func (s *Server) filterTransactions(ctx context.Context, _ *mcp.CallToolRequest, input filterQueryInput) (map[string]any, error) {
	service, ok := s.service.(filterService)
	if !ok {
		return nil, fmt.Errorf("filter service unavailable")
	}
	filterSet, opts, limit, offset, err := buildFilterQuery(input, "transactions")
	if err != nil {
		return nil, err
	}
	transactions, count, err := service.GetAllTransactionsWithFilterAndOptions(ctx, filterSet, opts, limit, offset)
	if err != nil {
		return nil, err
	}
	result := map[string]any{
		"transactions":          transactions,
		"transaction_summaries": transactionSummaries(transactions),
		"limit":                 limit,
		"offset":                offset,
	}
	if count != nil {
		result["total_count"] = *count
	}
	return result, nil
}

func (s *Server) filterBalances(ctx context.Context, _ *mcp.CallToolRequest, input filterQueryInput) (map[string]any, error) {
	service, ok := s.service.(filterService)
	if !ok {
		return nil, fmt.Errorf("filter service unavailable")
	}
	filterSet, opts, limit, offset, err := buildFilterQuery(input, "balances")
	if err != nil {
		return nil, err
	}
	balances, count, err := service.GetAllBalancesWithFilterAndOptions(ctx, filterSet, opts, limit, offset)
	if err != nil {
		return nil, err
	}
	result := map[string]any{
		"balances":          balances,
		"balance_summaries": balanceSummaries(balances),
		"limit":             limit,
		"offset":            offset,
	}
	if count != nil {
		result["total_count"] = *count
	}
	return result, nil
}

func (s *Server) getAuditStatus(ctx context.Context, _ *mcp.CallToolRequest, input getAuditStatusInput) (map[string]any, error) {
	if input.Verify && s.requireAuth && !policy.FromContext(ctx).Master {
		return nil, fmt.Errorf("chain verification requires administrator authority")
	}
	stateSvc, hasState := s.service.(auditStateService)
	verifySvc, hasVerify := s.service.(auditVerifyService)
	if !hasState && !hasVerify {
		return nil, fmt.Errorf("audit service unavailable")
	}

	result := map[string]any{}
	if hasState {
		state, err := stateSvc.GetChainState(ctx)
		if err != nil {
			return nil, err
		}
		if state != nil {
			result["chain_key"] = state.ChainKey
			result["last_seq"] = state.LastSeq
			result["head_hash"] = state.HeadHash
			result["genesis_hash"] = state.GenesisHash
			result["genesis_at"] = state.GenesisAt
			result["updated_at"] = state.UpdatedAt
		}
	} else if !input.Verify {
		return nil, fmt.Errorf("audit chain state unavailable; set verify=true to run chain verification")
	}

	if input.Verify {
		if !hasVerify {
			return nil, fmt.Errorf("audit chain verification unavailable")
		}
		if s.verifySem != nil {
			select {
			case s.verifySem <- struct{}{}:
				defer func() { <-s.verifySem }()
			default:
				return nil, fmt.Errorf("chain verification is already in progress")
			}
		}
		verifyCtx, cancel := context.WithTimeout(ctx, auditVerifyTimeout)
		defer cancel()
		verification, err := verifySvc.VerifyChain(verifyCtx, nil)
		if err != nil {
			return nil, err
		}
		result["verification"] = verification
		if !hasState {
			result["last_seq"] = verification.LastSeq
			result["head_hash"] = verification.HeadHash
		}
	}

	return result, nil
}

func transactionFromPreviewTransfer(input previewTransferInput) (*model.Transaction, error) {
	if input.SourceBalanceID == "" || input.DestinationBalanceID == "" || input.Currency == "" {
		return nil, fmt.Errorf("source_balance_id, destination_balance_id, and currency are required")
	}
	if input.SourceBalanceID == input.DestinationBalanceID {
		return nil, fmt.Errorf("source_balance_id and destination_balance_id must differ")
	}
	if err := model.ValidatePrecision(input.CurrencyMultiplier); err != nil || input.CurrencyMultiplier < 1 {
		return nil, fmt.Errorf("currency_multiplier must be a finite positive integer")
	}
	amount, err := parsePositivePreciseAmount(input.AmountMinor, "amount_minor")
	if err != nil {
		return nil, err
	}
	return &model.Transaction{
		PreciseAmount:  amount,
		Precision:      input.CurrencyMultiplier,
		Source:         input.SourceBalanceID,
		Destination:    input.DestinationBalanceID,
		Reference:      input.Reference,
		Currency:       input.Currency,
		Description:    input.Description,
		AllowOverdraft: input.AllowOverdraft,
		Inflight:       input.Inflight,
		SkipQueue:      input.ProcessImmediately,
		MetaData:       input.Metadata,
		EffectiveDate:  input.EffectiveDate,
		ScheduledFor:   dereferenceTime(input.ScheduledFor),
	}, nil
}

func buildFilterQuery(input filterQueryInput, table string) (*filter.QueryFilterSet, *filter.QueryOptions, int, int, error) {
	if len(input.Filters) > maxFilterConditions {
		return nil, nil, 0, 0, fmt.Errorf("filters must contain at most %d conditions", maxFilterConditions)
	}
	logicalOp := filter.LogicalAnd
	if raw := strings.ToLower(strings.TrimSpace(input.LogicalOperator)); raw != "" {
		switch filter.LogicalOperator(raw) {
		case filter.LogicalAnd, filter.LogicalOr:
			logicalOp = filter.LogicalOperator(raw)
		default:
			return nil, nil, 0, 0, fmt.Errorf("unsupported logical_operator %q: must be and or or", input.LogicalOperator)
		}
	}

	filters := make([]filter.QueryFilter, 0, len(input.Filters))
	for index, cond := range input.Filters {
		field := strings.TrimSpace(cond.Field)
		if field == "" {
			return nil, nil, 0, 0, fmt.Errorf("filter %d: field is required", index+1)
		}
		if len(cond.Values) > maxFilterValueItems {
			return nil, nil, 0, 0, fmt.Errorf("filter %d: values must contain at most %d items", index+1, maxFilterValueItems)
		}
		op := filter.Operator(strings.ToLower(strings.TrimSpace(cond.Operator)))
		if !isValidFilterOperator(op) {
			return nil, nil, 0, 0, fmt.Errorf("filter %d: unsupported operator %q", index+1, cond.Operator)
		}
		filters = append(filters, filter.QueryFilter{
			Field:    field,
			Operator: op,
			Value:    cond.Value,
			Values:   cond.Values,
		})
	}

	sortOrder := filter.SortDesc
	if raw := strings.ToLower(strings.TrimSpace(input.SortOrder)); raw != "" {
		switch filter.SortOrder(raw) {
		case filter.SortAsc, filter.SortDesc:
			sortOrder = filter.SortOrder(raw)
		default:
			return nil, nil, 0, 0, fmt.Errorf("unsupported sort_order %q: must be asc or desc", input.SortOrder)
		}
	}

	limit, offset := normalizePagination(paginationInput{Limit: input.Limit, Offset: input.Offset})
	filterSet := &filter.QueryFilterSet{
		Filters:         filters,
		LogicalOperator: logicalOp,
	}
	opts := &filter.QueryOptions{
		SortBy:       strings.TrimSpace(input.SortBy),
		SortOrder:    sortOrder,
		IncludeCount: input.IncludeCount,
	}
	if err := filter.Validate(filterSet, table); err != nil {
		return nil, nil, 0, 0, err
	}
	if err := filter.ValidateSortByForTable(opts, table); err != nil {
		return nil, nil, 0, 0, err
	}
	return filterSet, opts, limit, offset, nil
}

func isValidFilterOperator(op filter.Operator) bool {
	switch op {
	case filter.OpEqual,
		filter.OpNotEqual,
		filter.OpGreaterThan,
		filter.OpGreaterThanOrEqual,
		filter.OpLessThan,
		filter.OpLessThanOrEqual,
		filter.OpIn,
		filter.OpBetween,
		filter.OpLike,
		filter.OpILike,
		filter.OpIsNull,
		filter.OpIsNotNull:
		return true
	default:
		return false
	}
}
