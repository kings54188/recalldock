# 合成防护探针与导出指纹

在仓库根运行：

```sh
python3 -I -B tools/guardcanary.py
```

脚本仅构造合成邮箱、假 token、假受保护路径和假私钥头，在临时目录调用真实导出扫描器，并通过 Go 辅助程序调用真实 privacy API。覆盖正常对照、脱敏副本、secret 拒绝、Base64、跨 JSON 字段拼接、无效 JSON 的文本回退和检查预算超限。不会读取真实配置、数据库或凭证，也不会连接后端。结果仅含探针 ID、规则 ID、状态和完整 SHA-256，不包含输入、脱敏后的副本或命中原文。非零退出表示需检查规则变化。

`make gate-fast` 每次执行本探针。建议每周以及规则或发布候选变化后手工运行同一命令，并保存 JSON 输出；比较 `source_sha256` 可识别规则或探针源码漂移。无需修改生产定时器或网关配置。本任务不安装定时任务。该探针证明当前源码的扫描/脱敏行为，不证明部署中的 strict 开关或供应商的隐私承诺。

导出工具 `tools/export-public.py` 在复制前计算每个公开候选文件的完整 SHA-256，复制后验证目标文件集合与字节，并再次检查源指纹未变化。导出 JSON 的 `fingerprints` 为逐文件摘要，`manifest_sha256` 为排序键、紧凑 JSON 的 manifest 语义摘要，`scanner_sha256` 为当前扫描器源码摘要。将 JSON 保存在导出目录之外作为本地核对记录，不把它混入公开文件集合。

对尚未编辑的导出副本重新核对：

```sh
python3 -I -B tools/export-public.py --source . --check --target /tmp/dedicated-public-export
```

显式 `--target` 会同时比较当前 source 的 allowlist 集合与完整 SHA-256；篡改、缺失、额外文件均失败。不带 `--target` 的 `--check` 保留仅扫描当前目录的用法。此校验要求保留对应源码版本；源码变更后应切回原提交或重新导出。摘要验证字节一致性，不判断内容是否适合公开，也不能抵抗同时篡改源码和记录的同 UID 进程。
