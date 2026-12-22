package stacksoperation

import (
	"bytes"
	"context"
	"testing"

	"github.com/cylewitruk-stacks/stacks-k8s/operators/network/internal/protocolcontracts"
	"github.com/cylewitruk-stacks/stacks-k8s/operators/network/internal/stacksworker"
)

func TestLatePoX4EnrollmentUsesCurrentCycleWithoutReplayingBootstrap(t *testing.T) {
	r, n, s := newPoXFixture(t)
	resolve := r.Resolve
	r.Resolve = func(ctx context.Context, snapshot stacksworker.Snapshot) (PoX4Inputs, error) {
		in, err := resolve(ctx, snapshot)
		in.InitialCohort, in.TargetCycle = false, 0
		return in, err
	}
	n.cycle, n.burn, n.first = 13, 270, 14
	result, err := r.Step(context.Background(), s)
	if err != nil || result.Failed || result.Pending != 1 || len(n.sent) != 1 || r.goal == nil || r.goal.target != 14 {
		t.Fatalf("late enrollment inherited the frozen cycle/ceiling: %+v %v", result, err)
	}
	n.present = true
	n.nonce++
	result, err = r.Step(context.Background(), s)
	if err != nil || result.Pending != 0 || result.PoX4 == nil || result.PoX4.TargetCycle != 14 || result.Failed {
		t.Fatalf("late native enrollment did not settle: %+v %v", result, err)
	}
	_, _ = r.Step(context.Background(), s)
	if len(n.sent) != 1 {
		t.Fatal("settled late enrollment replayed")
	}
}

func TestLatePoX5UsesExistingManagerAndCurrentCycleAfterOutage(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(map[bool]string{false: "separate-keys", true: "shared-administrator"}[shared], func(t *testing.T) {
			r, n, s := newPoX5Fixture(t, shared)
			resolve := r.ResolvePoX5
			r.ResolvePoX5 = func(ctx context.Context, snapshot stacksworker.Snapshot) (PoX5Inputs, error) {
				in, err := resolve(ctx, snapshot)
				in.InitialCohort, in.TargetCycle = false, 0
				return in, err
			}
			n.readyManager()
			n.cycle, n.burn, n.first = 20, 404, 21
			s.Paused = true
			paused, err := r.Step(context.Background(), s)
			if err != nil || paused.Failed || len(n.sent) != 0 {
				t.Fatalf("late observation failed or submitted while paused: %+v %v", paused, err)
			}
			// Cached public policy must not cache the eligible native enrollment cycle.
			s.Paused, s.CachedApplied = false, true
			n.cycle, n.burn, n.first = 22, 444, 23
			result, err := r.Step(context.Background(), s)
			if err != nil || result.Failed || result.Pending != 1 || len(n.sent) != 1 || r.goal == nil ||
				r.goal.kind != "PoX5Enrollment" ||
				r.goal.target != 23 {
				t.Fatalf("late worker replayed manager/bootstrap or used cached cycle: %+v %v", result, err)
			}
			n.present = true
			n.nonce++
			result, err = r.Step(context.Background(), s)
			if err != nil || result.Pending != 0 || result.PoX5 == nil || result.PoX5.TargetCycle != 23 ||
				result.Failed {
				t.Fatalf("late enrollment did not settle: %+v %v", result, err)
			}
			_, _ = r.Step(context.Background(), s)
			if len(n.sent) != 1 {
				t.Fatal("late worker repeated a completed native operation")
			}
		})
	}
}

// A stacker joining after epoch 4.1 with a fresh administrator must publish its manager
// unversioned: Core rejects every pinned Clarity version from 4.1.
func TestLatePoX5FreshAdministratorPublishesUnversionedManagerAfterEpochFourOne(t *testing.T) {
	r, n, s := newPoX5Fixture(t, false)
	resolve := r.ResolvePoX5
	r.ResolvePoX5 = func(ctx context.Context, snapshot stacksworker.Snapshot) (PoX5Inputs, error) {
		in, err := resolve(ctx, snapshot)
		in.InitialCohort, in.TargetCycle = false, 0
		return in, err
	}
	// Burn 404 follows 4.1 activation (300 in the built-in schedule); no manager exists yet.
	n.cycle, n.burn, n.first = 20, 404, 21
	ctx := context.Background()
	step := func(stage string) stacksworker.RoleResult {
		t.Helper()
		result, err := r.Step(ctx, s)
		if err != nil || result.Failed {
			t.Fatalf("%s: %+v %v", stage, result, err)
		}
		return result
	}

	deployed := step("manager deployment")
	if deployed.Pending != 1 || len(n.sent) != 1 || r.goal == nil || !r.goal.administrator {
		t.Fatalf("fresh administrator did not deploy its manager: %+v", deployed)
	}
	n.source, _ = protocolcontracts.DirectManager(n.holder)
	requireUnversionedManager(t, n.sent[0].Bytes, n.source)
	n.sourceFound = true
	n.adminNonce++
	if observed := step("manager observation"); observed.Pending != 0 || observed.Reason != "StateObserved" {
		t.Fatalf("manager did not settle: %+v", observed)
	}

	registered := step("signer registration")
	if registered.Pending != 1 || len(n.sent) != 2 || !bytes.Contains(n.sent[1].Bytes, []byte("register-self")) {
		t.Fatalf("registration missing: %+v", registered)
	}
	n.registered, n.granted = true, true
	n.adminNonce++
	step("registration observation")

	staked := step("enrollment")
	if staked.Pending != 1 || len(n.sent) != 3 || !bytes.Contains(n.sent[2].Bytes, []byte("stake")) ||
		r.goal == nil || r.goal.kind != "PoX5Enrollment" || r.goal.target != 21 {
		t.Fatalf("late enrollment did not target the next cycle: %+v", staked)
	}
	n.present = true
	n.nonce++
	enrolled := step("enrollment observation")
	if enrolled.Pending != 0 || enrolled.PoX5 == nil || enrolled.PoX5.TargetCycle != 21 ||
		enrolled.PoX5.EndCycleExclusive != 27 || enrolled.AdministratorTransactions == nil ||
		enrolled.AdministratorTransactions.Offered != 2 || enrolled.Transactions.Offered != 1 {
		t.Fatalf("late enrollment evidence incorrect: %+v", enrolled)
	}
	// Until cycle 21 starts, the current cycle precedes the enrollment: nothing is resent.
	if waiting := step("before the first enrolled cycle"); waiting.Pending != 0 || len(n.sent) != 3 {
		t.Fatalf("late stacker resent before its first cycle: %+v", waiting)
	}
	n.cycle, n.burn = 21, 424
	for range 2 {
		if again := step("steady state"); again.Reason != "PoX5EnrollmentObserved" || again.Pending != 0 ||
			again.PoX5 == nil || again.PoX5.TargetCycle != 21 {
			t.Fatalf("late stacker did not settle: %+v", again)
		}
	}
	if len(n.sent) != 3 {
		t.Fatalf("completed operations replayed: %d sends", len(n.sent))
	}
}

func TestInitialPoX5CohortStillFailsMissedFrozenCycle(t *testing.T) {
	r, n, s := newPoX5Fixture(t, false)
	n.cycle, n.burn = 20, 404
	n.readyManager()
	result, err := r.Step(context.Background(), s)
	if err != nil || !result.Failed || result.Reason != "BootstrapWindowMissed" || len(n.sent) != 0 {
		t.Fatalf("initial cohort bypassed its immutable target: %+v %v", result, err)
	}
}
