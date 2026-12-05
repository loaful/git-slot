// Package cli is git-slot's command table and dispatcher: it declares every
// verb in one registry and turns an invocation into exactly one envelope.
package cli

import (
	"fmt"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/loaful/git-slot/internal/envelope"
	"github.com/loaful/git-slot/internal/registry"
	"github.com/loaful/git-slot/internal/sanitize"
	"github.com/loaful/git-slot/internal/skill"
)

// version is set at build time with -ldflags "-X
// github.com/loaful/git-slot/internal/cli.version=<v>".
var version = "0.1.0-dev"

// Build declares every git-slot command. A new verb is one more entry here
// (or a group plus its entries) and a package that implements it.
func Build() *registry.Registry {
	r := &registry.Registry{
		Groups: []registry.Group{
			{Name: "skill", Summary: "the SKILL.md embedded in this binary: print or install it"},
			{Name: "hook", Summary: "the pre-/post- hooks of create, assign, park, and remove: list, run, and approve them"},
		},
		Verbs: append(slotVerbs(), []*registry.Verb{
			{
				Path: []string{"version"}, Summary: "print the build version",
				Examples: []string{"git-slot version", "git-slot version --json"},
				Run:      runVersion, Text: textVersion,
			},
			{
				Path: []string{"schema"}, Summary: "describe every command, flag, input kind, and exit code as JSON",
				Args: []registry.Arg{{Name: "target", Kind: sanitize.Name, Help: "a command id such as skill.install, a group name, or errors"}},
				Guardrails: []string{
					"needs no repository, config, HOME, or network",
					"`schema errors` is the exit-code and error-code table; codes are never renumbered",
				},
				Examples: []string{"git-slot schema", "git-slot schema skill.install", "git-slot schema errors"},
				Run:      runSchema,
			},
			{
				Path: []string{"skill", "show"}, Summary: "print the embedded SKILL.md", GroupDefault: true,
				Examples: []string{"git-slot skill show --pretty > SKILL.md"},
				Run:      runSkillShow, Text: textSkillShow,
			},
			{
				Path: []string{"skill", "install"}, Summary: "write SKILL.md to <dir>/git-slot, skills-switch's catalog when it exists, or ~/.agents/skills/git-slot (and ~/.claude/skills/git-slot when that exists)",
				Mutating: true, Idempotent: true,
				Flags: []registry.Flag{
					{Name: "dir", Kind: registry.FlagString, Input: sanitize.Path, Help: "skills directory: write only <dir>/git-slot/SKILL.md (a relative dir resolves against -C or the working directory)"},
					{Name: "dry-run", Kind: registry.FlagBool, Help: "list the targets and whether each would change; write nothing"},
				},
				Guardrails: []string{
					"writes only <skills dir>/git-slot/SKILL.md, atomically",
					"without --dir: only ~/.agents/resources/skills/local/shared/git-slot when that catalog exists, else ~/.agents/skills/git-slot plus ~/.claude/skills/git-slot when ~/.claude/skills exists",
					"never enables the skill; in catalog mode data.next_action is the skills-switch command that does",
					"rerunning when the files already match reports changed: false",
				},
				Examples: []string{"git-slot skill install --dry-run", "git-slot skill install", "git-slot skill install --dir ./skills"},
				Run:      runSkillInstall,
			},
		}...),
	}
	r.Verbs = append(r.Verbs, hookVerbs()...)
	r.Verbs = append(r.Verbs, tuiVerb(), shellInitVerb())
	if err := r.Validate(); err != nil {
		panic("registry: " + err.Error())
	}
	return r
}

func ok(data any) (registry.Result, error) { return registry.Result{Data: data}, nil }

// VersionInfo is `git-slot version`'s data.
type VersionInfo struct {
	Name            string `json:"name"`
	Version         string `json:"version"`
	Commit          string `json:"commit,omitempty"`
	Go              string `json:"go"`
	EnvelopeVersion int    `json:"envelope_version"`
	// Capabilities name the contracts this build keeps, so a caller gates
	// on them instead of on Version (a local build is 0.1.0-dev).
	Capabilities []string `json:"capabilities"`
}

// capabilities are the contracts a caller may gate on:
//   - lease_fence: assign returns data.lease; park --lease releases only
//     that occupancy (lease_mismatch otherwise).
//   - exclusive_assign: assign --new-branch refuses branch_exists.
//   - committed_phase: assign's data.attached and park's data.released
//     say whether the mark was committed, on errors too.
//   - exact_delivery: park counts unpushed work as squash-delivered only
//     on exact tree-entry evidence at the release commit.
//   - local_release: with no origin remote, park releases onto slot 0's
//     attached branch and keeps branch refs.
var capabilities = []string{"lease_fence", "exclusive_assign", "committed_phase", "exact_delivery", "local_release"}

func runVersion(*registry.Env, registry.Input) (registry.Result, error) {
	info := VersionInfo{Name: registry.Program, Version: version, Go: runtime.Version(), EnvelopeVersion: envelope.Version,
		Capabilities: append([]string(nil), capabilities...)}
	if bi, found := debug.ReadBuildInfo(); found {
		for _, s := range bi.Settings {
			if s.Key == "vcs.revision" {
				info.Commit = s.Value
			}
		}
	}
	return ok(info)
}

func textVersion(d any) string {
	v := d.(VersionInfo)
	s := fmt.Sprintf("%s %s (%s", v.Name, v.Version, v.Go)
	if v.Commit != "" {
		s += ", " + v.Commit
	}
	return s + ")"
}

func runSchema(env *registry.Env, in registry.Input) (registry.Result, error) {
	target := in.Arg("target")
	if target == "" {
		return ok(env.Registry.SchemaAll(version))
	}
	d, err := env.Registry.SchemaOf(target)
	if err != nil {
		return registry.Result{}, err
	}
	return ok(d)
}

// SkillDoc is `git-slot skill show`'s data.
type SkillDoc struct {
	Name     string `json:"name"`
	Markdown string `json:"markdown"`
}

func runSkillShow(*registry.Env, registry.Input) (registry.Result, error) {
	return ok(SkillDoc{Name: skill.Name, Markdown: skill.Doc})
}

func textSkillShow(d any) string { return d.(SkillDoc).Markdown }

// SkillInstall is `git-slot skill install`'s data.
type SkillInstall struct {
	Targets []skill.Target `json:"targets"`
	Changed bool           `json:"changed"`
	DryRun  bool           `json:"dry_run"`
	// NextAction, set only in catalog mode, is the skills-switch command
	// that enables the installed copy; install never runs it.
	NextAction string `json:"next_action,omitempty"`
}

func runSkillInstall(env *registry.Env, in registry.Input) (registry.Result, error) {
	dry := in.Bool("dry-run")
	dir := in.Str("dir")
	if dir != "" && !filepath.IsAbs(dir) {
		// Relative to where git-slot runs, -C included (like git -C).
		base, err := env.WorkDir()
		if err != nil {
			return registry.Result{}, err
		}
		dir = filepath.Join(base, dir)
	}
	files, catalog, err := skill.Targets(env.Home, dir)
	if err != nil {
		return registry.Result{}, err
	}
	targets, err := skill.Install(files, dry)
	if err != nil {
		return registry.Result{}, err
	}
	out := SkillInstall{Targets: targets, DryRun: dry}
	if catalog {
		out.NextAction = skill.EnableCommand(env.Home)
	}
	var paths []string
	for _, t := range targets {
		out.Changed = out.Changed || t.Changed
		paths = append(paths, t.Path)
	}
	res := registry.Result{Data: out}
	if dry && out.Changed {
		res.Warnings = []string{"dry run: nothing written; would update " + strings.Join(paths, ", ")}
	}
	return res, nil
}
