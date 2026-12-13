# Changelog

## v0.6.0 — 2026-12-13

两种 app 模式（task / service）评审修正：P0 六项收口 + P1 五项补齐。核心是“平台已经知道的事实，
必须交给工具或拒绝，不接受配置了但静默无效”：产物路径成为契约（ADR-032）、服务生命周期补齐动词
（ADR-033）、kind/backend 专属配置拒绝、walltime 真正生效。含多项行为变更，升级前请读下文。

- **服务启动语义变更（ADR-033，行为变更）**：`start` 不再无条件停旧起新。同参启动是 **no-op**
  （返回现有实例，不重启）；不同参启动默认 **409**，需显式 `replace=true` 才替换。新增
  `POST /api/tools/<id>/restart` 与 `srcos svc restart`（从实例记录重建提交，同参也换进程）；
  `svc start` 新增 `--replace`。MCP `srcos_start_service` 增 `replace` 参数、新增 `srcos_restart_service`。
  **agent 重试/双击/刷新不再误杀活实例**。删除只写不读的 `srcos-service.json` manifest。

- **产物路径成为契约（ADR-032，行为变更）**：每个 `interface.outputs` 注入 `SRCOS_OUTPUT_<NAME>`；
  提交未声明 outputs 时平台补默认 `/workspace/out/<name>`（兜底表单第一次有产物）；显式 outputs
  与 interface **按位置对应**，数量不等拒绝。同一份 `work.sh` 在直跑/流程/自带 UI 三个上下文都对。
  以前"声明了 outputs 但表单提交"的任务没有产物，现在默认生成。

- **服务名与 svc start flag 修复**：服务实例记录保留用户提供的名字（此前被工具名覆盖）；
  `svc start --cpu/--mem` 现在生效，`--time/--output/--force` 对 service 无效改为**明确拒绝**
  （此前静默吞掉）；服务表单不再渲染无效的"时长"输入。

- **external 启动竞态修复**：启动探活窗口内的 cancel 不再被健康检查成功覆盖（此前已停止的
  实例会复活、路由重发布）；改用与 local/SGE 同一套 generation 守卫。

- **服务日志跨重启保留 + 启动时上限（行为变更）**：服务日志从"每次启动截断"改为 **append、跨重启保留**；
  超过 64 MiB 时下次启动先轮转成 `<log>.1`（只留上一代）。任务日志仍每次截断。运行期不轮转，
  `srcos doctor` 对超限的运行中服务告警。

- **服务 lifecycle 默认值（行为变更）**：`lifecycle: {}` 或留空字段现在取默认值
  `restart: on-failure`、`max_lifetime: 12h`（`idle_ttl` 仍默认 0）。**升级后原本无限运行的
  服务会在 12h 被回收**；需要更长的工具请显式声明 `max_lifetime`。`tool validate` / `tool list`
  会打印补齐了哪些默认值，不静默。降级 local（无 user systemd）不执行 restart。

- **local task 的 walltime 真正生效（行为变更）**：systemd 任务加 `RuntimeMaxSec`，超时被杀的任务
  报 `exceeded walltime <H:MM:SS>`（判定优先读 systemd `Result=timeout`，不会把边界附近的其他失败误标）。
  以前"超时但跑完"的任务现在会被杀。service 不受影响（上限仍是 `lifecycle.max_lifetime`），
  服务表单不再显示无效的"时长"输入。降级模式（无 user systemd）由 watchdog 强制（到点杀进程）。

- **注册期收紧（行为变更）**：`kind: service` 声明 `completion` / `interface.outputs` / `internal`，
  以及 `backend: external` 声明 `resources` / `workspace` / `home` / `lifecycle`，现在一律拒绝注册
  （此前静默通过但运行时永不生效；`tool-spec §9` 早已承诺拒绝 external 的 resources）。
  错误文案给出原因与替代做法。仓库内示例与 e2e 工具均不含这些组合，无需迁移；
  第三方包若命中，删掉对应字段即可（它们本来就没有效果）。

## v0.5.1 — 2026-12-12

发布后实测发现并修掉一个初始化顺序造成的可用性缺口（v0.5.0 产物实测时暴露）。

- **全新账号的 home/workspace 根目录由平台物化**：此前 `/view?src=srcos://file/home` 会
  404、首次上传报 `not found: /home/<user>`，因为虚拟 home 只有跑过第一个实例才被创建。
  现在内置作用域的**根**在解析时（选择页 / 直接链接 / 上传写入）按需创建（home `0700`、
  workspace `0755`，都在 `data/` 之下并过 `safefs.MkdirAllBeneath`）。
  **仍然不做**两件事：创建任意子目录（mkdir 是另一个动词，缺子目录仍拒绝）、
  创建 storage 根（那是管理员的声明，缺失是配置错误，不应该被页面掩盖）。
- **测试修正**：`TestUploadIntoWorkspaceRequiresGrantAndTool` 此前是「因为目录不存在」而通过，
  并未真正验证授权门；现改用 alice-only 策略，断言 bob 被读侧同一条授权规则拒绝。
- 验证：新增「全新账号首次上传/直达 home 不 404」「缺 storage 根不被创建」单测；
  vet/test 全绿、e2e 30 步 bwrap 通过；仓库构建与 v0.5.0 发布包实测均确认修复。

## v0.5.0 — 2026-12-12

UI 评审收尾（P2）：日志可搜、资源可写、页面降噪并适配窄屏，任务状态在标签页可见。
P0/P1 已随 v0.4.x 发布；「全局完成通知」经三个独立方案评审后**裁定不做**，改为零成本的
状态可见性（见下），判断依据与证据触发条件写在 `docs/plans/2026-12-12-notification-plan.md`。

### 任务状态可见性（P2 收尾，替代全局事件流）

- `/tasks` 的标签页标题带未结束计数（`任务（2 进行中）`，归零恢复 `任务`），配合既有的
  30s 自刷新；计数描述**当前视图**（筛选后即该筛选集），与表格保持一致。
- 任务详情页的 SSE 终态会标记标签页标题（`✓` / `✗` / `■`）；无 JavaScript 时保持服务端标题。
- `/tasks` 的「产物」列变成链接，直达详情页的 `#artifacts` 区块——「跑完了」到「看看产出了什么」
  少一次寻找。
- 跨设备不新增通道：`state.yaml` 的 `audit.forward_url` 外发（`instance.done` 带 state/exit），
  或让 agent 轮询 `srcos_list_instances` / `srcos_task_status`。

### 日志搜索、资源上传、资源页降噪与窄屏适配

- **日志搜索 / 出错行过滤**：`GET /api/jobs/<id>/logs?q=&errors=1` 在**同一个有界尾读**上过滤
  （不扫全文件）；匹配数与行数走响应头（`X-SRCOS-Log-Matches` / `X-SRCOS-Log-Lines`），
  正文保持纯文本（`| grep` 仍可用）。任务详情页加 GET 表单（无 JS 可用、URL 可分享）、
  匹配计数，并说明「出错行」的判定词表（error / failed / failure / traceback / exception /
  fatal / panic / cannot / denied）。筛选视图**不跟随实时流**：追加未过滤的行会让面板自相矛盾，
  而在客户端重实现一遍规则会让平台对同一个问题有两种答案。
- **资源上传（新写面，先评审后实现）**：`POST /api/resources/upload`（multipart）。
  写路径复用**读**作用域的同一张表与同一个 Jail：只能写自己的 home、已授权工具的 workspace、
  或声明为 `rw` 的 storage（`ro` 一律 403）。不跟随 symlink（`Lstat` + `O_NOFOLLOW`）、
  覆盖需显式（默认 409）、`0644` 且永不 `+x`、单文件上限 512 MiB + 并发 2、失败不留半截文件；
  需 `submit` scope，入审计（`upload`）。`/view` 的目录页在可写作用域显示上传表单，
  浏览器提交后 303 回到目录（API 调用仍拿 JSON）。**明确不做**：zip/tar 解压（文件内路径是第二套
  语法）、目录上传、分片续传。评审见 `docs/plans/2026-12-12-upload-security-review.md`。
- **资源页降噪 + 最近文件（G9）**：从未使用过的工作区（每个已授权工具都会有一个）不再与
  有内容的并排，而是折进「空工作区（N）」；有内容的显示条目数；顶部新增「最近文件」
  （home 与各 workspace 的有界遍历：深度 3、每根 4000 条、跳过 `jobs/` 与隐藏目录），
  直接链进 viewer。storages 不参与「最近」排序：共享参考数据只读、常常巨大、
  「最近变化」通常是别人上传的。
- **窄屏适配**：≤720px 时表格卡片改为横向滚动（不再挤压成不可读的多列）、
  管理页表单纵向堆叠、日志/代码块保持不换行横向滚动；页面本身不产生横向溢出。
- 验证：新增 inspect/api/web 单测（有界遍历、地址可被 `/view` 解析、跳过投递目录、
  空工作区折叠、窄屏规则存在性）+ e2e 资源页步骤；bwrap 与降级均通过；
  Playwright 以 390×844 实测管理页表格在卡片内滚动而不溢出页面。

## v0.4.1 — 2026-12-12

发布修复：v0.4.0 的发布门禁在 e2e 断言处失败（未产生任何发布产物），根因在测试脚本而非产品。
改用 v0.4.1 标记包含修复的构建——把失败的那次留成一次真实记录，比改写已推送的 tag 更诚实。

- **修复 e2e 断言的管道陷阱**：`set -o pipefail` 下 `A | grep -q X` 会在 grep 提前退出时
  让 A 写管道失败（SIGPIPE / "Failed writing body"），整条管道报失败——**即使文本确实存在**。
  这是一个缓冲竞态：小响应通常在 grep 退出前写完，所以本地过、CI 挂。所有「响应是否包含 X」
  的检查现在先取回再匹配，不走管道（`contains` / `matches` / `http_contains` / `http_matches`）；
  行首锚定检查（`^ok`、metrics 实例行）保留正则语义，不退化成子串。
- **仪表盘目录读取失败不再静默**：`dashboardPlatform` 读不到工具目录时记日志，而不是渲染成
  「没有工具」——正是这个静默把测试 bug 伪装成了产品缺陷。

验证：降级 e2e 连跑 8 次、bwrap 3 次均通过；vet + 全量测试绿。

## v0.4.0 — 2026-12-12（未能发布：发布门禁在 e2e 断言处失败，产物未生成）

UI 评审落地与平台面补齐：让执行的事实可见，并把这批事实变成可见、可重跑、可管的界面。

### UI 评审收尾与平台面补齐

- **管理端用户管理（P2 提前）**：`/admin` 的「用户与组」新增账号表 —— 新建账号（可设为管理员）、
  改密码、关闭 2FA、删除账号（同时撤销其 agent token，拒绝删掉最后一个管理员），
  全部入审计（`user.create` / `user.password` / `user.2fa_reset` / `user.delete`）。
  管理面仍只认浏览器 session。此前这四项只能靠 `srcos user/passwd/2fa-reset/del`。
- **MCP 补 flow 读工具**：`srcos_list_flows` 与 `srcos_flow_status`（逐节点状态/尝试数/task id/
  `.sign`/DAG 边；图来自归档定义，旧运行 `archived=false`）——agent 不再需要靠实例 tag 猜流程进度。
- **卡片存活状态点（P1-3）**：仪表盘卡片显示后端可达/不可达/未探测（仅 tooltip 区分的三态）；
  按需探测（1s 超时、16 并发上限、20s 缓存、请求路径最多等 150ms），并用与代理相同的
  `config.ResolveAllowedIPs` 先校验——探测不会变成 SSRF 扫描器。
- **修正陈旧判定**：`srcos tool validate`/`doctor` 曾把 `sandbox: apptainer` 报成
  「not implemented yet (Phase 6)」，而该后端早已实现并真机验证；现在调真实 probe，
  并区分「缺 image」（工具问题）与「运行时不在本机」（环境问题）。
- **模板防线**：`dashboard.html` 里一个 `border-radius: 50%` 被 `fmt.Sprintf` 当成动词、
  静默吃掉一个参数（标题槽位变成导航栏）；新增测试锁住「模板中的格式动词数 == `%s` 数」。

### UI 评审 P1：流程运行页、目录搜索、列表体验

- **用户侧 `/flows` 运行页（ADR-031）**：运行列表 + 单运行详情。执行图是**服务端 SVG**
  （无 JS 也能读），节点按状态着色，每个节点链到它的任务。图**按运行启动时归档的
  flow.yaml 渲染**，归档在 `data/flow-defs/<user>/<run>/`（**不在** 沙箱 rw 挂载的
  `data/flows` 里）——不拿今天的定义冒充历史；未归档的旧运行明确标注且不画图。
  `POST /api/flows/runs/<id>/resume|cancel` 与 `srcos flow resume|cancel` 同一实现
  （`flowrun.ResumeBlocked` 同一条拒绝规则），入审计（`resume_flow` / `cancel_flow`）。
  Go 侧拓扑分层是 `webui/src/layout.ts` 的移植，用固定向量锁定两边一致。
- **工具目录搜索/分组（P1-2）**：GET 搜索框（id/名称/描述）+ 按 task/service 分组，
  开发者元数据（backend/sandbox）不再出现在列表。
- **任务与产物体验（P1-4）**：列表新增状态筛选与名称搜索（`inspect.InstanceFilter`，
  与 `/api/jobs?status=&name=` 同一条规则）、相对时间、仅在存在未结束实例时 30s 自刷新；
  产物加**下载**链（`/api/resources/raw?download=1`，附件而非内联）、日志下载
  （`/api/jobs/<id>/logs?download=1`，日志不在任何资源 scope 内，不能走 raw 端点）。
- 验证：新增 inspect/web 单测与 e2e 第 29 步（归档定义→画图 / 未归档→不画图并说明 /
  cancel→标记+审计 / resume 被 cancel flag 拒绝），bwrap 与降级沙箱均通过。

### UI 评审 P0：让执行的事实可见

- **提交事实入实例记录（ADR-030）**：`params` / `tool_version` / `requested_walltime` /
  `script_submission` 在提交/启动时由平台写进 `data/instances/`（沙箱不挂载）；
  任务详情与 `GET /api/jobs/<id>` 展示参数（经 `audit.Redact` 脱敏）与工具版本/摘要。
  旧记录显示「未记录」。不再拿工具可写的 `job.json` 当展示依据。
- **同参数重跑**：`POST /api/jobs/<id>/rerun`（`execute.Rerun` → `Submit`，同一套
  Grant/配额/校验，新幂等键，审计带 `rerun_of`）；拒绝非终态、流程节点、脚本作业、
  无记录参数四类；详情页按钮仅对可重跑实例出现。状态 JSON 的 `links` 增加 `rerun`。
- **首页聚合**：仪表盘新增「平台实例」（打开/停止）、「最近任务」、「工具」快捷入口，
  读扫描 tick 快照（不全量扫描）；与手工转发卡片分区共存（拖拽网格不变）；
  空态主 CTA 改为「去工具目录」。
- **配额可见 + 表单分层**：生成表单显示「当前占用 / 配额」（核/内存/实例三维，
  `execute.UsageFor` 与准入同锁同预留集）；资源项收进 `<details>` 高级选项，
  收起时回显已改值。
- 验证：新增 execute/web 单测与 e2e 26–28 步（提交事实/重跑/首页聚合/表单配额），
  bwrap 与降级沙箱均通过。

## v0.3.0 — 2026-12-11

安全与可靠性评审修复 + 使用逻辑评审：让等待可解释，让 CLI 自描述。

### 使用逻辑评审（P0）

- **幻影用户拒绝**：`job submit` / `job run` / `svc start` / `flow run`（含 resume）拒绝未注册的
  用户名（不存在或配置不可读）。队列只消费注册用户的投递目录，此前 `--user ghost` 或
  `$USER`（OS 账号）回退会提交成功但永远不跑；错误文案指明虚拟账号模型与修法。
- **等待原因可见**：实例记录新增 `blocked_reason`（API 为 `blockedReason`）：被授权/配额拦下的
  提交仍是 `pending`，但记录写明原因（任务详情页「等待原因」、`job status` 的 `waiting`）；
  条件解除后同一提交自动开跑，标注随之消失。语义不变：标注是可见性，不是终态判决。
- **CLI 帮助系统**：顶层帮助补齐 tool/job/svc/grant 与 flow/audit 的全部子命令；`--help` 不再被
  全局拦截，子命令用自己的用法回答（退出 0）；新增 `srcos help`；删除过期的 token 只读描述。
- **提交提示**：`job submit` 末尾改为「queued: 网关自动执行 / follow: job logs / manual: 仅无网关时」，
  与「提交即执行」的队列模型一致。

### 安全与可靠性评审修复

- **安全**：job 目录名在扫描与提交两处都必须是合法 job id；systemd `ExecStopPost` 的 verdict 路径改为
  `sh -c '... "$1"'` 的位置参数，不再拼接进 shell 程序文本。此前工具可在自己的 `/workspace/jobs`
  下创建带 shell 元字符的目录名，在 unit 停止时于沙箱外执行命令。
- **安全**：`flow cancel` 在使用 run 记录里的 job id 推导实例路径前先校验；`/flow` 对工具可写，
  被篡改的记录不能再指向其他用户的实例。
- **可靠性**：`job prune` 先退休 `job.json` 再删实例记录，历史任务不会被队列重跑；日志 tail 从文件
  尾部最多读 8 MiB，不再把整个日志载入内存；`state.yaml` 与用户配置改为原子写并上报失败；
  `writePending` 不再覆盖 runner 已推进到 running/终态的记录；`EnsureFresh` 在锁内读取 `lastScan`。
- **流程**：`flow resume` 会重跑失败节点及其下游 skipped 节点，并保留每个样本 unit 的持久化重试预算。
- **运维**：`srcos doctor` 新增 `state.yaml` 与用户配置解析检查（以及 state 权限检查）；
  `srcos job logs` 支持 `--tail N`。
- **安全**：service 启动在发布路由前校验端口监听者属于本实例（degraded 按进程树、systemd 按
  MainPID/cgroup）；外部进程抢到 portpool 的绑定窗口时启动失败，不再把用户流量交给同源的其他进程。
  运行期 `SO_REUSEPORT` 后加入的监听者仍超出启动检查范围。
- **流程**：flow 的 user/sample 路径参数现在与直接提交走同一套 storage 闭包校验；
  binding/output 生成的 `/flow` 路径不受影响。
- **运维**：`/-/metrics` 读取 ScanLoop 发布的实例快照，新增 `srcos_instances_error`，免认证抓取
  不再触发全表扫描。
- **可靠性**：degraded task 在启动前先落 `starting`；启动器崩溃后结算为 `launch outcome unknown`，
  不会被队列当成未执行而重跑。`ReconcileServices`/`RenewServices`/`WarnExpiringLeases` 改为
  `UpdateInstance` CAS，并且先落盘再释放端口/撤路由。
- **CLI**：`svc reconcile`、`svc reap`、`flow cancel` 的部分失败现在退出非零（仍先打印实际结果）；
  `job list --user/--tool` 真正按记录字段过滤。
- **契约/健壮性**：`job.name` 限制 200 个字符（按 rune）；`type: int` 使用精确整数解析；
  `/api/tools/<id>` 对未授权与不存在返回同一文案；storage listing 的 symlink 通过 Jail 解析，
  越界/悬空链接不再暴露元数据；audit 警告走 `slog`，坏行每文件只报一次。
- **发布**：release workflow 在发布前跑 `go test -race ./...` 与 degraded `make e2e`；接受并正确
  标记 semver 预发布 tag。

## v0.2.0 — 2026-10-27

首个面向人的工具平台版本：工具自带页面，平台拥有执行、挂载、资源、实例与审计。

### 工具契约与 Task UI

- 共享包：`tool.yaml` 的 `root` 指向包根，UI 与 task 可以同目录注册；平台把包根只读挂到
  `/tool` 并注入 `SRCOS_TOOL_DIR`。不做 bundle、digest pin、多版本共存。
- Task UI 交接协议（`docs/tool-ui-spec.md`）：`POST /api/jobs`、`GET /api/jobs/<id>`、
  `/logs?follow=1`（SSE）、`/artifacts`、`/cancel`；状态以 `/api/jobs/<id>` 为准。
- `GET /api/jobs/<id>/artifacts` 只列 `interface.outputs` 声明的产物，带 `srcos://` 地址。
- 新示例 `srcos-tools/scrna-demo/`：UI service + 普通 task + `type: path` task，共用包根；
  UI 用 `srcos-path-picker` 选择 `data` storage 里的目录。
- 默认 `serve`（只设 `SRCOS_TOOLS_DIR`、不传 `--tools-dir`）也会启动任务队列；
  `srcos job submit <script>` 只产生一个 job，按 `work.sh` → `job.json` 顺序发布。

### 可靠性

- 实例记录新增 flock 串行化的 `runtime.UpdateInstance`（CAS 语义）：故意停止不会被迟到的
  verdict 覆盖；service 用 `StartedAt` 区分上一代停止与本次启动取消。
- claim 改为 flock 租约：`Claim` 返回 `*Lease`，进程死亡自动释放；权威文件移到
  `data/claims/<user>/<tool>/<job>.lock`，不再受工具可写的 workspace 影响。
- `job.SubmitAs`、`flow.SaveFlow/SaveLayout`、`grant.Save`、`activity.Flush` 改为原子写；
  `job.json` 用唯一临时文件发布。
- flow run 记录 owner pid/start；网关启动时把 owner 已死的 `running` 标记为 `interrupted`，
  节点回 `pending`，并提示用 `flow resume` 继续。`flow resume` 拒绝仍被 live owner 持有
  或残留 cancel flag 的 run。
- 修复队列测试在 `prepare` 创建 `data/` 子目录时的清理竞态。

### 运维

- 无需认证的 `GET /-/healthz`、`GET /-/readyz`、`GET /-/metrics`（实例状态、队列 in-flight、
  build info）；readyz 的 bwrap 检查按工具声明触发。
- `X-Request-ID`：合法客户端值回写，否则生成；网关自有请求记录结构化访问日志。
- `--log-format text|json`：JSON 模式把现有 `log.Printf` 桥接到 `slog`，一行一个对象。
- 新命令 `srcos doctor`：离线检查 config/data 可写、claims 的 flock 是否可用、按工具检查
  bwrap/apptainer、storages/environments 可达性、flow 包校验。
- 修复 `/-/metrics` 字面 `\n` 导致指标完全不输出的问题。

### 文档

- 新增 `docs/tool-ui-spec.md`、`srcos-tools/scrna-demo/README.md`；更新 `tool-spec.md`
  的 `/api/jobs/<id>` 与 `/artifacts`、README 的保留路径/`doctor`/`--log-format`；
  `docs/handoff.md` 记录各轮已验证事实与踩坑。

### 兼容性

- 认领标记的权威位置从 job 目录移到 `data/claims/`；旧 `.srcos-claimed` 仅在一个兼容窗口内
  （job walltime + 10 分钟）被尊重，之后忽略。不要同时用两个版本的二进制操作同一份 `data/`。
- 状态/日志/产物接口是增量新增；`POST /api/jobs` 与 `job.json` 契约不变。
