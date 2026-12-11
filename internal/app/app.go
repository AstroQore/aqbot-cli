package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	aqbotcli "github.com/AstroQore/aqbot-cli"
	"github.com/AstroQore/aqbot-cli/internal/api"
	"github.com/AstroQore/aqbot-cli/internal/auth"
	"github.com/AstroQore/aqbot-cli/internal/catalog"
	"github.com/AstroQore/aqbot-cli/internal/output"
)

// Version is set at build time via -ldflags "-X github.com/AstroQore/aqbot-cli/internal/app.Version=..."
var Version = "dev"

const updateTimeout = 3 * time.Minute

// Frozen CLI exit codes.
const (
	ExitOK             = 0
	ExitUsageOrPreview = 2
	ExitNetwork        = 3
	ExitRejected       = 4
	ExitPartial        = 5
	ExitOutcomeUnknown = 6
)

// GlobalOpts holds global CLI options accepted in any argument position.
type GlobalOpts struct {
	GroupID   *int64
	Yes       bool
	DryRun    bool
	RequestID string
	Format    output.Format
	Timeout   time.Duration
	URL       string
	URLSet    bool
	Profile   string
	NoWait    bool
	Help      bool
}

// App is the top-level CLI runtime with injectable IO, storage, clock, and browser opener.
type App struct {
	Version     string
	Stdin       io.Reader
	Stdout      io.Writer
	Stderr      io.Writer
	Getenv      func(string) string
	Store       *auth.Store
	OpenBrowser func(link string) error
	Now         func() time.Time
	Sleep       func(ctx context.Context, d time.Duration) error
	PollInitial time.Duration
	PollMax     time.Duration
	NewClient   func(baseURL, version string, timeout time.Duration) (*api.Client, error)
}

// NewDefaultApp creates an App wired to OS stdio, env, default config/cache dirs, and system browser.
func NewDefaultApp() *App {
	return &App{
		Version:     Version,
		Stdin:       os.Stdin,
		Stdout:      os.Stdout,
		Stderr:      os.Stderr,
		Getenv:      os.Getenv,
		Store:       auth.NewStore("", "", os.Stderr),
		OpenBrowser: openSystemBrowser,
		Now:         time.Now,
		Sleep:       defaultSleep,
		PollInitial: 500 * time.Millisecond,
		PollMax:     3 * time.Second,
		NewClient:   api.NewClient,
	}
}

func defaultSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (a *App) version() string {
	if a.Version != "" {
		return a.Version
	}
	return Version
}

func (a *App) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *App) sleep(ctx context.Context, d time.Duration) error {
	if a.Sleep != nil {
		return a.Sleep(ctx, d)
	}
	return defaultSleep(ctx, d)
}

func (a *App) getenv(key string) string {
	if a.Getenv != nil {
		return a.Getenv(key)
	}
	return os.Getenv(key)
}

func (a *App) newAPIClient(baseURL string, timeout time.Duration) (*api.Client, error) {
	factory := a.NewClient
	if factory == nil {
		factory = api.NewClient
	}
	c, err := factory(baseURL, a.version(), timeout)
	if err != nil {
		return nil, err
	}
	if a.Now != nil {
		c.Now = a.Now
	}
	if a.Sleep != nil {
		c.Sleep = a.Sleep
	}
	return c, nil
}

// Run executes aqbot-cli with the given argument slice (excluding argv[0]) and returns an exit code.
func (a *App) Run(ctx context.Context, args []string) int {
	if len(args) == 1 && args[0] == "--version" {
		args = []string{"version"}
	}
	opts, rem, err := parseGlobalArgs(args, a.getenv)
	if err != nil {
		return a.emitError(output.FormatJSON, ExitUsageOrPreview, "invalid_params", err.Error(), "", nil, globalHelpText())
	}
	if err := auth.ValidateProfileName(opts.Profile); err != nil {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", err.Error(), "", nil, "")
	}
	if opts.URLSet {
		if _, _, err := auth.NormalizeBaseURL(opts.URL); err != nil {
			return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", err.Error(), "", nil, "")
		}
	}

	if len(rem) == 0 {
		if opts.Help {
			_, _ = io.WriteString(a.Stdout, globalHelpText())
			return ExitOK
		}
		_, _ = io.WriteString(a.Stderr, globalHelpText())
		return ExitUsageOrPreview
	}

	cmdWord := rem[0]
	switch cmdWord {
	case "help":
		return a.runHelp(ctx, opts, rem[1:])
	case "version":
		if opts.Help {
			_, _ = io.WriteString(a.Stdout, "用法: aqbot-cli version\n显示客户端版本与运行平台信息。\n")
			return ExitOK
		}
		return a.runVersion(opts)
	case "upgrade":
		if opts.Help {
			_, _ = io.WriteString(a.Stdout, upgradeHelpText())
			return ExitOK
		}
		return a.runUpgrade(ctx, opts, rem[1:])
	case "skills":
		return a.runSkills(opts, rem[1:])
	case "login":
		if opts.Help {
			_, _ = io.WriteString(a.Stdout, loginHelpText())
			return ExitOK
		}
		return a.runLogin(ctx, opts, rem[1:])
	case "logout":
		if opts.Help {
			_, _ = io.WriteString(a.Stdout, logoutHelpText())
			return ExitOK
		}
		return a.runLogout(ctx, opts, rem[1:])
	case "whoami":
		if opts.Help {
			_, _ = io.WriteString(a.Stdout, "用法: aqbot-cli whoami [--profile <名称>] [--url <地址>]\n查询当前已登录设备的服务端身份与权限信息。\n")
			return ExitOK
		}
		return a.runWhoAmI(ctx, opts, rem[1:])
	case "schema":
		if opts.Help {
			_, _ = io.WriteString(a.Stdout, "用法: aqbot-cli schema [命令...]\n不带参数列出全部可用命令；指定命令（如 schema config set）显示完整参数定义。\n")
			return ExitOK
		}
		return a.runSchema(ctx, opts, rem[1:])
	}

	// Built-in business command: `images upload <文件>` (only built-in business command).
	if (cmdWord == "images" && len(rem) >= 2 && rem[1] == "upload") || cmdWord == "images.upload" {
		subArgs := rem[1:]
		if cmdWord == "images" {
			subArgs = rem[2:]
		}
		if opts.Help {
			_, _ = io.WriteString(a.Stdout, imagesUploadHelpText())
			return ExitOK
		}
		return a.runImagesUpload(ctx, opts, subArgs)
	}

	// Dynamic catalog-driven command.
	return a.runCatalogCommand(ctx, opts, rem)
}

func parseGlobalArgs(args []string, getenv func(string) string) (GlobalOpts, []string, error) {
	opts := GlobalOpts{
		Format:  output.FormatJSON,
		Timeout: 120 * time.Second,
		Profile: auth.DefaultProfile,
	}

	if envURL := strings.TrimSpace(getenv("AQBOT_URL")); envURL != "" {
		opts.URL = envURL
		opts.URLSet = true
	}
	if envGroup := strings.TrimSpace(getenv("AQBOT_GROUP")); envGroup != "" {
		gid, err := strconv.ParseInt(envGroup, 10, 64)
		if err != nil {
			return opts, nil, fmt.Errorf("环境变量 AQBOT_GROUP 必须为整数: %q", envGroup)
		}
		opts.GroupID = &gid
	}

	var rem []string
	endOfFlags := false
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if !endOfFlags && tok == "--" {
			endOfFlags = true
			rem = append(rem, tok)
			continue
		}
		if endOfFlags {
			rem = append(rem, tok)
			continue
		}

		if tok == "-h" || tok == "--help" {
			opts.Help = true
			continue
		}

		if !strings.HasPrefix(tok, "--") {
			rem = append(rem, tok)
			continue
		}

		body := tok[2:]
		name := body
		hasEq := false
		eqVal := ""
		if idx := strings.IndexByte(body, '='); idx >= 0 {
			name = body[:idx]
			eqVal = body[idx+1:]
			hasEq = true
		}

		consumeVal := func() (string, error) {
			if hasEq {
				return eqVal, nil
			}
			if i+1 >= len(args) {
				return "", fmt.Errorf("全局参数 --%s 缺少取值", name)
			}
			i++
			return args[i], nil
		}

		parseBoolFlag := func() (bool, error) {
			if !hasEq {
				return true, nil
			}
			switch strings.ToLower(strings.TrimSpace(eqVal)) {
			case "true", "1", "yes":
				return true, nil
			case "false", "0", "no":
				return false, nil
			default:
				return false, fmt.Errorf("全局参数 --%s 需要布尔值，收到 %q", name, eqVal)
			}
		}

		switch name {
		case "group":
			v, err := consumeVal()
			if err != nil {
				return opts, nil, err
			}
			gid, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil {
				return opts, nil, fmt.Errorf("参数 --group 必须为整数，收到 %q", v)
			}
			opts.GroupID = &gid
		case "yes":
			b, err := parseBoolFlag()
			if err != nil {
				return opts, nil, err
			}
			opts.Yes = b
		case "dry-run":
			b, err := parseBoolFlag()
			if err != nil {
				return opts, nil, err
			}
			opts.DryRun = b
		case "no-wait":
			b, err := parseBoolFlag()
			if err != nil {
				return opts, nil, err
			}
			opts.NoWait = b
		case "help":
			b, err := parseBoolFlag()
			if err != nil {
				return opts, nil, err
			}
			opts.Help = b
		case "request-id":
			v, err := consumeVal()
			if err != nil {
				return opts, nil, err
			}
			v = strings.TrimSpace(v)
			if v == "" {
				return opts, nil, errors.New("参数 --request-id 不能为空")
			}
			opts.RequestID = v
		case "format":
			v, err := consumeVal()
			if err != nil {
				return opts, nil, err
			}
			switch strings.ToLower(strings.TrimSpace(v)) {
			case "json":
				opts.Format = output.FormatJSON
			case "table":
				opts.Format = output.FormatTable
			default:
				return opts, nil, fmt.Errorf("不支持的输出格式 %q，仅支持 json 或 table", v)
			}
		case "timeout":
			v, err := consumeVal()
			if err != nil {
				return opts, nil, err
			}
			d, err := parseTimeout(v)
			if err != nil {
				return opts, nil, err
			}
			opts.Timeout = d
		case "url":
			v, err := consumeVal()
			if err != nil {
				return opts, nil, err
			}
			opts.URL = strings.TrimSpace(v)
			opts.URLSet = true
		case "profile":
			v, err := consumeVal()
			if err != nil {
				return opts, nil, err
			}
			opts.Profile = strings.TrimSpace(v)
		default:
			rem = append(rem, tok)
		}
	}

	return opts, rem, nil
}

func parseTimeout(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("参数 --timeout 不能为空")
	}
	if d, err := time.ParseDuration(s); err == nil {
		if d <= 0 {
			return 0, errors.New("参数 --timeout 必须大于 0")
		}
		return d, nil
	}
	if secs, err := strconv.ParseFloat(s, 64); err == nil && secs > 0 {
		return time.Duration(secs * float64(time.Second)), nil
	}
	return 0, fmt.Errorf("无效的 --timeout 取值 %q（示例：30s、2m、120）", raw)
}

func (a *App) emitSuccess(format output.Format, data any, requestID string, rowsPath string, cols catalog.ColumnList) int {
	switch format {
	case output.FormatTable:
		if err := output.WriteTable(a.Stdout, data, rowsPath, cols); err != nil {
			fmt.Fprintf(a.Stderr, "输出表格失败: %v\n", err)
			return ExitRejected
		}
	default:
		if err := output.WriteJSONSuccess(a.Stdout, data, requestID); err != nil {
			fmt.Fprintf(a.Stderr, "输出 JSON 失败: %v\n", err)
			return ExitRejected
		}
	}
	return ExitOK
}

func (a *App) emitError(format output.Format, exitCode int, code, message, requestID string, data any, usage string) int {
	if usage != "" {
		_, _ = io.WriteString(a.Stderr, usage)
		if !strings.HasSuffix(usage, "\n") {
			_, _ = io.WriteString(a.Stderr, "\n")
		}
	}
	switch format {
	case output.FormatTable:
		if data != nil {
			_ = output.WriteTable(a.Stdout, data, "", nil)
		}
		if requestID != "" {
			fmt.Fprintf(a.Stderr, "错误 [%s] (request_id=%s): %s\n", code, requestID, output.SanitizeText(message))
		} else {
			fmt.Fprintf(a.Stderr, "错误 [%s]: %s\n", code, output.SanitizeText(message))
		}
	default:
		_ = output.WriteJSONError(a.Stdout, code, message, requestID, data)
	}
	return exitCode
}

func mapError(err error) (exitCode int, code string, message string, requestID string, usage string) {
	if err == nil {
		return ExitOK, "", "", "", ""
	}
	var ue *catalog.UsageError
	if errors.As(err, &ue) {
		return ExitUsageOrPreview, "invalid_params", ue.Message, "", ue.Usage
	}
	var ou *api.OutcomeUnknownError
	if errors.As(err, &ou) {
		return ExitOutcomeUnknown, "outcome_unknown", ou.Error(), ou.RequestID, ""
	}
	var ne *api.NetworkError
	if errors.As(err, &ne) {
		return ExitNetwork, "unavailable", ne.Error(), "", ""
	}
	var ae *api.APIError
	if errors.As(err, &ae) {
		switch ae.Code {
		case "unknown_command", "invalid_params", "group_required":
			return ExitUsageOrPreview, ae.Code, ae.Message, ae.RequestID, ""
		case "unavailable", "authority_unavailable", "draining":
			return ExitNetwork, ae.Code, ae.Message, ae.RequestID, ""
		default:
			if ae.StatusCode == 502 || ae.StatusCode == 503 || ae.StatusCode == 504 {
				return ExitNetwork, ae.Code, ae.Message, ae.RequestID, ""
			}
			return ExitRejected, ae.Code, ae.Message, ae.RequestID, ""
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return ExitRejected, "unauthenticated", "尚未登录，请先运行 aqbot-cli login", "", ""
	}
	return ExitRejected, "error", err.Error(), "", ""
}

func (a *App) runVersion(opts GlobalOpts) int {
	info := map[string]any{
		"version":    a.version(),
		"go_version": runtime.Version(),
		"os":         runtime.GOOS,
		"arch":       runtime.GOARCH,
	}
	return a.emitSuccess(opts.Format, info, "", "", nil)
}

func (a *App) runSkills(opts GlobalOpts, args []string) int {
	if opts.Help || len(args) == 0 {
		_, _ = io.WriteString(a.Stdout, skillsHelpText())
		if opts.Help {
			return ExitOK
		}
		return ExitUsageOrPreview
	}

	switch args[0] {
	case "install":
		if len(args) > 1 {
			return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", "skills install 不接受额外参数", "", nil, skillsHelpText())
		}
		installed, err := installSkill()
		if err != nil {
			return a.emitError(opts.Format, ExitRejected, "skill_install_failed", fmt.Sprintf("安装技能失败: %v", err), "", nil, "")
		}
		return a.emitSuccess(opts.Format, map[string]any{"installed": installed}, "", "", nil)
	case "list":
		if len(args) > 1 {
			return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", "skills list 不接受额外参数", "", nil, skillsHelpText())
		}
		desc := extractSkillDescription(aqbotcli.EmbeddedSkillAQBotCLI)
		data := map[string]any{
			"skills": []map[string]any{
				{
					"name":        "aqbot-cli",
					"description": desc,
				},
			},
		}
		return a.emitSuccess(opts.Format, data, "", "skills", catalog.ColumnList{
			{Key: "name", Label: "NAME"},
			{Key: "description", Label: "DESCRIPTION"},
		})
	case "read":
		name := "aqbot-cli"
		if len(args) == 2 {
			name = args[1]
		} else if len(args) > 2 {
			return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", "skills read 最多接受一个名称参数", "", nil, skillsHelpText())
		}
		if name != "aqbot-cli" {
			return a.emitError(opts.Format, ExitUsageOrPreview, "unknown_skill", fmt.Sprintf("未知 skill: %q（可用: aqbot-cli）", name), "", nil, "")
		}
		if opts.Format == output.FormatTable {
			_, _ = io.WriteString(a.Stdout, aqbotcli.EmbeddedSkillAQBotCLI)
			return ExitOK
		}
		return a.emitSuccess(opts.Format, map[string]any{
			"name":    "aqbot-cli",
			"content": aqbotcli.EmbeddedSkillAQBotCLI,
		}, "", "", nil)
	default:
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", fmt.Sprintf("未知子命令: skills %s", args[0]), "", nil, skillsHelpText())
	}
}

func extractSkillDescription(md string) string {
	lines := strings.Split(md, "\n")
	for i, line := range lines {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "description:")
		if !ok {
			continue
		}
		if text := strings.Trim(strings.TrimSpace(rest), "\"'"); text != "" && !strings.HasPrefix(text, ">") && !strings.HasPrefix(text, "|") {
			return text
		}
		// A folded block: the indented lines that follow.
		var parts []string
		for _, next := range lines[i+1:] {
			if !strings.HasPrefix(next, " ") {
				break
			}
			parts = append(parts, strings.TrimSpace(next))
		}
		return strings.Join(parts, "")
	}
	return "aqbot-cli 使用规范"
}

func (a *App) runHelp(ctx context.Context, opts GlobalOpts, args []string) int {
	if len(args) == 0 {
		_, _ = io.WriteString(a.Stdout, globalHelpText())
		return ExitOK
	}
	switch args[0] {
	case "login":
		_, _ = io.WriteString(a.Stdout, loginHelpText())
		return ExitOK
	case "logout":
		_, _ = io.WriteString(a.Stdout, logoutHelpText())
		return ExitOK
	case "whoami":
		_, _ = io.WriteString(a.Stdout, "用法: aqbot-cli whoami [--profile <名称>] [--url <地址>]\n查询当前已登录设备的服务端身份与权限信息。\n")
		return ExitOK
	case "schema":
		_, _ = io.WriteString(a.Stdout, "用法: aqbot-cli schema [命令...]\n查看服务端下发的命令目录或单条命令的参数详情。\n")
		return ExitOK
	case "skills":
		_, _ = io.WriteString(a.Stdout, skillsHelpText())
		return ExitOK
	case "upgrade":
		_, _ = io.WriteString(a.Stdout, upgradeHelpText())
		return ExitOK
	case "version":
		_, _ = io.WriteString(a.Stdout, "用法: aqbot-cli version\n显示客户端版本信息。\n")
		return ExitOK
	case "images":
		if len(args) >= 2 && args[1] == "upload" {
			_, _ = io.WriteString(a.Stdout, imagesUploadHelpText())
			return ExitOK
		}
	case "images.upload":
		_, _ = io.WriteString(a.Stdout, imagesUploadHelpText())
		return ExitOK
	}

	// Try looking up catalog command help if logged in.
	opts.Help = true
	return a.runCatalogCommand(ctx, opts, args)
}

func globalHelpText() string {
	return `用法: aqbot-cli <命令> [参数...] [全局选项]

本地命令:
  login                 登录并授权本机设备（支持 --start / --code 两步模式）
  logout                撤销当前设备并清理本地凭据（支持 --local）
  whoami                显示当前登录身份与设备信息
  schema [命令...]      查看服务端命令目录或单条命令参数定义
  skills install        安装内置 agent skill（安装和升级时会自动执行）
  skills list           列出内置 agent skill
  skills read [名称]    读取内置 SKILL.md
  images upload <文件>  上传图片资产（≤10 MiB，需 --yes）
  version               显示客户端版本
  upgrade               更新到最新发布版本（--check 只查看）
  help [命令...]        显示帮助

业务命令由服务端按登录身份动态下发，运行 "aqbot-cli schema" 查看完整列表。
"aqbot-cli <分组> --help"（如 activity、shop、guard）列出一组命令，
"aqbot-cli <命令> --help" 说明每个参数。完整用法见 "aqbot-cli skills read"。

全局选项（可放在任意位置）:
  --group <群ID>        目标群 ID（也可用环境变量 AQBOT_GROUP，支持负群号）
  --yes                 确认执行写操作（不带 --yes 时仅预演，退出码 2）
  --dry-run             显式预演写操作（成功返回退出码 0）
  --request-id <ID>     指定幂等请求 ID（缺省自动生成 UUIDv4）
  --format json|table   输出格式（默认 json）
  --timeout <时长>      请求与轮询超时（默认 120s）
  --url <地址>          覆盖服务地址（也可用环境变量 AQBOT_URL）
  --profile <名称>      配置档名称（默认 default）
  --no-wait             写操作返回 operations 后不等待终态
  --help, -h            显示帮助
`
}

func loginHelpText() string {
	return `用法:
  aqbot-cli login [--name <设备名>] [--no-open] [--profile <名称>] [--url <地址>]
  aqbot-cli login --start [--name <设备名>] [--no-open]
  aqbot-cli login --code <6位确认码> [--request-id <ID>]

选项:
  --name <设备名>   自定义设备名称（默认当前主机名）
  --no-open         不自动打开浏览器
  --start           两步登录第一步：输出 JSON 并保存待完成状态
  --code <确认码>   两步登录第二步：使用 6 位确认码完成授权
`
}

func logoutHelpText() string {
	return `用法: aqbot-cli logout [--local] [--profile <名称>]

选项:
  --local   仅删除本地凭据，不要求服务端可达
`
}

func skillsHelpText() string {
	return `用法:
  aqbot-cli skills install        把内置技能装到 ~/.agents/skills，并接入已有的 Claude Code、Codex
  aqbot-cli skills list
  aqbot-cli skills read [aqbot-cli]
`
}

func imagesUploadHelpText() string {
	return `用法: aqbot-cli images upload <图片文件> [--yes | --dry-run]

说明: 上传原始图片到服务端（≤10 MiB，按文件内容自动探测 image/*）。
类型: 写操作（不带 --yes 仅预演，退出码 2）
`
}
