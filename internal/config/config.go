// Package config reads git-slot's two config files: the project's
// <repo>/.config/git-slot.toml and the user's <state-dir>/config.toml. Both
// accept only max_slots and the 8 hook phase tables; any other top-level key
// is refused, so settings such as base, remote, or pool_dir cannot exist.
// Hook semantics (approval, execution) belong to the hook runner; this
// package only parses them into typed values.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"

	"github.com/pelletier/go-toml/v2"

	"github.com/est7/git-slot/internal/envelope"
	"github.com/est7/git-slot/internal/lock"
)

// Phase is one of the 8 hook phases.
type Phase string

const (
	PreCreate  Phase = "pre-create"
	PostCreate Phase = "post-create"
	PreAssign  Phase = "pre-assign"
	PostAssign Phase = "post-assign"
	PrePark    Phase = "pre-park"
	PostPark   Phase = "post-park"
	PreRemove  Phase = "pre-remove"
	PostRemove Phase = "post-remove"
)

var phases = []Phase{PreCreate, PostCreate, PreAssign, PostAssign, PrePark, PostPark, PreRemove, PostRemove}

// Phases lists the 8 phases in lifecycle order.
func Phases() []Phase { return append([]Phase(nil), phases...) }

func isPhase(k string) bool {
	for _, p := range phases {
		if string(p) == k {
			return true
		}
	}
	return false
}

// MaxSlotsKey is the one non-hook key.
const MaxSlotsKey = "max_slots"

// Origin says which file a hook came from: project hooks need approval,
// user hooks do not, and user hooks run first.
type Origin string

const (
	User    Origin = "user"
	Project Origin = "project"
)

// Hook is one named command of a phase. A phase given as a plain string
// (`pre-park = "cmd"`) is one hook named after the phase.
type Hook struct {
	Origin  Origin
	Phase   Phase
	Name    string
	Command string
}

// File is one parsed config file. Hooks are in phase order, then name
// order: TOML tables are unordered, so name order is the stable choice.
type File struct {
	MaxSlots *int
	Hooks    []Hook
}

// Config is the merged view of the user and project files.
type Config struct {
	// MaxSlots caps the pool; 0 means it grows on demand. The project's
	// value overrides the user's.
	MaxSlots int
	// Hooks holds user hooks, then project hooks, each in File order.
	Hooks []Hook
}

// HooksFor returns phase p's hooks in run order: user, then project.
func (c Config) HooksFor(p Phase) []Hook {
	var out []Hook
	for _, h := range c.Hooks {
		if h.Phase == p {
			out = append(out, h)
		}
	}
	return out
}

// ProjectFile is where a repository's config lives.
func ProjectFile(repoRoot string) string {
	return filepath.Join(repoRoot, ".config", "git-slot.toml")
}

// UserFile is where the user's config lives.
func UserFile(stateDir string) string { return filepath.Join(stateDir, "config.toml") }

// StateDirEnv overrides the state directory.
const StateDirEnv = "GIT_SLOT_STATE_DIR"

// StateDir is git-slot's one directory for config, approvals, and crash
// dumps: $GIT_SLOT_STATE_DIR (absolute) or ~/.git-slot.
func StateDir(getenv func(string) string, home string) (string, error) {
	if d := getenv(StateDirEnv); d != "" {
		if !filepath.IsAbs(d) {
			return "", envelope.New(envelope.CodeInvalidConfig, "%s must be an absolute path, got %q", StateDirEnv, d)
		}
		return filepath.Clean(d), nil
	}
	if home == "" {
		return "", envelope.New(envelope.CodePreconditionFailed, "HOME is unset and %s is not set; git-slot has no state directory", StateDirEnv).
			WithHint("set " + StateDirEnv + " to an absolute directory")
	}
	return filepath.Join(home, ".git-slot"), nil
}

// Load reads and merges both files; a missing file is an empty one.
func Load(projectFile, userFile string) (Config, error) {
	user, err := read(userFile, User)
	if err != nil {
		return Config{}, err
	}
	project, err := read(projectFile, Project)
	if err != nil {
		return Config{}, err
	}
	var c Config
	for _, f := range []File{user, project} {
		if f.MaxSlots != nil {
			c.MaxSlots = *f.MaxSlots
		}
		c.Hooks = append(c.Hooks, f.Hooks...)
	}
	return c, nil
}

func read(path string, origin Origin) (File, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return File{}, nil
	}
	if err != nil {
		return File{}, envelope.New(envelope.CodeInternal, "read config %s: %v", path, err)
	}
	return Parse(data, origin, path)
}

var hookName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// Parse decodes one file. path is used only in errors.
func Parse(data []byte, origin Origin, path string) (File, error) {
	var raw map[string]any
	if err := toml.Unmarshal(data, &raw); err != nil {
		e := envelope.New(envelope.CodeInvalidConfig, "%s is not valid TOML: %v", path, err)
		var de *toml.DecodeError
		if errors.As(err, &de) {
			line, col := de.Position()
			e.WithDetails(map[string]any{"file": path, "line": line, "column": col})
		}
		return File{}, e
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var f File
	for _, k := range keys {
		switch {
		case k == MaxSlotsKey:
			n, ok := raw[k].(int64)
			if !ok || n < 0 || n > lock.MaxSlot {
				return File{}, invalid(path, k, "max_slots must be an integer from 0 to %d (0 means no cap), got %v", lock.MaxSlot, raw[k])
			}
			v := int(n)
			f.MaxSlots = &v
		case isPhase(k):
			hooks, err := parseHooks(path, origin, Phase(k), raw[k])
			if err != nil {
				return File{}, err
			}
			f.Hooks = append(f.Hooks, hooks...)
		default:
			return File{}, envelope.New(envelope.CodeUnknownConfigKey, "%s: unknown key %q; git-slot accepts only %s and the hook tables %v", path, k, MaxSlotsKey, phases).
				WithDetails(map[string]any{"file": path, "key": k, "accepted": accepted()})
		}
	}
	sort.SliceStable(f.Hooks, func(i, j int) bool { return phaseIndex(f.Hooks[i].Phase) < phaseIndex(f.Hooks[j].Phase) })
	return f, nil
}

func parseHooks(path string, origin Origin, p Phase, v any) ([]Hook, error) {
	switch v := v.(type) {
	case string:
		if v == "" {
			return nil, invalid(path, string(p), "%s is an empty command", p)
		}
		return []Hook{{Origin: origin, Phase: p, Name: string(p), Command: v}}, nil
	case map[string]any:
		names := make([]string, 0, len(v))
		for n := range v {
			names = append(names, n)
		}
		sort.Strings(names)
		hooks := make([]Hook, 0, len(names))
		for _, n := range names {
			cmd, ok := v[n].(string)
			switch {
			case !hookName.MatchString(n):
				return nil, invalid(path, string(p), "hook name %q in [%s] must match %s", n, p, hookName)
			case !ok:
				return nil, invalid(path, string(p), "[%s] %s must be a command string, got %T", p, n, v[n])
			case cmd == "":
				return nil, invalid(path, string(p), "[%s] %s is an empty command", p, n)
			}
			hooks = append(hooks, Hook{Origin: origin, Phase: p, Name: n, Command: cmd})
		}
		return hooks, nil
	}
	return nil, invalid(path, string(p), "%s must be a command string or a table of named commands, got %T", p, v)
}

func invalid(path, key, format string, a ...any) error {
	return envelope.New(envelope.CodeInvalidConfig, "%s: %s", path, fmt.Sprintf(format, a...)).
		WithDetails(map[string]any{"file": path, "key": key})
}

func accepted() []string {
	out := []string{MaxSlotsKey}
	for _, p := range phases {
		out = append(out, string(p))
	}
	return out
}

func phaseIndex(p Phase) int {
	for i, q := range phases {
		if q == p {
			return i
		}
	}
	return len(phases)
}
