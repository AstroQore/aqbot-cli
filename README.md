# aqbot-cli

AQ Bot 管理者命令行工具（Go 薄客户端）：负责本机 Ed25519 设备登录、请求签名、按服务端动态目录解析参数以及结构化输出。业务命令与权限校验均由服务端统一控制。

## 安装

macOS 和 Linux：

```bash
curl -fsSL https://raw.githubusercontent.com/AstroQore/aqbot-cli/main/install.sh | sh
```

脚本会下载对应平台的最新版本，校验 SHA-256 后装到 `~/.local/bin/aqbot-cli`。可用 `AQBOT_INSTALL_DIR` 换目录，用 `AQBOT_VERSION=0.2.0` 装指定版本。Windows 从[发布页](https://github.com/AstroQore/aqbot-cli/releases)下载 `.exe`。

安装时会把内置的 agent 技能装到 `~/.agents/skills/aqbot-cli`，并接入已有的 Claude Code 和 Codex；升级时自动刷新，也可以手动运行 `aqbot-cli skills install`。

升级：

```bash
aqbot-cli upgrade          # 下载最新版本，校验后替换当前程序
aqbot-cli upgrade --check  # 只查看是否有新版本
```

## 从源码构建与发布

需要 Go 1.24+：

```bash
make build                  # 生成 ./aqbot-cli
make dist VERSION=0.1.0     # 全平台构建与 dist/SHA256SUMS
```

发布新版本：推送形如 `v0.2.0` 的 tag，GitHub Actions 会跑测试、构建全平台程序并创建 Release。

## 登录与身份

交互式登录（默认连接 `https://lottery.astroqore.org`，可用 `--url` 或 `AQBOT_URL` 覆盖）：

```bash
aqbot-cli login --name my-mac
```

终端会在 stderr 打印 Telegram 授权链接与 8 位配对码，在 Telegram MiniApp 核对配对码并批准后，输入 6 位确认码即可完成绑定。

两步登录（适合自动化 / Agent）：

```bash
aqbot-cli login --start --no-open
aqbot-cli login --code 123456
```

查看当前登录身份与退出：

```bash
aqbot-cli whoami
aqbot-cli logout          # 通知服务端撤销设备并清理本地凭据
aqbot-cli logout --local  # 服务端不可达时仅清理本地凭据
```

## 常用例子

```bash
# 查看当前账号可用的全部命令与单条命令 Schema
aqbot-cli schema
aqbot-cli schema config set

# 读取并按表格输出
aqbot-cli shop orders --group -1001234567890 --format table

# 写操作：不带 --yes 仅预演（退出码 2），加 --yes 正式执行
aqbot-cli config set --group -1001234567890 points_name=金币
aqbot-cli config set --group -1001234567890 points_name=金币 --yes

# 显式预演（退出码 0）
aqbot-cli config set --group -1001234567890 points_name=金币 --dry-run

# 从 JSON 文件创建活动、上传图片（内置命令，同样需 --yes）
aqbot-cli activity create lottery --group -1001234567890 --file lottery.json --yes
aqbot-cli images upload banner.png --yes

# 生成群 API key（明文仅写入 0600 文件，不覆盖已有文件）
aqbot-cli api-keys create --group -1001234567890 --out ./group-key.txt --yes

# 查看内置 Agent Skill
aqbot-cli skills list
aqbot-cli skills read
```

## 退出码

| 退出码 | 含义 |
|---|---|
| `0` | 成功（含 `--dry-run` 预演成功） |
| `2` | 用法错误，或写操作缺少 `--yes` |
| `3` | 网络或服务不可达（含 503 `unavailable`） |
| `4` | 未登录、无权限、业务拒绝、操作 `failed` / `cancelled` |
| `5` | 多个操作部分成功 |
| `6` | 结果未知，需使用原 `--request-id` 重试或用 `ops get` 查询 |
