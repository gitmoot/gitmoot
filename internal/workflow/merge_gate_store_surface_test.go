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
// merge authority and display-only review evidence. The nineteen calls below are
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
		// ListJobsByType, ListJobsForPull and ListReviewJobsForPullPoll are READS,
		// added for #3073. They return the same job rows ListJobs already gives
		// the gate, narrowed in SQL to the rows sameTask/sameCorrelatedTask can
		// accept (taskPullScope), keeping every row whose columns cannot vouch
		// for its scope. They carry no events, notes or proof artifacts, and a
		// row they drop is one the predicates already refused.
		"ListJobsByType",
		"ListJobsForPull",
		"ListReviewJobsForPullPoll",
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
		"RecoverClaimedTaskState",
		"ReleaseRetainedTaskStateClaim",
		"ReleaseResourceLock",
		"RecordJobEventOnce",
		"ReleaseTaskStateClaim",
		"RenewTaskStateClaim",
		"RetainTaskStateClaim",
		"UpsertMergeGate",
		"UpsertNoCIObservation",
		"UpsertPullRequest",
	}
	sort.Strings(want)

	wantHelpers := []string{
		"EnsureLedgerObligationsObserved",
		"RecordPullRequestWorkflowTransition",
		"ResolveRuntimeFamily",
		"acquireCheckoutMutationLock",
		"ensureWorkloadModeReconciled",
	}
	sort.Strings(wantHelpers)

	mergeGate := parseGoFile(t, "merge_gate.go")
	routing := parseGoFile(t, "engine_routing_merge.go")
	got, gotHelpers, gotEscapes := storeSurface(mergeGate, "g", "")
	routingMethods, routingHelpers, routingEscapes := storeSurface(routing, "e", "allRequiredReviewersApproved")
	got = uniqueSorted(append(got, routingMethods...))
	gotHelpers = uniqueSorted(append(gotHelpers, routingHelpers...))
	gotEscapes = uniqueSorted(append(gotEscapes, routingEscapes...))

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merge-gate store access surface changed:\n got: %v\nwant: %v\n"+
			"display-plane reads such as workflow_notes and proof artifacts must never enter the gate",
			got, want)
	}
	if !reflect.DeepEqual(gotHelpers, wantHelpers) {
		t.Fatalf("merge-gate store helper surface changed:\n got: %v\nwant: %v\n"+
			"passing Store to an unlisted helper bypasses the merge-gate store firewall (#2038)",
			gotHelpers, wantHelpers)
	}
	if len(gotEscapes) > 0 {
		t.Fatalf("merge-gate store escaped without a direct call or allowlisted helper: %v", gotEscapes)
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

func TestMergeGateStoreAccessSurfaceDetectsHelperPassing(t *testing.T) {
	const src = `package workflow
func (g *PolicyMergeGate) example() {
	if g.Store == nil {
		return
	}
	_ = g.Store.GetTask()
	_ = RecordHeadBoundExclusion(ctx, g.Store)
	_ = s.Helper(g.Store)
	alias := g.Store
	_ = alias
}
`
	file, err := parser.ParseFile(token.NewFileSet(), "synthetic.go", src, 0)
	if err != nil {
		t.Fatalf("parse synthetic: %v", err)
	}
	methods, helpers, escapes := storeSurface(file, "g", "")
	if want := []string{"GetTask"}; !reflect.DeepEqual(uniqueSorted(methods), want) {
		t.Fatalf("methods = %v, want %v", methods, want)
	}
	if want := []string{"RecordHeadBoundExclusion", "s.Helper"}; !reflect.DeepEqual(uniqueSorted(helpers), want) {
		t.Fatalf("helpers = %v, want %v", helpers, want)
	}
	if len(escapes) != 1 {
		t.Fatalf("escapes = %v, want 1 alias escape", escapes)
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

func storeSurface(file *ast.File, receiver, function string) (methods, helpers, escapes []string) {
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || (function != "" && fn.Name.Name != function) {
			continue
		}
		accounted := make(map[*ast.SelectorExpr]bool)
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			switch n := node.(type) {
			case *ast.CallExpr:
				if method, ok := n.Fun.(*ast.SelectorExpr); ok {
					if sel, ok := method.X.(*ast.SelectorExpr); ok && isReceiverStore(sel, receiver) {
						accounted[sel] = true
						methods = append(methods, method.Sel.Name)
					}
				}
				for _, arg := range n.Args {
					if sel, ok := arg.(*ast.SelectorExpr); ok && isReceiverStore(sel, receiver) {
						accounted[sel] = true
						helpers = append(helpers, formatCallTarget(n.Fun))
					}
				}
			case *ast.BinaryExpr:
				if n.Op == token.EQL || n.Op == token.NEQ {
					if sel, ok := n.X.(*ast.SelectorExpr); ok && isReceiverStore(sel, receiver) && isNilIdent(n.Y) {
						accounted[sel] = true
					}
					if sel, ok := n.Y.(*ast.SelectorExpr); ok && isReceiverStore(sel, receiver) && isNilIdent(n.X) {
						accounted[sel] = true
					}
				}
			}
			return true
		})
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			if sel, ok := node.(*ast.SelectorExpr); ok && isReceiverStore(sel, receiver) && !accounted[sel] {
				escapes = append(escapes, fn.Name.Name)
			}
			return true
		})
	}
	return methods, helpers, escapes
}

func isReceiverStore(sel *ast.SelectorExpr, receiver string) bool {
	if sel == nil || sel.Sel.Name != "Store" {
		return false
	}
	ident, ok := sel.X.(*ast.Ident)
	return ok && ident.Name == receiver
}

func isNilIdent(expr ast.Expr) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == "nil"
}

func formatCallTarget(fun ast.Expr) string {
	switch f := fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if x, ok := f.X.(*ast.Ident); ok {
			return x.Name + "." + f.Sel.Name
		}
		return f.Sel.Name
	default:
		return "<expr>"
	}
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
