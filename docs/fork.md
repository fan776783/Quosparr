# Fork 维护说明

本仓库 `fan776783/Quosparr` 是 `Licoy/Quosparr` 的独立 fork，在上游基础上保留 Cursor 额度监控（上游 PR #59 未合并）。

## 与上游的差异

- 多 Agent 额度监控：Cursor、Copilot、Droid、Devin；Cursor 专有授权与隐私说明见 `docs/cursor-monitoring.md`
- 更新源：`mygo.json` 的 `updates.github` 为 `fan776783/Quosparr`，`updates.publicKey` 为 fork 自有公钥；`internal/app/update.go` 的 Releases 链接同步指向 fork
- 版本号：`<上游版本>-fork.<序号>`，如上游 `1.7.3` 对应 `1.7.3-fork.1`，同一上游版本上的后续发布递增序号
- 发布：Fork Sync 发布 macOS arm64 与 Windows x64 正式包到同一个 fork Release；`Scripts/fork-release.sh` 保留本机 macOS 发布入口（设为 latest）；fork 仓库停用了 `Release Draft` 与 `Website` workflow，CI 保留，另有 Fork Checks 执行 fork 专项检查

## 自动同步

`.github/workflows/fork-sync.yml` 每天 UTC 00:17（北京时间 08:17，也可在 Actions 页手动运行）合并上游 `Licoy/Quosparr` 的 main：

- `Scripts/fork-merge.sh` 先合并但不提交，叠加 fork 配置后再生成一个合并提交；只有 `mygo.json` 冲突时自动解决：保留上游其他字段，写回 fork 的公钥与仓库；上游升版时版本号改为 `<上游版本>-fork.1`，`CFBundleVersion` 保持递增（不低于合并前 fork 构建号加一，除非上游构建号更高）；上游预发布版本不自动同步
- 其他冲突、测试失败，或上游改动了 `.github/workflows`（`GITHUB_TOKEN` 无权推送 workflow 文件，构建前检查）时不推送，运行失败并在摘要中列出原因，需按下方步骤手动同步
- 有新合并或待发布版本时，必须运行完整发布前检查 `Scripts/check-go-release.sh`：`go vet`、race 测试、开发包测试、六平台交叉编译及全部发布辅助检查；检查通过后才推送和发布。没有新合并也不能跳过待发布版本的检查，检查失败不发布
- `mygo.json` 的版本尚无对应 Release 时，在 macOS runner 上用 `FORK_UPDATE_PRIVATE_KEY` Secret 打包签名并发布 arm64 版本，已安装的 fork 版本随后经应用内更新升级；写权限仅授予限定本 fork 的同步 job，签名私钥临时文件在退出时清理
- fork 的 `-fork.N` 版本始终使用自己的 stable 更新源与公钥。macOS 发布通过 `FORK_ADHOC_PACKAGE=1` 保留现有 ad-hoc 应用签名，不做 Apple 公证；更新归档仍使用 fork 私钥签名。该模式只接受 fork 版本及更新仓库，上游正式发布继续要求 Developer ID 签名和公证，首次安装可能需要在系统设置中允许打开
- 同步成功后，独立 Windows x64 job 检查同版本 Release：缺少全部 Windows 附件时，从该 Release 的标签检出源码，以同一 `FORK_UPDATE_PRIVATE_KEY` 构建正式包（更新器开启），通过归档验签及 Windows 原生安装、卸载、SQLite 检查后，追加 `Quosparr.Setup.<version>.amd64.exe`、`quosparr-<version>-windows-amd64.tar.gz` 和 `update-windows-amd64.json`；更新清单最后上传。macOS 发布后、Windows job 完成前，Release 暂时只有 macOS 包
- Windows 三个附件已完整存在时跳过；因此重跑 Fork Sync 也能给已有版本补包。部分附件存在、附件为空或网络查询失败时停止，不覆盖已有文件、不移动标签；需核对上次上传后再处理。Windows 写权限同样只授予限定本 fork 的发布 job
- Windows 安装验证脚本取触发本次 workflow 的提交，应用和打包源码仍取发布标签；这样可以修复旧标签的验收脚本并补包，同时保持已发布版本的源码一致。校验排除打包器额外生成的 `install.ps1` 下载辅助脚本，继续逐项检查实际安装文件
- 手动运行时可勾选 `windows_only`：仅为当前 `mygo.json` 版本的已有 Release 补 Windows 包，跳过上游合并与 macOS 发布；定时运行仍按正常同步流程执行
- 每次运行先由 Ubuntu 上的 `plan` job 判断是否有待合并的上游提交或尚无 Release 的版本；都没有时跳过 macOS 同步 job，只由 Windows job 检查补包，避免无事可做的定时运行因 macOS runner 排队失败
- 普通 CI 还会执行 Windows / Linux 原生测试、安装器验证与 macOS 双架构开发包检查；Fork Sync 的共用检查不替代这些平台验收。GitHub macOS ARM runner 容量不足时任务可能未启动，恢复容量后可重跑；代码冲突必须先手动解决
- 运行失败由 GitHub 的定时 workflow 通知邮件提醒（fork 未开启 issues）

## 手动同步上游

```bash
git fetch origin
git switch main
bash Scripts/fork-merge.sh origin/main
# 若业务代码冲突，脚本会中止合并；手动 git merge --no-commit --no-ff origin/main 后逐项核对
# mygo.json 的 version 取上游版本加 -fork.1；publicKey / github 保留 fork 值
bash Scripts/check-go-release.sh
git push fork main
```

## 发布

```bash
bash Scripts/fork-release.sh
```

脚本要求工作区干净、`HEAD` 已推送到 `fork/main`、版本号符合 `-fork.N` 格式，签名私钥默认读取 `~/.config/quosparr-fork/mygo-update.key`（不进仓库，丢失后已安装的 fork 版本无法再收到更新）。已安装的 fork 版本通过应用内更新升级；从上游正式版切换到 fork 版需手动安装一次。

## 减少重复冲突

- `AGENTS.md` 与所有 `README*.md` 完全跟随上游，不加入 fork 内容或入口提示；Cursor 的七语言功能、隐私和验收说明只保留在 fork 独有的 `docs/fork-cursor.md`。
- Cursor / Copilot 的生命周期和界面动作放在 `internal/app/fork_runtime.go`，图标放在 `fork_icons.go`；共享运行时保留固定调用点。`internal/runway/fork_providers.go` 集中配置、快照、偏好刷新与重置调度，避免在上游供应商字段组和分支中逐项接线。
- 共享文件里的 fork 调用点放在上游长期不变的语句旁，例如函数开头、`s.bootstrap()` 之后、供应商序列的第一项之前；不要追加在最后一个供应商的块之后，也不要放进上游 `switch` 的末尾分支。上游新增供应商时通常在序列末尾追加，紧邻的 fork 行会因相邻改动而冲突。依赖锁或忙碌状态的判断放进 fork 函数内部，不在共享函数中另开分支。
- fork 测试替身实现上游接口时嵌入该接口，只定义测试实际调用的方法；上游新增方法不再导致编译失败，修改已用方法的签名仍需同步。
- 上游 `ci.yml` 跟随上游；`fork-ci.yml` 通过 `Scripts/check-fork.sh` 运行六平台交叉编译和 `test-fork-*.py`。Fork Sync 的完整发布前检查继续覆盖共享 Go / 发布检查及 fork 专项检查。公共 workflow 测试排除 `fork-*.yml`，由 `test-fork-workflows.py` 单独验证其权限与发布门禁。
- 不对 README、AGENTS.md 或业务代码配置全局 ours/theirs 策略；上游的新功能与 Cursor 功能必须同时保留。版本、更新仓库与公钥由配置叠加脚本明确维护。
- `python3 Scripts/Tests/test-fork-merge.py` 使用临时 Git 仓库验证版本冲突、源码冲突回滚、配置保留与重复同步。

## Cursor 隔离约定

为降低后续同步冲突，保留上游通用入口的含义，通过小范围显式接线扩展显示能力，不复制整份上游业务文件，也不按整侧覆盖冲突。

- `store.Providers()` 继续表示上游账号 / CLI 服务商。账号、会话、Skills、MCP、模型价格及上游通用测试都使用它；不要为了显示 Cursor 往该列表追加条目。
- `internal/store/cursor.go` 提供 `DisplayProviders()`、`DisplayPanelSelection()` 与 `CursorPreferences`。面板、状态栏、悬浮窗及只读账号页显式采用显示列表；保留既有 `cursorMonitoringEnabled`、`selectedProvider` 和列表字段的 JSON 格式，不重置用户配置。上游的 `PanelSelection()` 保留基础列表语义。
- 账号页只保留 `renderCursorAccountsPage` / `cursorAccountTabs` 接线，Cursor 页签位置由上游服务商数量计算；授权、读取与额度投影仍放在 `cursor_*.go`、`*_cursor.go` 或 `internal/cursor/` 中。
- Cursor 基础文案放在 `internal/l10n/cursor_catalog.go`，授权文案放在 `cursor_authorization.go`；通过统一查询入口返回，不修改上游 `tables.go` / `allKeys` 的冻结集合。独立测试覆盖七语言、英文回退及扩展键完整性。
- Cursor 专项测试使用独立的 `cursor_*_test.go`、`*_cursor_test.go` 或 `internal/cursor/` 文件。上游新增测试应能直接运行，不逐个改成“跳过 Cursor”；显示扩展与基础列表分别验证。
- `internal/store/preferences_test.go` 的未知枚举样例使用 `future-provider`，因为 Cursor 和 Gemini 均已支持；面板配置测试保留 Cursor 选择并继续验证未知值被忽略。发布配置测试以输入配置为准验证更新仓库，fork 固定身份由专项测试锁定。这些是实际协议和配置差异，不能靠改运行时行为或跳过测试隐藏。
- 同步前可用 `git diff origin/main -- '*_test.go'` 复核：新增专项文件不算上游测试侵入，共享文件上的额外差异需要逐项解释。隔离减少文本冲突，不保证上游接口或配置语义变更永远无需人工适配。
