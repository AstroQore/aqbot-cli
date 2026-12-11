package app

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	aqbotcli "github.com/AstroQore/aqbot-cli"
)

func TestSkillsInstallReachesEveryAgentPresent(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	claude := filepath.Join(home, ".claude", "skills")
	ownCopy := filepath.Join(home, ".codex", "skills", "aqbot-cli")
	for _, dir := range []string{claude, ownCopy} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(ownCopy, "SKILL.md"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stdout bytes.Buffer
	a := &App{Stdout: &stdout, Stderr: &stdout}
	for range 2 {
		if code := a.Run(t.Context(), []string{"skills", "install"}); code != ExitOK {
			t.Fatalf("exit %d: %s", code, stdout.String())
		}
	}
	for _, dir := range []string{filepath.Join(home, ".agents", "skills", "aqbot-cli"), filepath.Join(claude, "aqbot-cli"), ownCopy} {
		got, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
		if err != nil || string(got) != aqbotcli.EmbeddedSkillAQBotCLI {
			t.Fatalf("%s: %v", dir, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, ".cursor")); err == nil {
		t.Fatal("an agent that is not installed must not get a directory")
	}
}

func TestSyncInstalledSkillRefreshesOnlyAnInstalledCopy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dir := filepath.Join(home, ".agents", "skills", "aqbot-cli")
	SyncInstalledSkill()
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("a skill that was never installed must not appear")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "SKILL.md")
	if err := os.WriteFile(path, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	SyncInstalledSkill()
	if got, _ := os.ReadFile(path); string(got) != aqbotcli.EmbeddedSkillAQBotCLI {
		t.Fatal("a stale installed skill must be rewritten")
	}
}
