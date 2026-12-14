# 将本地记忆 MCP 接到 Gateway

宿主的七工具 Gateway 不直接暴露 `mem_search`。如果 `recalldock gateway list` 中已有本地记忆后端，复用实际 server ID 即可，不要重复登记。纯手工接入时可以用下面的配置创建一个本地记忆后端。

在自己的配置目录保存 `memory-backend.json`，将 executable、项目工作目录和数据目录占位路径替换为真实绝对路径。后端与 Gateway 应使用同一个数据目录。Gateway 只转发基础环境与显式声明的变量，因此此处用 `env` 明确指定后端的 `RECALLDOCK_DATA_DIR`。真实 Agent 项目应先按 [CLI 快速上手](../docs/LOCAL-QUICKSTART.md) 注册并绑定目录。

```json
{
  "mcpServers": {
    "memory": {
      "command": "/absolute/path/to/recalldock",
      "args": ["mcp", "--tools=agent"],
      "cwd": "/absolute/project/root",
      "env": {"RECALLDOCK_DATA_DIR": "/absolute/path/to/recalldock-data"}
    }
  }
}
```

从终端显式登记该配置并发现工具。这里的路径是刚保存的配置文件，`memory-local` 是新后端的 ID；如已被占用，请先检查现有定义，不要覆盖。

```sh
recalldock gateway add --server memory-local \
  --source-file /absolute/config/memory-backend.json \
  --keys mcpServers,memory \
  --description "Local RecallDock memory" --enable --stateful
recalldock gateway discover --server memory-local
recalldock gateway list
recalldock gateway check
```

宿主中让 Agent 先 `tools_find(query="memory")`，再 `tools_describe(server="memory-local", tool="mem_search")`，按返回 Schema 组装 `tools_call`。将当前目录作为真实绝对 `root`，用返回的 `schema_hash` 填入 `expected_schema_hash`；`mem_search` 的 `project` 参数应为当前项目 ID（临时 CLI 演示可用 `docs-demo`），`query` 可用 `schema backup rollback`。默认返回 L0 摘要和实际 observation ID；继续描述并调用 `mem_get_observation`，用该 ID、相同 project 和 `detail="l2"` 读取完整正文。正文应包含演示决策的备份与回滚约束。释放实际返回的 lease，不编造 token。

此示例使用 Gateway 默认 `agent` 信任模式；`strict` 还需要操作人对具体工具和根目录授权，见 [授权模型](../docs/GATEWAY-AUTH.md)。源码中 `--tools=agent` 选择检索、候选和生命周期工具，不授予操作人写入或候选批准权限。
