# 贡献指南

感谢你对 reliable-trade 的关注！

## 开发流程

`main` 始终保持可用，**不直接向 `main` 提交**。每项改动都走「分支 → PR → 合并」：

1. **先同步 `main`，再拉分支**：多人协作时 `main` 随时可能有新合并，切新分支前**务必先 `git pull`**，否则新分支会基于旧代码。一项任务一个分支（如 `feat/timeout-close`、`fix/mq-reconnect`；云端会话的分支名形如 `claude/...`）。
   ```bash
   git switch main && git pull
   git switch -c feat/xxx
   ```
2. **开发并自测**：提交前至少跑通与 CI 相同的检查。
   ```bash
   make fmt && make vet
   make test                 # 单元测试
   make test-integration     # 涉及数据库 / MQ 时（需先 make up）
   ```
3. **推送前再同步一次 `main`**：开发期间别人的 PR 可能已合并。推送或更新 PR 前，把最新 `main` 变基进来，冲突在本地解决并重新跑测试。
   ```bash
   git fetch origin
   git rebase origin/main          # 有冲突：改完 git add <文件>，再 git rebase --continue
   git push --force-with-lease     # 分支已推送过时需要；只对自己的分支这样做
   ```
4. **推送分支并发起 PR**：PR 描述写清改了什么、为什么、怎么验证的。
5. **评审与 CI**：等 PR 上的 `test` 检查通过、维护者评审确认后再合并。所有 CI 路径均运行 Git 历史密钥扫描。只改 README、更新日志、贡献指南或已知文档目录下的 Markdown 时，CI 另外检查新增的空白错误与冲突标记。其他改动会运行完整测试、应用编译、镜像构建与扫描。推送到 `main` 用同样的规则判断（与推送前的 `main` 比较）：纯文档合并不构建也不推送镜像，其他合并执行完整发布流程。发布标签始终执行完整流程。同一个 PR 推了新提交时，旧的 CI 运行会被自动取消。
6. **合并后删除分支**，下一项任务回到第 1 步，从最新 `main` 开始。

### Issue 与 PR 的关系

- **里程碑任务**（如 [V0.2](https://github.com/EthanChenLabs/reliable-trade/milestone/1)）：在 PR 描述里写 `Closes #N`，合并后 issue 自动关闭。
- **开发中顺手发现的小 bug**：直接开 PR 修复，不必先建 issue；在 PR 描述里说明现象和原因即可。

### 提交说明

采用 `类型(范围): 简述` 的格式，简述用中文，例如：

```
feat: 下单事务、库存预扣、幂等键与模拟支付回调
fix(mq): RabbitMQ 断线后自动重连，/readyz 随之恢复
docs: 核心状态机、ER 图与 ADR 0001
```

常用类型：`feat` 新功能、`fix` 修复、`docs` 文档、`test` 测试、`refactor` 重构、`chore` 杂项。涉及架构取舍的改动，在 `docs/adr/` 补一篇 ADR。

## 本地运行最新代码

PR 合并后，本机同步并重新编译：

```bash
git switch main && git pull
go build -o bin/ ./cmd/...      # 编译全部命令到 bin/（Windows 下生成 .exe）
go run ./cmd/migrate up         # 有新迁移时执行
```

以下文件只在本机使用，**不提交到仓库**（已加入 `.gitignore`）：

- `dev-env.ps1`：本机环境变量（`RT_*` 配置、密钥等）
- `deploy/compose/docker-compose.local.yml`：本机 Compose 覆盖

## 问题反馈

在 GitHub Issues 中描述现象、复现步骤和期望结果；与里程碑相关的请打上对应标签（如 `area:交易`、`area:部署`）。

安全漏洞请按 [安全问题报告](SECURITY.md) 中的私密渠道提交。
