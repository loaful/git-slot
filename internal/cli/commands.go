// Package cli is git-slot's command table and dispatcher: it declares every
// verb in one registry and turns an invocation into exactly one envelope.
package cli

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/est7/git-slot/internal/envelope"
	"github.com/est7/git-slot/internal/registry"
	"github.com/est7/git-slot/internal/sanitize"
	"github.com/est7/git-slot/internal/skill"
)

// version is set at build time with -ldflags "-X
// github.com/est7/git-slot/internal/cli.version=<v>".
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
				Path: []string{"skill", "install"}, Summary: "write SKILL.md to ~/.agents/skills/git-slot and, when ~/.claude/skills exists, ~/.claude/skills/git-slot",
				Mutating: true, Idempotent: true,
				Flags: []registry.Flag{{Name: "dry-run", Kind: registry.FlagBool, Help: "list the targets and whether each would change; write nothing"}},
				Guardrails: []string{
					"writes only <skills dir>/git-slot/SKILL.md under $HOME, atomically",
					"rerunning when the files already match reports changed: false",
				},
				Examples: []string{"git-slot skill install --dry-run", "git-slot skill install"},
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
}

func runVersion(*registry.Env, registry.Input) (registry.Result, error) {
	info := VersionInfo{Name: registry.Program, Version: version, Go: runtime.Version(), EnvelopeVersion: envelope.Version}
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
}

func runSkillInstall(env *registry.Env, in registry.Input) (registry.Result, error) {
	dry := in.Bool("dry-run")
	targets, err := skill.Install(env.Home, dry)
	if err != nil {
		return registry.Result{}, err
	}
	out := SkillInstall{Targets: targets, DryRun: dry}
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
