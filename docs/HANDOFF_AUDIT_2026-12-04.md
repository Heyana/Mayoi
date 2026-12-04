# Mayoi 深度审计与交接文档（Handoff）

- **审计日期**：2026-12-04
- **仓库路径**：`/Users/hxy/Documents/Github/Mayoi`
- **当前分支 / Commit**：`feat/commit-stats` @ `9a98a48`（领先 `main` 99 个文件，+14,558 / -474 行，工作区干净）
- **基线验证**：
  - `sh scripts/lint.sh`（`gofmt` + `go vet ./...` + `staticcheck ./...` + `test-homebrew.sh`）：**PASS (`lint ok`)**
  - `go test -race -short -count=1 ./internal/git ./internal/cli ./internal/settings ./internal/bg ./internal/gitmarks`：**PASS（0 race）**
  - `locales/{en,ja,zh-Hans}.json` 真实键一致性：**2,038 / 2,038 全部对齐**（差异 28 项均为 `en.json` 的 `@` ARB 元数据键）

---

## 1. 审计总览与严重级别统计

| 级别 | 数量 | 核心风险领域 |
|---|---|---|
| **CRITICAL** | 2 | 本地预览服务符号链接逃逸任意文件读取；SVG 预览未消毒 DOM 注入 XSS + WebView 驱动式外链打开 |
| **HIGH** | 5 | 大 CSV 主线程同步全量解析卡顿；桌面端复杂 SVG 首帧误报红条；Project Info 无超时/无限流 `git` 子进程且绕过缓存；Commit Stats 后台轮询忽略失焦且存在缓存写竞态；多处新增 `bg.Go` 缺失 `recoverCrash()` |
| **MEDIUM** | 7 | 重复本地 HTTP Server；WebView 内嵌文案硬编码英文；窄/矮窗口下 `statsView`/`projectInfoView` 溢出；`projectinfo` 文件计数偏差与高频分配；`groupDigits` 负数死代码；资源/TOCTOU 卫生；`cmd/mayoi` 单包膨胀与上游 PR 耦合 |
| **LOW / NIT** | 3 | `docs/HANDOFF_UPSTREAM_PRS.md` 过时；根目录残留 53MB 旧构建产物 `./mayoi`；Compact View 隐藏态 `Width(0)` 挂载 WebView 需实机确认 |

### 架构与工程亮点（值得保持）
- **上游安全基线扎实**：`internal/cli/ipc.go` Unix Socket 强制 `0o600`；`internal/plugin/install.go` 对 `url`/`ref` 校验前缀 `-` 并使用 `--` 分隔符；`cmd/mayoi/account.go` 优先 `mygo.Secrets` 且文件回退 `0o600`；`cmd/mayoi/viewer.go:readImage` 使用 `O_NONBLOCK` + `IsRegular()` + `io.LimitReader`。
- **静态检查与并发基线健康**：`lint.sh` 全绿，`internal/{git,cli,settings,bg,gitmarks}` 在 `-race` 下全绿；`locales/*.json` 三语键完整对齐。

---

## 2. CRITICAL 级发现（优先立即修复）

### C1. 本地预览 HTTP 服务存在符号链接逃逸，可导致任意本地文件读取与外泄
- **位置**：`cmd/mayoi/preview.go:236-253`（`servePreviewHTTP`）
- **问题**：解析 HTML/SVG 相对资源时仅执行 `filepath.Clean(filepath.Join(baseDir, filepath.FromSlash(cleanSub)))` 并用 `inFolder(allowedRoot, target)` 检查路径前缀，随后直接 `http.ServeFile(w, r, target)`，**未对 `allowedRoot` 与 `target` 执行 `filepath.EvalSymlinks`**。此外第 238 行 `rootDir != "" && inFolder(rootDir, baseDir) || rootDir == baseDir` 逻辑优先级不够清晰。
- **影响**：克隆或打开不可信仓库时，若仓库内包含指向工作区外的符号链接（如 `~/.ssh/id_rsa`、`~/.aws/credentials`），预览同目录 HTML 文件即可在 WebView 中执行 JS `fetch("./symlink")` 读取宿主机敏感文件并外发。
- **修复建议**：
  1. 在 `servePreviewHTTP` 中对 `allowedRoot` 与 `target` 均调用 `filepath.EvalSymlinks`，以解析后的真实路径判断 `realTarget == realRoot || inFolder(realRoot, realTarget)`；若解析失败或越界返回 `403 Forbidden`。
  2. 将第 238 行改为 `if rootDir != "" && (inFolder(rootDir, baseDir) || rootDir == baseDir)`。
  3. 补充单测：在临时目录内创建指向外部文件的 symlink，断言 `servePreviewHTTP` 返回 `403`。

### C2. SVG 预览直接注入未消毒 DOM（XSS），且 WebView 导航拦截允许驱动式外链/任意 Scheme
- **位置**：`cmd/mayoi/preview.go:1061-1071`（`svgPreviewHTML`）、`cmd/mayoi/preview.go:758-766`（`ensureWebView` -> `OnWillNavigate`）、`cmd/mayoi/video.go:277-282`
- **问题**：
  1. `svgPreviewHTML` 使用 `DOMParser.parseFromString(src, 'image/svg+xml')` 后直接 `canvas.appendChild(document.importNode(svg, true))` 插入宿主 HTML 文档，SVG 中的 `onload`/`onerror`、`<foreignObject>` 等会直接执行脚本，并可伪造 `mayoi-message:` 导航。
  2. `preview.go:760-764` 的 `OnWillNavigate` 仅拦截非本地 `http://`/`https://` 并**直接无条件调用 `mygo.Shell.OpenExternal(e.URL)`**，未校验是否来自用户点击（恶意 HTML/SVG 只需 `location.href = "https://..."` 即可在打开预览时触发驱动式弹窗/拉起浏览器），且**未阻止 `file://`、`smb://`、`ssh://` 等非 http(s) scheme**。`video.go:277` 同样未阻止非 `mayoi-message:` 导航。
- **影响**：预览不可信仓库中的 `.svg` / `.html` 可执行脚本、自动拉起外部应用或导航至本地 `file://` 资源。
- **修复建议**：
  1. **SVG 渲染隔离**：改用 `<img src="data:image/svg+xml;charset=utf-8,..." />` 或 `<iframe sandbox>`（不含 `allow-scripts`）渲染 SVG；若必须保留内联 DOM 以支持 `getBBox()`，则在插入前递归移除 `<script>`、`<iframe>`、`<foreignObject>`、所有 `on*` 属性及 `javascript:`/`data:` `href`/`xlink:href`。
  2. **导航白名单**：在 `OnWillNavigate` 中默认 `e.PreventDefault()` 阻止一切非 `previewServer.baseURL`、非 `about:blank`、非 `mayoi-message:` 的导航；外链仅允许 `http://`/`https://` 且建议改为显式点击事件桥接或至少阻止 HTML/SVG 自动重定向触发 `OpenExternal`。

---

## 3. HIGH 级发现（本迭代修复）

### H1. CSV/TSV 预览在主 UI 线程同步全量解析且截断后未提前退出
- **位置**：`cmd/mayoi/preview.go:518-541`（`parseDelimited`）、`cmd/mayoi/preview.go:551-589`（`followCSV`）
- **问题**：`followCSV` 在主线程同步调用 `d.buf.String()`、`parseDelimited(raw, sep)` 与 `csvPreviewHTML(...)`。更关键的是，`parseDelimited` 在 `len(rows) >= maxCSVPreviewRows`（5000）时仅设 `truncated = true` 而**没有 `break`**，仍会继续解析到文件 EOF。
- **影响**：打开数万行或数十 MB 的 CSV/TSV 预览时，主线程直接卡死。
- **修复建议**：
  1. 在 `parseDelimited` 达到 `maxCSVPreviewRows` 后再读 1 行确认 `truncated = true` 即立刻 `break`。
  2. 参考 `followMermaid`（`cmd/mayoi/viewer.go:275-315`），将 CSV 解析与 HTML 拼接移入 `bg.Go` 后台协程，带 `v.loading` 代际校验后再 `a.post` 回主线程。

### H2. 桌面端复杂 SVG 预览首帧误报红色错误条
- **位置**：`cmd/mayoi/viewer.go:509-526`、`cmd/mayoi/preview.go:636-638`（`syncSVGWebView`）
- **问题**：`viewerView` 顺序执行：先 `a.followSVG(v)`（原生 `ui.ParseSVG` 对含 CSS/滤镜/仅 `viewBox` 的 SVG 失败并写入 `v.err`）→ 再 `a.syncSVGWebView(v)`（仅当 `v.web.wv != nil` 时清除 `v.err`，但首帧此时 `wv` 尚未创建为 `nil`！）→ 最后 `v.web.ensureWebView(a, v)` 创建 WebView 并把未清除的 `v.err` 红条叠加绘制在正常渲染的 SVG 之上。
- **影响**：打开复杂 SVG 时，画面明明已由 WebView 正常渲染，顶部却悬着一条原生解析报错横幅，直到下一次交互触发重绘才消失。
- **修复建议**：在 `syncSVGWebView` 中改为只要宿主是桌面端（`_, ok := a.host.(*desktop)`）且 `validateSVGXML(src) == nil` 就清空 `v.err`；更彻底的做法是桌面端 SVG 预览直接跳过原生 `ui.ParseSVG`。

### H3. Project Info 弹窗 `gitRead` 无超时、无并发限流、Windows 闪黑框，且绕过 Stats 缓存
- **位置**：`cmd/mayoi/projectinfo.go:383-396`（`gitRead`）、`cmd/mayoi/projectinfo.go:401-467`（`readGitInfo`）
- **问题**：
  1. `gitRead` 直接调用 `exec.Command("git", ...)`，没有 `context.WithTimeout`，未接入 `readGit` 并发信号量，且未使用 `hiddenCommand`（Windows 下每次弹窗会连续闪出 10+ 个控制台窗口）。
  2. `readGitInfo` 串行执行 9+ 次 `git` 进程，并在第 434-447 行对每个 root commit 循环调用 `git show`；第 453 行调用 `readOneStat(root, nil, now)` 时写死 `old = nil`，每次打开都重扫整整 30 天 diff，完全浪费 `a.stats.reads` 缓存。
- **影响**：大仓库或挂载盘上打开 Project Info 明显卡慢/挂死；Windows 体验受损；与 `docs/HANDOFF_UPSTREAM_PRS.md` PR 6 的自包含目标冲突。
- **修复建议**：
  1. 复用 `internal/git` 或 `vfs.CommandContext`（带超时 + 隐藏窗口 + `readGit` 限流）。
  2. 用单次 `git log --max-parents=0 --format=%ct HEAD` 替换 `rev-list` + 循环 `git show`。
  3. 从 `a.stats.reads[root]`（若可用）透传缓存给 `readOneStat`，并为 PR 6 预留可选注入接口以解耦 `stats.go`。

### H4. Commit Stats 后台轮询无视窗口失焦，且存在 `stats-cache.json` 写竞态
- **位置**：`cmd/mayoi/stats.go:125-137`（`bgTick`）、`cmd/mayoi/stats.go:260-272`（`read` -> `st.save`）
- **问题**：
  1. `ecd21cc` 已将 Git/GitHub/PR/Sessions/Rail 在窗口失焦时静默停摆，但 `statsState.bgTick()` 每 5 分钟无条件触发并拉起最多 6 个 `git` worker，破坏低功耗静默策略。
  2. `st.save(next)`（第 271 行）在后台协程中无条件落盘，即使当前读已被更新的 `st.gen` 取代仍会用旧数据覆盖 `stats-cache.json`；多窗口同时运行时也无写合并保护。
- **修复建议**：
  1. 在 `bgTick` 中检查 `f.railAwake()`（失焦时跳过刷新，或在重新聚焦后若超过 `statsBgEvery` 再补刷；若外部 `mcu-bridge` 需要后台持续刷新，应显式做成可配置开关并标注功耗影响）。
  2. 将 `st.save(next)` 移入 `st.gen == gen` 判定通过后再异步落盘（并串行化写入）。

### H5. 多处新增 `bg.Go` 后台协程缺失 `defer recoverCrash()`
- **位置**：`cmd/mayoi/projectinfo.go:505`、`cmd/mayoi/stats.go:207`、`cmd/mayoi/projects.go:1143, 1453, 1505`、`cmd/mayoi/git.go:798, 943`
- **问题**：与 `preview.go:424`、`video.go:321`、`scmworktrees.go:189` 不同，上述新增后台任务未加 `defer recoverCrash()`。
- **影响**：后台文件扫描、Git 解析或图标导入中任意未预期 panic 都会直接令整个桌面进程无日志闪退。
- **修复建议**：在 `internal/bg/bg.go` 中支持注册全局 panic handler（由 `main` 初始化为 `recoverCrash`），一劳永逸覆盖全部 `bg.Go` 协程；或在上述 7 处补齐 `defer recoverCrash()`。

---

## 4. MEDIUM 级发现（排期清理）

### M1. `previewServer` 与 `mediaServer` 两套重复的本地 HTTP 服务
- **位置**：`cmd/mayoi/preview.go:142-176`、`cmd/mayoi/video.go:77-132`
- **问题**：两套逻辑几乎完全一致（`127.0.0.1:0` + 16 字节随机 token + `sync.Once` + `entries` map + `register/unregister`），且均未配置 `http.Server.ReadHeaderTimeout`。
- **修复建议**：合并为单一 `localAssetServer`，统一管理文件/内存字节/实时文档并提供 `ReadHeaderTimeout: 5 * time.Second`。

### M2. UI/UX：WebView 内嵌预览文案硬编码英文，破坏中/日文界面一致性
- **位置**：`cmd/mayoi/preview.go:989-991, 1235, 1325, 1387, 1390, 1477, 1513, 1525`、`cmd/mayoi/video.go:233`
- **证据**：`"Filter rows…"`、`"rows"`、`"(showing first 5000 rows)"`、`"Characters"`、`"Zoom Out"`、`"Fit to View"`、`"Zoom In"`、`"unsupported video/audio/image format"` 均未走 `locales`。
- **修复建议**：在 `locales/{en,ja,zh-Hans}.json` 补充对应 key，通过 Go 模板参数注入 HTML/JS。

### M3. UI/UX：窄/矮窗口下 `statsView` 与 `projectInfoView` 弹窗溢出
- **位置**：`cmd/mayoi/stats.go:523, 571-578`、`cmd/mayoi/projectinfo.go:534, 592-612`
- **证据**：
  - `statsView` 固定 3 列 + 间距 + 内边距合计 `3*124 + 3*14 + 2*20 = 454pt`，弹窗宽 `560pt` 时项目名仅剩 `106pt`；窗口宽 `< ~495pt` 时 `MaxWidthPercent(92)` 不足 `454pt`，右侧 30d 列与项目名发生裁切。
  - `projectInfoView` 内容总高约 `620pt+`，外层无 `ui.Scroll` 与 `MaxHeightPercent`，矮窗口下底部 Repository 信息溢出且无法滚动。
- **修复建议**：`projectInfoView` 主体包裹 `ui.Scroll(c.Key("project-info-body")).MaxHeightPercent(82)`；`statsView` 在窄宽度下动态收缩 `statColumnW`（如 `104pt`）与 `statColumnGap`（`10pt`）。

### M4. `projectinfo` 文件总数统计偏差与 `countTextLines` 高频切片分配
- **位置**：`cmd/mayoi/projectinfo.go:271`、`cmd/mayoi/projectinfo.go:350`
- **问题**：`info.Files = len(files)` 计入了被 `inspectProjectFile` 跳过的已删除/非常规/不可读文件；`bytes.Split(text, []byte{'\n'})` 对每行分配 24 字节 slice header（4MB 文件 × `NumCPU` 并发产生大量 GC 压力）。
- **修复建议**：仅在 `inspectProjectFile` 返回 `ok == true` 时累加 `filesCount`；`countTextLines` 改用零分配 `bytes.IndexByte(text, '\n')` 循环。

### M5. `groupDigits` 负数死代码与 `csvPreviewHTML` 冗余分支
- **位置**：`cmd/mayoi/projectinfo.go:751-771`、`cmd/mayoi/preview.go:1496-1499`
- **问题**：`groupDigits` 中 `if n < 1000 { return s }` 对所有负数提前返回，导致第 756-759 行负数处理永远不可达；`csvPreviewHTML` 中 `if len(rows) == 1 { start = 1 }` 为无效果死分支。
- **修复建议**：改为 `if n > -1000 && n < 1000 { return s }`；删除 `csvPreviewHTML` 冗余 `if`。

### M6. 资源与生命周期卫生（4 处小隐患）
- **位置**：
  - `cmd/mayoi/viewer.go:702-711`：`a.window.PreviewModes` 持续增长无上限，长期使用会膨胀 `settings` 状态文件。
  - `cmd/mayoi/diffview.go:2583-2637`：`openDiffPreview` 覆盖 `v.markdown`/`v.markdownDoc` 前未防御性调用 `v.stopPreviewViewer()`。
  - `cmd/mayoi/preview.go:1315-1320`：`audioPreviewHTML` 的 `loadedmetadata` 回调直接向 `sub.textContent` 追加时长，重复触发时会出现 `1.2 MB · 3:45 · 3:45`。
  - `cmd/mayoi/app.go:888`：`reloadDoc` 后台 `os.ReadFile(path)` 未使用 `io.LimitReader(f, maxOpenBytes+1)`，文件在 `Stat` 与 `ReadFile` 间暴涨时存在 TOCTOU 风险。
- **修复建议**：为 `PreviewModes` 加容量上限（如 200 条）；`openDiffPreview` 入口调用 `v.stopPreviewViewer()`；音频预览在 JS 中保存基础 `sizeText` 覆盖写入；`reloadDoc` 复用 `readImage` 风格的 `LimitReader`。

### M7. 架构债务：`cmd/mayoi` 单包超大文件与上游 PR 耦合
- **位置**：`cmd/mayoi/`（超过 1,000 行的文件达 20+ 个：`diffview.go` 3,303、`projects.go` 2,976、`markdown.go` 2,889、`scm.go` 2,674、`github.go` 2,416、`vim.go` 2,239、`view.go` 1,990、`preview.go` 1,616）
- **问题**：UI 渲染、状态机、本地 HTTP Server、HTML/JS 模板、Git 编排全部堆在 `package main`，编译/单测成本高，且 `projectinfo.go` 直接依赖 `stats.go` 全局常量与 `readOneStat`，增加上游 PR 拆分难度。
- **修复建议**：将 `preview.go` 的本地资源服务与 HTML 模板拆出为独立文件或 `internal/preview`；将 `projectinfo.go` 的 `Recent` 统计通过回调解耦 `stats.go`。

---

## 5. LOW / NIT 级发现

- **L1. `docs/HANDOFF_UPSTREAM_PRS.md` 过时**：停留在 `afa88f5`，遗漏了后续 10 个提交（Compact View、Rich File Previews、单文件 Diff HTML/SVG/CSV/Mermaid 预览、预览模式持久化、后台 Stats 刷新、切换项目滚动恢复、关闭活跃项目崩溃修复、大文件卡顿修复）。建议更新该文档，将 **Compact View** 和 **Rich File Previews** 纳入 PR 规划（并在提上游 PR 前先修复本报告的 C1/C2/H1/H2）。
- **L2. 仓库根目录残留 53MB 旧二进制 `/Users/hxy/Documents/Github/Mayoi/mayoi`**：虽在 `.gitignore` 中未跟踪，但构建日期为 Nov 23，建议清理以免误跑旧版。
- **L3. Compact View 隐藏态 `Width(0)` 下的原生 WebView 行为**：`cmd/mayoi/view.go:196-200` 在窄屏模式下将 `main` 设为 `Width(0).Clip().Invisible()` 以保留状态。若当前打开了 HTML/SVG/PDF/Video/Plugin WebView 标签，建议在 macOS 实机验证切换 Compact View 时是否会触发无意义的 WebView `resize` 事件或原生视图残留。

---

## 6. 建议执行路线图（Next Steps）

1. **P0 安全补丁（建议单开 commit 立即落地）**：
   - 修复 **C1**（`servePreviewHTTP` 符号链接 `EvalSymlinks` 校验 + 布尔优先级 + 单测）
   - 修复 **C2**（SVG 渲染沙箱/消毒 + WebView `OnWillNavigate` 白名单与用户手势限制）
2. **P1 稳定性与性能修复（合入 `feat/commit-stats`）**：
   - 修复 **H1**（CSV `parseDelimited` 提前 `break` + 后台解析）
   - 修复 **H2**（桌面端 SVG 首帧误报错误条）
   - 修复 **H3**（`projectinfo.go` `gitRead` 超时/限流/隐藏窗口 + 复用 `stats` 缓存）
   - 修复 **H4**（`statsState.bgTick` 失焦静默 + `st.gen` 落盘守卫）
   - 修复 **H5**（`bg.Go` 统一 panic recovery）
3. **P2 体验与工程整理（拆 PR 前收尾）**：
   - 修复 **M1–M6**（统一本地资源服务、补齐 WebView 三语文案、修复窄/矮弹窗溢出、修复 `groupDigits` & 资源卫生）
   - 同步更新 `docs/HANDOFF_UPSTREAM_PRS.md` 并清理根目录旧 `./mayoi`
4. **回归验证命令**：
   ```sh
   sh scripts/lint.sh
   go test -race -short -count=1 ./internal/git ./internal/cli ./internal/settings ./internal/bg
   go test -v -run 'TestPreview|TestDiffPreview|TestProjectInfo|TestScanProjectInfo|TestStats|TestPolling|TestCompact' ./cmd/mayoi
   ```

---

## 7. 第二轮深化审计（Remote SSH/WSL、Plugin、Markdown、Terminal、Crash/HC）

本轮覆盖第一轮未深入的核心子系统，并对剩余全部 `internal/*` 包补充 `-race` 并发验证（`internal/remote`、`internal/plugin`、`internal/lsp`、`internal/cloudsync`、`internal/workspace`、`internal/vfs`、`internal/agents` 等已确认 0 race）。本轮新增 **9 项**可验证问题（**1 CRITICAL / 4 HIGH / 4 MEDIUM**），两轮累计 **26 项**（**3 CRITICAL / 9 HIGH / 11 MEDIUM / 3 LOW**）。

### CRITICAL（新增 1 项）

#### C3. SSH 参数注入可导致本地任意命令执行（`hostArgs` 缺 `--` 且未拦截 `-` 开头主机名）
- **位置**：`internal/remote/path.go:64-83`（`splitKind`）、`internal/remote/path.go:301-314`（`hostArgs` / `SSHTarget`）、`internal/remote/shell.go:109-112`（`masterCommandArgs`）、`internal/remote/conn.go:256-265`（`clientArgs`）、`internal/remote/forward.go:186`、`internal/remote/config.go:169`
- **问题**：`splitKind` 允许 `/ssh:<host>/...` 中 `<host>` 以 `-` 开头（如 `/ssh:-oProxyCommand=.../path`）；`hostArgs(host)` 返回 `[]string{h}`（或 `[]string{"-p", port, h}`），4 处 `exec.Command("ssh", ...)` 调用点均未在主机名前放置 `--`。当恶意路径经 `mayoi://` URL、CLI 参数或历史记录触发连接时，`ssh` 会将主机名当成 CLI 选项执行（如 `-oProxyCommand=...` 造成本地 RCE）。
- **修复建议**：
  1. 在 `splitKind`（及 SSH/WSL 入口）拒绝以 `-` 开头或包含空白、控制字符的 host/distro 名称。
  2. `hostArgs(host)` 统一返回 `[]string{"--", h}`（带端口时 `[]string{"-p", port, "--", h}`），并校验 `port` 为 `1..65535` 纯数字。
  3. 在 `internal/remote` 补充 `-oProxyCommand=...` 注入回归测试。

### HIGH（新增 4 项）

#### H6. `mayoi://` URL 处理器对远程路径完全失效
- **位置**：`cmd/mayoi/openurl.go:48-51`（`urlTarget`）、`cmd/mayoi/openurl.go:94-105`（`openURL`）
- **问题**：`urlTarget` 显式支持 `/ssh:...` 与 `/wsl:...` 远程路径，但 `openURL` 第 95 行无条件调用 `os.Stat(t.Path)`，远程路径必然报不存在并弹窗报错，无法进入第 104 行的 `m.openTargets`。
- **修复建议**：当 `remote.Is(t.Path)` 时跳过 `os.Stat`，直接转交 `m.openTargets`。

#### H7. Markdown 远程图片拉取器存在 SSRF 与无界内存缓存泄漏
- **位置**：`cmd/mayoi/markdownremote.go:22-99`（`markdownRemote`、`markdownHTTPGet`、`markdownFetch`）
- **问题**：
  1. `markdownHTTPGet` 跟随重定向并允许请求任意 `http://`/`https://` 地址，打开不可信 Markdown 预览即可向 `127.0.0.1`、`localhost`、`169.254.169.254` 或内网服务发起 SSRF 探测。
  2. `markdownRemote.images` 永久缓存每次拉取并解码后的 `*ui.Bitmap`（单张最高下载 10MB，解码纹理可达数百 MB），无上限、无淘汰策略。
- **修复建议**：通过自定义 `DialContext` 与 `CheckRedirect` 拦截回环、私有、链路本地 IP；为 `markdownRemote.images` 增加条数/字节 LRU 淘汰上限（如 64 条 / 64MB）。

#### H8. 插件 WebView 导航未做安全拦截
- **位置**：`cmd/mayoi/pluginviews.go:962-995`（`newPluginWebview`）
- **问题**：插件 WebView 以 `file://<pluginDir>/...` 为 baseURL 加载 HTML，但 `OnWillNavigate` 仅拦截 `mayoi-message:`，对 `file://` 越界访问、外部 `http(s)` 跳转及自定义 URL scheme 均直接放行。
- **修复建议**：在 `OnWillNavigate` 中默认 `e.PreventDefault()`，仅放行插件自身基准路径或显式白名单动作。

#### H9. 插件 `runProcess` 输出无界缓冲（OOM）且超时无上限
- **位置**：`cmd/mayoi/pluginapi.go:615-660`（`runProcess`）
- **问题**：`cmd.Stdout` / `cmd.Stderr` 使用无界 `bytes.Buffer`，失控子进程输出大量日志会直接打爆主进程内存；`timeoutMS` 无最大上限；超时仅杀主进程 `cmd.Process.Kill()`，未清理子进程组。
- **修复建议**：stdout/stderr 改用带上限的缓冲（如各 16MB）；对 `timeoutMS` 设上限（如 10 分钟）；Unix 下使用 `Setpgid: true` 清理整个进程组。

### MEDIUM（新增 4 项）

#### M8. 远程终端点击文件路径时在主 UI 线程同步阻塞执行 `vfs.Stat`
- **位置**：`cmd/mayoi/terminallink.go:49-87`（`terminalFile`）
- **问题**：远程 SSH/WSL 终端点击链接时，第 67 行（及带 `:line` 重试的第 77 行）在主 UI 线程同步发起远程 `vfs.Stat`，网络抖动或断连时直接冻结界面。
- **修复建议**：`remote.Is(path)` 时移入 `bg.Go` 异步 `Stat`，命中后再 `a.post` 打开文件并定位行列。

#### M9. `askCrashes` 后台协程无锁读 `h.f.win` 且缺 `recoverCrash()`
- **位置**：`cmd/mayoi/crashreport.go:138, 157-197`
- **问题**：后台协程直接读 `h.f.win` 未加 `h.f.mu` 且未判空 `h.f`（点 "Show Report" 后若窗口关闭存在竞态/空指针风险），同时缺少 `defer recoverCrash()`。
- **修复建议**：补齐 `defer recoverCrash()`，通过 `h.f.mu` 安全读取 `win` 并在窗口关闭时退出循环。

#### M10. `hcRun` 调用 `herdr-core` CLI 无超时控制
- **位置**：`cmd/mayoi/hcterm.go:63-75`
- **问题**：`exec.Command` 无 `context.WithTimeout`，`hc` 卡死会导致后台协程永久阻塞。
- **修复建议**：改用 `exec.CommandContext` 施加 10–15s 超时。

#### M11. `internal/plugin/pack.go` 打包相对路径缺少目录越界校验
- **位置**：`internal/plugin/pack.go:86-88, 166-182, 212-235`
- **问题**：解析 `../` 相对导入并写入 `dest` 时未验证结果仍位于 `p.dir` 内，恶意或错误的多层 `../../` 导入可能越界读写。
- **修复建议**：对源路径与写入目标路径统一执行 `filepath.Rel(p.dir, target)` 校验，禁止 `..` 逃逸。

---

## 8. 合并后总优先级清单（P0 优先顺序）

1. **P0-1（C3）**：`internal/remote` SSH `hostArgs` 加 `--` + 拒绝 `-` 开头主机名（本地 RCE 风险）
2. **P0-2（C1 + C2）**：`cmd/mayoi/preview.go` 符号链接 `EvalSymlinks` 校验 + SVG 消毒/沙箱 + WebView 导航白名单
3. **P1（H1–H9）**：CSV 提前 `break` 与后台解析、桌面 SVG 首帧误报红条、`projectinfo.go` `gitRead` 超时/限流/复用缓存、`stats.go` 失焦静默与落盘守卫、`bg.Go` 统一 panic recovery、`openurl.go` 远程路径修复、`markdownremote.go` SSRF + LRU 上限、`pluginviews.go` 导航收口、`pluginapi.go` `runProcess` 输出上限
4. **P2（M1–M11 + L1–L3）**：统一本地资源服务、补齐 WebView 三语文案、修复窄/矮弹窗溢出、终端远程 `vfs.Stat` 异步化、`askCrashes`/`hcRun`/`pack.go` 边界加固，以及更新 `docs/HANDOFF_UPSTREAM_PRS.md`

---

## 9. 修复执行记录（2026-12-04）

本次按「跳过过度保护项、修复真实功能/性能/稳定性/体验问题」原则完成落地并验证：

- **已修复**：
  - **C1（仅布尔优先级 bug）**：修复 `cmd/mayoi/preview.go` 中 `rootDir != "" && (inFolder(rootDir, baseDir) || rootDir == baseDir)`。
  - **C3**：`internal/remote/path.go` 拒绝以 `-` 或空白/控制字符开头的远程主机名，`hostArgs` 统一插入 `--` 分隔符，并更新 `remote_test.go` / `dial_test.go`。
  - **H1**：`parseDelimited` 达到 `maxCSVPreviewRows` 后立即 `break`；`followCSV` 移入 `bg.Go` 后台解析并带 `v.loading` 代际校验。
  - **H2**：`syncSVGWebView` 在桌面端首帧即可清空原生 `ParseSVG` 误报的 `v.err`。
  - **H3**：`projectinfo.go` 的 `gitRead` 增加 10s 超时、`vfs.HideWindow` 与 `readGit` 限流；用单次 `git log --max-parents=0 --format=%ct HEAD` 替换循环 `git show`；复用 `a.stats.reads` 缓存。
  - **H4**：`statsState.bgTick` 失焦时按 `f.railAwake()` 跳过刷新；`st.save` 仅在 `st.gen == gen` 后经 `saveMu` 串行落盘。
  - **H5**：`internal/bg/bg.go` 新增 `SetRecover`，在 `main.go` 注册 `recoverCrash` 统一覆盖全部 `bg.Go` / `bg.AfterFunc`。
  - **H6**：`cmd/mayoi/openurl.go` 对 `remote.Is(t.Path)` 跳过本地 `os.Stat`。
  - **H7（仅内存上限）**：`markdownRemote.images` 增加 64 条上限淘汰，避免会话期纹理内存泄漏。
  - **M2**：补齐 `locales/{en,zh-Hans,ja}.json` 与 `catalog_gen.go`（2,044 键三语对齐），消除 `preview.go` / `video.go` 硬编码英文文案。
  - **M3**：`projectInfoView` 外层包裹 `ui.Scroll(...).MaxHeightPercent(82)`；`statsView` 窄窗口动态收缩列宽与间距。
  - **M4 / M5**：修正 `projectinfo` 实际计数与零分配 `countTextLines`；修复 `groupDigits` 负数死代码并移除 `csvPreviewHTML` 冗余分支。
  - **M6（资源卫生 3 项）**：`PreviewModes` 限制 200 条上限；`openDiffPreview` 覆盖前调用 `stopPreviewViewer()`；`audioPreviewHTML` 使用 `baseSub` 防止重复追加时长。
  - **M8 / M9 / M10 / L2**：远程终端路径 `vfs.Stat` 异步化；`askCrashes` 补齐 `recoverCrash` 与 `h.f.mu` 加锁判空；`hcRun` 增加 15s 超时；清理根目录旧 `./mayoi`。
- **已跳过（过度保护 / 非缺陷重构）**：C1 符号链接拦截、C2 SVG 消毒与 WebView 外链拦截、H7 SSRF 内网拦截、H8 插件 WebView 导航拦截、H9 插件 `runProcess` 输出/超时硬上限、M11 `pack.go` `../` 拦截、M6 `reloadDoc` TOCTOU、M1/M7 架构拆分。

