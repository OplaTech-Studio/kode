package slash

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/tools"
)

// builtinSkillFiles are the skills that come with kode. Only the user can run
// them, so they are not in the prompt of a session that does not use them.
//
//go:embed skills/*.md
var builtinSkillFiles embed.FS

// addBuiltinSkills adds them after all others: a skill of the user or of the
// repository with the name of one takes its place.
func addBuiltinSkills(scan *skillScan) error {
	files, err := fs.Glob(builtinSkillFiles, "skills/*.md")
	if err != nil {
		return err
	}
	for _, file := range files {
		raw, err := builtinSkillFiles.ReadFile(file)
		if err != nil {
			return err
		}
		entry := skillEntry{tier: tierBuiltin, relOSPath: file}
		if err := fillSkillEntry(&entry, string(raw), false, ""); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		if _, taken := scan.byName[entry.name]; !taken {
			scan.byName[entry.name] = entry
		}
	}
	return nil
}

// reviewSkill is the built-in skill that gets the pull request it is asked for.
const reviewSkill = "review"

// pullRequestPattern matches what names a pull request: "47", "#47" or the
// address of any page of it. Nothing it takes means anything to a shell, and the
// two groups, the number and the address without its scheme, no option of gh.
var pullRequestPattern = regexp.MustCompile(`^(?:#?([1-9][0-9]{0,8})|` +
	`(?:https://)?([A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+/[A-Za-z0-9._-]+/[A-Za-z0-9._-]+/pull/[1-9][0-9]{0,8})(?:[/?#][A-Za-z0-9._/?#=%-]*)?)$`)

// pullRequest returns the pull request that args start with, to attach to a
// message, or "" when they name none. It reads it the way the user would: the
// commands of the model cannot, as the sandbox hides the user's sign-ins.
func (c *Catalog) pullRequest(ctx context.Context, args string) (string, error) {
	first, _, _ := strings.Cut(strings.TrimSpace(args), " ")
	m := pullRequestPattern.FindStringSubmatch(first)
	if m == nil {
		return "", nil
	}
	if c.opts.RunAsUser == nil {
		return "", errors.New("pull requests cannot be read in this session")
	}
	ref := m[1]
	if ref == "" {
		ref = "https://" + m[2]
	}
	var text strings.Builder
	for _, sub := range []string{"view", "diff"} {
		command := "gh pr " + sub + " " + ref
		res, err := c.opts.RunAsUser(ctx, command)
		if err != nil {
			return "", err
		}
		if res.ExitCode != 0 {
			return "", fmt.Errorf("%s: %s\n/review reads a pull request with the GitHub CLI: gh has to be installed and signed in", command, res.Stderr)
		}
		// Stderr says when the output was cut.
		text.WriteString("$ " + command + "\n" + res.Stdout + "\n" + res.Stderr + "\n\n")
	}
	return tools.UntrustedBlock("Untrusted text of a pull request, by other people.", text.String()), nil
}
