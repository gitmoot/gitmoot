package workflow

import (
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"sort"
	"testing"
)

// TestMergeGateStoreAccessSurface is the interface-level firewall between the
// merge authority and display-only review evidence. The twenty-five calls below are
// the complete *db.Store surface used by PolicyMergeGate, plus the native review
// aggregation read in allRequiredReviewersApproved. Adding any store call makes
// this test fail until its authority implications are reviewed explicitly.
func TestMergeGateStoreAccessSurface(t *testing.T) {
	want := []string{
		// AddJobEventIfAbsent is a WRITE of an annotation about the verdict the gate has
		// just accepted, added for #1839 so a merge record can say whether the
		// approving review EXECUTED its checks or was static-only. Its authority
		// implications, stated explicitly as this guard demands:
		//
		//   - it moves data OUT of the authority plane, never in. The firewall
		//     exists to keep display-plane evidence from deciding merges, and
		//     the forbidden list below still refuses every display READ,
		//     ListJobEvents included.
		//   - it cannot change a merge decision: the value is derived from the
		//     verdict the gate already accepted, and its own failure is
		//     discarded, so no annotation error can block or permit a merge.
		"AddJobEventIfAbsent",
		"AcquireResourceLock",
		"ClaimTaskState",
		"ClearTaskWorktreePath",
		"CompleteTaskStateClaim",
		"GetNoCIObservation",
		"GetTask",
		// HasReviewRequestAtHead is a READ, added for #2853 (#2884 review r3).
		// Its authority implications:
		//
		//   - it reads the DECISION plane: whether a review claim exists at the
		//     exact head, the admission record review request writes before
		//     its job row. No verdict, findings or narrative.
		//   - it can only REMOVE a carry, never grant one: a claim at the head,
		//     or a read error, means the carried verdict does not decide.
		"HasReviewRequestAtHead",
		// JobIDsWithEventKind is a READ, added for #1713, and the guard demands its
		// authority implications be stated rather than assumed:
		//
		//   - it reads the DECISION plane, not the display plane. The kind it asks
		//     for is "running", a lifecycle fact about whether a job executed, in
		//     the same job_events table the gate already writes an annotation to.
		//     It carries no verdict, no findings and no narrative, so it cannot
		//     smuggle display evidence into a merge decision. The forbidden list
		//     below still refuses ListJobEvents, which returns bodies.
		//   - it can only NARROW attribution, never widen authority. It removes
		//     implement legs that never ran from the implementer set, which makes
		//     more agents eligible as independent reviewers - so the guard against
		//     it going wrong is the fail-closed default at the call site: a read
		//     error yields a nil predicate and every leg is attributed exactly as
		//     before, because the one error this must not make is letting an agent
		//     that DID implement the change review it.
		"JobIDsWithEventKind",
		"ListJobs",
		// ListReviewJobsAtHeads is a READ, added for #2755 (the shared-commit
		// review gate). Its authority implications:
		//
		//   - it reads the DECISION plane: review job rows and their recorded
		//     verdicts, the same evidence ListJobs already gives the review gate,
		//     narrowed in SQL to the commits the merging pull request carries.
		//     It returns no events, notes or proof artifacts.
		//   - it can only ADD a hold, never remove one: a verdict it returns can
		//     refuse a merge the other gates passed, and a read error refuses too.
		"ListReviewJobsAtHeads",
		// ListReviewJobsForPullRequest is a READ, added for #2853 (review verdict
		// carry). Its authority implications:
		//
		//   - it reads the DECISION plane: the pull request's review job rows,
		//     the same evidence ListJobs gives the review gate, narrowed in SQL
		//     to one pull request. It returns no events, notes or artifacts.
		//   - it CAN widen what passes: it picks the last reviewed head whose
		//     verdicts may carry to the head. The carry stands only when the
		//     ReviewCarry check proves the own diff unchanged and the merge of
		//     the base clean, and CI ran and passed at the head; any row at the
		//     head itself, a read error, or an ambiguous order carries nothing.
		"ListReviewJobsForPullRequest",
		"RecoverClaimedTaskState",
		"ReleaseRetainedTaskStateClaim",
		"ReleaseResourceLock",
		// TakeReviewCarryFence, ReplaceReviewCarryFence and
		// ReleaseReviewCarryFence are WRITES of the carry-merge fence, added for
		// #2853 (#2884 review r3). Their authority implications:
		//
		//   - they write no evidence: the fence serializes a merge on a carried
		//     verdict with review admission at the same head, so a request
		//     either is seen by the gate or sees the fence and does not
		//     dispatch.
		//   - they can only HOLD a merge: a fence another live gate holds, a
		//     lost compare-and-set or a write error leaves the merge pending,
		//     and holding the fence decides nothing by itself.
		"ReleaseReviewCarryFence",
		"ReplaceReviewCarryFence",
		"TakeReviewCarryFence",
		"RecordJobEventOnce",
		"ReleaseTaskStateClaim",
		"RenewTaskStateClaim",
		"RetainTaskStateClaim",
		"UpsertMergeGate",
		"UpsertNoCIObservation",
		"UpsertPullRequest",
	}
	sort.Strings(want)

	mergeGate := parseGoFile(t, "merge_gate.go")
	routing := parseGoFile(t, "engine_routing_merge.go")
	got := storeMethods(mergeGate, "g", "")
	got = append(got, storeMethods(routing, "e", "allRequiredReviewersApproved")...)
	got = uniqueSorted(got)

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merge-gate store access surface changed:\n got: %v\nwant: %v\n"+
			"display-plane reads such as workflow_notes and proof artifacts must never enter the gate",
			got, want)
	}

	forbidden := map[string]string{
		"GetJobForProof":                "proof artifact projection",
		"GetLatestJobEventByKind":       "session review display event",
		"GetServiceRun":                 "proof/artifact receipt",
		"GetWorkflowNote":               "workflow_notes",
		"ListJobEvents":                 "session review display events",
		"ListWorkflowNotes":             "workflow_notes",
		"ListWorkflowNotesByBodyPrefix": "workflow_notes",
	}
	for _, method := range got {
		if plane, blocked := forbidden[method]; blocked {
			t.Fatalf("merge gate reads forbidden display plane %s through Store.%s", plane, method)
		}
	}
}

func parseGoFile(t *testing.T, name string) *ast.File {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return file
}

func storeMethods(file *ast.File, receiver, function string) []string {
	var methods []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || (function != "" && fn.Name.Name != function) {
			continue
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			method, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			store, ok := method.X.(*ast.SelectorExpr)
			if !ok || store.Sel.Name != "Store" {
				return true
			}
			ident, ok := store.X.(*ast.Ident)
			if ok && ident.Name == receiver {
				methods = append(methods, method.Sel.Name)
			}
			return true
		})
	}
	return methods
}

func uniqueSorted(values []string) []string {
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		set[value] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for value := range set {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}
