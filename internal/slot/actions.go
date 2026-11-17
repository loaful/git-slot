package slot

import "reflect"

// A plan's actions are the part of it that says what a command will do to
// which slot, branch, and paths. The CLI compares the actions of the plan
// its pre-* hooks approved with the plan computed again under the lock: a
// difference means another process changed the slot in between. Fields
// derived from origin (the start point, release targets, delivery, orphan
// status) are left out, since origin may move between the two plans
// without changing what the command does to the slot.

// AssignActions are an assign plan's actions.
type AssignActions struct {
	Slot          int    `json:"slot"`
	Path          string `json:"path"`
	Branch        string `json:"branch"`
	CreatedSlot   bool   `json:"created_slot"`
	CreatedBranch bool   `json:"created_branch"`
}

// Actions projects the plan onto its actions.
func (p AssignPlan) Actions() AssignActions {
	return AssignActions{Slot: p.Slot, Path: p.Path, Branch: p.Branch, CreatedSlot: p.CreatedSlot, CreatedBranch: p.CreatedBranch}
}

// ParkActions are a park plan's actions: which members it releases from
// which branch at which tip, how, and what an abandon discards.
type ParkActions struct {
	Slot           int                `json:"slot"`
	Path           string             `json:"path"`
	State          Kind               `json:"state"`
	Branch         string             `json:"branch"`
	DetachedByUser bool               `json:"detached_by_user"`
	Outcome        Outcome            `json:"outcome"`
	Members        []ParkMemberAction `json:"members"`
	Discard        []string           `json:"discard"`
}

// ParkMemberAction is one member's part of ParkActions.
type ParkMemberAction struct {
	Path   string `json:"path"`
	Branch string `json:"branch"`
	Tip    string `json:"tip"`
}

// Actions projects the plan onto its actions.
func (p ParkPlan) Actions() ParkActions {
	a := ParkActions{Slot: p.Slot, Path: p.Path, State: p.State, Branch: p.Branch, DetachedByUser: p.DetachedByUser,
		Outcome: p.Outcome, Members: []ParkMemberAction{}, Discard: append([]string{}, p.Discard...)}
	for _, m := range p.Members {
		a.Members = append(a.Members, ParkMemberAction{Path: m.Path, Branch: m.Branch, Tip: m.Tip})
	}
	return a
}

// RemoveActions are a remove plan's actions.
type RemoveActions struct {
	Slot int    `json:"slot"`
	Path string `json:"path"`
	Head string `json:"head"`
}

// Actions projects the plan onto its actions.
func (p RemovePlan) Actions() RemoveActions {
	return RemoveActions{Slot: p.Slot, Path: p.Path, Head: p.Head}
}

// SameActions reports whether two projections are equal.
func SameActions[A AssignActions | ParkActions | RemoveActions](a, b A) bool {
	return reflect.DeepEqual(a, b)
}
