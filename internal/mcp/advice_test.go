package mcp_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/devaccuracy/ledgerforge/v2/internal/domain"
)

func capture() map[string]any {
	return map[string]any{"id": "trf_1", "reference": "cap-1", "legs": []any{map[string]any{"leg": 0, "amount": "300"}}, "keep_open": true}
}

func TestCaptureNeedsAReference(t *testing.T) {
	f := setup(t)
	s := f.session("writer")
	for _, keepOpen := range []bool{true, false} {
		for _, reference := range []any{nil, ""} {
			args := with(with(capture(), "keep_open", keepOpen), "reference", reference)
			if r := f.call(s, "capture_transfer", args); r.Error == nil || r.Error.Code != "invalid_request" || !strings.Contains(r.Error.Message, "reference") {
				t.Errorf("keep_open %v, reference %v: %s", keepOpen, reference, r.raw)
			}
		}
	}
	if _, called := f.fake.Last("CaptureTransfer"); called {
		t.Error("a capture without a reference reached the service")
	}
	if r := f.call(s, "capture_transfer", capture()); r.Error != nil {
		t.Errorf("capture: %s", r.raw)
	}
	call, _ := f.fake.Last("CaptureTransfer")
	if got := call.Args[1].(domain.CaptureTransfer).Reference; got != "cap-1" {
		t.Errorf("the service got reference %q", got)
	}
}

// After an unclear failure, only a tool that sends a reference may be told to repeat the call.
func TestAdviceAfterUnclearFailure(t *testing.T) {
	f := setup(t)
	s := f.session("writer")
	for _, failure := range []error{errors.New("lost"), domain.E(503, domain.CodeUnavailable, "down")} {
		for _, tc := range []struct {
			tool, method string
			args         map[string]any
			want, never  string
		}{
			{"create_transfer", "CreateTransfer", payment(), "same reference", "get_transfer"},
			{"reverse_transfer", "ReverseTransfer", map[string]any{"id": "trf_1", "reference": "rev", "rationale": "r"}, "same reference", "get_transfer"},
			{"capture_transfer", "CaptureTransfer", capture(), "same reference", "get_transfer"},
			{"release_transfer", "ReleaseTransfer", map[string]any{"id": "trf_1"}, "get_transfer first", "reference"},
			{"get_account", "GetAccount", map[string]any{"id": "acc_1"}, "changes nothing", "reference"},
			{"preview_transfer", "PreviewTransfer", with(with(payment(), "reference", nil), "task_id", nil), "changes nothing", "reference"},
		} {
			f.fake.Errors[tc.method] = failure
			r := f.call(s, tc.tool, tc.args)
			if !strings.Contains(r.Next, tc.want) || strings.Contains(r.Next, tc.never) {
				t.Errorf("%s after %v: %q", tc.tool, failure, r.Next)
			}
		}
	}
	f.fake.Errors["CaptureTransfer"] = domain.E(409, domain.CodeReferenceConflict, "used")
	if r := f.call(s, "capture_transfer", capture()); strings.Contains(r.Next, "ref:") || !strings.Contains(r.Next, "get_transfer") {
		t.Errorf("a capture's reference cannot be looked up with ref: %q", r.Next)
	}
}

func TestHeldWording(t *testing.T) {
	f := setup(t)
	s := f.session("writer")
	n := domain.NewAmount
	f.fake.Results["GetTransfer"] = domain.Transfer{ID: "trf_1", Status: domain.StatusHeld, Legs: []domain.Leg{{Asset: "USD", Amount: n(1000)}}}
	r := f.call(s, "get_transfer", map[string]any{"id": "trf_1"})
	if r.Outcome != "held" || !strings.Contains(r.Next, "reserved, not paid") || !strings.Contains(r.Next, "capture_transfer") {
		t.Errorf("held: %s", r.raw)
	}
	f.fake.Results["GetTransfer"] = domain.Transfer{ID: "trf_1", Status: domain.StatusHeld, Legs: []domain.Leg{
		{Asset: "USD", Amount: n(1000), Captured: n(300), Released: n(50)}, {Asset: "USD", Amount: n(20)}, {Asset: "EUR", Amount: n(7)}}}
	for _, tool := range []string{"get_transfer", "explain_transfer"} {
		r = f.call(s, tool, map[string]any{"id": "trf_1"})
		if r.Outcome != "partly_paid" || strings.Contains(r.Next, "not paid") ||
			!strings.Contains(r.Next, "USD: 300 paid, 670 still reserved") || !strings.Contains(r.Next, "EUR: 0 paid, 7 still reserved") {
			t.Errorf("%s, partly paid: %s %s", tool, r.Outcome, r.Next)
		}
	}
}

func TestIntentIsNeverPresentedAsFact(t *testing.T) {
	f := setup(t)
	s := f.session("writer")
	claimed := domain.Transfer{ID: "trf_1", Status: domain.StatusPosted, Intent: &domain.Intent{Rationale: "x"}}
	f.fake.Results["GetTransfer"] = claimed
	f.fake.Results["ListTransfers"] = domain.Page[domain.Transfer]{Data: []domain.Transfer{claimed}}
	f.fake.Results["ListApprovals"] = domain.Page[domain.Approval]{Data: []domain.Approval{{ID: "apr_1", Transfer: &claimed}}}
	for tool, args := range map[string]map[string]any{
		"get_transfer": {"id": "trf_1"}, "explain_transfer": {"id": "trf_1"}, "list_transfers": {}, "list_approvals": {},
	} {
		if r := f.call(s, tool, args); !strings.Contains(r.raw, `"intent_note":"stated by the agent, not verified"`) {
			t.Errorf("%s: %s", tool, r.raw)
		}
	}
}

func TestExplainAsksForTheRightRecords(t *testing.T) {
	f := setup(t)
	f.fake.Results["GetTransfer"] = domain.Transfer{ID: "trf_1", AdmissionID: "adm_1", ApprovalID: "apr_1", InitiatedBy: "prn_x"}
	f.fake.Results["ListAdmissions"] = domain.Page[domain.Admission]{Data: []domain.Admission{{ID: "adm_1"}}}
	f.call(f.session("reader"), "explain_transfer", map[string]any{"id": "trf_1"})
	if call, _ := f.fake.Last("ListAdmissions"); len(call.Args) != 1 || call.Args[0].(domain.AdmissionFilter).PrincipalID != "prn_x" {
		t.Errorf("admissions of the initiator: %+v", call.Args)
	}
	if call, _ := f.fake.Last("GetApproval"); len(call.Args) != 1 || call.Args[0] != "apr_1" {
		t.Errorf("approval: %+v", call.Args)
	}
	var subjects []string
	for _, call := range f.fake.Calls() {
		if call.Method == "ListEvents" {
			subjects = append(subjects, call.Args[0].(domain.EventFilter).SubjectID)
		}
	}
	if strings.Join(subjects, " ") != "trf_1 apr_1" {
		t.Errorf("events of %q", subjects)
	}
}
