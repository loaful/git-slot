// Package tui is git-slot's terminal interface. It is a client of the verbs'
// data contract: every slot it shows and every action it takes goes through
// a Backend, which the cli package implements by running the registered
// verbs and decoding the JSON data an agent would read. This package never
// runs git and never starts a process.
package tui

import "errors"

// Slot is one item of `git-slot ls` data. Unknown fields are ignored and an
// unknown state renders as its plain name, so a later Slice can add both.
type Slot struct {
	ID             int       `json:"id"`
	Slot           string    `json:"slot"`
	State          string    `json:"state"`
	Branch         string    `json:"branch"`
	Head           string    `json:"head"`
	Op             string    `json:"op"`
	DetachedByUser bool      `json:"detached_by_user"`
	Path           string    `json:"path"`
	Problems       []Problem `json:"problems"`
	// Submodules are the initialized submodules that differ from the
	// commit their parent records; one at that commit and clean is absent.
	Submodules []Submodule `json:"submodules"`
}

// Submodule is one submodule of `git-slot ls` data that differs from its
// gitlink.
type Submodule struct {
	Path    string `json:"path"`
	Head    string `json:"head"`
	Gitlink string `json:"gitlink"`
	Moved   bool   `json:"moved"`
	Dirty   bool   `json:"dirty"`
}

// Problem is one reason a slot is broken, with the command that fixes it.
type Problem struct {
	Code       string `json:"code"`
	Member     string `json:"member"`
	Message    string `json:"message"`
	NextAction string `json:"next_action"`
}

// Listing is `git-slot ls` data.
type Listing struct {
	// Main is slot 0, the main worktree.
	Main      string `json:"main"`
	Items     []Slot `json:"items"`
	Total     int    `json:"total"`
	Truncated bool   `json:"truncated"`
}

// Assigned is the part of `git-slot assign` data the interface uses.
type Assigned struct {
	Slot    int    `json:"slot"`
	SlotID  string `json:"slot_id"`
	Path    string `json:"path"`
	Branch  string `json:"branch"`
	Changed bool   `json:"changed"`
}

// Backend runs the pool verbs. A failure is the verb's error as it reported
// it; an *envelope.Error keeps its next_action for the status line.
type Backend interface {
	List() (Listing, error)
	Assign(branch string) (Assigned, error)
	// Park frees slot: it delivers the slot's work, or with discard abandons
	// it. The caller has had the user confirm an abandon by typing the slot
	// id; the backend passes that confirmation on (--discard --confirm).
	Park(slot int, discard bool) error
	// Remove deletes a free slot; the caller has had the user confirm it.
	Remove(slot int) error
}

// ErrUnavailable: this build has no verb for the action.
var ErrUnavailable = errors.New("unavailable in this build of git-slot")
