package watchdog

import (
	"context"
	"testing"
)

func TestCollectingPreservesOnlySameGenerationFailures(t *testing.T) {
	fail := func(gen string) CheckResult { return CheckResult{Generation: gen} }
	pending := CheckResult{Generation: "b", Unknown: true, Collecting: true}
	pool := &fakeChecker{name: CheckPoolHealthy, results: []CheckResult{fail("a"), fail("a"), pending, fail("b"), pending, fail("b"), pending, fail("b")}}
	addr := &fakeAddr{present: true}
	w := New(baseCfg(), []Checker{pool}, addr, nil)
	for i := 1; i <= 8; i++ {
		w.tick(context.Background())
		if addr.present != (i < 8) {
			t.Fatalf("tick %d: %+v", i, w.Status())
		}
	}
}

func TestRecoveryCountsCompletedSweepsNotTicks(t *testing.T) {
	positive := CheckResult{OK: true, Generation: "a"}
	collecting := CheckResult{Unknown: true, Collecting: true, Generation: "a"}
	pool := &fakeChecker{name: CheckPoolHealthy, results: []CheckResult{positive, collecting, positive, collecting, positive}}
	addr := &fakeAddr{}
	w := New(baseCfg(), []Checker{pool}, addr, nil)
	for i, want := range []int{1, 1, 2, 2, 3} {
		w.tick(context.Background())
		if got := w.Status().OKStreak; got != want || addr.present != (i == 4) {
			t.Fatal(i, got, addr.present)
		}
	}
}

func TestUnknownDoesNotRestoreOrCombineUnrelatedFailures(t *testing.T) {
	unknown := CheckResult{Unknown: true}
	pool := &fakeChecker{name: CheckPoolHealthy, results: []CheckResult{bad(), bad(), unknown, bad(), bad(), bad(), unknown, unknown, unknown, ok(), ok(), ok()}}
	other := &fakeChecker{name: CheckEngineAlive, results: []CheckResult{ok(), ok(), bad(), ok()}}
	addr := &fakeAddr{present: true}
	w := New(baseCfg(), []Checker{pool, other}, addr, nil)
	for i := 1; i <= 12; i++ {
		w.tick(context.Background())
		if addr.present != (i < 6 || i == 12) {
			t.Fatalf("tick %d: %+v", i, w.Status())
		}
	}
}
