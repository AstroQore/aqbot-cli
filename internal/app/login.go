package app

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/AstroQore/aqbot-cli/internal/api"
	"github.com/AstroQore/aqbot-cli/internal/auth"
)

func (a *App) runLogin(ctx context.Context, opts GlobalOpts, args []string) int {
	var (
		deviceName string
		noOpen     bool
		startOnly  bool
		codeFlag   string
		hasCode    bool
	)

	for i := 0; i < len(args); i++ {
		tok := args[i]
		if !strings.HasPrefix(tok, "--") {
			return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", fmt.Sprintf("login 不接受位置参数: %s", tok), "", nil, loginHelpText())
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
				return "", fmt.Errorf("参数 --%s 缺少取值", name)
			}
			i++
			return args[i], nil
		}
		switch name {
		case "name":
			v, err := consumeVal()
			if err != nil {
				return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", err.Error(), "", nil, loginHelpText())
			}
			deviceName = strings.TrimSpace(v)
		case "no-open":
			if hasEq {
				noOpen = eqVal == "true" || eqVal == "1"
			} else {
				noOpen = true
			}
		case "start":
			if hasEq {
				startOnly = eqVal == "true" || eqVal == "1"
			} else {
				startOnly = true
			}
		case "code":
			v, err := consumeVal()
			if err != nil {
				return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", err.Error(), "", nil, loginHelpText())
			}
			codeFlag = strings.TrimSpace(v)
			hasCode = true
		default:
			return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", fmt.Sprintf("未知参数: --%s", name), "", nil, loginHelpText())
		}
	}

	if startOnly && hasCode {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", "--start 与 --code 不能同时使用", "", nil, loginHelpText())
	}

	if hasCode {
		return a.runLoginCompleteTwoStep(ctx, opts, codeFlag)
	}

	if deviceName == "" {
		if h, err := os.Hostname(); err == nil && strings.TrimSpace(h) != "" {
			deviceName = strings.TrimSpace(h)
		} else {
			deviceName = "unknown"
		}
	}

	baseURL := auth.DefaultBaseURL
	if opts.URLSet {
		baseURL = opts.URL
	}
	normURL, host, err := auth.NormalizeBaseURL(baseURL)
	if err != nil {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", err.Error(), "", nil, "")
	}

	reqCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	client, err := a.newAPIClient(normURL, opts.Timeout)
	if err != nil {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", err.Error(), "", nil, "")
	}

	pub, priv, err := auth.GenerateKeyPair()
	if err != nil {
		return a.emitError(opts.Format, ExitRejected, "key_generation_failed", err.Error(), "", nil, "")
	}
	pubB64 := auth.EncodeBase64URL(pub)

	startData, reqID, err := client.LoginStart(reqCtx, api.LoginStartRequest{
		PublicKey:     pubB64,
		DeviceName:    deviceName,
		Platform:      runtime.GOOS + "/" + runtime.GOARCH,
		ClientVersion: a.version(),
	})
	if err != nil {
		ec, code, msg, rID, u := mapError(err)
		return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
	}

	// Verify pairing code locally before displaying or opening anything.
	localPairing := auth.PairingCode(pub, startData.RequestID)
	if !strings.EqualFold(localPairing, strings.TrimSpace(startData.Pairing)) {
		return a.emitError(opts.Format, ExitRejected, "pairing_mismatch",
			fmt.Sprintf("配对码校验失败（本地 %s != 服务端 %s），已中止登录", localPairing, startData.Pairing),
			reqID, nil, "")
	}

	if startOnly {
		pending := &auth.PendingLogin{
			URL:        normURL,
			RequestID:  startData.RequestID,
			Pairing:    localPairing,
			Link:       startData.Link,
			DeviceName: deviceName,
			PublicKey:  pubB64,
			ExpiresAt:  a.now().Add(time.Duration(startData.ExpiresIn) * time.Second).Unix(),
		}
		if err := a.Store.SavePendingLogin(opts.Profile, host, pending, priv); err != nil {
			return a.emitError(opts.Format, ExitRejected, "store_error", err.Error(), reqID, nil, "")
		}
		if !noOpen {
			a.tryOpenTelegramLink(startData.Link)
		}
		return a.emitSuccess(opts.Format, startData, reqID, "", nil)
	}

	// Interactive mode: print link & pairing code to stderr, try opening browser, read 6-digit code from stdin.
	fmt.Fprintf(a.Stderr, "请在 Telegram 打开以下链接授权登录：\n  %s\n配对码：%s\n", startData.Link, localPairing)
	if !noOpen {
		a.tryOpenTelegramLink(startData.Link)
	}

	scanner := bufio.NewScanner(a.Stdin)
	var lastErr error
	for {
		fmt.Fprint(a.Stderr, "请输入授权页显示的 6 位确认码: ")
		if !scanner.Scan() {
			if scanErr := scanner.Err(); scanErr != nil {
				return a.emitError(opts.Format, ExitRejected, "read_error", fmt.Sprintf("读取确认码失败: %v", scanErr), reqID, nil, "")
			}
			if lastErr != nil {
				ec, code, msg, rID, u := mapError(lastErr)
				return a.emitError(opts.Format, ec, code, msg, rID, nil, u)
			}
			return a.emitError(opts.Format, ExitRejected, "cancelled", "未输入确认码，登录已取消", reqID, nil, "")
		}
		code := strings.TrimSpace(scanner.Text())
		if code == "" {
			continue
		}

		compCtx, compCancel := context.WithTimeout(ctx, opts.Timeout)
		completeData, compReqID, err := client.LoginComplete(compCtx, startData.RequestID, code, priv)
		compCancel()
		if err != nil {
			lastErr = err
			var ae *api.APIError
			if errors.As(err, &ae) {
				if ae.Code == "authorization_pending" {
					fmt.Fprintln(a.Stderr, "尚未在 Telegram 批准此次登录，请先在 Telegram 完成批准后重新输入 6 位确认码。")
					continue
				}
				if ae.Code == "invalid_code" {
					fmt.Fprintf(a.Stderr, "确认码错误（%s），请重新输入。\n", ae.Message)
					continue
				}
			}
			ec, ecode, msg, rID, u := mapError(err)
			return a.emitError(opts.Format, ec, ecode, msg, rID, nil, u)
		}

		// Login succeeded: now replace credentials atomically!
		return a.persistCompletedLogin(opts, normURL, host, deviceName, completeData, priv, compReqID)
	}
}

func (a *App) runLoginCompleteTwoStep(ctx context.Context, opts GlobalOpts, code string) int {
	if code == "" {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", "--code 不能为空", "", nil, loginHelpText())
	}

	pending, priv, pendingHost, err := a.Store.LoadPendingLogin(opts.Profile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return a.emitError(opts.Format, ExitRejected, "no_pending_login", "没有待完成的登录请求，请先运行 aqbot-cli login --start", "", nil, "")
		}
		return a.emitError(opts.Format, ExitRejected, "store_error", err.Error(), "", nil, "")
	}

	requestID := pending.RequestID
	if opts.RequestID != "" && opts.RequestID != pending.RequestID {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params",
			fmt.Sprintf("--request-id (%s) 与待完成登录 (%s) 不一致", opts.RequestID, pending.RequestID),
			"", nil, "")
	}

	targetURL := pending.URL
	targetHost := pendingHost
	if opts.URLSet {
		norm, h, err := auth.NormalizeBaseURL(opts.URL)
		if err != nil {
			return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", err.Error(), "", nil, "")
		}
		targetURL = norm
		targetHost = h
	}

	reqCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	client, err := a.newAPIClient(targetURL, opts.Timeout)
	if err != nil {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", err.Error(), "", nil, "")
	}

	completeData, compReqID, err := client.LoginComplete(reqCtx, requestID, code, priv)
	if err != nil {
		var ae *api.APIError
		if errors.As(err, &ae) {
			switch ae.Code {
			case "authorization_pending":
				fmt.Fprintln(a.Stderr, "尚未在 Telegram 批准此次登录，请先在 Telegram 完成批准后再执行 aqbot-cli login --code <6位码>。")
			case "login_expired":
				_ = a.Store.DeletePendingLogin(opts.Profile, pendingHost)
			}
		}
		ec, ecode, msg, rID, u := mapError(err)
		return a.emitError(opts.Format, ec, ecode, msg, rID, nil, u)
	}

	codeExit := a.persistCompletedLogin(opts, targetURL, targetHost, pending.DeviceName, completeData, priv, compReqID)
	if codeExit == ExitOK {
		_ = a.Store.DeletePendingLogin(opts.Profile, pendingHost)
	}
	return codeExit
}

func (a *App) persistCompletedLogin(
	opts GlobalOpts,
	normURL, host, deviceName string,
	data *api.LoginCompleteData,
	priv ed25519.PrivateKey,
	reqID string,
) int {
	// Load old profile so we can clean up stale catalog cache after replacement.
	oldProfile, _ := a.Store.LoadProfile(opts.Profile)

	if err := a.Store.SaveKey(opts.Profile, keySlot(host, data.DeviceID), priv); err != nil {
		return a.emitError(opts.Format, ExitRejected, "store_error", err.Error(), reqID, nil, "")
	}

	newState := &auth.ProfileState{
		URL:        normURL,
		DeviceID:   data.DeviceID,
		DeviceName: deviceName,
		UserID:     data.User.ID,
		UserName:   data.User.Name,
		Mode:       data.Mode,
		ExpiresAt:  data.ExpiresAt,
	}
	if err := a.Store.SaveProfile(opts.Profile, newState); err != nil {
		return a.emitError(opts.Format, ExitRejected, "store_error", err.Error(), reqID, nil, "")
	}

	if oldProfile != nil && oldProfile.DeviceID != "" && oldProfile.DeviceID != data.DeviceID {
		if _, oldHost, err := auth.NormalizeBaseURL(oldProfile.URL); err == nil {
			_ = a.Store.DeleteKey(opts.Profile, keySlot(oldHost, oldProfile.DeviceID))
		}
		a.Store.DeleteCatalogCache(opts.Profile, oldProfile.DeviceID)
	}

	return a.emitSuccess(opts.Format, data, reqID, "", nil)
}

func (a *App) tryOpenTelegramLink(link string) {
	if !strings.HasPrefix(link, "https://t.me/") {
		fmt.Fprintln(a.Stderr, "警告：登录链接不是 https://t.me/ 开头，已拒绝自动打开浏览器。")
		return
	}
	opener := a.OpenBrowser
	if opener == nil {
		opener = openSystemBrowser
	}
	if err := opener(link); err != nil {
		fmt.Fprintf(a.Stderr, "提示：未能自动打开浏览器，请手动复制上方链接打开（%v）。\n", err)
	}
}

func openSystemBrowser(link string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", link)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", link)
	default:
		cmd = exec.Command("xdg-open", link)
	}
	return cmd.Start()
}

func (a *App) runLogout(ctx context.Context, opts GlobalOpts, args []string) int {
	localOnly := false
	for _, tok := range args {
		switch tok {
		case "--local", "--local=true":
			localOnly = true
		case "--local=false":
			localOnly = false
		default:
			return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", fmt.Sprintf("未知参数: %s", tok), "", nil, logoutHelpText())
		}
	}

	profile, err := a.Store.LoadProfile(opts.Profile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if localOnly {
				_ = a.Store.DeletePendingLogin(opts.Profile, "")
				return a.emitSuccess(opts.Format, map[string]any{
					"logged_out": true,
					"local_only": true,
					"profile":    opts.Profile,
				}, "", "", nil)
			}
			return a.emitError(opts.Format, ExitRejected, "unauthenticated", "当前 profile 未登录", "", nil, "")
		}
		return a.emitError(opts.Format, ExitRejected, "store_error", err.Error(), "", nil, "")
	}

	targetURL := profile.URL
	if opts.URLSet {
		targetURL = opts.URL
	}
	normURL, host, err := auth.NormalizeBaseURL(targetURL)
	if err != nil {
		return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", err.Error(), "", nil, "")
	}

	reqID := ""
	if !localOnly {
		priv, kerr := a.Store.LoadKey(opts.Profile, keySlot(host, profile.DeviceID))
		if kerr != nil {
			return a.emitError(opts.Format, ExitRejected, "unauthenticated", "未找到本机设备密钥；如需仅清理本地状态请使用 --local", "", nil, "")
		}
		reqCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
		client, err := a.newAPIClient(normURL, opts.Timeout)
		if err != nil {
			return a.emitError(opts.Format, ExitUsageOrPreview, "invalid_params", err.Error(), "", nil, "")
		}
		_, rID, err := client.Logout(reqCtx, profile.DeviceID, priv)
		reqID = rID
		if err != nil {
			var ae *api.APIError
			if errors.As(err, &ae) && ae.Code == "device_revoked" {
				// Already revoked server-side; proceed with local cleanup.
			} else {
				ec, code, msg, errReqID, u := mapError(err)
				// An unauthenticated answer may only mean a wrong clock: the device can still be live.
				fmt.Fprintln(a.Stderr, "提示：设备可能仍然有效，可在 MiniApp 的 CLI 设备页撤销；仅删除本地凭据请运行 aqbot-cli logout --local")
				return a.emitError(opts.Format, ec, code, msg, errReqID, nil, u)
			}
		}
	}

	// Delete local credentials & cache.
	if _, profHost, err := auth.NormalizeBaseURL(profile.URL); err == nil {
		_ = a.Store.DeleteKey(opts.Profile, keySlot(profHost, profile.DeviceID))
		_ = a.Store.DeletePendingLogin(opts.Profile, profHost)
	}
	if host != "" {
		_ = a.Store.DeleteKey(opts.Profile, keySlot(host, profile.DeviceID))
		_ = a.Store.DeletePendingLogin(opts.Profile, host)
	}
	_ = a.Store.DeleteProfile(opts.Profile)
	a.Store.DeleteCatalogCache(opts.Profile, profile.DeviceID)

	return a.emitSuccess(opts.Format, map[string]any{
		"logged_out": true,
		"local_only": localOnly,
		"profile":    opts.Profile,
		"device_id":  profile.DeviceID,
	}, reqID, "", nil)
}
