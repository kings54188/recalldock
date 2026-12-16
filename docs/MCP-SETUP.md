# MCP 宿主接入教程

先完成 [安装](INSTALLATION.md)，在终端运行 `recalldock version` 确认入口可用。宿主会通过 stdio 启动 Gateway；无需预先运行常驻服务。手工配置中的 `/absolute/path/to/recalldock` 必须替换为实际可执行文件的绝对路径；Windows JSON 中可使用 `C:/Users/you/AppData/Local/RecallDock/bin/recalldock.exe`。

配置只接入七工具 Gateway。长期记忆后端和其他 MCP 后端仍需登记、发现；见下方“端到端验证”。完整安装还包含原生插件与生命周期 Hook，手工 MCP 配置本身不等同于完整安装，也不提供可信宿主 session 身份。

## Codex

在 `~/.codex/config.toml`（Windows：`%USERPROFILE%/.codex/config.toml`）合入以下条目。若已有同名条目，编辑原条目，不重复追加。

```toml
[mcp_servers.recalldock_gateway]
command = "/absolute/path/to/recalldock"
args = ["gateway", "serve", "--host", "codex"]
enabled = true
```

完整文件见 [codex.config.toml](../examples/codex.config.toml)。保留现有工具审批策略；宿主审批和 Gateway 的 `agent` / `strict` 信任是两层独立设置。重新启动会话，用 `codex mcp list` 查看服务器状态。

Codex 官方格式说明：[MCP](https://developers.openai.com/codex/mcp)。此处与 RecallDock 安装器的 stdio 参数一致。

## Claude Code

将以下内容保存为独立 JSON 文件，例如 `/absolute/path/claude-gateway.json`。已有文件应合并 `mcpServers`，保留其他条目。

```json
{
  "mcpServers": {
    "recalldock_gateway": {
      "command": "/absolute/path/to/recalldock",
      "args": ["gateway", "serve", "--host", "claude-code"]
    }
  }
}
```

启动时指定该文件：

```sh
claude --mcp-config /absolute/path/claude-gateway.json --strict-mcp-config
```

`--strict-mcp-config` 只加载这个文件里的 MCP 服务器；需要其他服务器时一并列入该文件。安装器生成的 `recalldock-claude` wrapper 使用相同机制；无需再登记一份重复 Gateway。进入 Claude Code 后用 `/mcp` 检查。示例文件：[claude-code.mcp.json](../examples/claude-code.mcp.json)。官方说明：[Claude Code MCP](https://code.claude.com/docs/en/mcp)。

## Antigravity CLI（agy）

使用已安装 RecallDock 发布包中的原生插件；`AGY_PLUGIN` 指向该包的 `marketplace/plugins/antigravity`，不是源码的未打包插件目录。在 Bash 中执行：

```sh
set -eu
AGY_PLUGIN=/absolute/path/to/release/marketplace/plugins/antigravity
agy plugin validate "$AGY_PLUGIN" --strict --json
agy plugin install "$AGY_PLUGIN"
```

插件的 `mcp_config.json` 声明如下（独立样例：[antigravity.mcp.json](../examples/antigravity.mcp.json)）：

```json
{
  "mcpServers": {
    "recalldock": {
      "command": "recalldock",
      "args": ["gateway", "serve", "--host", "antigravity"]
    }
  }
}
```

确保宿主进程的 PATH 可找到 `recalldock`，按宿主提示信任插件，再开新会话。不要在已有原生插件之外重复添加相同 Gateway。插件 manifest 与接入行为以本仓库 `integrations/host-plugins/plugins/antigravity/` 和 [宿主适配说明](HOST-ADAPTERS.md) 为依据。

## DSH（DeepSeek Harness）

在 `~/.dsh/cordis.patch.yml` 的既有 YAML 序列中合入以下 block。若文件原为 `[]`，用此 block 替换空序列；已有相同 id 时只更新其配置。

```yaml
# BEGIN RECALLDOCK GATEWAY
- insert:
  - id: mcp-recalldock-gateway
    name: "@deepseek-ai/dsh-mcp-client"
    config:
      serverName: recalldock_gateway
      transport: stdio
      command: /absolute/path/to/recalldock
      args: [gateway, serve, --host, dsh]
      failOnStartupError: true
# END RECALLDOCK GATEWAY
```

独立文件：[dsh.cordis.patch.yml](../examples/dsh.cordis.patch.yml)。该格式来自 RecallDock 安装器；重新打开 DSH 会话后检查工具列表。DSH 没有可供 RecallDock 验证的可信 SessionStart 通道，不能据此声称父子 Agent 的 Work writer 可区分。详见 [验证范围](HOST-ADAPTERS.md)。

## 端到端验证

1. 宿主 MCP 列表应显示 Gateway 的七个工具：`tools_find`、`tools_describe`、`tools_call`、`tools_release`、`work_find`、`work_read`、`work_checkpoint`。宿主可能为工具名添加前缀。Codex 可用 `codex mcp list` 查看已配置的服务；Claude Code 可用 `/mcp` 查看当前会话状态。
2. 在终端执行 `recalldock gateway list`、`recalldock gateway check`，确认要用的后端已登记且 source 存在。Gateway 不会自动导入宿主直连 MCP。本地记忆后端见 [记忆后端示例](../examples/memory-gateway.md)；外部服务器注册步骤见 [Gateway 管理](GATEWAY-MCP.md)。
3. 对已登记后端运行 `recalldock gateway discover --server SERVER_ID`，其中 `SERVER_ID` 取自 list 的实际结果。
4. 让 Agent 按以下提示验收；将 `/absolute/project/root` 换为真实目录：

   > 查询 /absolute/project/root 的已有 Work；用 tools_find 找记忆检索工具，tools_describe 获取准确 Schema，再 tools_call 搜索 README 演示保存的决策。采用返回的 server、tool 和 schema_hash，若返回 lease 则按响应复用并在结束时释放。回读原文后报告找到的决策；没有结果就如实报告。

Gateway 的 MCP 连通只证明协议可用。新机器仍需一次真实宿主交互验收；各平台已验证范围见 [HOST-ADAPTERS.md](HOST-ADAPTERS.md)，Windows 路径和安装细节见 [WINDOWS.md](WINDOWS.md)。

## 常见连接故障

| 现象 | 排查 |
|---|---|
| 找不到命令 / 启动失败 | 用绝对 executable 路径，检查宿主日志，开新会话 |
| 只见七个工具，找不到 mem_search | 这是 Gateway 接口；确认后端已登记并 discover，再调用 tools_find |
| 搜不到项目记忆 | 进入绑定目录，运行 `recalldock projects current --json`，确认数据目录一致 |
| configuration_or_schema_changed | 检查配置变化，重新 discover；strict 模式重新审查 grant |
| strict 拒绝调用 | 核对 root、schema_hash、参数、session 和有效期，见 [授权模型](GATEWAY-AUTH.md) |
