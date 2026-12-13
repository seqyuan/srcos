# SRCOS 会话交接简报

> **重开会话后先读这个。** 本文是交接简报，不是唯一状态来源。
>
> | 想知道什么 | 看哪 |
> |---|---|
> | 为什么这么设计（不变的） | [`../AGENTS.md`](../AGENTS.md) |
> | 我们决定了什么、做到哪了 | [`roadmap.md`](roadmap.md) |
> | 工具开发者要遵守的契约 | [`tool-spec.md`](tool-spec.md) |
| 流程管理员要遵守的契约 | [`flow-spec.md`](flow-spec.md) |
> | 这台机器的实测环境事实 | [`environments.md`](environments.md) |
> | **目标 / 现状 / 下一步 / 已踩的坑** | **本文** |
>
> 2026-12-13（**两种 app 模式（task/service）评审修正：P0+P1 全部落地**）：先审后做。方案
> [`plans/2026-12-13-two-app-modes-review-remediation.md`](plans/2026-12-13-two-app-modes-review-remediation.md)（本地不提交）经独立复核
> （逐条对代码 + 实跑反例）后采纳 D1–D5 推荐项，并修正原方案四处问题（P0-6 漏 CLI/admin 旁路启动、
> P0-5 fail() 已有守卫、附录反例缺 ingress/tpl、P1-1 漏 isReapable）。**P0 六项**：① 产物契约 ADR-032
> （`SRCOS_OUTPUT_<NAME>` + 默认 `/workspace/out/<name>` + 位置对应，`job.EffectiveOutputs`）；② 服务名保留 +
> `svc start` flag（--cpu/--mem 生效，--time/--output/--force 拒绝）；③ kind/backend 专属配置拒绝（`Tool.Resources`
> 指针化 + `Res()`）；④ local task walltime（`RuntimeMaxSec` + 判定优先读 `Result=timeout`）；⑤ external 启动竞态
> （`saveUnlessStoppedGeneration`）；⑥ 服务生命周期 ADR-033（`runtime.DecideStart` 同参 no-op/显式 replace/409，
> `RestartService` 从记录重建，删 manifest，CLI/admin/HTTP/MCP 四路同一决策）。**P1 五项**：lifecycle 默认值
> （restart=on-failure/max_lifetime=12h）+ 删幽灵 StateIdle；两张矩阵（kind×字段 §0.2 / backend×能力 §6.2）+ 9 处漂移；
> 服务日志 append 跨重启 + 64MiB 启动轮转 + doctor 告警；`tool validate` 校 requires_storages；降级 walltime watchdog。
> **已实测**：vet/test 全绿、-race（runtime/execute/job/tool/api/server/web/mcp/flowrun/主包）全绿、e2e 扩到 **33 步**
> （新增默认产物/流程产物契约/walltime 超时/服务 no-op·409·restart/storages 负例）bwrap+降级均 PASS。
> **踩坑**：① AGENTS 要求每提交独立 build+test 绿，所以"先红"测试在工作区跑红后与修复同提交，不落红色提交；
> ② `docs/plans/` 被 .gitignore，方案文档不提交；③ CHANGELOG 累积在"未发布"节，单独 docs 提交，不混进功能提交；
> ④ 服务日志原本 `os.Create` 对 task/service 都截断，P1-3 才改为 service append（原方案误以为已 append）。
> **代码地图**：`runtime/startdecision.go`（DecideStart/JobFromRecord）、`job.go`（EffectiveOutputs/OutputEnvName）、
> `tool.go`（Res/EnvNameSuffix/lifecycleDefaults）、`run.go`（annotateWalltimeTimeout/outputEnv/watchdog）、`local.go`（RuntimeMaxSec/ServiceLogCap）。
> **下一步**：本轮 P0+P1 清零；P2（共享实例/静态托管/命名/CLI 配额一致化/local GPU/运行期日志轮转）未拍板不动（方案 §7）。
> **发版**：`2454781` release commit（仅 CHANGELOG）+ annotated tag **v0.6.0** 已推送，release run 49057124852 全绿
> （vet/test -race/降级 e2e/前端构建/发布）；amd64 发布包 `sha256sum -c` 通过、`--version` = SRCOS v0.6.0。
> P2 需先定 scope：可立即做的安全小项（CLI 配额 README 文档、/tasks 加 tab）与需 brainstorm+ADR 的设计项（共享实例/静态托管/卡片收进 Grant/运行期轮转）分开推进。
>
> 2026-12-12（**v0.5.0 / v0.5.1 发版：UI 评审 P2 收尾**）：`af39422`（任务状态可见性）经我独立复核 + 实测后，`74e465b`/`a9cf39d` 补两处语义注释（标题计数描述**当前视图**；`stopped` 统一 ■，orphaned 的错误留给详情页），`66a5749` 定版 **v0.5.0**，release run 48998714245 全绿，amd64 包校验通过。**随后用发布包实测时发现真缺口**：全新账号 `/view?src=srcos://file/home` 404、首次上传 `not found: /home/<user>`——虚拟 home 只有跑过第一个实例才创建，这是**初始化顺序**问题而非策略。修法：内置作用域的**根**（home `0700` / workspace `0755`，均经 `safefs.MkdirAllBeneath` 落在 `data/` 下）在「选择页列出 / 直链解析 / 上传写入」三处按需物化；**仍不做**：创建任意子目录（mkdir 是另一个动词，缺子目录依旧拒绝）、创建 storage 根（管理员声明，缺失是配置错误）。顺带修掉一个**因错误原因通过的测试**：`TestUploadIntoWorkspaceRequiresGrantAndTool` 此前依赖 workspace 目录不存在，从未真正走到 Grant 门；改用 alice-only 策略后断言 bob 被读侧同一条规则拒绝。`4d2a234` 修复 + `f004530` 定版 **v0.5.1**，release run 48999275386 全绿，发布包实测「直达 home 200 / 首次上传成功 / 子目录 404」。**踩坑**：两次把 CHANGELOG 混进功能提交（`git add -A` 的惯性）——release commit 应只含 CHANGELOG，已 `git reset --mixed` 拆分。
>
> 2026-12-12（**P2 收尾：全局完成通知裁定不做，改为任务状态可见性三件小事**）：先审后做。方案 [`plans/2026-12-12-notification-plan.md`](plans/2026-12-12-notification-plan.md) 升 **v2**：不做全局 SSE（唯一出处是 UI 评审表抄来的一行，无用户诉求；连接边界成本 2.5 人天 vs 功能本体 0.5）；**v2 复审又否掉了 v1 备查的进程内 ring + epoch + 新端点**——终态事实的权威存储是实例 YAML（文件系统即数据库），而 `GET /api/jobs` 今天就是会话认证、owner 过滤、含 state/exitCode/endedAt 的可轮询端点，ring 是在权威存储旁造第二份状态再用 epoch/LRU/静默播种修补副本。**D5（证据触发：回看延迟中位数 > 10min 且用户明确提出，剔除非正样本/重连噪声）改为纯前端轮询既有端点 + localStorage 游标，≤ 1 人天，服务端零改动**。本次落地（约 0.5 人天，全在 `internal/web/tasks.go`）：① `/tasks` 标题带未结束计数（`任务（N 进行中）`，归零恢复 plain，配合既有 30s meta refresh）；② 详情页 SSE 终态改 `document.title`（✓/✗/■，boot 带 name/site，无 JS 保持服务端标题）；③ 产物列变链接 → `/tasks/<id>#artifacts`，详情页产物区块加锚点；④ README 补跨设备写法（`audit.forward_url` 外发 / agent 轮询 `srcos_list_instances` + `task_status`，不新增邮件/webhook 通道）。**已实测**：vet/test 全绿；e2e 新增第 30 步（sleep 任务窗口内标题计数出现→结束后消失、产物链接+锚点）bwrap+降级均 PASS；Playwright 实测标题 `任务（1 进行中）` 与详情页终态 `✓ pw title long`。**踩坑**：e2e 的 siteTitle 是配置驱动的 `srcos-e2e`，断言别硬编码 SRCOS（首跑因此挂，改为断言形状）。**P2 至此全部收尾**；D5 未立项，触发条件见方案 §4。
>
> 2026-12-12（**P2 收尾：资源页降噪 + 最近文件、窄屏适配**）：① `inspect/recent.go`——`ScopeUsage`（一根目录读，空工作区折叠用）与 `RecentFiles`（**有界遍历**：深度 3、每根 4000 条、跳过 `jobs/`/`node_modules`/`__pycache__`/隐藏目录；storages **不参与**，共享数据只读且巨大）；`/view` 选择页加「空工作区（N）」折叠、条目计数与「最近文件」（地址经 `RecentFile.Addr()` 拼成 `/view` 可解析的形式，有单测验证 round-trip）。② 窄屏（≤720px）：表格卡片 `overflow-x: auto`（**必须 !important**：页面模板自己的 `overflow:hidden` 内联样式在 base.css 之后，会盖掉媒体查询——实测确认才改）、`min-width: 560px` 保住行不断行、管理页表单堆叠、日志不换行。Playwright 390×844 实测：表格在卡片内滚动，`document.scrollWidth == 视口`。**踩坑**：媒体查询写在 base.css 末尾并不代表会赢——模板内联 <style> 在它之后；判断“生效了没有”必须读 computedStyle 而不是看截图。**已实测**：vet/test 全绿、e2e（新增资源页步骤）bwrap+降级 PASS。**P2 剩余**：全局完成通知（需全局 SSE 通道，最重）。
>
> 2026-12-12（**UI 评审 P2：日志搜索 + 资源上传**）：① **日志搜索**：`inspect/logfilter.go`（`LogFilter{Query,ErrorsOnly}`，`LogsFiltered` 复用 `Logs` 的同一有界尾读），API 走 `?q=`/`?errors=1`，计数放响应头保正文纯文本；任务页加 GET 表单 + 匹配计数 + 词表说明；**筛选视图不跟随实时流**（否则面板自相矛盾，或平台对同一问题有两套规则）。② **资源上传**：先写安全评审（`plans/2026-12-12-upload-security-review.md`）再实现——`inspect/upload.go` 的 `PrepareUpload` 复用 `resourceSpec`+`resolveHost`（写路径与读路径同一张表、同一个 Jail），scope 只限 home / 已授权 workspace / `rw` storage；`Lstat`+`safefs.OpenFile`(O_NOFOLLOW) 拒 symlink、默认 409、`0644` 永不 `+x`、512MiB + 并发 2、失败 `os.Remove` 不留半截；`POST /api/resources/upload`（submit scope + Origin + 审计 `upload`）；`/view` 目录页表单 + `back` 字段 → 303 回目录（API 仍 JSON）；新增 `inspect.ErrConflict`→409 映射。**踩坑**：a) `mux` 是**显式路径白名单**（server.go），新 API 路径必须加进去，否则 404 ——README 的保留路径表同步；b) 浏览器表单 POST 会落在 JSON 上，必须有 `back` → 303；c) `a/b.txt` 取 Base 是安全行为而非拒绝（浏览器会发 fakepath），但 `a\\b.txt` 在 POSIX 上有歧义，拒绝。**已实测**：vet/test 全绿、e2e（含上传步骤）bwrap+降级均 PASS、Playwright 真实浏览器选文件上传→回目录并列出文件。**未做（P2 剩余）**：全局完成通知（需全局 SSE，最重）、资源页最近文件/空工作区降噪、移动端表格适配。
>
> 2026-12-12（**v0.4.1 发版（v0.4.0 发布失败后重发）**）：v0.4.0 的发布门禁在 e2e 断言处失败（run 48956208111，未产生任何产物）。**根因是测试脚本，不是产品**：两个 e2e 脚本都在 `set -o pipefail` 下运行，而 `A | grep -q X` 在 grep 首个命中处退出时会让 A 写管道失败（SIGPIPE / "Failed writing body"），整条管道报失败——**即使文本确实存在**。这是缓冲竞态：小响应往往在 grep 退出前写完，所以本地过、CI 挂（step 26 报「detail page has no params section」而页面里明明有；step 27 偶发报「no tool quick links」而页面里有 4 处 `pf-chip`——用 `SRCOS_E2E_KEEP=1` 抓到现场后才看清）。修复：新增 `contains` / `matches` / `http_contains` / `http_matches` 四个无管道断言辅助，替换 26 处 `printf|grep`、9 处 `curl|grep` 与全部 CLI|grep；行首锚定检查（`^ok`、metrics 实例行）保留正则语义不退化成子串（否则 `^ok` 与 `[0-9]*` 会静默失效）。顺带：`dashboardPlatform` 读工具目录失败时记日志，不再静默渲染成「没有工具」——正是这个静默把测试 bug 伪装成产品缺陷。**发版策略**：v0.4.0 tag 已推但无产物，删 tag 改发 **v0.4.1**（不改写已推 tag；CHANGELOG 把 v0.4.0 标为「未能发布」，把失败留成真实记录）。**已实测**：降级 e2e 连跑 8 次 + bwrap 3 次均绿、vet/test 绿、release run 48957811066 全绿、amd64 包 `sha256sum -c` 通过且 `--version` = SRCOS v0.4.1。
>
> 2026-12-12（**UI 评审收尾：apptainer 陈旧判定 / 卡片探测 / MCP flow 读 / 管理端账号管理**）：四项依次完成。① **修正** `cmd_job.go` 的 `sandboxStatus`：apptainer 不再是硬编码「not implemented yet (Phase 6)」（该后端早已实现且真集群验过），改为调 `sandbox.ApptainerProbe()`；缺 `image` 与运行时不在本机分别给信息，`backend: sge` 额外提示 probe 跑在本机；新增 `cmd_sandbox_test.go` 钉死「不能再说某个已实现的 sandbox 不存在」。② **P1-3 卡片存活**：`internal/server/cardprobe.go`（1s 超时 / 16 并发 / 20s 缓存 / 单飞行 / 请求路径最多等 150ms），先用 `config.ResolveAllowedIPs` 验证目标——拒绝探测的地址返回 `unknown` 而不是 `down`；仪表盘 `CardState` 三态点 + tooltip。**踩坑**：`.card-dot` 里的 `border-radius: 50%` 单个 `%` 被 `fmt.Sprintf` 当动词，静默吃掉 siteTitle 参数，整个头部参数错位——已修为 `50%%` 并新增 `template_format_test.go`（动词数 == `%s` 数 + 标题槽位断言）。③ **MCP 补读**：`srcos_list_flows` / `srcos_flow_status`（复用 `inspect.FlowRuns/FlowRun`，描述里明确「图来自归档定义」与 `archived=false`）；MCP 测试计数与 README 表同步。④ **管理端账号管理**：`internal/api/admin_users.go`（`GET/POST /api/admin/users`、`DELETE /users/<n>`、`PUT /users/<n>/password`、`DELETE /users/<n>/2fa`），复用 `config.EnsureUserConfig/UpdatePasswordHash/UpdateTOTPSecret`，删除时 `RevokeAllFor` 撤销 token、拒删最后一个管理员，全部入审计（`user.*`）；`/admin`「用户与组」加账号表 + 创建/改密/2FA/删除按钮。**已实测**：vet/test 全绿、e2e 29 步（bwrap+降级）PASS、Playwright 实测建号/删号/页面列表、curl 验证审计行、卡片状态点实测（活后端 up / 死端口 down）。**未做**：P2 其余（日志搜索、上传、全局通知、移动端）。
>
> 2026-12-12（**UI 评审 P1：/flows 运行页 + 目录搜索/分组 + 列表体验**）：先落 **ADR-031**（历史运行按归档定义渲染，归档在 `data/flow-defs/<u>/<run>/`——**不在** 沙箱 rw 挂载的 `data/flows`）再动代码。① `internal/flow` 加 `ArchiveFlow`/`LoadArchivedFlow`/`FlowDefsRoot`，`execute.RunFlow` 启动时归档（失败只记日志，页面诚实说“未归档”）；② `internal/inspect/flows.go` 新读模型（`FlowRuns`/`FlowRun`/`FlowRunRecord`，复用 `flowrun.ListRunRecords`/`ResumeBlocked`，不重写规则）；③ `FlowTopology` 是 `webui/src/layout.ts` 的 Go 移植，用固定向量（链/菱形/环）锁定两边同结果（webui 无测试框架，故用向量而非双跑）；④ `/flows` 与 `/flows/<run>` 服务端渲染 + 服务端 SVG DAG（节点状态着色、`g.fl-node` × N、边用 marker）；未归档时**不画图**并说明；⑤ `execute.ResumeFlow`/`CancelFlow`（与 CLI 同次序：flag → StopRun → 标记，同受 `ResumeBlocked` 与逐工具 submit 白名单）+ `POST /api/flows/runs/<id>/{resume,cancel}` + 审计 `resume_flow`/`cancel_flow`；⑥ `inspect.InstanceFilter` 统一过滤规则（tool/kind/status/name），`/api/jobs?status=&name=` 与任务页共用；⑦ 任务列表：状态筛选/名称搜索/相对时间/仅有未结束实例时 30s meta refresh；⑧ 产物下载 `raw?download=1`、日志下载 `logs?download=1`（日志不在任何资源 scope，**不能** 走 raw 端点——审核已纠正）；⑨ 工具目录：GET 搜索 + task/service 分组，开发者元数据收进详情页。**已实测**：vet/test 全绿、-race（inspect/web/api/execute/server/flow）、e2e 扩到 29 步（bwrap+降级 PASS）、Playwright（DAG 2 节点、状态筛选生效、搜索 `q=shiny` 只留 Shiny、分组标题）。**踩坑**：a) 误覆盖了 CHANGELOG 的 P0 节标题，已按 git diff 恢复——批量改 Markdown 标题前先看结构；b) 又一次被上轮实演遗留的 `srcos-ops-shiny-demo-svc` systemd unit 撞到，已 `stop`+`reset-failed` 清完；c) `ToolsPage` 原本没有自己的 CSS 常量，新样式需独立 `toolsCSS`（别塞进 `toolFormCSS`）。**未做**：P1-3 卡片存活探测（需按需探测，独立小节），P2（日志搜索/上传/管理端用户 UI/全局通知）。
>
> 2026-12-12（**UI 评审 P0 实现：提交事实/重跑/首页聚合/配额可见**）：按方案（plans/2026-12-12）实施 P0-1a/1b/2/3，采纳 D1/D2/D4。先落 **ADR-030**（提交事实进实例记录）再动代码：① 记录新字段 params/tool_version/requested_walltime/script_submission，五个写点（RunTaskWithStarted/newServiceInstance/writePending/recordFailure/annotateBlocked）经 `runtime.RecordSubmissionFacts` 统一写入；② `inspect.InstanceView` 加 params（audit.Redact 脱敏）/toolVersion/toolDigest/scriptSubmission，导出 `inspect.View` 供快照消费者；③ `execute.Rerun`（读记录原始值→Submit，四类拒绝：非终态/流程节点/脚本作业/无 params）+ `POST /api/jobs/<id>/rerun` + links.rerun + 审计 rerun_of；④ 详情页参数表/版本/摘要/重跑按钮（tkRerun）；⑤ 首页三区块（平台实例/最近任务/工具 chips，读 s.instances 快照，拖拽网格外）+ 空态 CTA 改工具目录（含 script.js 客户端空态同步）；⑥ `execute.UsageFor` 导出（同锁同预留集），表单配额行三维 + 资源 `<details>` 高级项（收起回显已改值）。**已实测**：vet/test 全绿、-race（execute/web/api/server/主包）、e2e 扩到 28 步（bwrap+降级均 PASS）、Playwright 实演（参数表/重跑点击→新实例成功/配额行/首页区块）。**踩坑**：a) 首页读快照有 ≤一个 tick 的最终一致，e2e 须轮询不能立即断言；b) 临时部署的 systemd unit 活得比网关久，下次同名实例启动会撞名失败——清理临时部署必须 `svc stop`（或 systemctl --user stop/reset-failed）而不只是 kill 网关；c) script.js 会客户端重渲染空态，服务端改文案必须同步它。**未做**：P1（/flows 需 ADR、搜索分组、卡片探测、列表体验）与 P2。
>
> 2026-12-12（**UI 评审与借鉴方案（提案，待拍板）**）：Playwright 实测 9 个页面 + 对比 6 个开源平台（Open OnDemand / Galaxy / Windmill / JupyterHub / Homepage·Coolify / Argo·Kestra），产出 [`plans/2026-12-12-ui-review-and-borrowing-plan.md`](plans/2026-12-12-ui-review-and-borrowing-plan.md)：9 项实测缺口（G1–G9）、P0/P1/P2 路线与明确不借清单。核心结论：缺口几乎都不缺数据（参数在 job.json、配额在 grant、流程状态在 run 记录），缺的是展示层。P0 三项：任务详情参数/版本+同参数重跑、仪表盘聚合、配额可见+表单分层。**未动代码**；待拍板后开工，进度记本文。同日审稿人修订（新增 §0.5 可信度分层、D1–D4 决策、工作量还原），经逐条对代码复核：主体采纳，修正其四处新错误（flowrun.yaml 实为工具可写 /flow rw、任务列表无 30s 刷新、ADR-018 误引、日志不在 resources scope），补流程节点作业禁重跑。
>
> 2026-12-11（**v0.3.0 发版**）：`1138818`（安全/可靠性评审批次）与 `eb3e372`（使用逻辑评审 P0）之后，release commit `d46bf54` + annotated tag `v0.3.0` 已推送；release.yml run `48766320338` 全绿（含 `-race` + 降级 e2e 门禁，首次实跑新门禁）。资产：linux amd64/arm64 + SHA256SUMS；实测下载 amd64 包 `sha256sum -c` 通过、`--version` = SRCOS v0.3.0、`job --help` 退出 0。Node 20 action 警告仍为环境提示，不影响发布。
>
> 2026-12-11（**使用逻辑评审 P0 修复：提交反馈 + CLI 可发现性**）：四项修复。① **U1 幻影用户拒绝**：新增 `checkUserExists`（cmd_job.go），`job submit` / `job run` / `svc start` / `flow run`（含 resume，经 buildFlowRunner）四条创建路径拒绝未注册用户（不存在或 YAML 不可读），错误文案指明「SRCOS 用户是虚拟账号」与 `srcos user <name>` 修法；读/停路径不受影响。此前 `--user ghost`（public 工具）或 `$USER` 回退会提交成功但队列永不消费（队列只扫注册用户）。② **U2 等待原因可见**：`runtime.Instance.BlockedReason`（yaml `blocked_reason`）+ `inspect.InstanceView.blockedReason`；`Queue.annotateBlocked` 在授权缺失/配额背压时给 pending 记录写原因（无记录的 CLI 提交会创建 pending 记录），只改 pending、原因不变不重写；**语义不变**：条件解除后同一提交自动开跑，runner 的新记录自然丢弃标注。任务详情页新增「等待原因」行，`job status` 新增 `waiting` 行。`TestQueueLeavesUngrantedWorkAlone` 改为断言「有标注的 pending + 未认领 + 授权后照跑」，新增 `TestQueueAnnotatesQuotaBackpressure`。③ **U3 帮助系统**：顶层 usage 补齐 tool/job/svc/grant、flow 补 run/resume/status/cancel、audit 补 prune/verify；tagline 改为 tool runtime platform；token 段删除过期的「read scope only」；`-h/--help` 只对共享解析器命令全局拦截，自有 flag 集的子命令自己回答（`wantsHelp` + 各 printXUsage）；`parseFlagsLoose` 对 `flag.ErrHelp` 退出 0；新增 `srcos help`；`TestUsageListsEverySubcommand` 防再次过期。④ **U4 提交提示**：`job submit` 末尾的 `next: srcos job run …` 改为「queued: 网关自动执行 / follow: job logs / manual: 仅无网关时」。**已实测**：gofmt/vet/build、`go test ./...`、`go test -race`（execute/runtime/主包）、`make e2e`（25 步 bwrap）与 `SRCOS_E2E_SANDBOX=none make e2e` 全绿；临时部署实演：配额占满→pending+waiting、释放→自动成功、撤权→标注 not granted、恢复授权→同一提交成功；ghost/OS 用户拒绝且不落 workspace。**提交**：上一轮（2026-10-27/28 评审批次）已先行独立提交（`1138818`，独立 build+test+e2e 验证），本轮改动单独提交。文档同步：README 任务队列节、tool-ui-spec §3（blockedReason）。
>
> 2026-10-28（**状态机/CLI/审计 P1+P2 批次**）：先由规划子 agent 产出 1178 行落地方案，parent 审核后裁掉高风险/低收益项再执行。完成：A1 degraded task 在 `Start` 前预写 `starting`（SGE/external 不预写），2 分钟 settle grace 后无 unit/pid 的记录写 `stopped + launch outcome unknown`，队列绝不自动重跑；A2 `ReconcileServices`/`RenewServices`/`WarnExpiringLeases` 改 `UpdateInstance` CAS（`StartedAt` 当代号）且先落盘再放端口/摘路由；A3 `svc reconcile`/`svc reap`/`flow cancel` 先打印结果再非零退出；B1 `job list --user/--tool` 真过滤；B2 audit warn/scan 改 `slog` 且坏行每文件只报一次；B4 storage listing 的 symlink 过 `ResolveExisting`；B5 job name ≤200 rune；B6 `type:int` 精确解析（不经过 float64）；B7 未授权/不存在 tool 同一文案；C1 release workflow 加 `-race` + degraded e2e + 预发布标记。**已实测**：gofmt/vet/build、`go test -count=1 ./...`、`go test -count=1 -race ./...`、A2 用例 `-race -count=20`、`make e2e`（25 步，bwrap）与 `SRCOS_E2E_SANDBOX=none make e2e` 全绿；release 仅做 YAML/正则/bash 语法检查，需合并后 `workflow_dispatch` 实跑。**本轮明确不做**：B3 audit spool 增量/批量淘汰（下一轮）、C2 运行期 SO_REUSEPORT 监听者复核（P2，误杀风险，保留启动期检查与边界注释）。
>
> 2026-10-27（**剩余 P1：端口归属 / flow path 闭包 / metrics 快照**）：① portpool 的 `bind→close` TOCTOU 在 `StartService` 的 healthcheck 之后、发布路由之前加监听者归属校验：解析 `/proc/net/tcp{,6}` 的 LISTEN inode，扫 `/proc/<pid>/fd` 找持有者，degraded 用 ChildPID+递归子孙、systemd 用 `MainPID+ControlGroup` 的 cgroup；任何非本实例监听者/无法归属/无监听者都 fail closed，错误 `port <n> is served by pid <pid> outside this instance`。只封启动窗口；运行期 `SO_REUSEPORT` 后加入的监听者仍需 socket activation，已在 `portowner.go` 和 `portpool.go` 注释里写明。② flow 的 `Unit.ParamSources` 记录参数来源，`flowrun.Plan` 与 `submit` 只对 user/sample 来源调用与 `runtime.ValidatePathParams` 同一套 storage 规则；binding/output 的 `/flow` 路径不误伤。③ `/-/metrics` 改读 ScanLoop 发布的快照（30s TTL、并发合并、失败 5s 内不重试），新增 `srcos_instances_error 1|0`，不再每次抓取都全量 `ListInstances`。**已实测**：gofmt/vet/build、`go test -count=1 ./...`、`go test -race`（runtime/flowrun/server/portpool/execute）、`make e2e`（systemd 23 步）、`SRCOS_E2E_SANDBOX=none make e2e`、`SRCOS_SHINY_PYTHON=python3 make e2e-shiny` 全绿。复审另修两处：无 provenance 的 unit 现在按 caller-supplied 校验；空 `children` 文件不再触发全 `/proc` ppid 回退。**仍留**：运行期 SO_REUSEPORT 监听、`svc reconcile/reap` 退出码、`job list --user/--tool` 死参数、release workflow 未跑 `-race`/e2e。
>
> 2026-10-27（**安全/可靠性评审修复**）：3 个独立审核员分别审执行/沙箱、Job/API/流程、运维/测试。修复 **P0 systemd `ExecStopPost` 注入**：job 目录名此前无校验且 `/workspace/jobs` 对工具可写，可把 shell 元字符带进 `systemd-run -p ExecStopPost=` 在沙箱外执行；现在 `job.ValidID` 在 `Scan`/`SubmitAs` 两层拒绝非法 id，`verdictCommand` 改用 `sh -c '... "$1"'` 位置参数并做字符白名单。同类的 flow 记录路径也补了 `job.ValidID`（`/flow` 对工具 rw，record 里的 JobIDs 曾可 `../` 到别的用户实例）。另修：prune 后历史 job 被队列重跑（先退休 `job.json` 再删 record）、日志 tail 整文件读入内存（`inspect.TailLog` 尾部 8MiB 有界）、`state.yaml`/用户 YAML 改原子写且错误上报 + doctor 补 state/users 检查、`writePending` 改 CAS 不再覆盖 running、`UserRegistry.lastScan` 锁读、`flow resume` 重跑 failed 节点并保留 per-unit retry 预算。**已实测**：`gofmt`/`go vet`/`go test -count=1 ./...`、`go test -race`（config/execute/job/flowrun/inspect/runtime）、`SRCOS_E2E_SANDBOX=none make e2e`（23 步）全绿。**明确留下**：portpool `Acquire` 的 bind→close TOCTOU（跨用户流量劫持，需监听者归属校验或 socket activation，下一轮）、flow 提交绕过 `ValidatePathParams`、`/-/metrics` 免认证全表扫描、`svc reconcile/reap` 失败仍退出 0、`job list --user/--tool` 死参数、release workflow 未跑 `-race`/e2e。
>
> 2026-10-27（**发布工作流**）：新增 `.github/workflows/release.yml`，push annotated `v*` tag 时跑 `go vet`/`go test`、构建前端、交叉编译 linux amd64/arm64 静态包（注入 `main.version`=tag）、生成 `SHA256SUMS` 并创建/更新 GitHub Release；`workflow_dispatch` 可对已有 tag 重建。已用 `workflow_dispatch tag=v0.2.0` 实跑成功：run `40520643521`，资产为 workflow 构建版，下载 amd64 包执行 `--version` 得到 `SRCOS v0.2.0`，`sha256sum -c` 两个包均通过。**注意**：GitHub Runner 上的 Node 20 action 警告是环境提示，不影响发布。
>
> 2026-10-25（**claim 移出 workspace / resume 守卫 / 请求 ID + JSON 日志 + doctor**）：权威认领文件从工具可写的 job 目录移到 `data/claims/<user>/<tool>/<job>.lock`；`Claim`/`Claimed` 用 `ClaimPair` 统一推导，legacy `.srcos-claimed` 只读、`Lstat`、按 **job walltime + 10min** 判定新鲜度（旧 binary 的 marker 没有 flock），`Claimed` 绝不创建它。`flow resume` 现在拒绝 owner 仍活着的 run 和残留 cancel flag 的 run；新增 `interrupted → succeeded` 的 resume 测试（Error 清空、`.sign`、OwnerPID 重写）。运维面补齐：`X-Request-ID`（合法值回写，否则生成）+ 网关路径访问日志、`--log-format text|json`（JSON 用 slog handler 桥接现有 `log.Printf`）、`srcos doctor`（config/data 可写、claims flock、按工具检查 bwrap/apptainer、storages、environments、flows 校验）。顺带修掉 `/-/metrics` 里字面 `\n` 导致**一条指标都没输出**的 bug（测试改为整行断言）。**已实测**：`go vet`、`go test ./...`、`go test -race`（job/execute/flowrun/server/logging/config）、`go test ./internal/execute -count=20`、`make e2e`（23 步）与 `SRCOS_E2E_SANDBOX=none make e2e`、`--log-format json` 手工启动抓 JSON 行、`--log-format bogus` 非零退出。**计划内未完成项已清零**；仍属可选后续：flow 自动 resume（明确不做，重启不静默启动计算）、claim 文件清理策略。
>
> 2026-10-25（**实例 CAS / flow 重启对账 / 运维面**）：`runtime.UpdateInstance`（flock 串行化 read-modify-write）接管 task 的 starting/running/submitted/final 写入、service 的 start/stop、以及 reconcile 的终态写入；故意 stop 不再被迟到的 verdict 覆盖，`job run --force` / 失败重试会先删掉旧终态记录（否则会被 stopped guard 当成“当前取消”）；service 用 `StartedAt` 区分“上一代已停止”和“本次启动被取消”。C3：flow run 记录 `owner_pid/owner_start`，网关启动时把 owner 已死的 `running` 标记为 **`interrupted`** 并给 `flow resume` 提示（不自动重跑）；e2e 用一条 owner_pid=999999 的假记录验证。Phase D（部分）：新增无需认证的 `/-/healthz`、`/-/readyz`（config/tools/按需 bwrap/storages/environments/runner/queue）与 `/-/metrics`（up/build/实例状态/队列 in-flight）。**已实测**：`go vet`、`go test ./...`、`go test -race`（runtime/execute/flowrun/job/safefs）、`make e2e`（bwrap 22 步）与 `SRCOS_E2E_SANDBOX=none make e2e`（path 步骤按设计跳过，其它全绿）、`go test ./internal/execute -count=20`。**仍未做**：Phase D 的 `X-Request-ID`/slog JSON/`srcos doctor`；flow 自动 resume（当前是 interrupted + 显式 resume）；claim 文件移出 workspace。
>
> 2026-10-25（**未完成细节：B6 + 写入/认领可靠性**）：示例共享包新增 `scrna-demo-path`（`type: path` + `requires_storages: [data]`），UI 用 `<srcos-path-picker>` 选目录并提交；Playwright 实测 picker → `/data/ref` → `succeeded`，日志 `input_dir = /data/ref`。`safefs` 新增原子写 helper（唯一 temp + rename；exclusive 用 hard link，文件系统不支持时回退 O_EXCL），`job.SubmitAs`/`flow.SaveFlow`/`flow.SaveLayout`/`grant.Save`/`activity.Flush` 全部改用它。`job.Claim` 从“永久 marker”改成 **flock 租约**：`Claim` 返回 `*Lease`，进程死亡自动释放，不再有 TTL/时钟问题；`job run` 与 `flowrun.runJob` 持有租约，CLI 没拿到且非 `--force` 就跳过，`starting/stopping` 加入跳过表。`TestQueueStopsAtTheWorkerCap` 的清理竞态已定位并修复（`prepare` 在记录之前创建 `data/` 子目录，测试现在等 `Queue.InFlight()==0`）。**已实测**：`go vet`、`go test ./...`、`go test -race`（job/safefs/execute/flow/flowrun/grant/activity）、`make e2e`（20 步，新增 path 闭包）、`go test ./internal/execute -count=20`、`tool validate` 三个 demo 组件同根、Playwright 路径选择器全链路。**仍未做**：`runtime.UpdateInstance`/状态机 CAS、claim 文件移出 workspace、C3 flow 重启恢复、C4 故障注入、Phase D。
>
> 2026-10-25（**Phase A/B：默认路径 + Task UI 交接协议**）：默认 `srcos serve`（只设 `SRCOS_TOOLS_DIR`、不传 `--tools-dir`）现在真的启用任务队列，并在启动日志打印 worker 数与 tools dir；`srcos job submit <script>` 走新的 `job.SubmitScript`，先写 `work.sh` 再原子写 `job.json`，只产生一个 job；`server.Options` 新增 `Environments`，`NewWithOptions` 加载 `config/environments.yaml` 并传进写路径，`execute.runnerFor` 在 `Supervisor != nil` 时改用 `Supervisor.ForUser`（不再自建一个丢掉 environment/storages/audit 的 runner）。新增 `GET /api/jobs/<id>`（状态 JSON + links）、`GET /api/jobs/<id>/artifacts`（只列声明产物，带 `srcos://` 地址），`/logs` 行为不变；新增 [`tool-ui-spec.md`](tool-ui-spec.md) 与可运行的共享包示例 [`../srcos-tools/scrna-demo/`](../srcos-tools/scrna-demo/README.md)（`ui/tool.yaml` + `task/tool.yaml` 共用 `root: ..`）。**已实测**：`go vet ./...`、`go test ./...`、`make e2e`（bwrap，19 步含 A1/A2/A3/B1/B2）、`./srcos tool validate --tools-dir srcos-tools`、Playwright 打开 `/proxy/alice/scrna-demo-ui/` 点「运行」→ `succeeded`、日志出现 `tool dir = /tool`、产物链接 `/view?src=srcos%3A%2F%2Ffile%2Fworkspace%2Fout...` 返 200。Phase B6 已在下一轮完成；Phase C3/C4/D 未做。
>
> 2026-10-25（**执行链路收口**：工具级 `completion.doneWhen` 现在真正生效；`submitted` 中间态落盘、重启后继续探测而不是把 exit 0 当成功；探针期间取消不再被覆盖；`doneWhen`/`lifecycle`/`healthcheck`/`init_from`/`entry` 注册期校验；`--tools-dir` 默认值下任务队列不再被静默关闭；`srcos job submit <script>` 只产生一个 job；实例凭据改为共享 home 之外 + 只读 bind；`SaveInstance` 唯一 temp + fsync；symlink 挂载根可正常解析；GPU 不能绕过工具上限；degraded flow 产物可解析；REST/MCP 数字保留精确；工具发现短 TTL 缓存 + 实例详情直查。`go vet` + `go test ./...` + `go test -race`（关键包）+ `make e2e`（degraded）全绿）。
>
> 最后更新：2026-10-23（**评审修复**：SGE endpoint 主机校验 + `ssh --`（拒绝 `-oProxyCommand=` 注入）、bwrap task 默认 `network: none`（服务仍必须 host）、管理端/任务页实例 ID 的 JS 转义、`bwlimit`/`backend_path`/`websocket` 持久化进实例记录、实例凭据改为共享 home 之外的 per-instance 文件并只读 bind 进实例（`$SRCOS_AGENT_TOKEN_FILE`）、`internal/safefs` 写入拒绝 symlink + 读路径 open 后校验 `/proc/self/fd`、拒绝 `/` 根挂载、flow 并发上限、登录深链接；第二轮：`read_file` 的 tool 参数必过 Grant、管理面/服务卡片改成 session-only、路径参数在写入路径校验 `from`/类型/`files`、`select` 默认归一化、`tool.Find` 校验 id；第三轮：配额 admission 预留（queue/service/flow）、管理员代启动要求目标 Grant、策略写盘失败回滚、产物必须落在可写挂载、flow `provides` 校验。`go vet` + `go test ./...` + `go test -race`（关键包）+ `make e2e` 全绿）。上一轮 2026-09-29（**评审遗留项 step 0–3/5–6**：基准（1k/10k 记录的 `ListInstances`、50MiB 工具包的 `Discover`）→ `ScanLoop` 每 tick 一次快照、六个消费者共享、写入前 `reloadForWrite` 重读（10k 记录时每 tick ~6s→~1s）→ digest stat 签名缓存（50MiB 工具包 74ms→0.235ms）→ `audit.forward_token_file`（0600 文件）→ `warnedInstances` 注释。`#2-b`（flowrun 每轮快照）经核对无效、搁置；`#4`（StartService 串行化的覆盖范围）待拍板。上一轮 2026-09-29（**apptainer probe 加固**：`sandbox: apptainer` 的探测此前只看 `--version` 的退出码，
> Ubuntu 自带的 pygame 游戏 `/usr/games/singularity` 也会退出 0，于是 probe 误判「可用」、工具在运行期才失败且报错归因给工具。
> 改为校验版本输出内容（真运行时打印 `apptainer|singularity version x.y`），probe 改为可注入并加回归测试。详见 §4.1 末行。
> 上一轮 2026-09-29（**修 systemd 兼容性 bug**：任务用 `systemd-run --working-directory`，这个便捷选项在 systemd < 246 上不存在，导致「探测到 user systemd → 走 systemd 分支 → 每次运行都启动失败」，且报错被丢弃（空日志 + 裸 `exit code 1`）。改用 `-p WorkingDirectory=` 并捕获 launcher 自身报错；新增两个单测。详见 §4.2 末行。上一轮 2026-09-27（**服务实例化补齐三条**：①**自助启动**——被授权用户可在 `/tools/<id>` 点「启动服务」，`POST /api/tools/<id>/start` 走 `execute.StartService`（Grant × submit scope × 配额，与 MCP 的 `srcos_start_service` 同一实现）；②**运行期存活对账**——网关每 tick（10s）把「记录说 running、进程已不在」的 service 结算为 `stopped` 并撤路由（新增 `UnitGone`，不误判 systemd 重启中的 `activating`；`external` 跳过）；③**任务详情页可直接停止**。另：**`tool.yaml` 改严格解码**（未知字段/拼错键名在注册期拒绝，`grants:` 带提示），tool-spec 修正了三处与实现不符的表述（`grants:` 块、camelCase 键、workspace 共享/投递通道）。`make e2e` 扩到 16 步（新增自助启动/停止 + 杀死进程后由周期对账结算）。上一轮 2026-09-26：移除 dsh 路 B、审计流两期、CI、管理端可启动服务、B3 申请审批、统一服务实例化（ADR-026/027/028）；Phase 5 全部完成、MCP 第二期、ADR-022 收尾，`go vet` + `go test ./... -race` 全绿）

---

## 0. 30 秒版

**SRCOS 是面向人的工具运行平台：拥有执行，不拥有呈现。**

现状：一个 Go 单二进制（`github.com/seqyuan/srcos`，**30 个包 / 193 个 Go 文件（101 非测试）/ 约 5.9 万行 /
92 个测试文件 / 686 个测试函数**），在**网关**（继承自 goprox 的多用户认证反向代理）之上长出了
**工具平台**四层：工具契约、实例化运行时、存储 provider、授权模型。认证面两扇门：浏览器的 session
cookie，与程序（agent / MCP 客户端）的 **agent token**（`Authorization: Bearer`，可在 `/tokens`
自助生成、随时撤销）。全部在 node01 上端到端实测过。

**「执行」这条路的三个缺口都在本轮补上了：**

1. **agent 能执行** —— `/mcp` 有 9 个只读 + 3 个写工具（`srcos_submit_job` / `srcos_cancel_instance` /
   `srcos_run_flow`）。`submit` scope 按**工具 × 用户**双维度授权（token 可带 `submit_tools` 白名单，
   owner 的 Grant 是外层上界）。
2. **提交自己会跑** —— 网关自己消费投递目录（ADR-022）：启动冲刷（网关不在时的提交不丢）+
   提交唤醒 + 每 tick 结算；一次提交自动执行一次（O_EXCL 认领，与 `srcos job run`、流程执行器互斥）。
3. **判定活得比等待者长** —— 任务跑在 **systemd 瞬时 unit** 里，判定由 `ExecStopPost` 写进
   `<log>.verdict`，所以网关重启后再结束的运行也有**真实退出码**（不再是「no verdict」）。

**「看」的一侧**：`/view`（`srcos://` 资源协议 + 自带 viewer：文本/Markdown/表格/图片/PDF/
sandbox HTML）、`/tasks`（实例列表 + 详情 + **SSE 实时日志**）、`/tokens`（凭据自助页）、
`/admin`（控制台）、`/admin/flows/<id>/edit`（画布：连线 + **拖拽摆放** + **expose 一键补齐**）。

**可审计**：`internal/audit` 把写入面（submit/cancel/run_flow）、拒绝事件与配置变更写进
`data/audit/audit-YYYY-MM-DD.jsonl`（只追加、按天轮转、参数脱敏），`srcos audit tail|list` 读（ADR-024）。

**流程**：`flow run` 把「节点 × 样本」展开成普通任务，并发 / 重试 / 取消 / 续跑 / 配额 / 画布都通。

**dsh**：只保留一条已验证用法 —— 作为「本地优先应用」被网关代理（`docs/dsh-demo.md`）；
曾经探索的「路 B」资源协议插件已于 2026-09-26 移除（未验证 + 逆向 developer preview +
与自带 viewer 重叠，ADR-016）。`srcos://` 与 `dsh-resource://` 的地址同构作为协议特性保留。

下一步：**Phase 6（SGE）**（需要一台真登录节点）；或收尾 Phase 2/3 的几条（申请审批、`svc start` 进管理端）；
或审计流的第二期（防篡改 / 管理页）。

---

## 1. 目标

### 一句话

> SRCOS 是工具的运行时契约层：拥有执行，不拥有呈现。

展开见 [`../AGENTS.md`](../AGENTS.md)「定位」章。三个支柱：

1. **执行路径 0 token** —— 一次性 token 投入（把探索出的方法固化成工具）+ 零边际 token 成本（反复执行）。
   本质是**把 AI 的探索成果资本化**。
2. **确定性 / 可复现 / 可审计** —— `work.sh` + `.sign` + 工具引用 + `interface` 签名；
   谁、何时、哪个工具、什么参数全部留痕；内容版本由外部 git/制品库管理。
3. **不碰工具 UI** —— AI 让造 UI 的边际成本趋近于零，UI 因此不再是护城河；
   平台价值转移到**注册、授权、隔离、资源、编排、审计**。

### 差异化三角

| | 传统生信云平台 | 通用 AI Agent 平台 | **SRCOS** |
|---|---|---|---|
| 工具 UI | 平台托管（护城河） | 无，对话即 UI | 工具自己出；平台只提供**原语控件** |
| 交互 | 参数表单 | 自然语言 | 表单为主（确定性）+ agent 问答为辅（只读） |
| token 消耗 | 0 | 每步都消耗 | 执行路径 0；探索与问答路径消耗 |
| 确定性 / 可复现 | 中 | 差 | 强 |
| 可审计 | 中 | 弱 | 强 |

### 推论链（推导出后面所有设计）

```
UI 造起来便宜了 → UI 不再是护城河
  → 工具的核心资产 = work.sh（函数体）+ interface（类型签名），UI 是可替换的壳
  → 同一个工具可以有多个 UI：shiny / CLI / agent / 自动生成的表单
  → "注册什么"的答案不是 UI，而是 interface + entry
  → 一份 interface 派生三个前端（MCP schema / 画布连线 / 用户表单）
```

---

## 2. 现在到哪了

### 2.1 分层现状

```
┌─ 控制面 ────────────────────────────────────────────────────────────┐
│ ✅ 认证/授权：Grant（默认拒绝 · 组/用户/public/通配 · 聚合配额）      │
│ ✅ 程序认证：agent token（Bearer · 只存哈希 · scope · 过期 · 撤销）  │
│ ✅ 工具注册：扫描 --tools-dir / $SRCOS_TOOLS_DIR                    │
│ ✅ 流程注册（Flow）：契约 + 校验 + 展开 + 调度 + 画布（Phase 4）      │
│ ✅ 实例编排：Backend/Handle + 端口池 + 动态路由表 + Reconcile/Reaper│
└─────────────────────────────────────────────────────────────────────┘
┌─ 数据面（继承自 goprox）────────────────────────────────────────────┐
│ ✅ 反向代理：<base> 注入 · WebSocket · 带宽限制 · SSO 头 · cookie 隔离│
│ ✅ 代理层接入动态路由表：/proxy/<user>/<tool>/ 可达 · 实例优先于卡片   │
│ ✅ 网关自查：启动 reconcile · 按 tick 回收 · 启动中/失败给页面而非 404 │
│ ✅ 管理端：/admin 控制台 + /api/admin/*（实例总览/强制停止/授权，仅管理员）│
│ ✅ 流程：契约/校验/展开/并发调度/重试/取消/续跑 + 画布（/admin/flows/<id>/edit）│
└─────────────────────────────────────────────────────────────────────┘
┌─ 运行层 ────────────────────────────────────────────────────────────┐
│ ✅ local（bwrap 沙箱；任务与 service 都是 systemd 瞬时 unit，prlimit 兜底）│
│ ✅ sge（qsub/qstat/qdel 架构 + rendezvous + ssh -L，未接真集群）     │
│ ⛔ apptainer sandbox（Phase 6）                                      │
└─────────────────────────────────────────────────────────────────────┘
┌─ 契约与界面 ────────────────────────────────────────────────────────┐
│ ✅ Tool：tool.yaml + 13 类注册期校验 + 机器可读 interface            │
│ ✅ Job：job.json + 目录即队列 + 对工具的校验 + 聚合配额              │
│ ✅ 存储：StorageProvider（/Volumes/data → /data，ro）               │
│ ✅ HTTP 面：/api/tools · /api/tools/<id> · /api/paths · /api/jobs   │
│ ✅ 生成式表单 + srcos-path-picker 原语控件                          │
│ ✅ agent token：Bearer 认证 · 只存哈希 · 只读 scope · 立即撤销       │
│ ✅ MCP Server：/mcp · 9 个只读工具 + 3 个写工具（需 submit scope）   │
│ ✅ agent token ＋ 自助页 /tokens ＋ /api/tokens（只认 session）      │
│ ✅ 资源协议：srcos:// ＋ /api/resources ＋ /view（自带 viewer）      │
│ ✅ 任务/日志：/tasks ＋ /tasks/<id> ＋ /api/jobs/<id>/logs（SSE）    │
│ ✅ Task UI 交接：GET /api/jobs/<id>（状态＋links）· /artifacts      │
│    · docs/tool-ui-spec.md · srcos-tools/scrna-demo（UI＋task 同包）  │
│ ✅ 路径选择器示例：scrna-demo-path（type: path + data storage）       │
│ ✅ 运维面：/-/healthz · /-/readyz · /-/metrics · X-Request-ID        │
│    · --log-format text|json · srcos doctor（离线自检）               │
│ ✅ 任务队列：网关消费投递目录（启动/唤醒/tick）· 认领 · 每 tick 结算 │
│ ✅ 画布：拖拽摆放（layout.yaml 旁挂）· expose 一键补齐            │
│ ✅ 审计流：structured JSONL（data/audit）· srcos audit tail/list      │
│ ✅ 管理与申请：/admin（含待审申请）· /requests · grant requestable     │
│ ✅ 托管 agent 凭据：agent: 声明 → 启动签发 → home 0600 → 停止撤销      │
│ ✅ 服务实例化：environment 具名环境 · command 声明式 · external 转发  │
└─────────────────────────────────────────────────────────────────────┘
```

### 2.2 已经端到端验证过的（node01 实测）

| 场景 | 结果 |
|---|---|
| **资源查看器（`srcos://`）** | `/api/resources` 不带 `src` → 列出三个根（home / workspace·Demo / storage `share`）；带地址 → 元数据（`/home/alice/notes.md`、`mode: rw`、`viewer.kind: markdown`，**不含正文**）；`../../../../etc/passwd` → 403；未声明的 storage → 404；`raw`：`.md`/`.html`/`.csv` 全部 `text/plain`（永不 text/html）；`html` 端点 → `text/html` + `Content-Security-Policy: sandbox …`（**无 `allow-same-origin`**、无 `X-Frame-Options`）；`/view` 页面：Markdown 服务端渲染成 `<h1>Notes</h1>`/`<strong>world</strong>`、CSV 成 `rv-table`、文本带行号、目录可逐级导航、HTML 只出现在 `sandbox="allow-scripts …"` 的 iframe 里且**正文未内联进页面**；headless Chromium 实测：父页读该 iframe 的 `contentDocument` 为 `null`（不透明 origin），框内 `document.cookie` 抛异常 |
| **任务列表 + SSE 日志流** | `srcos job run` 一个每秒打印一行的任务 → `/tasks` 列表出现「运行中」；`/tasks/<id>` 页面**不重载**的情况下 `#log` 文本在 2.5s 内从 32 字长到 64 字（真流）；任务结束后 `state` 事件把徽章改成「成功」、指示器变「日志结束」、EventSource 自行 `close()`；产物的「预览」→ `/view?src=srcos%3A%2F%2Ffile%2Fworkspace%2Fout%3Ftool%3Dticker`（目录）→ 点 `result.txt` → 文本 viewer 显示 `all ticks done`；`/api/jobs/<id>/logs` 默认纯文本尾部，`?follow=1` 返回 `text/event-stream` + `X-Accel-Buffering: no` 并以 `event: state` / `event: end` 收尾；未知 id、`<id>/other`、另一用户的实例全部 404（`-race` 全绿）|
| **MCP 第二期（submit / cancel / run_flow）** | 官方 Python MCP SDK：read token → 9 个工具（无写工具），调 `srcos_submit_job` → `isError`「需要 submit scope」；submit token（`--tool ticker`）→ 12 个工具（3 个 write，`readOnlyHint=false`）→ `srcos_submit_job` 返回 `jobId`+`instanceId` → `srcos_task_status` 轮询到 `succeeded` → `srcos_task_logs` 有 tick 1..3 → `srcos_list_artifacts` 给出 `srcos://file/workspace/out?tool=ticker` → `srcos_read_file` 读到产物；白名单外工具（sleeper）被拒「may not submit」；`srcos_cancel_instance` → `stopped`；`srcos_run_flow` → 1 job 且跑到成功；网关日志有 `audit submit/cancel/run_flow` 五行（含工具版本与 job/instance/run）|
| **任务队列（提交即自动执行）** | 网关起着：`POST /api/jobs`（带会话 cookie）→ 返回 `pending` + instanceId → **2.5s 后实例已 `succeeded`**（无人敲任何 CLI）；网关**停着**时用 `srcos job submit` 提交 → 启动网关 → `task queue: started 1 run(s) after startup` → 1s 内 `succeeded`；`--no-task-drainer` 时同一提交停 `pending` → `srcos job run` 手动跑成功；**运行中重启**：记录先被 `tasks reconcile: adopted 1`，进程死后下一 tick `settled`（state=stopped + 「no verdict」说明），**不重跑**；流程（`flow run`，2 样本）在队列运行时依然成功且每个 job 只出现一次（队列不偷流程节点）|
| **任务 = systemd 瞬时 unit（判定文件）** | 任务 `succeeded` + 日志里**既有 stdout 也有 stderr**（此前 unit 的日志根本没被捕获）+ `<log>.verdict` = `0 success`；失败任务 `failed` + `exitCode=3` + 「tool exited with code 3」；**运行中重启** → `tasks reconcile: adopted 1` → 进程死后 `settled … as succeeded (exit 0)`（真实判定，不是「no verdict」）；取消 → `stopped` 且 unit `inactive`（判定文件写的是 `TERM success`）；`job run --force` 重跑同一实例正常（`reset-failed` + 旧判定被删）；无 systemd 的降级模式仍能跑并写日志 |
| **agent token 自助页** | Playwright：仪表盘有「令牌」入口 → `/tokens` 勾 `submit` + 工具 `ticker` → 生成 → 明文只显示一次且**不在 URL 里** → 刷新后列表（服务端渲染）显示 `有效` + `read,submit` + `ticker`，且页面里不再出现明文；用这枚 token 跑官方 Python MCP SDK → 12 个工具 → `srcos_submit_job` → 任务成功、日志可读；**撤销后**：行消失、该 token 立即被拒；**一枚活的 submit token** 打 `/api/tokens` 的 GET/POST/DELETE 全部 403「needs a browser session」，而同一个 token 打 `POST /api/jobs` 是 201 |
| **画布：拖拽 + expose 补齐** | Playwright（headless Chromium）打开 `/admin/flows/scrna/edit` → 拖动节点 `translate(32,28)` → `translate(292,178)` → **刷新后位置不变**（读自 `layout.yaml`）→ 磁盘上 `layout.yaml` 有坐标而 `flow.yaml` **没有**（旁挂，契约不被污染）→ 服务端给出「1 个未接的必填输入」→ 一键补齐 → 草稿转为 `校验通过` → 保存写回 `flow.yaml`（`expose` 多出 `sample_id`） |
| **dsh 路 B（`integrations/dsh-plugin`）** | `make dsh-plugin`：**19 个用例**（地址前缀替换双向、协议归属、目录子地址、provider 的「未变化不重复发帧」「mtime 变了发新帧」「404 → `srcos/missing` 失败帧且流不断」「连不上 → `srcos/unreachable`」「外来地址不打扰网关」「abort 结束流」、配置注入/localStorage 回退、**打包契约**（bundle 塞进替身 `__ModuleLoader__` 后 `apply`/`inject`/`srcosDefinition` 的面，以及 `apply()` 用假 ctx 装配出 provider + tab + 面板体））；`sh test/live-run.sh`：起临时网关 + read token，真 HTTP 跑通 `roots` / 目录（**每个条目自带 `addr`**）/ 文本读 / 缺资源失败帧 / 401；`build.mjs` 产物按 dsh 的 `__ModuleLoader__.load({id, factory})` 信封注册（Node 里 fake `window` 加载并检查导出的 `apply`/`inject`/`srcosDefinition`/`SrcosPane`）|
| **流程画布** | Playwright 驱动真实浏览器（headless Chromium）：打开 `/admin/flows/scrna/edit` → 渲染 2 节点 1 连线；点输出端口再点 int 输入端口 → 服务端拒绝：`a file output cannot fill a int input: only paths travel between nodes`；加节点 + 连线 → `校验通过（未保存）` → 保存 → `已保存到 flow.yaml`，文件里出现新节点与连线，且**画布自动补上了 `depends_on`**；刷新后 3 节点 2 连线（读的是文件）；节点几何无重叠、无越界（拓扑分层：count/qc-2 第 1 列、qc 第 2 列）；`srcos flow validate` 读同一份文件 → 3 nodes / 2 layers / 合法 |
| **流程的并发/重试/取消/配额** | `--concurrency 2` + 6 样本 × `sleep 3` → **9.4s**（顺序 18s），时间线显示恰好 2 个重叠；`retry: {max: 2}` + 故意失败一次的任务 → 日志 `retry … in 30s (attempt 1/2)` → 最终 succeeded，记录里 `units: {s01-x: 2}`；`flow cancel`（另一进程）→ 运行 `cancelled`、实例 `stopped`、`sleep 120` 被杀、调度器自行收敛、节点标 `skipped`；`--max-instances 1` + 并发 2 → 第二个任务被拒：`instance quota reached: you have 1 of 1 allowed for this tool; stop one first` |
| **流程跑起来** | `srcos flow run --samples samples.csv scrna` → 2 节点 × 2 样本 = **4 个普通任务**（`job list` 里带 flow/run/node/sample 标签），按依赖顺序执行；下游 `qc` **真的读到了**上游 `count` 的产物（`clean.txt` = `counts.txt` 的内容，路径 `/flow/runs/<run>/nodes/count/s01-s001/outs`）；`nodes/*/.sign` 自动写好；`flow status` 列出运行；`flow resume` 两节点全 `skip (already done, signed)`；`flow run --dry-run` 打印每个 job 的参数与产物路径。失败路径：下游工具 `exit 3` → 该节点 `failed`（只提交了 1 个样本就停）、`when: always` 的 report 节点仍跑、普通下游 `strict` 标 `skipped`、退出码 1 |
| **流程契约与校验** | `srcos flow list` 显示 3 节点 / 3 层 / 样本列 `fastq_dir,sample_id`；`flow validate` 对合法流程给出拓扑序（`count → qc → report(when=always)`）；对坏流程**一次报出 8 个问题**（含环 `a → c → b → a`、未知输出、非法 `from`、4 个未满足的必填输入）；`count@9.9.9` 版本不匹配与 `kind: service` 当节点各自被点名；退出码 1 |
| **管理端（控制台 + API）** | `/admin` 渲染出全部用户的实例（含 `usage`：python 服务 RSS 71.6 MiB / CPU 0.013s，样本来自 systemd cgroup）、端点、限额与沙箱、授权矩阵（`组:bio`）与「强制停止」；非管理员 `/admin` → 302 回仪表盘、`/api/admin/tools` → 403；管理员 PUT 授权 → `grants.yaml` 落盘且**同一进程内 alice 立刻从 `/api/tools` 消失**（无需重启）；`POST /api/admin/instances/<id>/stop` → 记录 `stopped` 且 unit 变 inactive；仪表盘只对管理员显示「管理」入口 |
| **冷启动与自动回收** | `svc start` 一个 8 秒才就绪的服务 → 浏览器访问拿到 **503 + Retry-After: 3 + 「服务启动中」进度页**（自动刷新、含日志末尾）→ 就绪后再访问 **200**；`idle_ttl: 20s` 的实例被每 5 秒访问、持续 40 秒**不被回收**（活跃心跳写到 `data/service-activity.yaml`），停止访问 20 秒后网关日志出现 `reaped alice-idle1-svc (idle past idleTTL)`、unit 变 inactive、记录 stopped、页面变 **502「服务未在运行」+ 重启命令**；重启网关时日志 `reconcile: adopted 1 [alice-slow-svc]`、服务仍 200；`idle_ttl: 10m` 的邻居实例不受影响 |
| **服务实例经网关访问** | CLI `svc start` 起一个 service 工具 → `curl -b cj /proxy/alice/websvc/` → 200（含 `<base>` 注入）；子路径 `/index.html` → 200；裸路径 `/index.html` 带路由 cookie → 200（SPA 回投）；bob 访问 alice 的实例 → 404；裸短链接 `/websvc/lab` → 302 到 `/proxy/alice/websvc/lab`；**重启网关**后仍 200（启动时从记录重建路由表）；`svc stop`（另一进程）→ 第一次 502 + 日志「dropped ... after a failed dial」→ 第二次 404；记录被手改成 `10.0.0.5:80` / `169.254.169.254:80` → 不成为路由 |
| **agent token** | `token create` → `curl -H 'Authorization: Bearer srcos_...' /api/tools` → 200；`POST /api/jobs` → 403（只读 scope）；`token revoke` 后**不重启网关**再请求 → 401；把 `agent-tokens.yaml` 改坏 → 同一 token 立即 401（失败关闭），改回即恢复；`srcos del alice` 连带撤销该用户 token |
| **MCP（agent 面）** | 官方 Python MCP SDK 客户端连 `/mcp` → `initialize`（`srcos dev`、协议 2025-06-18）/ `list_tools`（9 个）/ `call_tool`：列工具、列 storage（范围=工具声明）、浏览 `/data/ref`、读 `/data/ref/genes.tsv`、查实例状态与日志、列产物全部正确；`read_file /etc/passwd` → `isError`「not under any mount」；无 token → 401 + `WWW-Authenticate`；GET → 405；通知 → 202 空体；每次调用一行审计日志；撤销 token 后立即 401 |
| **授权** | 无 `grants.yaml` → 所有工具对非管理员不可见；授权后 alice 可见可提交，carol 的目录/描述/提交/浏览全部 403「未授权」而非「未知」 |
| **配额** | 工具允许 4 核但配额给 2 核 → `cpu 4` 被配额拦（消息说明用了多少、上限多少）；实例满额后拦新实例；转终态后放行 |
| **存储** | `/api/paths` 列出 `/Volumes/data` 内容并映射到 `/data`；沙箱内可读、**写入被拒（ro 生效）**、宿主路径 `/Volumes` 不可见 |
| **路径浏览边界** | 未声明的 storage → 403；路径逃逸 → 400；未登录 → 401；`/assets/../../etc/passwd` → 404 |
| **task** | `srcos job submit` → `job run` → 走 `ata -t 5` 主路径，5 样本并行产出正确，`systemd-run` 限额生效（CPUQuota=300% MemoryMax=3G） |
| **task 失败路径** | 未声明参数 / 必填缺失 / 资源越界 / 越界数值 / 工具非零退出，全部正确判别 |
| **service** | `svc start` → 端口池分配 20000 → bwrap 沙箱 → 探活通过 → 路由发布 → 直连 HTTP 200 |
| **service 停止** | `svc stop` → unit inactive、连接被拒、0 残留进程与 unit |
| **reconcile** | 模拟 SRCOS 重启 → `adopted 1`，重占端口 + 重发路由；记录说 running 但进程已死的标 stopped |
| **reaper** | `idleTTL` 到期回收；有开放 WebSocket 时不算空闲；SGE 上默认不做空闲回收 |
| **降级模式的停止/回收** | 把 `systemd-run` 从 PATH 里拿掉（等价于无 user systemd 的登录节点）启动 service → 记录里有 `pid` + `pid_start`；**另起一个进程** `svc stop` → 进程消失、端口释放、记录 `stopped` 且无 error；`svc reap` 同样停掉；`svc reconcile` 对活着的降级实例 `adopted 1`、杀掉进程后 `orphaned 1`；systemd 可用时行为不变（`limiter=systemd-run` → `is-active` 变 inactive、unit 无残留） |

### 2.3 尚未实现（明确边界，不要误以为有）

**审计流** —— ✅ **第一期与第二期完成**（2026-09-26，ADR-024）：`internal/audit` 把「谁 / 何时 /
哪个版本的工具 / 什么参数 / 允许还是拒绝」写进 `data/audit/audit-YYYY-MM-DD.jsonl`（只追加、
按天轮转、参数脱敏）；写入面（submit/cancel/run_flow）、拒绝事件（CSRF/未认证/只读试写）、
配置变更（grant/group/admins/token，API 与 CLI 两条门）、生命周期（done/settled/reaped/stopped/
orphaned/adopted）全部入流。读取：`srcos audit tail|list` + 管理端 `/admin/audit`（+ API）。
防篡改：每文件 hash chain（`srcos audit verify`，多进程串链靠 flock + 重读文件尾）。
保留：`srcos audit prune --keep 90d`（显式）。**外发**：`state.yaml` 的 `audit.forward_url` → HTTP 采集端（真正的信任锚；本地签名明确不做）。

**在真实的 SGE 集群上跑过了（集群 `annuo`，2026-09-28）** —— `sge` backend 已完成注册与接线
（`state.yaml` 的 `sge` 段；qsub/qstat/qdel/qalter 翻译、rendezvous 控制通道、`ssh -L` 数据通道含端口池与 Stop 回收、
`h_rt` 续期与预警、重启后隧道采纳/结算、运行中隧道重连），并在 `annuo` 上跑通
`internal/runtime/sge/realcluster_test.go`（task exit 0 / exit 7 / service+隧道 HTTP 200 / `qalter` 续期 /
**apptainer-Singularity 容器**），同时修掉四个真集群才暴露的 bug（`qstat -xml -j` 查询格式、task 体 `exec`
导致 exit_code 不落盘、`qalter -l` 必须重述 `h_vmem`、登录节点无容器运行时需延迟到计算节点解析）。
关键环境事实：容器运行时在**计算节点**（只有 Singularity CE 4），且队列默认 `h_vmem=1G` 会把运行时压死 ——
工具必须声明足量 memory。本机 `node060-gpu` 非提交主机，qsub/qdel/qalter 需转发到 `hsy-test01`（见 environments.md）。

**统一服务实例化留下的**（ADR-026/027/028）：`external` 只支持**回环**后端（另一主机仍走卡片或 `ssh -L`）；
digest 的 git 记录（HEAD + dirty）暂不做；`storages.yaml` 的管理端编辑**评估后不做**（以下同）。

**其它**：`storages.yaml` 的管理端编辑**评估后不做**（价值低 + 遇安全边界，见 roadmap 变更记录）；
`apptainer` sandbox（Phase 6，
声明了会明确报错）；`prlimit` 路径下的 RSS 看门狗；降级模式（无 user systemd）下失去等待者的任务
只能写 `stopped` + 说明（没有判定文件可读，ADR-022 的兜底分支）。

---

## 3. 下一步

### 3.1 建议的下一步（按顺序，理由在右）

本轮的 1–12 全部完成（token 面 / MCP 只读 / 动态路由 / 进度页+回收 / 管理端 / Flow 调度器 /
Phase 4 收尾 / MCP 第二期 / 画布 / Phase 5 其余前端件 / 任务队列消费者 / 审计流第二期）。剩下的按这个顺序：

| # | 做什么 | 为什么现在做 | 需要什么 |
|---|---|---|---|
| **13** | ~~Phase 6 SGE：在真登录节点上跑 `probe-env.sh`，再接真集群~~ ✅ **已在 `annuo` 真集群跑通**（2026-09-28，见 §2.3） | 此前是唯一一个「架构在、从未真跑」的部分，现已验证 | — |
| 14 | 托管 agent 的首个真实用例（A1 已就绪，见 ADR-025）；SGE（缺集群） | 把「agent 用实例身份调 MCP」跑一次真实场景 | — |
| 15 | ~~Phase B6：示例 UI 接 `srcos-path-picker`~~ ✅ 已完成（`scrna-demo-path`，Playwright 全链路） | — | — |
| 16 | ~~Phase C1/C2 剩余：claim 文件移出 workspace~~ ✅ 已完成（`data/claims` + legacy 兼容窗口） | — | — |
| 17 | ~~Phase C3/C4：flow 重启恢复、故障注入~~ ✅ 已完成（interrupted + 显式 resume；CAS/claim/job.json 故障测试） | — | — |
| 18 | ~~Phase D 剩余：`X-Request-ID` + slog JSON、`srcos doctor`~~ ✅ 已完成 | — | — |

### 3.2 需要用户提供信息才能做的

| 项 | 阻塞什么 |
|---|---|
| **真正的 SGE 登录节点主机名** | `backend: sge` 的全部实现细节（`qsub`/`qstat` 路径、共享盘挂载点、`ssh` 免密可行性）。要在那台机器上跑 `scripts/probe-env.sh` |
| **`storages.yaml` 里除 `/Volumes/data` 外还要哪些根** | 目前只有 `data` → `/Volumes/data`（ro）。需要写区时得声明单独的项目目录 |
| **Phase 1 首个真实用例选哪个**（dsh 3080 / shiny 3838 / RStudio 8787） | node01 上三个都在跑，可以直接用现状验证 spec，比继续造示例更贴近需求 |

### 3.3 尚未被验证的假设

- **`runc 1.2.4` + `rootlesskit` 能否做无 root 容器化** —— 两者都已安装且 `/etc/apparmor.d/runc` 的 userns
  profile 已存在，可能零配置可用。这是 ADR-014 的进阶方案，值得实测
- **`prlimit` 路径下的 RSS 看门狗** —— RLIMIT 无法表达"每单元进程数"，超限只能靠外部轮询

---

## 4. 已经踩过的坑（不要再踩）

这一节是本文最有价值的部分。每条都是实测出来的，不是推测。

### 4.1 沙箱 / bwrap

| 坑 | 结论 |
|---|---|
| **Ubuntu 24.04 的 `apparmor_restrict_unprivileged_userns=1`** 会拦掉未带 setuid 的 bwrap，报 `setting up uid map: Permission denied` | 用**按二进制单独授权**的 AppArmor profile 修，**不要**全局关 sysctl。node01 已修好，重跑 `scripts/probe-env.sh` 可确认 |
| **`bwrap --setenv` 的签名是 `--setenv VAR VALUE`（两个参数）**，不是 `VAR=VALUE` | 写成后者的症状是 `bwrap: setenv failed` |
| **userns 把所有未映射 gid 折叠成 65534**，而沙箱进程本身就在 65534 组里 | 宿主的 `group` 权限位在沙箱内**等于公开可读**。所以 **`MountSpec` 的粒度 = 数据可见范围，必须 bind 最小必要路径，绝不 bind 父目录** |
| **bwrap 无法在已只读绑定的 `/usr` `/bin` `/lib*` 内创建挂载点** | 报 `Can't create file at ...: Read-only file system`。工具自带二进制统一放 `/opt/srcos/bin`（沙箱 PATH 第一项），注册期直接拒绝违规配置 |
| **`--clearenv` 后必须显式给 `PATH`** | 否则工具连 `bash` 都找不到 |
| **`unshare --user` 失败不代表 bwrap 不能工作** | AppArmor 授权是按二进制给的 |
| **`ResolveExisting` 会把「文件不存在」报成「symlink escape」**（2026-09-23，写 viewer 时发现） | 它靠「最深的存在祖先」做 symlink 校验：目标本身不存在时，那个祖先必然在 mount 之外 → 报成逃逸（例：用户的虚拟 home 还没创建时，`srcos://file/home` 得到误导性的 `symlink escapes mount /home/alice`）。修法：**先 `os.Lstat` 判存在**（不存在即 `ErrNotFound`），再交给 `ResolveExisting`。教训：错误消息会变成错误的诊断方向 |
| **同名二进制骗过 apptainer probe**（2026-09-29，代码评审发现） | `probeApptainer` 只 `LookPath` + 检查 `--version` 的**退出码**。Ubuntu `universe` 源里的 pygame 游戏就叫 `singularity`（`/usr/games/singularity`，而 `PATH` 含 `/usr/games` 是 Ubuntu 默认），它对 `--version` 退出 0 并打印 `Singularity 1.00 (commit: …)` → probe 判「可用」，工具随后在运行期失败，错误被归因给**工具**（`tool exited with code 2`）而非运行时；结果又被 `sync.Once` 缓存整个进程。**为什么 CI 没拦住**：GitHub runner 既没装该游戏也没装 apptainer → probe 如期失败 → 测试通过（与 §4.2 的 systemd `--working-directory` 同类：CI 环境与真实宿主不同）。修法：校验输出须匹配 `(?i)\b(apptainer|singularity)\s+version\s+\S`；probe 改为可注入（`sandbox.SetApptainerProbeForTest`）并加回归测试 |

### 4.2 进程与资源

| 坑 | 结论 |
|---|---|
| **「让 systemd 记判定」的三个坑**（2026-09-24，ADR-022 收尾） | ① **不能依赖 `systemctl show`**：瞬时 unit 退出后会被快速回收（实测 1.4s 后 `LoadState=not-found`），所以判定必须落成文件 —— 用 `ExecStopPost=-/bin/sh -c "echo $EXIT_STATUS $SERVICE_RESULT > <log>.verdict"`（前置 `-` 让写判定失败不影响运行结果）。② **unit 的 stdout 不继承我们的 fd**：`cmd.Stdout = file` 对 `systemd-run --unit`（非 scope）什么都抓不到，服务日志此前只有 systemd-run 自己那行；正解是 `-p StandardOutput=append:<log>`。③ **重跑同一实例会撞旧 unit 与旧判定**：先 `reset-failed` 再删旧 `.verdict`。顺带修掉 task/service 两条路径每次启动泄漏一个日志 fd |
| **重启后再结束的任务：退出码无从得知**（2026-09-24，ADR-022） | 网关重启不会杀掉任务（systemd 拥有进程），但记录退出码的是那个死掉的进程。更早的漏洞是 `Reconcile` **只处理 service**（`if inst.Kind != service { continue }`），于是任务记录会永远停在 `running` —— 既是谎话，又永久占着用户的配额。修法分两层：`runtime.ReconcileTasks` 在每个 tick 上结算失去等待者的任务；判定本身由 **systemd 写文件**（见下一条） |
| **取消会被等待者盖成 `failed`**（2026-09-24，写 MCP cancel 时发现） | `Cancel` → `StopService` 在 A 处写 `stopped`，而 `RunTask` 的等待者在 B 处被进程退出唤醒后可写 `failed (signal: terminated)` —— 两个 goroutine 各自 `SaveInstance`，谁后写谁赢，于是**一次故意的取消可能被记成崩溃**。修法：`RunTask` 在 `Wait` 返回后**回读记录**，若已是 `stopped` 就直接返回它（故意停止是权威）。确定性回归测试见 `execute` 的 `TestWaiterDoesNotOverwriteADeliberateStop`（先写 stopped、再放行进程）—— 去掉守卫它必失败（实测：`state=succeeded`）。教训：**记录是两个进程之间的决策点，只能回读，不能假设** |
| **提交返回的实例 id 一时查不到**（2026-09-24，MCP e2e 第一跑发现） | `submit` 先返回 `instanceId`、再由后台 goroutine 启动；而记录是启动时才写的 —— 于是 agent「刚提交就查」得到误导性的 `not found`。修法：`startTask` **先写 pending 记录再起 goroutine**。教训：一个立刻返回的 id 必须立刻可寻址 |
| **RLIMIT_NPROC 是按 real UID 全系统计数的，不是按单元** | node01 上该计数已达 1169，钳到 512 会让所有 `clone()` 返回 EAGAIN —— 连 bwrap 建 namespace 都失败，报成误导性的 `Creating new namespace failed: Resource temporarily unavailable`。每单元进程数上限本质是 cgroup 能力（systemd `TasksMax` 语义正确），**prlimit 路径下已移除 `--nproc`** |
| **`systemctl list-units <pattern>` 不按裸名匹配**（需要 glob） | "先问存在吗"的预检会静默返回 false 并跳过 stop —— 服务于是活过了自己的停止命令。正解：**直接 `stop` 并解释它自己的错误**（`not loaded`/`not found` 视为成功） |
| **降级模式下替换外层 `cmd.Env` 会弄丢 `DBUS_SESSION_BUS_ADDRESS`** | `systemd-run --user` 起不来，报 `Failed to connect to bus`。正解：用**内层 `env -i`** 清环境，让外层 limiter 继承宿主环境 |
| **`pkill -f '<pattern>'` 会匹配到执行它的 shell 自身** | 如果 pattern 出现在 shell 的命令行里（通常都会），pkill 会杀掉自己。用不自匹配的模式（如 `srcos[-]dev`）或改用 `lsof -ti:<port> \| xargs kill` |
| **`pkill -f 'srcos[-]dev serve'` 也自救不了** 如果同一条命令行里另有 `srcos-dev serve` 字面量（如 `nohup /tmp/srcos-dev serve ...`） | 括号只能避开「pattern 自己」，避不开同行其他字面量。症状：整条命令静默无输出（shell 被杀）。安全做法：**kill 与 start 分两次命令**，kill 用 `lsof -ti:<port> \| xargs kill` |
| **降级模式下 `svc stop` 停不掉自己启动的服务**（2026-09-22 已修） | 症状：`go test ./internal/runtime/` 每次泄漏 5 个 `python3 -m http.server`，连跑 4 次占满测试端口池（24100–24120）→ 服务测试全红（`no free port: port pool exhausted`）；生产上等于无 user systemd 的登录节点里**服务停不掉**（`_ = h.Stop()` 从不发生，实例却被标 stopped）。根因：`StartService` 成功后丢掉了活跃 Handle，`StopService` 只能按名停（`systemctl --user stop <ref>`），降级模式没有 unit 可停。修法：把 SRCOS 直接启动的子进程 `pid` + `/proc/<pid>/stat` 的 `starttime`（内核时钟节拍，标识「这个 pid 的这一次实例」）写进实例记录，`Local.StopUnit/UnitAlive` 在没有 user systemd 时用它停止/判断存活 —— **且发信号前必须校验 starttime 一致**（pid 会被 OS 复用，裸 pid 不能杀）。副作用收益：`Reconcile` 在降级模式下也能区分活着/已死（修前一律判成 orphaned，于是把正在服务的实例标成 stopped） |
| **`sandbox: none`（降级）+ storage 不相容** | 参数值与挂载点都是**沙箱路径**（如 `/data/ref`），而降级模式没有 mount namespace，宿主上没有这个路径 —— 工具直接报 `ls: cannot access '/data/ref'`。**✅ 已修（2026-09-26）：声明了 `requires_storages` 的工具必须用 `sandbox: bwrap`，注册期直接拒绝这个组合**（`tool.Validate`，tool-spec §9）。放弃“把 storage 参数翻成宿主路径”的选项：那是把一个安全边界（bind 粒度）换成隐式映射。 |
| **MCP 端点上 session cookie 不是凭据**（别把浏览器那套搬过来） | `/mcp` 只认 `Authorization: Bearer <agent token>`：程序没有浏览器，混用会让「谁在调用」变得不可审计；工具自建的 UI 想用只读数据，就签发自己的 token（`srcos_read_file` 那套范围是现成的只读后端） |
| **并发第一次上线就暴露了两个真 bug**（2026-09-22，流程并发） | ① `sandbox.BwrapProbe` 的缓存是裸 `done bool`：第二个并发调用者看到 `done=true` 但结果还没写，于是拿到 **空 path + 空 why** → `BuildInner` 造出 `errors.New("")` → 实例记录成 `failed`、error 为空（"state failed"），完全查不出原因。修法：`sync.Once` + 失败时绝不允许空消息（`why` 为空也要给一句）。**教训：空消息的错误是最坏的失败模式** ② 任务当时用 `systemd-run --user --scope` 启动，**scope 的名字是 systemd 生成的**，`systemctl --user stop <我们记的 ref>` 永远 "not loaded"（还被当成成功！），而降级模式下 `processHandle` 又不报 pid → 任务根本停不掉（`flow cancel` 会假装停成功）。修法：`processHandle` 也实现 `PidReporter`，任务记录 pid + starttime，停止统一走「按引用 → 回退到记录里的 pid（校验 starttime）」。**2026-09-24 后任务改用自命名的瞬时 unit（`--unit=<我们起的名字>`），「按名字停」才真正成立**，pid 只留给降级模式 |
| **画布暴露的语义漏洞：连线不等于依赖**（2026-09-22） | 在画布上给一个没有 `depends_on` 的节点连线时，它仍然留在第 1 层 —— 调度器可以先跑它去读一个**还不存在**的上游产物路径。修法：契约加一条规则（`flow-spec` §2.4 规则 5）**连线即依赖**：下游必须直接或间接 `depends_on` 上游，注册期校验；画布在画线时**自动补上** `depends_on`。教训：**UI 是检验契约的探针** —— 手写 YAML 的人不会忘，鼠标连线的人会 |
| **`systemd-run --working-directory` 在旧 systemd 上不存在**（2026-09-29，实跑 e2e 撞上） | 该「便捷选项」是较新 systemd 才有的；systemd 239（RHEL/CentOS 8 系登录节点同款）报 `unrecognized option '--working-directory'`。而 `useSystemd()` 只探测 `systemd-run --user --scope` 能否跑 `/bin/true` —— 探测**通过**，于是走了 systemd 分支，每个 task/service 都在启动前失败，反而不会回退到本来能用的降级路径。正解：用属性形式 `-p WorkingDirectory=`（两代 systemd 都支持）。**更教训**：systemd 分支不接 `cmd.Stdout/Stderr`（日志由 `StandardOutput=append:` 写），于是 systemd-run **客户端自身**的报错被丢进 `/dev/null` → 用户看到空日志 + `tool exited with code 1`。已单独捕获客户端输出并在**无 verdict**（= unit 从未启动）时写进实例日志。**为什么 CI 没拦住**：runtime 单测一律 `SystemdUser: false`，CI 的 e2e 在 GitHub runner 上也无 user systemd → systemd 分支零自动化覆盖。新增单测锁定 argv 与「失败必须留痕」。
| **手工起过的 service 没停，同名瞬时 unit 让下一次 start 直接失败**（2026-10-25，验证示例时撞上） | 示例 UI 的实例 id 固定为 `alice-scrna-demo-ui-svc`。上一次手工验证只杀了网关、unit 还在；再次 `POST /api/tools/<id>/start` 报 `systemd-run ... exit status 1`，而 `service.log` 是空的（错误在 systemd-run 客户端）。验证脚本的 `finally` 要 `systemctl --user stop srcos-<instance>`；真实使用用 `svc stop` / 页面停止。 |

### 4.3 契约与幂等

| 坑 | 结论 |
|---|---|
| **legacy claim marker 的兼容窗口不能拍一个固定 TTL**（2026-10-25） | 旧 binary 的 `.srcos-claimed` 没有 flock、写一次不刷新；固定 10 分钟会让 walltime >10 分钟的旧 runner 被新代码接管。现在按 **job walltime + 10min** 判新鲜度，且 `Claimed` 用 `Lstat` + 只读打开、**绝不创建**旧 marker（否则回滚到旧 binary 会永久 park 所有被探测过的 job） |
| **resume 前要检查 owner 与 cancel flag**（2026-10-25） | `flow resume` 对 owner 仍活着的 running run 会启动第二个调度器（job claim 只会让节点失败，但记录已被搞坏）；cancel flag 也从不删除，resume 会立刻停。`ResumeBlocked` 两种情况都拒绝并给出原因 |
| **claim 是 flock 租约，不是永久 marker**（2026-10-25） | `job.Claim` 返回 `*Lease`；**必须持有到运行结束**（`defer Release`，进程退出也会自动释放）。只 `OpenFile` 不持有锁等于没认领。`job run` 没拿到且非 `--force` 跳过；flow 节点在 `runJob` 里认领（不是 `submit`），否则租约会随 submit 返回而丢失 |
| **重新运行一个终态实例前要删掉旧记录**（2026-10-25，CAS 落地时踩到） | `RunTask` 的 stopped guard 把“当前记录是 stopped”视为“本次启动已被取消”。`job run --force` / 失败重试必须先用 `runtime.DeleteInstance` 重置旧终态，否则会把历史当成现在的取消。service 的重新启动不同：用 `StartedAt` 区分「上一代已经停止」和「本次启动被取消」，所以同一个 id 可以安全重启 |
| **flow run 的 owner 是进程，不是记录**（2026-10-25，C3） | 记录 `owner_pid/owner_start`；网关启动时 owner 已死就标 `interrupted`（节点 `running` 回 `pending`），不自动重跑。`flow resume` 是显式恢复动作；不要在 gateway 里偷偷重启调度器 |
| **readyz 的 bwrap 检查是按需的**（2026-10-25，degraded e2e） | 只有注册工具里出现 `sandbox: bwrap` 才要求 bwrap；全 `sandbox: none` 的部署/CI 仍然 ready。e2e 在 `SRCOS_E2E_SANDBOX=none` 下跳过 `type: path` 步骤（storage 必须 bwrap），这是设计边界，不是漏测 |
| **`storages.yaml` 只在网关启动时加载**（2026-10-25，B6 验证） | 先写 `config/storages.yaml` 再 `serve`；运行中新增 storage 要重启网关，否则 `requires_storages: [data]` 的工具会报 storage 未声明。示例里的 `host_root` 必须换成自己的目录 |
| **`safefs.WriteFileAtomic` 的 rename 会替换最终 symlink**（2026-10-25） | 它要求目录已经过 `MkdirAllBeneath`；与 `WriteFileBeneath` 的 `O_NOFOLLOW` 拒绝语义不同。exclusive 版本优先 `os.Link`，文件系统不支持硬链接时回退 `O_EXCL` 直写（独占但不原子，队列容忍一个 tick 的 `Broken`） |
| **「目录即队列」的另一半是消费者**（2026-09-24，ADR-022） | 投递目录一直是队列，但**唯一消费者是人手敲 `srcos job run`** —— agent 与表单提交等于石沉大海。补上守护进程时暴露出三个必须一起定的规则：① **`pending` 不能算配额占用**（否则一条提交过不了它自己排队位置蕴含的那道检查：队列里排 10 个 ≠ 占 10 份资源）；② **认领必须是原子的**（O_EXCL 文件），否则网关队列与另一个进程的 `job run` 会把同一任务跑两遍；③ **流程节点不能被队列当普通项偷走**（`flowrun` 自己按依赖顺序调度并认领；队列还额外按 `Tags["run"]` 跳过，那个判断写在提交里、无窗口期）。教训：**一个「队列」如果没有消费者，它只是目录** |
| **`.sign` 放工具级 → 不同参数的任务互相误判为"已完成"** | **幂等的单位是「一次任务」不是「一个工具」**，必须用 `$SRCOS_TASK_ID` 分派产物目录与标记 |
| **`xargs -I{} bash -c '{}'` 会二次处理反斜杠** | 把生成好的命令再破坏一层（`hi S001` 变成 `hinS001n`）。正解：`xargs -n 1 bash -c 'script' _` + `$1` + 环境变量 |
| **工具级 `interface.inputs[].default` 不会自动生效** | 必须经 `job.EffectiveParams` 合并后再生成 `SRCOS_PARAM_*`。空字符串视为"用默认值"不覆盖 |
| **用全角 `）` 闭合 `$(` 会让 bash 解析失败** | 全角括号不是括号，`$(...)` 永远不闭合，吞掉整行。写 bash 时注意输入法 |

### 4.4 CLI 与 API

| 坑 | 结论 |
|---|---|
| **Go 的 `flag` 包遇到第一个非 flag 参数就停止解析** | `srcos grant group bio --user alice` 会静默忽略 `--user`。`parseFlagsLoose` 必须逐个位置参数重新 `Parse` |
| **`tool.Interface/Input/Output` 缺 json tag 会让 API 返回 Go 字段名**（`Inputs`/`Name`/`Type`） | 它是公开契约（三处派生共用），必须有 json tag |
| **`fmt.Sscanf` 解析内存字符串会把非法后缀读成合法数字** | 等于配额静默不存在。用 `strconv` 严格解析 |
| **`systemctl --user list-units <name>` 见上** | 重复列在此处因为它是"看起来对了但没做"的典型 |
| **`/api/...` 必须在 mux 里精确注册** | 现有设计用精确匹配以避免遮蔽被代理后端的 `/api/...` 树。新增保留路径要同步 `README.md` 的「保留路径」表 |

### 4.5 文档与流程

| 坑 | 结论 |
|---|---|
| **Python heredoc 里嵌双引号写中文** 很容易触发 `SyntaxError` | 用三引号或写成 JSON 文件再读 |
| **`retain` 工具可能这一轮不可用** | 退路是把记忆直接 append 到 `~/.pi/agent/memory/<sha1(cwd)>/entries.jsonl`（格式见文件内已有条目） |


### 4.6 前端与资源地址

| 坑 | 结论 |
|---|---|
| **`Address.Child` 的语义陷阱：目录导航路径翻倍**（2026-09-23，浏览器 e2e 发现） | 资源条目的 `Rel` 是**相对 scope 根**的，而 `Address.Child(rel)` 是「拼接到当前路径」的。在 `/view?src=…/home/sub` 里用 `Child(entry.Rel)` 得到 `home/sub/sub/x.txt` —— 单测只断言「页面里出现了文件名」所以全绿，Playwright 点一下才发现 404。修法：条目的地址直接 `child.Path = entry.Rel`，**删掉 `Child`**（一个只在一个地方用、语义又容易搞错的便捷方法比没有更危险），并把「子链接必须是 scope 相对的」写成断言。教训：**UI 是检验契约的探针**（与流程画布那次同源）|
| **Sprintf 模板里的裸 `%` 会吞参数，整页静默损坏**（2026-09-30，渲染截图发现） | `admin.html` 的内嵌 CSS 经 `fmt.Sprintf` 渲染，样式表里的裸 `%`（`width: 100%;`、`translateX(-50%)`、`color-mix(… 35%, …)`）是坏动词：**吞掉下一个实参**，后面的 `%s` 全部错位成 `%!s(MISSING)` —— 管理控制台四张表线上不可见，而 e2e 只断言 200 一直没发现。dashboard.html 用 `%%` 转义所以幸免。修法：转义 + `TestAdminPageNoFmtArtifacts`（输出不得含 `%!`、CSS 必须原样存活、实参必须落位）。教训：**凡「CSS/正文内嵌进 Sprintf 模板」都要过这个断言；HTTP 200 不是渲染正确的证据，要截图或断言内容** |
| **请求 ID 的 writer 不能吞掉 Flusher/Hijacker**（2026-10-25） | API 的 SSE 直接 `w.(http.Flusher)`，代理直接 `w.(http.Hijacker)`；`Unwrap` 不够，包装器必须实现这两个方法，否则日志中间件会让 SSE/WebSocket 静默失效。header 要在 `ServeHTTP` 之前写；hijack 后不要再记 status |
| **`slog` 桥接要在 flag 解析之后装**（2026-10-25） | `main` 一开始设置了 `log` 的 flags/prefix；`logging.Install` 必须清掉它们并把 `log.Printf` 桥接到 slog handler，否则 JSON 模式会混入裸文本。JSON 模式里 `log.Fatalf` 也走同一 handler |
| **Prometheus 文本里的字面 `\n` 会让所有指标消失**（2026-10-25，审核发现） | Go 字符串里写 `\\n` 得到的是反斜杠+n，正文只有一行 `# HELP...`，**一个指标都不输出**；而子串断言仍然通过。测试改为按 `strings.Split(body, "\n")` 断整行，再也不能被字面转义骗过 |
| **快任务「状态先到、日志后到」**（2026-10-25，Playwright 发现） | 示例 UI 在 `refresh()` 看到终态就 `closeStream()`，而 EventSource 是之后才打开的——SSE 重放日志尾巴的流被自己提前关掉，页面显示 `succeeded` 但日志是空的。修法：提交后**先开流再轮询**；轮询到终态**不要**关流，让 SSE 的 `end` 事件关；状态仍以 `/api/jobs/<id>` 为准。 |

---

## 5. 关键设计决策速查（一句话版）

完整版见 [`roadmap.md`](roadmap.md) §5（29 条 ADR；下表是常用的几条，不是全部）。

| ADR | 一句话 |
|---|---|
| 002 | 后端只有 `local` 与 `sge`；`sandbox` 与 `image` 是 backend 的正交属性，不是后端 |
| 003 | `service` 与 `task` 是**同一个 `RunUnit`**，差异只有 `kind` / `restartPolicy` / `ingress` |
| 004 | 契约是 `job.json` + `work.sh`；**目录即队列**，任何语言任何位置都能提交 |
| 005 | 任务粒度 = 一个 `work.sh`；样本级并行归工具（`ata`/`annotask`），资源声明是**聚合需求** |
| 006 | `work.sh` **必须同步阻塞**；`doneWhen` 探针是逃生口；不做 `qstat` 子作业跟踪 |
| 007 | `backend` 由工具声明；`internal.executor: qsubsge` + `backend: sge` 是**非法组合**（SGE 禁嵌套 qsub） |
| 008/018 | `interface` 必须**机器可读**，一份签名派生三个前端（MCP schema / 画布 / 表单） |
| 011/016 | dsh 集成只借设计不借代码；只保留「本地优先应用被代理」（已验证）；**路 B 插件已移除**（未验证 + 逆向 preview + 与自带 viewer 重叠）；禁止把 dsh 变成硬依赖 |
| 014 | 不用需要 root 的工具（架构偏好）；`bwrap` 优先，`systemd-run --user` 限资源，`prlimit` 兜底 |
| 015 | HPC 上**实例是 Job 不是 Pod**；资源交给 SGE；闲置回收默认关闭；共享 FS 当控制通道 + `ssh -L` 当数据通道 |
| 017 | 定位：工具运行时契约层（拥有执行，不拥有呈现）；**必须**从 `interface` 自动生成兜底表单，工具自带页面是主形态 |
| 019 | MCP Server 内置网关，第一期 read-only（✅ **已完成**，见 roadmap「MCP 实现契约」）；agent token（✅）；**不做** MCP Client |
| 020 | 存储与路径 provider 化；**闭环：path 可选范围 == 已挂载 storage == `requires_storages`** |
| 021 | **OS 用户 ≠ SRCOS 注册用户**；虚拟 home/workspace 由 SRCOS 构造；隔离靠 mount namespace 而非 UID |
| 022 | **任务队列的消费者在网关内**；一次提交自动执行一次（认领互斥、`pending` 不算占用、流程节点不走队列）；任务以 systemd **瞬时 unit** 运行，判定由 `ExecStopPost` 写入 `<日志>.verdict`，所以重启后仍有真实退出码 |
| 023 | **画布布局是旁挂文件**（`layout.yaml`，不进契约、不跑校验）；`expose` 由服务端按与校验互补的规则推导，画布只展示答案 |
| — | **Grant 授权：默认拒绝；只有「允许」没有 deny**（见下文） |

### 授权模型的两条原则（未进 ADR 编号，但与 ADR 同级重要）

1. **默认拒绝** —— 未被任何 grant 提到的工具对非管理员不可见。发布一个工具不应等于发给所有人。
   逃生口是显式的 `default_allow: true` 或工具级 `public: true`。
2. **只有「允许」，没有 `deny`** —— 访问权是所有 grant 的并集，所以"为什么 alice 能用"永远能指到
   某一行某人写下的记录，而不是"因为没有 deny 规则"。这是可审计的前提。

---

## 6. 开发循环与验证

```bash
make build      # 构建到 ./srcos（版本取自最近的 git tag）
make test       # go test ./...
make vet        # go vet ./...
make fmt        # gofmt -w .
make webui      # Phase 5 起；webui/ 未建时只提示，不阻断
make e2e        # 端到端回归网：临时配置 + 临时端口，退出时清理（scripts/e2e.sh）
make e2e-shiny  # Shiny for Python 服务回归（可选；无 shiny 的机器 SKIP）：scripts/e2e-shiny.sh
make verify-commits  # 逐提交 build+vet+test（git worktree，不碰当前工作区/HEAD）

# 提交前必须
make vet && make test        # 涉及前端时另加 make webui（改到执行链路时另加 make e2e）

# CI（.github/workflows/ci.yml）跑同样的三件事（vet + test -race / make e2e 降级沙箱 / pnpm build）

# 环境探测（换主机时重跑，结果追加到 docs/environments.md）
bash scripts/probe-env.sh
```

### 一条能跑通全链路的验证脚本

```bash
go build -o /tmp/srcos-dev .
rm -rf /tmp/e2e && mkdir -p /tmp/e2e/config
cp config/grants.example.yaml /tmp/e2e/config/grants.yaml   # 或自己写

# 1. 校验工具契约（含 sandbox 是否真的可用）
/tmp/srcos-dev tool validate --tools-dir srcos-tools
/tmp/srcos-dev tool list     --tools-dir srcos-tools

# 2. 提交 + 执行 task
D="-d /tmp/e2e/config --tools-dir $PWD/srcos-tools"
/tmp/srcos-dev job submit $D -n "demo" --tool hello-fanout \
  --param samples=A1,A2,A3 --output /workspace/out
/tmp/srcos-dev job run  $D --tool hello-fanout
/tmp/srcos-dev job list -d /tmp/e2e/config
/tmp/srcos-dev job logs -d /tmp/e2e/config <instance-id>

# 3. 起一个 service 并确认真的停了
/tmp/srcos-dev svc start $D --tool <service-tool>
curl -s -o /dev/null -w '%{http_code}\n' "http://<endpoint>/"
/tmp/srcos-dev svc stop  $D --tool <service-tool>
systemctl --user is-active srcos-<user>-<tool>-svc    # 应为 inactive

# 4. 授权
/tmp/srcos-dev grant list -d /tmp/e2e/config
/tmp/srcos-dev grant set <tool> -d /tmp/e2e/config --user alice --max-cpu 8

# 5. 网关 + HTTP 面
/tmp/srcos-dev user alice -d /tmp/e2e/config
/tmp/srcos-dev serve -d /tmp/e2e/config --tools-dir $PWD/srcos-tools --host 127.0.0.1 --port 31111
curl -s -c cj -X POST http://127.0.0.1:31111/login -H 'Origin: http://127.0.0.1:31111' \
  --data 'username=alice&password=...'
curl -s -b cj http://127.0.0.1:31111/api/tools
curl -s -b cj 'http://127.0.0.1:31111/api/paths?tool=<tool>&input=<path-input>'

# 6. agent token（程序凭据）——与浏览器 session 完全独立
TOK=$(/tmp/srcos-dev token create -d /tmp/e2e/config --user alice --label annovibe \
      | grep -o 'srcos_[a-z2-7]*\.[A-Za-z0-9_-]*' | head -1)
curl -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $TOK" \
  http://127.0.0.1:31111/api/tools        # 200
curl -s -o /dev/null -w '%{http_code}\n' -X POST -H "Authorization: Bearer $TOK" \
  -H 'Content-Type: application/json' -d '{"tool":"hello-fanout"}' \
  http://127.0.0.1:31111/api/jobs         # 403：第一期只读（需预留的 submit scope）
ID=$(/tmp/srcos-dev token list -d /tmp/e2e/config | awk 'NR==2{print $1}')
/tmp/srcos-dev token revoke -d /tmp/e2e/config "$ID"
curl -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $TOK" \
  http://127.0.0.1:31111/api/tools        # 401：撤销立即生效，网关未重启
```

### 验证 MCP（agent 面，一步到位）

```bash
# 造一个带 storage 的工具（sandbox 用 bwrap：降级模式与 type: path 不相容，见 §4.2），
# 签发 token，起网关（--tools-dir 指向含该工具的目录），然后任选一种客户端：
TOKEN=$(./srcos token create -d /tmp/e2e/config --user alice --label mcp \
        | grep -o 'srcos_[a-z2-7]*\.[A-Za-z0-9_-]*' | head -1)

# ① curl（最小）
curl -s -H "Authorization: Bearer $TOKEN" -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}' \
  http://127.0.0.1:31111/mcp | python3 -m json.tool | head -20

# ② 官方 Python SDK（真实客户端，验证 initialize 握手与会话）
SRCOS_TOKEN=$TOKEN python3 - <<'PY'
import asyncio, os
from mcp import ClientSession
from mcp.client.streamable_http import streamablehttp_client
async def main():
    h = {"Authorization": "Bearer " + os.environ["SRCOS_TOKEN"]}
    async with streamablehttp_client("http://127.0.0.1:31111/mcp", headers=h) as (r, w, _):
        async with ClientSession(r, w) as s:
            print((await s.initialize()).serverInfo)
            print([t.name for t in (await s.list_tools()).tools])
asyncio.run(main())
PY

# 无 token → 401 + WWW-Authenticate；GET /mcp → 405；通知 → 202 空体；
# 审计行形如：[srcos] mcp alice via token <id> (label) [read] tools/call srcos_list_paths
```

### 在 node01（有 systemd）上验证降级路径

降级模式的代码只在 `useSystemd()` 为假时才会走到。这台机器有 `systemd-run`，所以想验证
「无 user systemd 的登录节点」那条路，就用一个只含所需可执行文件的 PATH 跑 CLI（缺了
`systemd-run` 探测就会失败 → 降级）：

```bash
mkdir -p /tmp/fakebin
for b in bash sh python3 env sleep kill cat printf; do ln -sf "$(command -v $b)" /tmp/fakebin/$b; done
env -i PATH=/tmp/fakebin HOME=/tmp SRCOS_USER=alice SRCOS_TOOLS_DIR=<tools> \
  ./srcos svc start -d /tmp/e2e/config --tools-dir <tools> --tool <service-tool>
# 记录里应出现 pid + pid_start；再另起一个同样 PATH 的进程 svc stop → 进程应真的消失
```

### 验证 Shiny for Python 服务（两个示例工具）

一条命令：`SRCOS_SHINY_PYTHON=<装了 shiny 的 python> make e2e-shiny`。它用
`srcos-tools/shiny-py-*` 跑：注册 → 启动 → healthcheck → HTTP 200 → WebSocket 握手 →
只凭实例记录停止。没有 shiny 的环境 SKIP（退出 0），所以不并入 `make e2e`。

手工复现：

```bash
PY=/path/to/python          # `$PY -c 'import shiny'` 必须成功
PREFIX=$($PY -c 'import sys;print(sys.prefix)')
SITE=$($PY -c 'import shiny,os;print(os.path.dirname(os.path.dirname(shiny.__file__)))')

rm -rf /tmp/shiny && mkdir -p /tmp/shiny/config
cat > /tmp/shiny/config/environments.yaml <<EOF
environments:
  - id: py-shiny
    root: $PREFIX
    env:
      - "PATH=/opt/srcos/bin:$PREFIX/bin:/usr/local/bin:/usr/bin:/bin"
      - "PYTHONPATH=$SITE"
      - "LANG=C.UTF-8"
    provides: [python3]
EOF
printf 'default_allow: true\n' > /tmp/shiny/config/grants.yaml
printf 'pw\npw\n' | ./srcos user alice -d /tmp/shiny/config        # 非交互建用户

D="-d /tmp/shiny/config --tools-dir $PWD/srcos-tools"
BWRAP=(); command -v bwrap >/dev/null || BWRAP=(--sandbox none)   # 无 bwrap 时降级
./srcos svc start $D --tool shiny-py-hello --user alice "${BWRAP[@]}" --param 'title=你好'
PORT=$(sed -n 's/^endpoint: .*://p' /tmp/shiny/data/instances/alice-shiny-py-hello-svc.yaml)
curl -s -o /dev/null -w 'HTTP %{http_code}\n' "http://127.0.0.1:$PORT/"
$PY - "$PORT" <<'PY'   # Shiny 的实时协议走 WebSocket（ingress.websocket: true）
import asyncio, sys, websockets
async def main():
    async with websockets.connect(f"ws://127.0.0.1:{sys.argv[1]}/websocket/"):
        print("ws open")
asyncio.run(main())
PY
./srcos svc stop --tool shiny-py-hello --user alice -d /tmp/shiny/config   # 无需 --tools-dir
```

要点：
- 工具默认 `sandbox: bwrap`（ADR-014 的隔离默认）；无 bwrap 的机器用 `--sandbox none` 覆盖
  （`make e2e-shiny` 自动降级并提示）。
- `shiny` 用 **`python3 -m shiny`** 调用：很多环境只有模块、没有 console script。
- SRCOS 的 `HOME` 是虚拟 home，所以 `pip install --user` 装的 shiny 必须用 **`PYTHONPATH`**
  指回真实 site-packages（`environments.yaml` 里写）。

### 清理测试残留（容易漏）

```bash
systemctl --user stop 'srcos-*' && systemctl --user reset-failed 'srcos-*'
lsof -ti:20000-30000 2>/dev/null | xargs -r kill    # 端口池范围
lsof -ti:31111,31112,31113 2>/dev/null | xargs -r kill
pkill -f 'http[.]server 241'                        # 历史遗留：降级模式的 stop 修好后已不再泄漏，留着当保险
ss -tln | awk '$4 ~ /:241[0-9][0-9]$/'              # 应为空（不为空说明有旧进程残留）
```

---

## 7. 代码地图

```
main.go                     CLI 入口与一级子命令分发（serve/user/sso/tool/job/svc/grant/token）
cmd_job.go                  tool / job / svc 子命令 + 通用 flag 解析（job run 也认领任务）
cmd_grant.go                grant 子命令
cmd_token.go                token 子命令（create / list / revoke；`--expires 90d|never|<date>`）
cmd_flow.go                 flow 子命令（list / validate；`--flows-dir`）
cmd_audit.go                audit 子命令（tail / list：读 data/audit 的结构化流水）

internal/resource/           资源协议（纯解析，无 I/O）：地址语法（与 dsh-resource:// 同构）+ viewer 注册表
  ├ address.go               srcos://<provider>/<scope>/<path>[?tool=]（无用户名：用户相对解析）
  └ viewer.go                patterns 认领 + 优先级 + glob 匹配（Match）
internal/config/            用户/状态/路径/存储与授权文件位置；registry 扫描 users/*.yaml
internal/auth/              密码（bcrypt）、TOTP、会话 cookie、SSO、ClientIP/SameOrigin
internal/inspect/           只读答案的唯一实现（REST API / HTML 页面 / MCP 三前端共用）
  ├ inspect.go              工具可见性、storage 闭包、路径浏览（Jail）
  ├ instances.go            实例 / 日志 / 产物（按用户收敛）
  ├ admin.go                管理视图：全部实例 + 资源快照、工具授权状态
  ├ read.go                 srcos_read_file 的读范围与文本、大小约束
  ├ resource.go             srcos:// 的唯一解析入口（复用 sandbox.Spec/Jail；scope 用户相对）
  └ logstream.go            FollowLogs：日志尾部回放 + 跟随 + 终态收尾（半行不当作一行、15s 心跳）
internal/mcp/               MCP Server（Streamable HTTP，无状态 /mcp）
  ├ mcp.go                  JSON-RPC 2.0 + 协议版本协商 + 认证 + 错误分层
  └ tools.go                9 个只读工具 + 3 个写工具（只对有 submit scope 的 token 列出）+ 参数校验
internal/agenttoken/        agent token（程序凭据）：只存 SHA-256、每次校验重读文件、失败关闭
  ├ agenttoken.go           Token/Store/Identity/Scope（read|submit）+ submit_tools + 注册期校验
  └ usage.go                使用时间（data/agent-token-usage.yaml，网关写、按 token 降频）
internal/execute/           写入面唯一实现：Submit / Cancel / RunFlow（校验 + 配额 + 投递）
  ├ execute.go              submit 授权 = scope × submit_tools × Grant；取消幂等；流程逐节点校验白名单
  └ queue.go                任务队列消费者：启动冲刷 / 提交唤醒 / tick；认领、(用户,工具) 串行、全局上限
                            （任务在 runtime 侧跑在 systemd 瞬时 unit 里，判定见 local.go 的 verdict*）
internal/proxy/             httputil.ReverseProxy 的 Rewrite/ModifyResponse 全部逻辑
  └ conns.go                ActiveConns：长连接（WebSocket）计数，供回收判断"在用"
internal/server/            网关：server.go（组装/Options/mux）+ auth.go（登录/TOTP）+
                            proxy.go（代理路由）+ pages.go（页面/资源/任务/管理端）+
                            routes.go（扫描/reconcile/回收）+ loops.go（后台循环）
  └ routes.go               动态路由 + 启动 reconcile / 周期回收 / 每 tick 结算任务 / 未就绪状态页
                            （TaskLoop 跑任务队列；ScanLoop 里的 reconcileTasks 收尾失去等待者的任务）
internal/api/               管理 API（services）+ 工具/存储/任务 API（tools.go, jobs.go）
  ├ admin.go                /api/admin/*（仅管理员）：实例总览/强制停止/日志/授权/组/管理员
  ├ flows.go                /api/admin/flows*：画布的读/写/校验（校验复用 internal/flow）
  ├ resources.go            /api/resources｜raw｜html（srcos:// 的 HTTP 拼写；raw 永不 text/html）
  ├ tokens.go               /api/tokens（自助凭据：只认 session、只给自己签、白名单只收窄）
  ├ logs.go                 /api/jobs/<id>/logs（默认纯文本尾部；?follow=1 为 SSE）
  └ execute.go              POST /api/jobs（run）｜/api/jobs/<id>/cancel｜/api/flows/<id>/run
internal/web/               内嵌模板（Go html 字符串）+ toolpages.go（生成式表单）
  ├ admin.go                /admin 控制台（服务端渲染 + 少量 JS 动作）
  ├ templates.go            PageShell / 登录页 / 「启动中」进度页 / 失败说明页
  ├ toolpages.go            工具目录 + 生成式表单；service 页含「启动/停止/打开」生命周期面板
  ├ resourcepage.go         /view 的 viewer 页面（文本/Markdown/表格/图片/PDF/HTML/目录 + 根选择页）+ NoticePage
  ├ markdown.go             服务端 Markdown（子集：先转义再自行输出标签，无需额外清洗器）
  ├ tasks.go                /tasks 与 /tasks/<id>（状态/产物/日志面板 + EventSource 客户端）
  ├ tokens.go               /tokens（列表服务端渲染；生成走 /api/tokens，明文只画进 DOM）
  └ templates/srcos-path-picker.js   原语控件（Web Component）

internal/tool/              tool.yaml 类型 + 13 类注册期校验 + input 值校验
  └ schema.go               Interface → JSON Schema（ADR-018 的第一处派生）
internal/job/               job.json 类型 + 对工具的校验 + 目录扫描 + Slug/NewID/Submit + Claim（认领）
internal/grant/             授权策略（默认拒绝 · 组/用户/public/通配 · 配额）+ yaml 往返
internal/storage/           StorageProvider（列表/浏览/Jail 复用/可达性检查）
internal/sandbox/           MountSpec + Jail（symlink 逃逸防护）+ bwrap argv 物化
internal/safefs/            工具可写树的安全写（拒绝 symlink）+ 读后校验 /proc/self/fd
internal/portpool/          loopback 端口池（真 bind 探测、Reserve 供 reconcile）
internal/runtime/           编排层
  ├ instance.go             Instance 记录（task/service 共用）+ Paths + PathView
  ├ backend.go              Backend / Handle 接口 + Limiter(spawn) + Runner(build)
  ├ local.go                local backend（task/service 都是 systemd 瞬时 unit）+ BuildInner + verdict*
  ├ external.go             external backend：转发一个已经跑着的后端（不启动/不停止/不回收）
  ├ proc_unix.go            processAlive + pid starttime（降级模式停止进程的身份校验）
  ├ run.go                  RunTask / StartService / StopService / Reap / Reconcile / ReconcileTasks
  │                         （Reaper.LastActive：由调用方提供「最近一次流量」；
  │                          ReconcileTasks：每 tick 结算失去等待者的任务，判定取 TaskProber）
  └ sge/                    SGE backend：qsub 翻译 / qstat -xml 解析 / rendezvous / ssh -L
internal/route/             动态路由表（编排层与代理层唯一的耦合点；ParseTarget 只收环回端点）
webui/                      管理端画布（Vite + React + TS，产物嵌入 internal/web/dist/）
                            拖动用指针捕获（node 上 pointerdown/move/up），坐标去抖 400ms 写 layout；补齐 expose 一键应用
internal/flow/              流程契约：Flow 类型 + DAG（拓扑序/环检测）+ 15 类注册期校验
  ├ canvas.go               画布旁挂数据：layout.yaml（ADR-023）+ MissingExpose（与校验互补）
  ├ plan.go                 样本表解析 + 展开成 (节点×样本) 的 job（参数四种来源）
  ├ layout.go               run 目录布局（/flow 内建挂载；路径由 run id 推导，无模板）
  └ record.go               运行记录（flowrun.yaml）+ .sign 逃生口
internal/flowrun/           流程执行器：并发窗口、AND 依赖、when: always、重试+退避、取消、配额、续跑
internal/activity/          write-behind 时间戳日志（token 使用时间 / 服务活跃时间共用）
internal/audit/             结构化审计流水（Event/Actor/Target/Request/Outcome + Recorder 追加写
                            data/audit/audit-YYYY-MM-DD.jsonl；按天轮转、nil no-op、参数脱敏）
  ├ forward.go              外发：Sink（HTTPSink）+ Forwarder（本地 spool → 按序发送 → 上限丢弃计数）
internal/accessrequest/     工具访问申请的数据层（data/requests/*.yaml；幂等、状态机、原子写）
internal/environment/       具名环境 provider（config/environments.yaml）：root 按宿主路径只读挂载 +
                            env 插在平台与工具之间 + provides 注册期断言；与 storage 同构
internal/runtime/usage.go   资源快照（systemd cgroup / /proc）—— UnitSampler 后端接口
internal/rate/              令牌桶限速（登录 + 带宽）

srcos-tools/hello-fanout/   示例工具：tool.yaml + work.sh + workspace-template
config/*.example.yaml       三份契约示例（state / storages / grants）
docs/                       roadmap（ADR+进度）· tool-spec（工具契约）· environments（环境事实）
                            handoff（本文）· tunnel · dsh-demo · reverse-proxy-tls
scripts/probe-env.sh        无 root 环境探测
```

---

## 8. 环境事实（node01）

完整记录见 [`environments.md`](environments.md)。**换主机时重跑 `scripts/probe-env.sh` 并追加。**

- `Ubuntu 24.04` · `kernel 6.8.0-139` · `user seqyuan(uid=1000)` · **bash 工具就跑在这台机器上**
- ✅ **bwrap 可用**（已用 AppArmor 按二进制授权修好）
- ✅ **`systemd-run --user` 完全可用**（`--scope` 与 `--unit` 均可；`CPUQuota`/`MemoryMax`/`TasksMax` 均接受，`Linger=yes`）
- ✅ `runc 1.2.4` / `rootlesskit` / `slirp4netns` 已装（未验证能否无 root 容器化）
- ❌ **无 `apptainer`/`singularity`**（注意 `/usr/games/singularity` 是 pygame 同名游戏）
- ❌ **node01 不是 SGE 登录节点**（无 `qsub`/`qstat`）
- 存储：`/`(ext4 394G, 含 `/home`) · `/work`(ext4 7.2T) · **`/Volumes/data`(ext4 15.5T, 最佳 storage 落点)** · `/Volumes/process`(NVMe)
- ⚠️ **数据盘全是 ext4（非 XFS）** → 不能用 XFS project quota 做配额
- **已在跑**：`dsh`(3080) · `shiny-server`(3838) · `RStudio Server`(8787) · 8080
- **SGE 集群 `annuo`**：本机 `node060-gpu` 有客户端但**非提交主机**（qsub/qdel 被拒），经 ssh 到 `hsy-test01` 转发可投递；
  `qstat` 本机可用；已用 `realcluster_test.go` 跑通 task/退出码/service+`ssh -L` 隧道（2026-09-28）
- 免密 sudo + `docker` 组均可用 → 「不用 root」是**架构偏好**

---

## 9. 待决策

见 [`roadmap.md`](roadmap.md) §8。其中与"下一步"直接相关的三条：

| # | 问题 | 倾向 |
|---|---|---|
| 12 | 真正的 SGE 登录节点在哪？ | 阻塞 `backend: sge` 的细节；需要在那台机器上跑 `probe-env.sh` |
| 13 | `runc` + `rootlesskit` 能否无 root 容器化？ | 值得实测（ADR-014 的进阶方案） |
| 14 | Phase 1 首个真实用例用哪个（dsh / shiny / RStudio）？ | 三者都在 node01 上运行，建议直接用现状验证 |

---

## 10. 重开会话时的第一句话建议

```
读 AGENTS.md、docs/roadmap.md、docs/handoff.md，然后从 handoff §3.1 的第 12 项
（审计流，范围 A）开始。
```

如果要继续做**已规划的**工作，说「继续」+ 指向 `handoff §3.1` 的编号即可。
如果要**换方向**，先说清要改哪一条不变式（`AGENTS.md`）或哪一条 ADR，
因为按仓库约定，架构回退必须先改文档再改代码。

> 上一轮（管理端流程画布）的收尾：`make vet && go test ./... -race` 全绿（前端另跑 `make webui`）；
> 端到端验证见 §2.2 的「流程画布」行（Playwright 驱动真实浏览器）。
