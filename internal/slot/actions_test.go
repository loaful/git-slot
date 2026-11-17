package slot

import "testing"

func parkPlan() ParkPlan {
	return ParkPlan{Slot: 2, SlotID: "slot-02", Path: "/p/slot-02", State: KindAttached, Branch: "feat", Outcome: OutcomeDeliver,
		StartPoint: StartEcho{Ref: "refs/remotes/origin/main", SHA: "aaa", Source: "remote"},
		Members: []ParkMember{
			{Path: ".", Branch: "feat", Tip: "t0", Target: "aaa", Delivered: DeliveredReachable, Unpushed: []string{}},
			{Path: "libs/a", Branch: "feat", Tip: "t1", Target: "g1", Delivered: "", Unpushed: []string{"t1"}},
		},
		Discard: []string{}, OrphanDirs: []string{}}
}

// TestHookPlanActionsIgnoreOriginDerivedFields: the park plan taken before
// the lock (pre-park hooks) and the one taken under it may differ in what
// origin decides (R', targets, delivery, orphans) and still be the same
// actions; any change to slot, branch, tips, outcome, or discarded paths
// is a different plan.
func TestHookPlanActionsIgnoreOriginDerivedFields(t *testing.T) {
	a := parkPlan()
	b := parkPlan()
	b.StartPoint.SHA = "bbb"
	b.Members[0].Target, b.Members[1].Target = "bbb", "g2"
	b.Members[1].Delivered, b.Members[1].Unpushed, b.Members[1].Truncated = DeliveredSquash, []string{}, true
	b.Members[1].Orphan = true
	b.OrphanDirs = []string{"libs/a"}
	if !SameActions(a.Actions(), b.Actions()) {
		t.Fatalf("origin-derived fields must not count:\n%+v\n%+v", a.Actions(), b.Actions())
	}
	for what, change := range map[string]func(*ParkPlan){
		"tip":     func(p *ParkPlan) { p.Members[1].Tip = "t9" },
		"member":  func(p *ParkPlan) { p.Members = p.Members[:1] },
		"branch":  func(p *ParkPlan) { p.Branch = "other" },
		"outcome": func(p *ParkPlan) { p.Outcome = OutcomeAbandon },
		"discard": func(p *ParkPlan) { p.Discard = []string{"new.txt"} },
		"state":   func(p *ParkPlan) { p.State = KindFree },
		"slot":    func(p *ParkPlan) { p.Slot = 3 },
	} {
		c := parkPlan()
		change(&c)
		if SameActions(a.Actions(), c.Actions()) {
			t.Errorf("a changed %s must be a different plan", what)
		}
	}

	x := AssignPlan{Slot: 1, Path: "/p/slot-01", Branch: "feat", Head: "h1", CreatedSlot: true, StartPoint: StartEcho{SHA: "h1"}}
	y := x
	y.Head, y.StartPoint.SHA = "h2", "h2"
	y.SubmodulesUninitialized = []string{"libs/a"}
	if !SameActions(x.Actions(), y.Actions()) {
		t.Fatal("assign: a moved start point is the same actions")
	}
	y.CreatedSlot = false
	if SameActions(x.Actions(), y.Actions()) {
		t.Fatal("assign: reusing a free slot instead of creating one is a different plan")
	}
	r := RemovePlan{Slot: 1, Path: "/p/slot-01", Head: "h1"}
	q := r
	q.Head = "h2"
	if SameActions(r.Actions(), q.Actions()) {
		t.Fatal("remove: a slot moved to another commit is a different plan")
	}
}
