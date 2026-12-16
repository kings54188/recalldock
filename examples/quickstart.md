# 隔离记忆演示

适用于 Linux Bash，要求 PATH 中已安装 `recalldock`。数据和工作目录都在新建的 `/tmp` 目录内，不会复用 RecallDock 默认数据库。演示结束会保留该目录并打印位置，供检查。

示例用显式项目别名进行操作人 CLI 演示，不注册或绑定项目目录。请在子 Shell 中复制运行整段（括号结束会恢复当前 Shell 的 HOME 与数据目录设置）：

```sh
(
set -eu
DEMO_ROOT=$(mktemp -d /tmp/recalldock-demo.XXXXXX)
test -n "$DEMO_ROOT" || { echo "mktemp returned an empty path" >&2; exit 1; }
DEMO_ROOT=$(realpath "$DEMO_ROOT")
test -n "$DEMO_ROOT" || { echo "realpath returned an empty path" >&2; exit 1; }
case "$DEMO_ROOT" in /|/tmp|/home|/home/*) echo "Unexpected unsafe demo path: $DEMO_ROOT" >&2; exit 1 ;; esac
export HOME="$DEMO_ROOT/home"
export RECALLDOCK_DATA_DIR="$DEMO_ROOT/data"
mkdir -p "$HOME" "$RECALLDOCK_DATA_DIR"
cd "$DEMO_ROOT"
recalldock version
recalldock save "Keep migrations reversible" "Before changing a schema, take a backup and keep a rollback path." --project docs-demo --type decision --topic docs-demo/migrations
recalldock search "schema backup rollback" --project docs-demo --json
echo "Demo data and project: $DEMO_ROOT"
)
```

预期结果：最后的 JSON 搜索结果 `results` 中有一条记录，`selected_content` 为 `Before changing a schema, take a backup and keep a rollback path.`。关闭 Shell 只会结束临时环境变量，不会删除数据目录。以后不再需要演示数据时，请按自己的常规清理流程处理打印出的目录。

此演示覆盖本地记忆 CLI，不包含 MCP 宿主握手。宿主配置和实时验收边界见 [MCP 接入教程](../docs/MCP-SETUP.md)。
