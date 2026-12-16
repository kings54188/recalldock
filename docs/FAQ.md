# FAQ

## 会上传聊天记录吗？

默认本地保存选定的长期知识和 Work，不采集完整聊天记录。用户主动配置的外部 MCP 后端或网络功能有自己的数据路径；详见 [隐私与网络行为](PRIVACY.md)。

## 七个工具是不是只能接七个 MCP？

七个是 Gateway 向宿主暴露的固定接口数量。登记表最多支持 200 个后端；Agent 按 `tools_find → tools_describe → tools_call` 按需加载。宿主直连 MCP 不会自动导入 Gateway，详见 [Gateway 管理](GATEWAY-MCP.md)。

## 为什么必须绑定项目？同名文件夹会共用记忆吗？

项目采用显式身份和目录绑定，不凭文件夹名推断。`projects create` 创建身份，`projects bind` 绑定目录。嵌套目录继承最近绑定；已绑定主仓库的 Git linked worktree 可以复用知识项目，而 Work root 仍独立。README 的短演示使用操作人 CLI 支持的显式项目名称；这不授予 Agent 未绑定项目的写权限。注册项目 ID 的写入始终需要匹配绑定，即使传入 `--project prj-…` 也不能省略绑定。见 [快速上手](LOCAL-QUICKSTART.md)。

## search 没结果，是否数据丢了？

先在项目目录运行 `recalldock projects current --json`，确认绑定和 `RECALLDOCK_DATA_DIR` 与保存时一致。用 `recalldock search "keyword" --scope project --json` 缩小到项目知识。没有匹配不代表数据丢失；中文可试一个正文中的具体词。演示脚本每次使用全新数据目录，之前的数据仍留在上次输出的路径。

## save 与候选准入有何区别？

CLI `save` 是操作人显式创建知识的入口；Agent 通常通过记忆后端提交有来源证据的候选，再由准入规则处理。不要把 CLI 演示理解成所有 Agent 内容都会自动成为长期知识。相同 topic 的修改应读取现有记录并按 snapshot CAS 更新，而不是重复 save；见 [CLI 指南](LOCAL-QUICKSTART.md)。

## Work 与长期知识有何区别？

`recalldock.db` 存稳定决策与已验证经验；独立的 `operations.db` 存目标、进度、下一步和阻塞。Work 按准确的 root 与 lane 隔离，写入使用 expected generation 防止覆盖他人更新。不要把任务日志存为长期知识。

## 能在不同宿主间继续任务吗？

同机宿主可以使用同一份本地数据，但需要各自配置 MCP，并使用准确的目录与 lane。手工 MCP 配置不创建可信宿主 session 身份。Windows 原生进程与 WSL2 不应并发共用 SQLite 文件；各宿主验证范围见 [HOST-ADAPTERS.md](HOST-ADAPTERS.md)。

## agent 与 strict 应该选哪个？

`agent` 是本地单用户默认模式，复用操作人登记的后端，仍检查配置和 live Schema。`strict` 额外要求与工具 Schema、root 等匹配的明确 grant；写操作还约束参数、session 与有效期。宿主自身审批仍生效。详见 [授权模型](GATEWAY-AUTH.md)。

## 更新后端后为什么报 configuration_or_schema_changed？

命令、参数、环境或 Schema 变化会使旧目录、授权或 lease 失效。先核对变化，再对该后端执行 `gateway discover`；strict 模式审查并更新 grant。不要沿用旧 schema_hash 或旧 lease 强行重试。

## 数据在哪，怎样备份和撤销文档演示？

默认 Linux 为 `~/.recalldock`，Windows 为 `%LOCALAPPDATA%/RecallDock`。`RECALLDOCK_DATA_DIR` 可改为独立绝对路径。升级前分别执行 `recalldock backup --json` 和 `recalldock work backup`。隔离演示不安装、不改宿主配置，退出子 Shell 即恢复原环境；临时数据路径会打印出来供检查，不自动删除。安装回滚见 [INSTALLATION.md](INSTALLATION.md)。

## 怎么判断接入成功？

终端 `version` 只验证二进制；MCP 握手只验证协议。还要在真实宿主中看到七工具、发现记忆后端并读回演示决策，参见 [接入教程](MCP-SETUP.md)。Linux 协议样例通过不等于 Windows 或所有宿主实时交互均通过。
