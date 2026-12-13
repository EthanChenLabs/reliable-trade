# V0.2 公开前安全与许可证检查

基线为合并模拟交易演示后的 `main`（`445fa8190ce0a87274f7f0cbf7e83147b76a4f82`）。

## Git 历史与数据

- [x] 从完整克隆扫描本地分支、已抓取的远端分支和标签，共 57 个可达提交。Gitleaks v8.30.1 报告 6 个命中。逐条核对后确认是签名与配置校验的 3 个单元测试常量，在原始提交和合并提交中各命中一次。登记这 6 个精确指纹后重跑，扫描通过。
- [x] 核对历史路径、部署和配置示例、初始化与压测数据、迁移和演练报告。在检查范围内未发现生产配置、真实交易或用户数据，也未发现明确的公司专有代码来源。公开前由维护者确认代码归属、提交者信息及演练材料均可公开。
- [x] PR、`main` 推送和发布标签均扫描当前提交历史，包括纯 Markdown 改动。扫描失败时，汇总 `test` 失败，镜像发布不会执行。
- [ ] 仓库公开时启用 GitHub 私密漏洞报告，并确认 [SECURITY.md](../../SECURITY.md) 的入口可用。[GitHub 配置说明](https://docs.github.com/en/code-security/how-tos/report-and-fix-vulnerabilities/configure-vulnerability-reporting/configure-for-a-repository)

复查前先同步远端分支和标签。下面的命令包括合并提交相对各父提交的差异，输出脱敏。

```bash
git fetch --prune --tags origin
gitleaks git --log-opts='--all HEAD --full-history -m' --redact=100 --no-banner .
```

## Go 依赖与镜像分发

- [x] 使用 go-licenses v2.0.1 检查 `linux/amd64`、`CGO_ENABLED=0` 下的应用及测试包。默认构建报告 31 个第三方许可条目。另测 `sonic`、`go_json`、`jsoniter` 构建标签，四组均通过许可清单。工具对带汇编的包报告了分析限制，已核对相关包归属的上游模块许可。
- [x] 核对以下许可与项目采用 MIT 的兼容性及镜像分发时的义务。

| 许可 | 分发检查 |
| --- | --- |
| MIT、BSD-2-Clause、BSD-3-Clause | 随镜像保留上游许可证和版权声明。 |
| Apache-2.0 | 保留许可证及适用的 `NOTICE`。`gopkg.in/yaml.v3` 的许可原文同时包含 MIT 和 Apache-2.0。 [Apache 2.0 分发条款](https://www.apache.org/licenses/LICENSE-2.0#redistribution) · [YAML 上游许可证](https://github.com/go-yaml/yaml/blob/v3.0.1/LICENSE) |
| MPL-2.0 | `github.com/go-sql-driver/mysql` 以未修改的上游版本编入二进制。随镜像提供其许可证及与实际版本匹配的源码获取地址。 [Mozilla MPL 2.0 FAQ](https://www.mozilla.org/en-US/MPL/2.0/FAQ/#distribute-executable) |

- [x] 镜像根据实际参与编译的 Go 模块生成 `/app/licenses/`，包含项目、Go 工具链和依赖的许可材料。CI 检查 MySQL 驱动的源码地址和 YAML 的 `NOTICE` 是否在成品镜像中。
- [ ] 公开分发前核对实际 Release 和 GHCR 标签指向的制品。早于此改动构建的镜像需要单独核对许可证与声明。分发范围还需覆盖基础镜像和任何单独转发的中间件镜像。

更新 Go 依赖后重新生成清单。对可选构建分别设置 `GOFLAGS=-tags=sonic`、`GOFLAGS=-tags=go_json` 或 `GOFLAGS=-tags=jsoniter` 重跑。

```bash
go install github.com/google/go-licenses/v2@v2.0.1
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go-licenses report --include_tests ./...
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go-licenses check --include_tests \
  --allowed_licenses=MIT,BSD-2-Clause,BSD-3-Clause,Apache-2.0,MPL-2.0 ./...
```
