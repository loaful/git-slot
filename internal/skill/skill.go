// Package skill embeds the SKILL.md that describes this exact binary and
// installs it where agent harnesses look for skills. The sections between
// generated markers are rendered from the command registry; a test in
// package cli fails when they drift.
package skill

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/est7/git-slot/internal/envelope"
)

// Doc is the embedded SKILL.md.
//
//go:embed SKILL.md
var Doc string

// Name is the skill's directory name.
const Name = "git-slot"

func begin(name string) string { return "<!-- BEGIN GENERATED: " + name + " -->\n" }
func end(name string) string   { return "<!-- END GENERATED: " + name + " -->" }

// Section returns the body between a section's markers.
func Section(doc, name string) (string, bool) {
	_, after, ok := strings.Cut(doc, begin(name))
	if !ok {
		return "", false
	}
	body, _, ok := strings.Cut(after, end(name))
	return body, ok
}

// Splice replaces a section's body.
func Splice(doc, name, body string) (string, error) {
	head, after, ok := strings.Cut(doc, begin(name))
	if !ok {
		return "", fmt.Errorf("SKILL.md has no %q marker", strings.TrimSpace(begin(name)))
	}
	_, tail, ok := strings.Cut(after, end(name))
	if !ok {
		return "", fmt.Errorf("SKILL.md has no %q marker", end(name))
	}
	return head + begin(name) + body + end(name) + tail, nil
}

// Target is one install location and what installing did there.
type Target struct {
	Path    string `json:"path"`
	Changed bool   `json:"changed"`
}

// Targets lists where `skill install` writes: ~/.agents/skills/git-slot
// always, and ~/.claude/skills/git-slot when ~/.claude/skills exists.
func Targets(home string) ([]string, error) {
	if home == "" {
		return nil, envelope.New(envelope.CodePreconditionFailed, "HOME is unset, so there is no skills directory to install into")
	}
	dirs := []string{filepath.Join(home, ".agents", "skills")}
	if fi, err := os.Stat(filepath.Join(home, ".claude", "skills")); err == nil && fi.IsDir() {
		dirs = append(dirs, filepath.Join(home, ".claude", "skills"))
	}
	out := make([]string, len(dirs))
	for i, d := range dirs {
		out[i] = filepath.Join(d, Name, "SKILL.md")
	}
	return out, nil
}

// Install writes Doc to every target whose content differs; with dryRun it
// only reports what it would change.
func Install(home string, dryRun bool) ([]Target, error) {
	paths, err := Targets(home)
	if err != nil {
		return nil, err
	}
	out := make([]Target, 0, len(paths))
	wrote := false
	for _, p := range paths {
		old, err := os.ReadFile(p)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			e := envelope.New(envelope.CodeInternal, "read %s: %v", p, err)
			if wrote {
				e.MarkChanged()
			}
			return out, e
		}
		t := Target{Path: p, Changed: err != nil || string(old) != Doc}
		if t.Changed && !dryRun {
			if err := writeAtomic(p, []byte(Doc)); err != nil {
				e := envelope.New(envelope.CodeInternal, "write %s: %v", p, err)
				if wrote {
					e.MarkChanged()
				}
				return out, e
			}
			wrote = true
		}
		out = append(out, t)
	}
	return out, nil
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".SKILL.md.*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
