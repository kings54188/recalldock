# Guards v2 设计决策

基线为 `f1e8f33`。`backup/a3.8-archived-20261129` 用于比对当时部署行为。该归档包含二进制、扩大的宿主安装逻辑及原来的注入路径，因此从干净的共同基线选择性重用组件。源码改动限定在独立 worktree，临时夹具使用隔离 HOME 和仓库外临时目录，历史证据只读。

## 证据与边界

- DSH 的 `additionalContexts` 会进入 next-step inbox。旧插件产生 `source: "system"` 且缺 `id` 的用户消息。V4 要求结构化 producer source，AgentInbox 对两种队列共用去重集合。重复的 undefined ID 还会在同一待处理批次冲突。主样本有 39 条实际注入消息，含 43 条告警。相邻请求用量显示命中率总体稳定，格式破坏成立，费用因果未成立。
- 正常允许路径保持宿主原始消息和 MCP 内容顺序、文本、structuredContent 与错误标记。只有真实拒绝在对应调用返回 MCP 工具错误。Gateway 在 _meta 保留 lease，使用现有 tools_describe 显式找回宿主隐藏的 lease。
- Claude Code、Codex、Antigravity 的候选插件只保留生命周期登记，启动与恢复也不产生模型上下文。遗留运行时 hook 收到中性响应。DSH 兼容模块停止注册 tool hook，遗留 stdio bridge 只回传关联 ID 和许可。宿主入口与配置迁移保持现有边界。

## 模块取舍

| 模块 | 证据与决定 | 运行边界 |
| --- | --- | --- |
| Continuity | 自动挑最近 Work lane 会把普通工具调用误记到无关任务。保留 WAL 和恢复能力。 | 仅显式指定现有 active/blocked lane 的 Gateway 调用记 intent。未知 dispatch 保留未决状态。复用 a3.8 的 WAL 中段损坏保护，发现后拒绝截断后续有效帧。 |
| RABM | 结构循环和资源增长会把正常资料收集、文稿迭代算作异常。 | 暂停实时 RABM，保留独立模型、研究实现和诊断。旧模式仍可读取。再次启用前以编译或测试的明确失败、同一操作重复、无实质进展作候选信号，并对论文与表格迭代单独验收。 |
| Privacy | 手机正则匹配任意形似手机号的数字，路径子串及通用邮箱在命令文本中造成告警，归档的 Gateway 警告还追加 MCP 文本。 | 脱敏复制仅用于显式离线流程。运行时强凭证规则及明确路径字段，warn 写去重 stderr，strict 返回完整工具错误。旧 redact 配置按同样的强信号拒绝策略运行，避免继续改写。 |
| Verifier | 停止钩子会把未验证工具执行解释为任务未完成。 | 仅显式 Work 完成状态验证操作者契约和未决写入。 |
| Retry | 原实现用错误文本的排除列表猜测未派发。 | 仅凭 Gateway 在明确启动阶段分类的瞬态传输错误重试。已经或可能派发的调用不会自动重放。 |
| CLI/UI | 配置意图、挂载文件与实际执行能力混在一起。 | 显示候选当前边界、旧挂载与操作方式。保留配置读取与回滚兼容性。 |

候选保持 Go 1.25.10 模块下限，由本机 Go 1.27.4 构建。新路径无需新增常驻子进程、后台协程或历史迁移。调用失败可按 WAL 证据核验，回滚只涉及候选 worktree。

## 使用入口

- `tools_call` 的可选 `work_lane` 关联计划中的副作用。传入已有 active 或 blocked 的精确 lane。未指定时走普通 Gateway 路径。
- Gateway 的正常结果保留后端内容。`_meta.recalldock_lease` 接续原调用。隐藏该元数据的宿主可以调用 `tools_describe(server, lease_root)` 找回同一 Gateway 会话的租约，再调用 `tools_release`。
- `recalldock doctor guards --root ABS_PATH --lane LANE` 检查运行档位与未决记录。旧 RABM 模式只启用模型完整性诊断。旧 `redact` 按 `strict` 拒绝已检测到的高置信凭证和受保护路径。
