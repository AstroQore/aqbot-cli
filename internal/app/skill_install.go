package app

import (
	"errors"
	"os"
	"path/filepath"

	aqbotcli "github.com/AstroQore/aqbot-cli"
)

// installSkill writes the bundled skill where agents look for skills and returns the paths it now lives at.
//
// ~/.agents/skills holds the one copy; each agent's own skill directory that
// exists gets a link to it, so an upgrade refreshes all of them at once.
func installSkill() ([]string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	shared := filepath.Join(home, ".agents", "skills", "aqbot-cli")
	if err := writeSkill(shared); err != nil {
		return nil, err
	}
	installed := []string{shared}
	for _, agent := range []string{".claude", ".codex"} {
		parent := filepath.Join(home, agent, "skills")
		if info, err := os.Stat(parent); err != nil || !info.IsDir() {
			continue
		}
		target := filepath.Join(parent, "aqbot-cli")
		info, err := os.Lstat(target)
		switch {
		case errors.Is(err, os.ErrNotExist):
			// Where links are not available, a copy does.
			if os.Symlink(shared, target) != nil {
				if err := writeSkill(target); err != nil {
					return installed, err
				}
			}
		case err != nil:
			return installed, err
		case info.Mode()&os.ModeSymlink == 0:
			if err := writeSkill(target); err != nil {
				return installed, err
			}
		}
		installed = append(installed, target)
	}
	return installed, nil
}

func writeSkill(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := filepath.Join(dir, "SKILL.md")
	if current, err := os.ReadFile(path); err == nil && string(current) == aqbotcli.EmbeddedSkillAQBotCLI {
		return nil
	}
	return os.WriteFile(path, []byte(aqbotcli.EmbeddedSkillAQBotCLI), 0o644)
}

// SyncInstalledSkill brings an installed skill in line with this binary.
//
// However the binary was replaced (upgrade, install script, a manual copy),
// the first run rewrites a stale skill.  Where the skill was never installed
// or was removed, nothing is created.
func SyncInstalledSkill() {
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	current, err := os.ReadFile(filepath.Join(home, ".agents", "skills", "aqbot-cli", "SKILL.md"))
	if err != nil || string(current) == aqbotcli.EmbeddedSkillAQBotCLI {
		return
	}
	_, _ = installSkill()
}
