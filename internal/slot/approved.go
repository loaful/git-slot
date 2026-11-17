package slot

import "reflect"

// SamePlan reports whether the plan a command computed under its lock is
// the plan its pre-* hooks approved. Every field counts: the slot, branch,
// and paths, and also what origin decided (the start point, the head, the
// release targets, delivery, orphans, submodule actions), since a hook
// approves the commits a command will act on, and origin may move between
// the hook and the lock. Any difference is plan_changed before the first
// write.
func SamePlan[P AssignPlan | ParkPlan | RemovePlan](approved, now P) bool {
	return reflect.DeepEqual(approved, now)
}
