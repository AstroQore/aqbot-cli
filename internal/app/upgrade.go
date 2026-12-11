package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"

	"github.com/AstroQore/aqbot-cli/internal/catalog"
	"github.com/AstroQore/aqbot-cli/internal/update"
)

var releasedVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

func upgradeHelpText() string {
	return `用法: aqbot-cli upgrade [--check] [--to <版本>]

下载最新发布的 aqbot-cli，校验后替换当前程序。
  --check        只查看是否有新版本，不安装
  --to <版本>    安装指定版本（如 0.2.0）
`
}

func (a *App) runUpgrade(ctx context.Context, opts GlobalOpts, args []string) int {
	check, to := false, ""
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--check":
			check = true
		case args[i] == "--to" && i+1 < len(args):
			i++
			to = strings.TrimPrefix(args[i], "v")
		case strings.HasPrefix(args[i], "--to="):
			to = strings.TrimPrefix(strings.TrimPrefix(args[i], "--to="), "v")
		default:
			return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", fmt.Sprintf("未知参数: %s", args[i]), "", nil, upgradeHelpText())
		}
	}
	updater, err := update.New(a.getenv("AQBOT_RELEASE_URL"))
	if err != nil {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", err.Error(), "", nil, "")
	}
	reqCtx, cancel := context.WithTimeout(ctx, max(opts.Timeout, updateTimeout))
	defer cancel()

	current, target := a.version(), to
	if target == "" {
		if target, err = updater.Latest(reqCtx); err != nil {
			return a.emitError(opts.Format, ExitNetwork, "unavailable", fmt.Sprintf("查询最新版本失败: %v", err), "", nil, "")
		}
	}
	// A build that is not a release (a local or development one) is always replaceable.
	newer := !releasedVersion.MatchString(current) || catalog.CompareSemver(current, target) < 0
	result := map[string]any{"current": current, "latest": target, "update_available": newer, "updated": false}
	if check || (to == "" && !newer) {
		return a.emitSuccess(opts.Format, result, "", "", nil)
	}
	data, err := updater.Download(reqCtx, target)
	if err != nil {
		return a.emitError(opts.Format, ExitNetwork, "unavailable", err.Error(), "", nil, "")
	}
	path, err := os.Executable()
	if err == nil {
		err = update.Replace(path, data)
	}
	if err != nil {
		return a.emitError(opts.Format, ExitRejected, "upgrade_failed", fmt.Sprintf("替换程序失败: %v", err), "", nil, "")
	}
	result["updated"], result["path"] = true, path
	// The skill that describes the new build ships inside it.
	result["skill_updated"] = exec.CommandContext(reqCtx, path, "skills", "install").Run() == nil
	return a.emitSuccess(opts.Format, result, "", "", nil)
}
