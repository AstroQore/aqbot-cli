package app

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/AstroQore/aqbot-cli/internal/api"
	"github.com/AstroQore/aqbot-cli/internal/auth"
	"github.com/AstroQore/aqbot-cli/internal/catalog"
)

type activeSession struct {
	Profile *auth.ProfileState
	PrivKey ed25519.PrivateKey
	Client  *api.Client
	BaseURL string
	Host    string
}

func (a *App) loadActiveSession(opts GlobalOpts) (*activeSession, error) {
	profile, err := a.Store.LoadProfile(opts.Profile)
	if err != nil {
		return nil, err
	}
	targetURL := profile.URL
	if opts.URLSet {
		targetURL = opts.URL
	}
	normURL, host, err := auth.NormalizeBaseURL(targetURL)
	if err != nil {
		return nil, &catalog.UsageError{Message: err.Error()}
	}
	priv, err := a.Store.LoadKey(opts.Profile, keySlot(host, profile.DeviceID))
	if err != nil {
		return nil, os.ErrNotExist
	}
	client, err := a.newAPIClient(normURL, opts.Timeout)
	if err != nil {
		return nil, &catalog.UsageError{Message: err.Error()}
	}
	return &activeSession{
		Profile: profile,
		PrivKey: priv,
		Client:  client,
		BaseURL: normURL,
		Host:    host,
	}, nil
}

// keySlot names a key by device too, so a login that fails half way cannot pair
// the stored device with another device's key.
func keySlot(host, deviceID string) string { return host + "#" + deviceID }

const catalogTTL = 10 * time.Minute

// syncCatalog returns the command catalogue; fresh allows a recent local copy.
func (a *App) syncCatalog(ctx context.Context, opts GlobalOpts, sess *activeSession, fresh bool) (*catalog.Catalog, string, error) {
	cachePath, err := a.Store.CatalogCachePath(opts.Profile, sess.Profile.DeviceID)
	if err != nil {
		return nil, "", err
	}
	cached, _ := catalog.LoadCache(cachePath)
	etag := ""
	if cached != nil {
		// The server re-checks every command, so a slightly old catalogue only
		// affects local argument parsing.
		if info, statErr := os.Stat(cachePath); fresh && statErr == nil && time.Since(info.ModTime()) < catalogTTL {
			return cached, "", nil
		}
		etag = cached.ETag
	}

	raw, reqID, err := sess.Client.FetchCatalog(ctx, sess.Profile.DeviceID, sess.PrivKey, etag)
	if err != nil {
		return nil, reqID, err
	}
	cat, changed, err := catalog.MergeResponse(cached, raw)
	if err != nil {
		// If server said unchanged but cache was missing/corrupt, retry once with empty etag.
		if etag != "" {
			raw, reqID, err = sess.Client.FetchCatalog(ctx, sess.Profile.DeviceID, sess.PrivKey, "")
			if err != nil {
				return nil, reqID, err
			}
			cat, changed, err = catalog.MergeResponse(nil, raw)
			if err != nil {
				return nil, reqID, err
			}
		} else {
			return nil, reqID, err
		}
	}
	if changed {
		_ = catalog.SaveCache(cachePath, cat)
	} else {
		now := time.Now()
		_ = os.Chtimes(cachePath, now, now)
	}

	if cat.MinClientVersion != "" {
		curVer := a.version()
		if curVer != "" && curVer != "dev" && catalog.CompareSemver(curVer, cat.MinClientVersion) < 0 {
			fmt.Fprintf(a.Stderr, "提示：当前客户端版本 %s 低于服务端最低兼容版本 %s，请运行 aqbot-cli upgrade 升级。\n", curVer, cat.MinClientVersion)
		}
	}
	return cat, reqID, nil
}

func (a *App) runWhoAmI(ctx context.Context, opts GlobalOpts, args []string) int {
	if len(args) > 0 {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", fmt.Sprintf("whoami 不接受额外参数: %s", strings.Join(args, " ")), "", nil, "")
	}
	sess, err := a.loadActiveSession(opts)
	if err != nil {
		ec, code, msg, rID, u := mapError(err)
		return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
	}
	reqCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	data, reqID, err := sess.Client.WhoAmI(reqCtx, sess.Profile.DeviceID, sess.PrivKey)
	if err != nil {
		ec, code, msg, rID, u := mapError(err)
		return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
	}
	return a.emitSuccess(opts.Format, data, reqID, "", nil)
}

func (a *App) runSchema(ctx context.Context, opts GlobalOpts, args []string) int {
	sess, err := a.loadActiveSession(opts)
	if err != nil {
		ec, code, msg, rID, u := mapError(err)
		return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
	}
	reqCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	cat, reqID, err := a.syncCatalog(reqCtx, opts, sess, false)
	if err != nil {
		ec, code, msg, rID, u := mapError(err)
		return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
	}

	if len(args) == 0 {
		items := make([]map[string]any, 0, len(cat.Commands))
		for _, c := range cat.Commands {
			items = append(items, map[string]any{
				"name":         c.Name,
				"summary":      c.Summary,
				"group":        c.Group,
				"write":        c.Write,
				"irreversible": c.Irreversible,
			})
		}
		return a.emitSuccess(opts.Format, map[string]any{
			"etag":               cat.ETag,
			"min_client_version": cat.MinClientVersion,
			"commands":           items,
		}, reqID, "commands", catalog.ColumnList{
			{Key: "name", Label: "COMMAND"},
			{Key: "group", Label: "GROUP"},
			{Key: "write", Label: "WRITE"},
			{Key: "irreversible", Label: "IRREVERSIBLE"},
			{Key: "summary", Label: "SUMMARY"},
		})
	}

	cmd, consumed := cat.MatchCommand(args)
	if cmd == nil || consumed != len(args) {
		want := strings.Join(args, ".")
		return a.emitError(opts.Format, ExitUsageOrPreview, "unknown_command", fmt.Sprintf("目录中未找到命令: %s", want), reqID, nil, "")
	}
	return a.emitSuccess(opts.Format, cmd, reqID, "", nil)
}

func (a *App) runImagesUpload(ctx context.Context, opts GlobalOpts, args []string) int {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", "请提供唯一一个图片文件路径", "", nil, imagesUploadHelpText())
	}
	filePath := args[0]
	info, err := os.Stat(filePath)
	if err != nil {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", fmt.Sprintf("无法读取图片文件: %v", err), "", nil, imagesUploadHelpText())
	}
	if info.IsDir() {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", "图片路径不能是目录", "", nil, imagesUploadHelpText())
	}
	if info.Size() == 0 {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", "图片文件不能为空", "", nil, "")
	}
	if info.Size() > api.MaxImageBytes {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", fmt.Sprintf("图片超过大小限制（最大 %d MiB）", api.MaxImageBytes>>20), "", nil, "")
	}

	f, err := os.Open(filePath)
	if err != nil {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", fmt.Sprintf("打开图片文件失败: %v", err), "", nil, "")
	}
	raw, err := io.ReadAll(io.LimitReader(f, api.MaxImageBytes+1))
	_ = f.Close()
	if err != nil {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", fmt.Sprintf("读取图片文件失败: %v", err), "", nil, "")
	}
	if len(raw) > api.MaxImageBytes {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", fmt.Sprintf("图片超过大小限制（最大 %d MiB）", api.MaxImageBytes>>20), "", nil, "")
	}

	contentType := http.DetectContentType(raw)
	if !strings.HasPrefix(contentType, "image/") {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", fmt.Sprintf("文件不是受支持的图片类型（探测结果: %s）", contentType), "", nil, "")
	}

	reqID := opts.RequestID
	if reqID == "" {
		reqID, _ = auth.GenerateUUIDv4()
	}

	if opts.DryRun || !opts.Yes {
		sum := sha256.Sum256(raw)
		preview := map[string]any{
			"dry_run":      true,
			"command":      "images.upload",
			"file":         filePath,
			"content_type": contentType,
			"size_bytes":   len(raw),
			"sha256":       hex.EncodeToString(sum[:]),
			"irreversible": false,
		}
		if opts.DryRun {
			return a.emitSuccess(opts.Format, preview, reqID, "", nil)
		}
		_ = a.emitSuccess(opts.Format, preview, reqID, "", nil)
		fmt.Fprintln(a.Stderr, "预演完成，未上传图片；确认无误后请加 --yes 执行。")
		return ExitUsageOrPreview
	}

	sess, err := a.loadActiveSession(opts)
	if err != nil {
		ec, code, msg, rID, u := mapError(err)
		return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
	}

	reqCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	data, respReqID, err := sess.Client.UploadImage(reqCtx, sess.Profile.DeviceID, sess.PrivKey, contentType, raw, reqID)
	if err != nil {
		ec, code, msg, rID, u := mapError(err)
		if ec == ExitOutcomeUnknown {
			fmt.Fprintf(a.Stderr, "上传结果未知，请稍后查询已上传图片或重试（request_id=%s）。\n", rID)
		}
		return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
	}
	return a.emitSuccess(opts.Format, data, respReqID, "", nil)
}

func (a *App) runCatalogCommand(ctx context.Context, opts GlobalOpts, args []string) int {
	sess, err := a.loadActiveSession(opts)
	if err != nil {
		ec, code, msg, rID, u := mapError(err)
		return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
	}

	reqCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	cat, catReqID, err := a.syncCatalog(reqCtx, opts, sess, true)
	var cmd *catalog.CommandSpec
	consumed := 0
	if err == nil {
		if cmd, consumed = cat.MatchCommand(args); cmd == nil {
			if cat, catReqID, err = a.syncCatalog(reqCtx, opts, sess, false); err == nil {
				cmd, consumed = cat.MatchCommand(args)
			}
		}
	}
	if err != nil {
		ec, code, msg, rID, u := mapError(err)
		return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
	}
	if cmd == nil {
		// A first word alone ("guard", "shop --help") names a group: list what is under it.
		group := catalog.FormatGroupUsage(cat, strings.SplitN(args[0], ".", 2)[0])
		if group != "" && opts.Help {
			_, _ = io.WriteString(a.Stdout, group)
			return ExitOK
		}
		hint := "运行 aqbot-cli schema 查看可用命令"
		if group != "" {
			hint = fmt.Sprintf("运行 aqbot-cli %s --help 查看这一组的命令", strings.SplitN(args[0], ".", 2)[0])
		}
		return a.emitError(opts.Format, ExitUsageOrPreview, "unknown_command",
			fmt.Sprintf("未知命令: %s（%s）", strings.Join(args, " "), hint), catReqID, nil, group)
	}

	if opts.Help {
		_, _ = io.WriteString(a.Stdout, catalog.FormatUsage(cmd))
		return ExitOK
	}

	var effectiveGroupID *int64
	if cmd.Group != "none" && cmd.Group != "" {
		effectiveGroupID = opts.GroupID
	}

	parsed, err := catalog.ParseCommandArgs(cmd, args[consumed:], a.Stdin, effectiveGroupID)
	if err != nil {
		ec, code, msg, rID, u := mapError(err)
		return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
	}

	rowsHint := ""
	var colsHint catalog.ColumnList
	if cmd.CLI != nil {
		rowsHint = cmd.CLI.Rows
		colsHint = cmd.CLI.Columns
	}

	// Read command path.
	if !cmd.Write {
		payload := api.CommandRequest{
			Params:    parsed.Params,
			GroupID:   effectiveGroupID,
			DryRun:    false,
			RequestID: opts.RequestID,
		}
		data, reqID, err := sess.Client.ExecuteCommand(reqCtx, sess.Profile.DeviceID, sess.PrivKey, cmd.Name, payload, api.RetryModeRead)
		if err != nil {
			ec, code, msg, rID, u := mapError(err)
			return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
		}
		return a.emitSuccess(opts.Format, data, reqID, rowsHint, colsHint)
	}

	// Write command path.
	reqID := opts.RequestID
	if reqID == "" {
		var genErr error
		reqID, genErr = auth.GenerateUUIDv4()
		if genErr != nil {
			return a.emitError(opts.Format, ExitRejected, "internal_error", genErr.Error(), "", nil, "")
		}
	}

	isAPIKeyGen := cmd.CLI != nil && cmd.CLI.Generate == "api_key"

	// Preview / dry-run path.
	if opts.DryRun || !opts.Yes {
		if isAPIKeyGen {
			if _, statErr := os.Stat(parsed.OutPath); statErr == nil {
				return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params",
					fmt.Sprintf("输出文件已存在，拒绝覆盖: %s", parsed.OutPath), reqID, nil, "")
			}
			// Generate ephemeral hash/hint in memory for preview; do NOT create --out file.
			genKey, genErr := catalog.GenerateAPIKey(a.now())
			if genErr != nil {
				return a.emitError(opts.Format, ExitRejected, "key_generation_failed", genErr.Error(), reqID, nil, "")
			}
			parsed.Params["key_id"] = genKey.KeyID
			parsed.Params["token_hash"] = genKey.TokenHash
			parsed.Params["token_hint"] = genKey.TokenHint
		}

		payload := api.CommandRequest{
			Params:    parsed.Params,
			GroupID:   effectiveGroupID,
			DryRun:    true,
			RequestID: reqID,
		}
		data, respReqID, err := sess.Client.ExecuteCommand(reqCtx, sess.Profile.DeviceID, sess.PrivKey, cmd.Name, payload, api.RetryModeRead)
		if err != nil {
			ec, code, msg, rID, u := mapError(err)
			return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
		}
		if opts.DryRun {
			return a.emitSuccess(opts.Format, data, respReqID, "", nil)
		}
		_ = a.emitSuccess(opts.Format, data, respReqID, "", nil)
		if cmd.Irreversible || previewHasIrreversible(data) {
			fmt.Fprintln(a.Stderr, "预演完成（警告：此操作不可逆），尚未执行；确认无误后请加 --yes 执行。")
		} else {
			fmt.Fprintln(a.Stderr, "预演完成，尚未执行；确认无误后请加 --yes 执行。")
		}
		return ExitUsageOrPreview
	}

	// Real write execution (--yes).
	createdOutFile := ""
	if isAPIKeyGen {
		genKey, genErr := catalog.GenerateAPIKey(a.now())
		if genErr != nil {
			return a.emitError(opts.Format, ExitRejected, "key_generation_failed", genErr.Error(), reqID, nil, "")
		}
		if err := createExclusive0600(parsed.OutPath, []byte(genKey.Token+"\n")); err != nil {
			if errors.Is(err, os.ErrExist) {
				return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params",
					fmt.Sprintf("输出文件已存在，拒绝覆盖: %s", parsed.OutPath), reqID, nil, "")
			}
			return a.emitError(opts.Format, ExitRejected, "write_file_failed", fmt.Sprintf("写入 --out 文件失败: %v", err), reqID, nil, "")
		}
		createdOutFile = parsed.OutPath
		parsed.Params["key_id"] = genKey.KeyID
		parsed.Params["token_hash"] = genKey.TokenHash
		parsed.Params["token_hint"] = genKey.TokenHint
	}

	payload := api.CommandRequest{
		Params:    parsed.Params,
		GroupID:   effectiveGroupID,
		DryRun:    false,
		RequestID: reqID,
	}
	data, respReqID, err := sess.Client.ExecuteCommand(reqCtx, sess.Profile.DeviceID, sess.PrivKey, cmd.Name, payload, api.RetryModeWrite)
	if err != nil {
		ec, code, msg, rID, u := mapError(err)
		if rID == "" {
			rID = reqID
		}
		if ec == ExitOutcomeUnknown {
			a.printOutcomeHint(effectiveGroupID, reqID, nil, createdOutFile)
		} else if createdOutFile != "" {
			_ = os.Remove(createdOutFile)
		}
		return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
	}

	// Check if server returned asynchronous operations to poll.
	ops, hasOps := extractOperations(data)
	if !hasOps || len(ops) == 0 || opts.NoWait {
		return a.emitSuccess(opts.Format, data, respReqID, rowsHint, colsHint)
	}

	// Poll ops.get until all operations reach terminal state.
	finalOps, pollErr := a.pollOperations(reqCtx, sess, cat, effectiveGroupID, ops)
	summaryData := map[string]any{"operations": finalOps}
	if pollErr != nil {
		a.printOutcomeHint(effectiveGroupID, reqID, finalOps, createdOutFile)
		return a.emitError(opts.Format, ExitOutcomeUnknown, "outcome_unknown",
			fmt.Sprintf("等待操作终态超时或中断: %v", pollErr), respReqID, summaryData, "")
	}

	succeeded := 0
	failed := 0
	var firstErrCode, firstErrDetail string
	for i, op := range finalOps {
		// An operation can finish normally and still report a refusal.
		if refused, code, detail := businessFailure(op); refused {
			finalOps[i].State, op.State = "failed", "failed"
			op.ErrorCode, op.ErrorDetail = code, detail
			finalOps[i].ErrorCode, finalOps[i].ErrorDetail = code, detail
		}
		switch op.State {
		case "succeeded":
			succeeded++
		case "failed", "cancelled":
			failed++
			if firstErrCode == "" {
				if op.ErrorCode != "" {
					firstErrCode = op.ErrorCode
				} else if op.State == "cancelled" {
					firstErrCode = "operation_cancelled"
				} else {
					firstErrCode = "operation_failed"
				}
				if op.ErrorDetail != "" {
					firstErrDetail = op.ErrorDetail
				} else {
					firstErrDetail = fmt.Sprintf("操作 %s 状态为 %s", op.OperationID, op.State)
				}
			}
		}
	}

	if failed == 0 {
		return a.emitSuccess(opts.Format, summaryData, respReqID, "operations", catalog.ColumnList{
			{Key: "label", Label: "LABEL"},
			{Key: "operation_id", Label: "OPERATION_ID"},
			{Key: "state", Label: "STATE"},
		})
	}
	if succeeded > 0 && failed > 0 {
		return a.emitError(opts.Format, ExitPartial, "partial_success",
			fmt.Sprintf("部分操作成功（成功 %d，失败 %d）", succeeded, failed),
			respReqID, summaryData, "")
	}

	// All operations failed/cancelled.
	if createdOutFile != "" {
		_ = os.Remove(createdOutFile)
	}
	return a.emitError(opts.Format, ExitRejected, firstErrCode, firstErrDetail, respReqID, summaryData, "")
}

// printOutcomeHint says how to find out what happened without doing it twice.
func (a *App) printOutcomeHint(groupID *int64, reqID string, ops []operationItem, keyFile string) {
	group := ""
	if groupID != nil {
		group = fmt.Sprintf(" --group %d", *groupID)
	}
	asked := false
	for _, op := range ops {
		if op.OperationID != "" && !isTerminalOpState(op.State) {
			fmt.Fprintf(a.Stderr, "操作已提交但尚未确认结果，请查询：aqbot-cli ops get %s%s\n", op.OperationID, group)
			asked = true
		}
	}
	switch {
	case keyFile != "":
		// A retry would generate a different key.
		fmt.Fprintf(a.Stderr, "已保留密钥文件 %s；请先查看 API Key 列表，确认它是否已生效。\n", keyFile)
	case !asked:
		fmt.Fprintf(a.Stderr, "写请求结果未知；在原命令后加上 --request-id %s 重试，不会重复执行。\n", reqID)
	}
}

type operationItem struct {
	Label       string `json:"label,omitempty"`
	OperationID string `json:"operation_id"`
	State       string `json:"state"`
	Result      any    `json:"result,omitempty"`
	ErrorCode   string `json:"error_code,omitempty"`
	ErrorDetail string `json:"error_detail,omitempty"`
}

func extractOperations(raw json.RawMessage) ([]operationItem, bool) {
	var wrapper struct {
		Operations []struct {
			Label       string `json:"label"`
			OperationID string `json:"operation_id"`
			ID          string `json:"id"`
			State       string `json:"state"`
			Result      any    `json:"result"`
			ErrorCode   string `json:"error_code"`
			ErrorDetail string `json:"error_detail"`
		} `json:"operations"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil || wrapper.Operations == nil {
		return nil, false
	}
	out := make([]operationItem, 0, len(wrapper.Operations))
	for _, it := range wrapper.Operations {
		id := it.OperationID
		if id == "" {
			id = it.ID
		}
		out = append(out, operationItem{
			Label:       it.Label,
			OperationID: id,
			State:       it.State,
			Result:      it.Result,
			ErrorCode:   it.ErrorCode,
			ErrorDetail: it.ErrorDetail,
		})
	}
	return out, true
}

func businessFailure(op operationItem) (bool, string, string) {
	result, isMap := op.Result.(map[string]any)
	if !isMap || op.State != "succeeded" {
		return false, "", ""
	}
	if ok, isBool := result["ok"].(bool); !isBool || ok {
		return false, "", ""
	}
	text := func(keys ...string) string {
		for _, key := range keys {
			if v, isString := result[key].(string); isString && v != "" {
				return v
			}
		}
		return ""
	}
	code := text("code", "error_code")
	if code == "" {
		code = "operation_failed"
	}
	detail := text("message", "error")
	if detail == "" {
		detail = "操作未完成"
	}
	return true, code, detail
}

func isTerminalOpState(state string) bool {
	return state == "succeeded" || state == "failed" || state == "cancelled"
}

func (a *App) pollOperations(
	ctx context.Context,
	sess *activeSession,
	cat *catalog.Catalog,
	groupID *int64,
	initial []operationItem,
) ([]operationItem, error) {
	ops := make([]operationItem, len(initial))
	copy(ops, initial)

	paramKey := cat.OpsGetParamName()
	interval := a.PollInitial
	if interval <= 0 {
		interval = 500 * time.Millisecond
	}
	maxInterval := a.PollMax
	if maxInterval <= 0 {
		maxInterval = 3 * time.Second
	}

	// A replayed request comes back already finished; its outcome still has to
	// be read once, because a refusal is reported inside the result.
	settled := make([]bool, len(ops))
	for i := range ops {
		settled[i] = ops[i].OperationID == ""
	}
	for first := true; ; first = false {
		pending := 0
		replayed := 0
		for i, op := range ops {
			if settled[i] {
				continue
			}
			pending++
			if isTerminalOpState(op.State) {
				replayed++
			}
		}
		if pending == 0 {
			return ops, nil
		}

		if !first || replayed < pending {
			if err := a.sleep(ctx, interval); err != nil {
				return ops, err
			}
		}

		for i := range ops {
			if settled[i] {
				continue
			}
			raw, _, err := sess.Client.ExecuteCommand(ctx, sess.Profile.DeviceID, sess.PrivKey, "ops.get", api.CommandRequest{
				Params:  map[string]any{paramKey: ops[i].OperationID},
				GroupID: groupID,
			}, api.RetryModeRead)
			if err != nil {
				if ctx.Err() != nil {
					return ops, ctx.Err()
				}
				var ne *api.NetworkError
				if errors.As(err, &ne) {
					// Keep polling until deadline expires.
					continue
				}
				return ops, err
			}
			var status struct {
				ID          string `json:"id"`
				OperationID string `json:"operation_id"`
				State       string `json:"state"`
				Result      any    `json:"result"`
				ErrorCode   string `json:"error_code"`
				ErrorDetail string `json:"error_detail"`
			}
			if err := json.Unmarshal(raw, &status); err == nil {
				if status.State != "" {
					ops[i].State = status.State
				}
				ops[i].Result = status.Result
				ops[i].ErrorCode = status.ErrorCode
				ops[i].ErrorDetail = status.ErrorDetail
				settled[i] = isTerminalOpState(ops[i].State)
			}
		}

		next := time.Duration(float64(interval) * 1.5)
		if next > maxInterval {
			next = maxInterval
		}
		interval = next
	}
}

func previewHasIrreversible(raw json.RawMessage) bool {
	var p struct {
		Irreversible bool `json:"irreversible"`
	}
	return json.Unmarshal(raw, &p) == nil && p.Irreversible
}

func createExclusive0600(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(path)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	cleanup = false
	return nil
}
