# 可复制示例

| 示例 | 用途 |
|---|---|
| [隔离记忆演示](quickstart.md) | 新临时 HOME、项目与数据目录中 save → search（操作人 CLI 显式项目别名） |
| [记忆维护](memory-maintenance.md) | 查看项目记忆评分、生成日期简报、运行健康检查、导入外部对话导出 |
| [本地记忆后端](memory-gateway.md) | 将 RecallDock 记忆 MCP 登记到 Gateway，发现和调用检索工具 |
| [Codex TOML](codex.config.toml) | 合入 `~/.codex/config.toml` 的最小 stdio 条目 |
| [Claude Code JSON](claude-code.mcp.json) | 通过 `--mcp-config` 指定 |
| [Antigravity JSON](antigravity.mcp.json) | 原生插件中的 MCP 声明形态 |
| [DSH YAML](dsh.cordis.patch.yml) | 合入 `cordis.patch.yml` 的 managed block |

配置文件里的 `/absolute/path/to/recalldock` 是占位符，必须替换为实际 executable 路径。不要用示例整文件覆盖既有配置；同名条目编辑更新，其他条目保留。完整操作与宿主验证边界见 [MCP 接入教程](../docs/MCP-SETUP.md)。本目录只含文档与配置样例，不自动安装或运行后端。
