# SRCOS 工具契约（Tool Spec）

> 本文档面向**工具开发者**，定义工具与 SRCOS 之间的全部契约。
> 设计取舍与理由见 [`roadmap.md`](roadmap.md)；仓库不变式见 [`../AGENTS.md`](../AGENTS.md)。
>
> **状态：Phase 1 草稿 —— `interface` 的 `type` 全集在此冻结，之后只增不改。**

---

## 0. 一句话理解

> 一个工具 = **一个 `work.sh`（函数体）+ 一份 `interface`（类型签名）+ 一份 `tool.yaml`（执行约束）**。

SRCOS 不认识工具的实现，工具也不需要知道 SRCOS 的内部结构。两者唯一的接触面就是这三个文件。

### 0.1 职责边界

| 谁负责 | 什么 |
|---|---|
| **工具开发者** | ① `work.sh` 的实际工作逻辑；② `interface` 的类型签名；③ 工具的业务 UI（可选，shiny / python / R / 静态页皆可）；④ 声明真实的资源需求与 backend |
| **SRCOS 平台** | ① 实例化与生命周期（起停、探活、回收、崩溃重启）；② 资源限制与配额；③ 沙箱与挂载（虚拟 home / workspace / storage）；④ 认证、授权、审计；⑤ 投递与状态、日志收集、产物登记；⑥ 从 `interface` 自动派生 agent（MCP）、编排画布、用户表单三个前端 |
| **两者都不做** | 平台不管工具 UI；工具不管进程管理、资源限制、路径挂载 |

### 0.2 两种 `kind`

| | `kind: service` | `kind: task` |
|---|---|---|
| 形态 | 长驻服务（shiny、Jupyter、agent…） | 一次性任务（跑完即止） |
| 生命周期 | 无限（`lifecycle.max_lifetime` 封顶），崩溃按 `lifecycle.restart` 重启 | `resources.walltime` 封顶（local systemd 用 `RuntimeMaxSec` 强制；SGE 用 `h_rt`），跑完即止，不重启 |
| 对外端口 | 有（`ingress.port`，网关代理） | 无（只有退出码） |
| 提交 / 资源校验 / 挂载隔离 / 审计 | 共用一条管线 | 共用一条管线 |

差异只在 **kind 专属字段**（其余共用）。下表的"拒绝"是注册期硬错（§9），不是静默忽略：

| 字段 | `kind: service` | `kind: task` |
|---|---|---|
| `entry` / `command` | 恰好给一个（必需） | 恰好给一个（必需） |
| `environment` | 可选 | 可选 |
| `resources.cpu` / `memory` | 必需 | 必需 |
| `resources.walltime` | 可选（仅 SGE 租约种子；本地上限是 `lifecycle.max_lifetime`） | **必需**（local systemd / SGE / 降级 watchdog 强制） |
| `ingress` | **必需** | 拒绝 |
| `lifecycle` | **必需**（`backend: external` 除外） | 拒绝 |
| `agent` | 可选 | 拒绝 |
| `completion` | 拒绝（服务没有退出码可判） | 可选 |
| `interface.inputs` | 可选 | 可选 |
| `interface.outputs` | 拒绝（服务没有产物清单） | 可选 |
| `requires_storages` | 可选（需 `sandbox: bwrap`） | 可选（需 `sandbox: bwrap`） |
| `network` | 必须 `host`（网关经 loopback 探活/代理） | 可选（bwrap 默认 `none`） |
| `workspace` / `home.init_from` | 可选 | 可选 |
| `internal` | 拒绝（fan-out 只对 task 有意义） | 可选（仅校验，SRCOS 不执行） |

**实例与队列规则**：一个 `(用户, 工具)` 只有**一个活实例**；同参启动是 no-op、不同参需显式
`replace=true`（ADR-033）；任务队列按 `(用户, 工具)` **串行**（同一 workspace 的两个运行会争产物）。

**"UI + 执行"成对时，注册两个工具**：一个 `kind: service` 的 UI 工具（如 `shiny-qc`），
一个 `kind: task` 的执行工具（如 `qc-run`），让前者产生后者的任务。

> **注意**：workspace 是 **per `(用户, 工具)`** 的（`data/ws/<user>/<tool>`），所以**两个工具不共享 workspace**。
> UI 工具把任务提交给执行工具走 `POST /api/jobs`（`execute.Submit` 会写进**目标任务**的投递目录，
> 并执行完整的授权/配额校验）；跨工具共享**数据**要显式走 `requires_storages`（管理端声明），
> 不要假设 `/workspace` 互通。详见 §3 与 §5.4。
>
> 本 spec 按**一个 `tool.yaml` 一个 `kind`** 描述；共享包可以在同一目录里放多份 `tool.yaml`（`ui/`、`task/`，见 §1）。

---

## 1. 工具目录结构

```
srcos-tools/<tool-id>/
├── tool.yaml                 # 必需，唯一契约入口
├── work.sh                   # 必需，entry 指向的执行入口
├── workspace-template/       # 可选，首次实例化时 copy 进 /workspace（只做一次）
├── home-template/            # 可选，首次实例化时 copy 进 /home/<user>（只做一次）
├── ui/                       # 可选，工具自建 UI（SRCOS 不解析，只在文档里说明怎么起）
│   └── app.py
├── README.md                 # 建议
└── data/                     # 可选，工具自带的静态数据（会被挂进沙箱）
```

`workspace-template/` 与 `home-template/` 只在**首次**初始化时展开：SRCOS 会在目标目录写下
`.srcos-initialized` 标记，之后不再覆盖。这样用户有意删掉的种子文件不会被静默恢复。
模板路径按 manifest 目录解析；共享包里的组件各带各的模板。

共享包（同一个目录里既有 UI 又有重计算）用两个 manifest 指向同一个包根：

```
srcos-tools/<pkg>/
├── ui/tool.yaml              # 可选，kind: service；root: ..
├── task/tool.yaml            # 重计算入口；root: ..
├── ui/...                    # Shiny / 静态 UI 代码
├── task/work.sh
└── scripts/                  # 两边共享的相对路径
```

`root: ..` 让 SRCOS 把 `<pkg>` 挂到 `/tool`；两个组件都拿到 `SRCOS_TOOL_DIR=/tool`。
版本由外部 git / 制品库管理，SRCOS 只注册和引用，不做 pin/快照。

**检验标准**：把这个目录单独拷给别人，对方能否在不安装 SRCOS 的情况下理解它在干什么、需要什么环境？

---

## 2. `tool.yaml` 规范

### 2.1 完整字段

```yaml
schemaVersion: 1                    # 必需，当前为 1
id: cellranger                      # 必需，[a-z0-9][a-z0-9-]*，全局唯一
version: 1.2.3                      # 可选，人类标签；SRCOS 不做版本管理
name: "Cell Ranger count"           # 必需，展示名（支持中文）
root: .                             # 可选，包根（相对 manifest 目录，必须是它或它的祖先）；默认 manifest 目录
description: "10X 单细胞比对计数"     # 可选，≤500 字

kind: task                          # 必需，task | service

# ── 执行环境 ──────────────────────────────────────────────
backend: sge                        # 必需，local | sge（见 §6）
sandbox: apptainer                  # 可选，none | bwrap | apptainer（默认 none）
network: none                       # 可选，host | none。bwrap task 默认 none；service 必须 host
image: /share/srcos/img/x-7.2.0.sif # sandbox=apptainer 时必需
env:                                # 可选，执行前的环境准备（sandbox 为 none/bwrap 时生效）
  - "module load cellranger/7.2.0"
ro_mounts:                          # 可选，只读环境挂载（宿主真实路径 → 沙箱路径）
  - { host: /opt/conda,           sandbox_path: /opt/conda }
  - { host: /share/ref/GRCh38,    sandbox_path: /ref/GRCh38 }

# 解释器/依赖从哪来：引用 config/environments.yaml 里的一个具名环境。
# root 按宿主路径本身只读挂进沙箱（解释器内部用绝对路径），它的 env 插在
# 平台默认与工具自己的 env: 之间。宿主路径因此不再写进工具包。
environment: r-miniforge

# 启动方式：`command` 与 `entry` **二选一**。
#
# command：声明式 argv，**直接 exec、不经 shell**。`${NAME}` 从本单元自己的
# 环境展开（值就是 SRCOS 注入的那些，所以命令与环境不会对不上）。服务类工具的
# 常见形态——“起一个 app server”——用它就够了，不必写一个只为了读端口/找解释器
# 的 work.sh。
command:
  - "jupyter"
  - "lab"
  - "--no-browser"
  - "--ip"
  - "127.0.0.1"
  - "--port"
  - "${SRCOS_PORT}"
  - "--notebook-dir"
  - "${SRCOS_WORKSPACE}"
# entry：脚本逃生口，工具有循环/条件/多进程时用它（六条硬规范见 §4）
# entry: work.sh

# ── 契约 ──────────────────────────────────────────────────
interface:
  inputs:  [...]                    # 见 §2.2
  outputs: [...]                    # 见 §2.3
requires_storages: [cluster-share]  # 可选，数据 storage 需求（见 §5）

# ── 资源 ──────────────────────────────────────────────────
resources:
  cpu: 8                            # 必需，核数（整数）
  memory: "32Gi"                    # 必需，支持 Gi/Mi/G/M
  walltime: "4:00:00"               # task 必需，H:MM:SS。local(systemd) 用 RuntimeMaxSec 强制、
                                    # SGE 用 h_rt 强制；超时被杀的任务报 "exceeded walltime"。
                                    # 降级 local（无 user systemd）由 watchdog 强制（到点杀进程）。
                                    # 对 service 只是 SGE 租约种子，本地上限是 lifecycle.max_lifetime。
  queue: "sci.q"                    # 可选，sge 队列名
  gpu: 0                            # 可选，GPU 数（默认 0）

internal:                           # 可选，仅供校验，SRCOS 不执行
  executor: local                   # local | qsubsge
  parallelism: 5                    # executor=local 时的内部并行度

# ── kind=service 专属 ─────────────────────────────────────
ingress:                            # kind=service 必需
  # port 可选：它只对 sge 有意义（作业在计算节点上**偏好**的端口；两个服务作业
  # 可能落在同一节点，所以脚本会退回一个空闲端口，并把实际端口公布出去）。
  # local 下一律用端口池分配的 $SRCOS_PORT —— 工具必须监听它，省略即可。
  # port: 3838
  healthcheck:
    path: "/"                       # 探活路径（不要与 backend_path 搞混）
    timeout: "120s"                 # 探活总窗口
    startup_grace: "180s"           # 冷启动宽限期；实际等待取 max(timeout, grace)，不是两次相加
  backend_path: "/app"               # 可选：后端自己期望的前缀（默认在它自己的根）
  websocket: true                   # 可选，默认 true：是否允许协议升级穿过代理
  bwlimit: 10485760                 # 可选，字节/秒，0 = 不限（与静态卡片共用同一套限速）
lifecycle:                          # kind=service 必需（backend: external 除外）
  restart: always                   # always | on-failure | never；留空默认 on-failure
  max_lifetime: "12h"               # 留空默认 12h（避免服务永久占配额）
  idle_ttl: "1h"                     # 留空默认 0（不空闲回收）；sge backend 下被忽略（改由 h_rt 决定）
# 空 lifecycle（`lifecycle: {}`）取上述默认值，`tool validate` / `tool list` 会打印补齐了哪些。
# 降级 local（无 user systemd）不执行 restart（没有 unit 可重启）；max_lifetime 仍由 reaper 执行。

# ── 转发一个已经跑着的后端（另一种 kind: service 的形态）──────
# backend: external
# external: {host: 127.0.0.1, port: 3838}
# ingress: {healthcheck: {path: "/"}}
# 详见 §6.1：SRCOS 只发布路由，不启动/不停止/不回收

# ── 托管 agent 的凭据（仅 kind=service，可选）──────────────
# 声明后，SRCOS 在实例启动时签发一枚 agent token（scope 与白名单来自这里，
# 所以它是 owner 权限的子集），写到 `data/instance-credentials/<instance-id>/agent-token`（0600），并只读挂进
# 本实例的 mount namespace；工具通过 `$SRCOS_AGENT_TOKEN_FILE` 读取。实例停止时撤销。
# 见 ADR-025。
agent:
  mcp: [read]                       # read | submit（至少一个）
  tools: [scrna_qc]                 # 可选：收窄 submit 到这些工具（需含 submit）

# ── 完成判定（仅 task，逃生口）─────────────────────────────
completion:                         # 可选，见 §7.3
  doneWhen: { type: file_exists, path: "/workspace/out/S001/_SUCCESS" }
  doneWhenTimeout: "12:00:00"

# ── 初始化模板 ────────────────────────────────────────────
workspace:
  init_from: workspace-template/     # 可选，首次实例化时 copy
home:
  init_from: home-template/          # 可选
```

> **`tool.yaml` 里没有授权字段，也不接受任何未知字段。** 授权只存在于 `config/grants.yaml`
> （或 `srcos grant`）—— 一个工具包不能给自己授权。`Load` 用**严格解码**：写错键名（如把
> `max_lifetime` 写成 `maxLifetime`）或写一个平台不认识的键（如 `grants:`）都会在**注册期**
> 直接报错，而不是被静默忽略（见 §9）。

### 2.2 `interface.inputs[]`

| 字段 | 必需 | 说明 |
|---|---|---|
| `name` | ✅ | `[a-z0-9_][a-z0-9_-]*`，同一工具内唯一 |
| `type` | ✅ | 见下表 |
| `label` | — | UI 显示名（缺省用 `name`） |
| `description` | — | ≤500 字 |
| `required` | — | 默认 `false` |
| `default` | — | 默认值 |

**`type` 全集（本文档冻结，之后只增不改）：**

| `type` | 用户侧控件 | MCP schema | 附加字段 |
|---|---|---|---|
| `string` | 文本框 | `string` | — |
| `int` | 数字框 | `integer` | `min` / `max` |
| `float` | 数字框 | `number` | `min` / `max` |
| `bool` | 开关 | `boolean` | — |
| `enum` | 下拉框 | `string` | `values: [...]` **必需** |
| `file` | 文件输入 | `string` | `from`（可选）、`files`（可选） |
| `directory` | 目录输入 | `string` | `from`（可选）、`files`（可选） |
| `dirpath` | 目录输入 | `string` | 同 `directory`（annopi 兼容别名） |
| **`path`** | **路径选择器** | `string` | **`from`（必需）**、`select`、`files`（可选） |

`type: path` 的附加字段：

| 字段 | 必需 | 说明 |
|---|---|---|
| `from` | ✅ | 一个或多个 storage id（逗号分隔）；必须是 `requires_storages` 的子集 |
| `select` | — | `directory`（默认）\| `file` |
| `files` | — | 选中目录内**必须存在**的文件名列表（仅纯文件名，注册期拒绝 `/`、`\`、`..`）；提交/启动时复核 |

> **为什么需要 `path` 而不是复用 `directory`**：`path` 强制绑定 storage，从而保证
> 「UI 里能选到的路径」=「沙箱里挂载了的路径」=「工具声明的需求」。三者不一致就会出现"选了却跑不了"。
> 详见 [`roadmap.md`](roadmap.md) ADR-020。
>
> **`type: path` 是输入选择器**：它指向一个**已存在**的文件/目录（`select` 默认 `directory`），
> 并在提交/启动时由 `runtime.ValidatePathParams` 复核。需要“让工具新建一个输出目录”的场景，
> 用普通 `string` 参数或 `type: directory` 的原始沙箱路径，不要用 `path`——否则会因目录尚不存在被拒绝。

### 2.3 `interface.outputs[]`

| 字段 | 必需 | 说明 |
|---|---|---|
| `name` | ✅ | 同上 |
| `type` | ✅ | `file` \| `directory`（输出只允许这两类） |
| `label` / `description` | — | 同上 |
| `provides` | — | 该输出目录下**保证产出**的文件名列表；仅对 `type: directory` 合法。流程节点成功后 `flowrun` 会检查这些文件，缺失则节点失败 |

**产物路径是平台契约（ADR-032）**：

- 每个声明的输出注入 `SRCOS_OUTPUT_<NAME>`（`name` 大写、`-`→`_`，与 `SRCOS_PARAM_*` 同规则）。
  **`work.sh` 写产物只用这个变量**，不要硬编码 `/workspace/out`：同一份脚本在直跑、
  流程、自带 UI 三个上下文才都对。
- 提交未声明 `outputs` 时，平台按声明生成默认路径 `/workspace/out/<name>`（兜底表单
  因此第一次就有产物）；显式声明的 `outputs[i]` 与 `interface.outputs[i]` **按位置对应**，
  数量不等在提交期拒绝。流程里平台把显式路径传成 `/flow/runs/<run>/nodes/<node>/<sample>/<name>`，
  同一个变量指向流程路径，`provides` 与下游接线不变。
- 输出名经映射后不得碰撞（`foo-bar` 与 `foo_bar` 会撞成同一个变量），注册期拒绝。
- 沙箱内变量值是契约路径；`sandbox: none`（降级）时是宿主路径，与 `SRCOS_WORKSPACE` 同规则。

### 2.4 注册与引用（不做版本控制）

SRCOS 只负责把 id 指向一个工具目录 + 启动声明，以及运行时按引用执行。工具的版本/内容
由外部（git、制品库、镜像）管理；SRCOS 不提供 digest pin、不可变快照、回滚或多版本共存。

| | 是什么 | 谁写 | 记录在哪 |
|---|---|---|---|
| `version` | 可选的人类标签（`0.1.0`） | 工具作者 | 实例/审计的展示字段；不参与调度 |
| **`digest`** | 工具包内容的 sha256（manifest + 脚本 + 模板，按路径+权限+内容） | SRCOS 算 | 实例记录、审计事件、`tool list` / `/api/tools`，仅作审计线索 |

**边界**：

- **`digest` 不是版本控制，也不是签名。** 它只是“这次引用的目录当时是什么内容”的附带线索；
  SRCOS 不围绕它做 pin/快照/回滚。
- **包内不要放大文件。** 镜像 / conda 前缀走 `ro_mounts` 或 [`environment`](#541-环境挂载ro_mounts与数据-storage-的区别)；
  大文件让每次加载都要重算摘要。
- **构建缓存与版本控制元数据不参与摘要**（`__pycache__` / `node_modules` / `.git` / `.DS_Store` / `*.pyc`）。

---

## 3. `job.json` 规范

一个任务 = 投递目录里的一个 `job.json`（可选再加一个 `work.sh`）。**投递目录即队列**：
SRCOS 扫描它、发现任务，没有提交守护进程、没有消息中间件。

**谁能在哪写这个目录**（两条通道，能力不同）：

| 通道 | 谁用 | 能带每-run 脚本吗 | 授权/配额 |
|---|---|---|---|
| **文件系统**：目标 **task 工具**的 `data/ws/<user>/<tool>/jobs/`（沙箱内即该工具的 `$SRCOS_JOB_DIR`） | CLI、宿主机上有文件权限的应用 | ✅ `job.json.command` 或同目录 `work.sh` | 队列消费时校验 |
| **REST**：`POST /api/jobs`（`{"tool":…, "params":…}`） | 沙箱内的 UI（用 `$SRCOS_API` + 实例凭据，见 §5.4.2） | ❌ 只收 params/resources/outputs/tags/idempotencyKey | 立即校验（`execute.Submit`） |

> **重要：workspace 是 per `(用户, 工具)` 的。** 每个工具只能看到**自己**的 `/workspace`，
> 所以一个 `kind: service` 的 UI **不能**写 `$SRCOS_JOB_DIR` 去驱动**另一个** task 工具
> （那是它自己的队列位置，而且队列只扫 `kind: task` 的工具）。
> UI 要发起任务，用 **`POST /api/jobs`**（把 `tool` 指向那个 task 工具）；
> 要每次运行带自定义脚本，用**文件系统通道**（CLI `srcos job submit ... [work.sh]`，
> 或宿主机上有写权限的应用），或在那个 task 工具的 `command:`/`entry:` 里把逻辑做成参数化。

`work.sh` 的来源有两条路，SRCOS 按以下顺序决定（**Phase 1 实现已冻结此规则**）：

| 顺序 | 条件 | 执行什么 | cwd |
|---|---|---|---|
| 1 | `job.json` 显式给了 `command` | 该 `command` | `$SRCOS_JOB_ROOT` |
| 2 | 任务目录里有 `work.sh` | `bash work.sh` | `$SRCOS_JOB_ROOT` |
| 3 | 都没有 | `bash /tool/<tool.yaml 的 entry>` | `$SRCOS_JOB_ROOT` |

规则 2 是“提交方为本次运行提供 `work.sh`”的通道（**文件系统通道**：CLI 或宿主机上有写权限的应用；
沙箱内的 UI 走 REST，见上表）；规则 3 是“直接用工具包里的入口”。
两者都以任务目录为 cwd，所以脚本可以引用同目录的兄弟文件而不写绝对路径。

```json
{
  "schemaVersion": 1,
  "name": "cellranger count S001",
  "command": ["bash", "work.sh"],
  "params": {
    "sample_id": "S001",
    "fastq_dir": "/workspace/raw/S001",
    "ref": "/data/share/ref/GRCh38"
  },
  "resources": { "cpu": 8, "memory": "32Gi", "walltime": "4:00:00" },
  "outputs": ["/workspace/out/S001"],
  "tags": { "sample": "S001", "step": "count" },
  "doneWhen": null
}
```

| 字段 | 必需 | 说明 |
|---|---|---|
| `schemaVersion` | ✅ | 当前 `1` |
| `name` | ✅ | 任务展示名，≤200 字 |
| `command` | — | 默认 `["bash", "work.sh"]`。**不要用 `sh -c` 包字符串** |
| `params` | — | 键必须匹配 `interface.inputs[].name`；SRCOS 会**校验**并拒绝未声明的键 |
| `resources` | — | 覆盖 `tool.yaml` 的默认值，**只能降不能升**（超出 `Grant` 配额直接拒绝） |
| `outputs` | — | 沙箱绝对路径列表，与 `interface.outputs` **按位置对应**；省略时平台补默认值 `/workspace/out/<name>`（ADR-032） |
| `tags` | — | 键值对，用于任务列表筛选（如按 sample） |
| `doneWhen` | — | 覆盖 `tool.yaml` 的完成判定（§7.3） |

`outputs` 是**字面沙箱路径**，不支持 `${SRCOS_TASK_ID}` 之类的模板。它必须落在
实例可写的挂载上（`/workspace`、虚拟 home、`/flow` 或 `rw` storage），否则在启动前被拒绝。
工具声明了 `interface.outputs` 时，显式列表必须**每个声明输出恰好一条路径**（数量不等拒绝）；
不写则平台补默认值。需要"每任务一个产物子目录"时，在脚本里用
`"${SRCOS_OUTPUT_OUTS}/${SRCOS_TASK_ID}"` 做子目录，幂等标记按任务区分 —— 见 §4.2.1。

**不提供的字段（有意为之）**：

- ❌ `mounts` —— 挂载由 `tool.yaml` 的 `requires_storages` + `ro_mounts` 决定，**工具不能临时加挂**（安全边界）
- ❌ `image` / `sandbox` / `backend` —— 执行环境由 `tool.yaml` 决定，不允许任务级覆盖
- ❌ `env` —— 不允许任务级注入环境变量（避免绕过配额或注入敏感信息）

### 3.1 CLI 等价通道

```bash
srcos job submit \
  -n "cellranger count S001" \
  --cpu 8 --mem 32G --time 4:00:00 \
  --param sample_id=S001 \
  --param fastq_dir=/workspace/raw/S001 \
  --tag sample=S001 \
  --output /workspace/out/S001 \
  work.sh
```

CLI 内部等价于往 `$SRCOS_JOB_DIR/<job-name>/` 写同一份 `job.json`，两者可混用。

---

## 4. 启动方式：`command:` 或 `entry:`，以及六条硬规范

**`command:`（声明式 argv，推荐）**

- argv **直接 exec，不经 shell**：不做引号/展开处理，也就没有注入面。
- `${NAME}` 只引用 SRCOS 为这个 `kind` 注入的变量（见 §4.1）；引用其它名字、或写错
  `${` 括号，**注册期就报错**（错误在注册时而不是运行时露出来）。
- 与 §4.1 的环境同源：展开值就是环境里的值。
- **服务类必读**：端口是 `${SRCOS_PORT}`（端口池分配的），命令必须监听它、绑 `127.0.0.1`；
  当开发现在本单元自己的根路径（SRCOS 转发前会剥掉 `/proxy/<用户>/<工具 id>` 前缀，
  所以应用**不需要** base-path 配置——Shiny 这类从 `location.pathname` 推导 base 的天然可用）。

**`entry:`（脚本逃生口）**

需要循环、条件、多个进程、或自己决定解释器时用它；SRCOS 以 `bash <包根>/<entry 相对 manifest 目录解析后的路径>` 运行它（组件里写 `entry: work.sh`、包根是 `..` 时，实际是 `/tool/task/work.sh`）。
两者**恰好给一个**，都给或都不给都拒绝注册。

**优先级**（谁覆盖谁）：

1. `job.json` 的 `command`（提交期显式 argv，最高）
2. job 目录里的 `work.sh`（task 的提交期脚本）
3. 工具的 `command:`
4. 工具的 `entry:`

**六条硬规范**（对 `command:` 与 `entry:` 同样适用）：

| # | 规则 | 为什么 |
|---|---|---|
| 1 | **幂等** —— 先查输出或 `.sign` 是否存在，存在则直接退出 0 | 失败任务可经 `flow retry` / `job run --force` / rerun 重跑（队列本身**不自动重试**）；非幂等会重复计算或损坏产物 |
| 2 | **参数化** —— 所有可变值从 `$SRCOS_PARAM_*` 或 `$1` 取，**不硬编码路径** | 同一份 `work.sh` 要在不同用户、不同集群、不同 storage 下复用 |
| 3 | **只写 `/workspace`**（和 `/home/<user>`） | 沙箱只挂载这两个可写路径；写别处会失败或污染环境 |
| 4 | **退出码即状态** —— `0` 成功，非 `0` 失败 | SRCOS 据此判定重试或标记失败 |
| 5 | **日志走 stdout/stderr** | SRCOS 自动收集并支持断线重看；不要自己写日志文件（写了也行，但 stdout 是规范） |
| 6 | **必须同步阻塞到所有实际工作完成** | 否则 SRCOS 看到"退出码 0"就立刻标记成功，而真正的工作还在跑（§7） |

**日志的保留与上限**：任务日志每次启动**截断**（一次运行一份日志）；服务日志**append、跨重启保留**
（便于回看上次为什么没起来）。服务日志超过 **64 MiB** 时，下次启动先 rename 成 `<log>.1` 再开新文件
（只留上一代）；运行期不轮转（rename 会让 systemd 的 fd 继续写旧文件），`srcos doctor` 对超限的
运行中服务告警。

**额外约束**：

- **不要后台化**（`&`、`nohup`、`disown`）—— 与第 6 条冲突
- **不要 `cd` 到 `/workspace` 之外**
- **不要依赖网络出站**（除非集群允许；HPC 计算节点常无外网）
- **临时文件放 `$TMPDIR` 或 `/tmp`**（沙箱内是 tmpfs），**大文件放 `/workspace`**

### 4.1 注入的环境变量

| 变量 | 沙箱内值 | 说明 |
|---|---|---|
| `SRCOS_WORKSPACE` | `/workspace` | 本工具的专属可写目录（跨任务持久） |
| `SRCOS_HOME` | `/home/<user>` | **虚拟 home**（跨工具持久，见 §8） |
| `HOME` | 同 `SRCOS_HOME` | 让 `.cache` / `.condarc` / `.config` 自动落进虚拟 home |
| `SRCOS_JOB_DIR` | `/workspace/jobs` | 任务提交扫描根（工具 UI 往这里写） |
| `SRCOS_JOB_ROOT` | `/workspace/jobs/<job-name>` | 本次任务目录，**也是 `work.sh` 的 cwd** |
| `SRCOS_USER` | 如 `alice` | SRCOS 注册用户名 |
| `SRCOS_TOOL` | 如 `cellranger` | 工具 id |
| `SRCOS_TASK_ID` | 如 `t-01J8…` | 本次任务 id |
| `SRCOS_TOOL_VERSION` | 如 `1.2.3` | 工具版本（可选标签），便于脚本记录到产物里 |
| `SRCOS_TOOL_DIR` | `/tool`（降级模式为宿主包根） | **工具包根**；UI 与重计算脚本用它解析共享相对路径 |
| `SRCOS_INSTANCE_ID` | 如 `alice-web-svc` | 服务实例 id（service 注入，task 不注入） |
| `SRCOS_API` | 如 `http://127.0.0.1:30152/api` | **SRCOS 自己的 REST 基址**，供工具 UI / 托管 agent 回调平台；**本机无已知网关时不注入**（工具应能区分「没网关」与「调用失败」） |
| `SRCOS_AGENT_TOKEN_FILE` | `/run/srcos/agent-token`（降级模式为宿主路径） | 本实例的托管 agent 凭据文件；仅 `agent:` 服务注入，内容不是秘密本身 |
| `SRCOS_PARAM_<NAME>` | 参数值 | `name` 大写、`-`→`_`。如 `sample_id` → `SRCOS_PARAM_SAMPLE_ID` |
| `SRCOS_OUTPUT_<NAME>` | 该输出的有效路径 | 每个 `interface.outputs` 一个（ADR-032）：显式声明优先，否则默认 `/workspace/out/<name>`；流程里是 `/flow/.../<name>`。降级模式为宿主路径 |
| `TMPDIR` | `/tmp` | 沙箱内 tmpfs |
| `PATH` | 见下 | 含 `/opt/srcos/bin`，供工具自带的二进制 |

**两条容易踩的规则**：

1. **宿主环境不会被继承。** SRCOS 用 `--clearenv` 清空后只注入上表的内容——SRCOS 自己的进程环境
   可能含密钥，且工具不应该依赖它没有声明的环境。所以 `PATH`、`LANG`、`LD_LIBRARY_PATH`
   之类**都要显式声明**（`PATH` 由平台给，其余用 `env:` 或 `ro_mounts`）。

   > 注：`env:` 里**不得**出现 `HOME` 或 `SRCOS_*`（平台契约，注册期直接拒绝）。工具声明的条目
   > 会**追加在最后**，所以同名键以工具的值为准。

2. **托管 agent 的凭据**（ADR-025）：工具声明 `agent: { mcp: [read] }` 后，SRCOS 在实例启动时
   签发一枚**只读**实例凭据到宿主 `data/instance-credentials/<instance-id>/agent-token`（0600），
   只读 bind 到该实例的 `$SRCOS_AGENT_TOKEN_FILE`，实例停止时撤销。
   用它调 `$SRCOS_API` 的只读端点——这类调用在审计里记为「这个实例做的」。
2. **工具自带的二进制放在 `/opt/srcos/bin`。** 它是沙箱 `PATH` 的第一项。
   不要挂到 `/usr/local/bin`、`/usr/bin` 之类的位置——那些目录（`/usr` `/bin` `/sbin` `/lib*`）
   是**只读绑定**的，bubblewrap 无法在其中创建挂载点，会报
   `Can't create file at ...: Read-only file system`。SRCOS 会在注册/运行前直接拒绝这种配置。

3. **`sandbox: none` 时上表的路径值是宿主路径**，不是 `/workspace` 这种契约路径
   —— 没有 mount namespace，那些路径在真实文件系统上并不存在。`PATH` 也沿用宿主的。
   **这正是不许硬编码路径的原因**：只用 `$SRCOS_*` 的 `work.sh` 在两种模式下都能跑。

**参数默认值**：`interface.inputs[].default` 由 SRCOS 填充进 `$SRCOS_PARAM_*`。
参数留空（空字符串）视为"用默认值"，不会把默认值覆盖成空。

参数同时以 `params.json` 落在 `$SRCOS_JOB_ROOT/params.json`（供不便读环境变量的场景）。

### 4.2 `work.sh` 模板

```bash
#!/usr/bin/env bash
set -euo pipefail

# ── 1. 取参数（规范 #2）──────────────────────────────────
SAMPLE_ID="${SRCOS_PARAM_SAMPLE_ID:?sample_id is required}"
FASTQ_DIR="${SRCOS_PARAM_FASTQ_DIR:?fastq_dir is required}"
REF="${SRCOS_PARAM_REF:?ref is required}"

OUT="${SRCOS_OUTPUT_OUTS:?SRCOS_OUTPUT_OUTS not injected — 声明了 outputs 的工具必有此变量}"
SIGN="${OUT}/.sign.${SRCOS_TASK_ID:-manual}"

# ── 2. 幂等检查（规范 #1）────────────────────────────────
if [[ -f "${SIGN}" ]]; then
  echo "[skip] ${SAMPLE_ID} already done"
  exit 0
fi

mkdir -p "${OUT}"

# ── 3. 干活，日志走 stdout（规范 #5）──────────────────────
echo "[run] cellranger count ${SAMPLE_ID}"
cellranger count \
  --id="${SAMPLE_ID}" \
  --transcriptome="${REF}" \
  --fastqs="${FASTQ_DIR}" \
  --localcores=8 \
  --localmem=32
# 注：平台不注入 SRCOS_CPU / SRCOS_MEM_GB。并行度要么与 resources 声明一致地写死，
# 要么做成 interface.inputs 参数（$SRCOS_PARAM_*）由提交方控制。

# ── 4. 只写 /workspace（规范 #3）─────────────────────────
mv "${SAMPLE_ID}"/* "${OUT}/"
rmdir "${SAMPLE_ID}"

# ── 5. 打完成标记（规范 #1 的另一半）─────────────────────
touch "${SIGN}"
echo "[done] ${SAMPLE_ID}"
```

### 4.2.1 幂等标记的粒度：按**任务**，不按**工具**

这是实现时踩到的第一个真坑：如果 `.sign` 放在**工具级**位置（例如
`/workspace/out/.sign`），那么第二次带**不同参数**的任务会被上一次的标记误判为"已完成"
而直接跳过 —— 静默地什么都没做，却报告成功。

**幂等的单位是「一次任务」**：

```bash
# ✅ 正确：产物目录来自平台契约（ADR-032），标记按任务区分
OUT="${SRCOS_OUTPUT_OUTS}"
SIGN="${OUT}/.sign.${SRCOS_TASK_ID:-manual}"

# ❌ 错误：工具级标记 —— 不同参数的任务会互相误判
# OUT="${SRCOS_OUTPUT_OUTS}"
# SIGN="${OUT}/.sign"
```

同一个任务重跑会命中自己的标记（正确跳过）；新任务则有自己的标记。
注意 `SRCOS_TASK_ID` 在**同一次任务**下是稳定的（等于任务目录名），所以重跑语义正确。
流程里每个样本有自己的输出目录，标记天然不互踩。

### 4.3 样本级并行归工具自己

`work.sh` **可以在内部并行处理 N 个样本**，SRCOS 不感知也不干预：

```bash
# 用 ata（本地并行执行器）
ata -t 5 -i samples.cmds

# 或退化方案
xargs -P 5 -I{} bash -c 'process {}' < samples.txt
```

**但资源声明必须是聚合需求**：如果 5 个样本各要 4 核，节点要声明 `cpu: 20`。
SRCOS 只保证"给了你一个 20 核 / 40Gi 的沙箱"，内部怎么切分是工具的事。

---

## 5. 存储与路径（Storage）

### 5.1 概念

| 概念 | 谁声明 | 作用 |
|---|---|---|
| **storage** | 管理端在 `config/storages.yaml` 声明一次 | 一个可访问的数据根（集群共享盘、项目目录、云路径） |
| **`requires_storages`** | 工具在 `tool.yaml` 声明需求 | 让 SRCOS 在实例化时把 storage 挂进沙箱 |
| **`type: path` 参数** | 工具在 `interface.inputs` 声明 | 让用户在**已挂载的 storage** 里选一个路径 |

**闭环**：`path` 参数可选范围 = 已挂载的 storage = 工具声明的需求。三者始终一致。

### 5.2 用法

```yaml
# tool.yaml
requires_storages: [cluster-share]

interface:
  inputs:
    - name: ref
      type: path
      from: cluster-share          # 必须是 requires_storages 的子集
      select: directory
      required: true
      default: /data/share/ref/GRCh38
```

```bash
# work.sh 里直接用沙箱路径
REF="${SRCOS_PARAM_REF}"           # 如 /data/share/ref/GRCh38
cellranger count --transcriptome="${REF}" ...
```

### 5.3 路径的表述空间

**`/api/paths` 与参数值一律用沙箱路径**（工具在沙箱里直接可用）。
SRCOS 内部用 `Jail` 双向映射到宿主真实路径，**工具不需要知道宿主路径**。

### 5.4 storage 声明的硬要求（重要）
1. **`host_root` 必须是 bind 的最小粒度的路径。**
   bwrap 的 userns 会把未映射的 gid 折叠成 `65534`，而沙箱进程本身就在 `65534` 组里，
   因此**宿主的 `group` 权限位在沙箱内等于公开可读**。
   把 `host_root` 写成 `/share` 就等于把 `/share` 下**所有 group-readable 内容**
   （含其他项目组的 `drwxrwx---` 目录）都交给了沙箱，与 `Jail` 的子路径限制无关。
   → **粒度就是数据可见范围。需要多个目录就声明多个 storage。**
2. **`host_root` 必须对 SRCOS 的 OS 用户可达。** bind 不改变权限，只让路径可见；
   宿主不可读的内容，沙箱内也读不到（而 SRCOS 也无法预览）。
   若目标是组独占目录（`drwxrwx--- group`），推荐用 ACL 而非改组：

   ```bash
   sudo setfacl -R -m u:<SRCOS 的 OS 用户>:r-x /share/projectA
   ```
   （已实测有效；比 `chmod o+rx` 安全，比改组简单。）
3. `mode: ro` 的 storage 在沙箱内同时是 `ro` 挂载，工具无法写入。
4. **声明了 storage 就必须用 `sandbox: bwrap`。** storage 是 bind mount，只存在于 mount
   namespace 里；`sandbox: none` 下沙箱路径（如 `/data/ref`）在宿主上根本不存在，工具会以
   `no such file` 失败 —— 指向错误的问题。注册期直接拒绝这个组合（§9）。

### 5.4.1 环境挂载（`ro_mounts`）与数据 storage 的区别

`ro_mounts` 是**环境**，`requires_storages` 是**数据**，两者不要混用（AGENTS.md）：

| | `ro_mounts` | `requires_storages` |
|---|---|---|
| 写在哪 | 工具包的 `tool.yaml` | 管理端的 `storages.yaml` |
| 谁声明宿主路径 | 工具作者 | 管理员 |
| 典型内容 | conda 环境、`module` 树、`.sif`、工具自带二进制 | 共享参考数据、项目目录 |
| 用户可选吗 | 不可选 | `type: path` 参数从中选择 |
| 粒度 | 允许较粗（不含用户数据） | **必须最小粒度**（§5.4 第 1 条） |

`ro_mounts[].sandbox_path` **不能落在系统只读目录内**（`/usr` `/bin` `/sbin` `/lib*` 及
`/etc` 下的白名单文件），否则 bubblewrap 无法创建挂载点。工具自带二进制请用
`/opt/srcos/bin/<name>`（沙箱 `PATH` 第一项）。

**推荐用 `environment:` 而不是手写 `ro_mounts` + `env:`。** 宿主路径是**管理端的事实**，不是
工具的属性；写进工具包就意味着换一台机器要改工具包（包变成这台机器的副本）。两者同构：

| | `requires_storages`（数据） | `environment`（环境） |
|---|---|---|
| 声明处 | 管理端 `storages.yaml` | 管理端 `config/environments.yaml` |
| 工具侧 | `requires_storages: [id]` | `environment: id` |
| 挂载 | `host_root` → `sandbox_path`（可不同） | `root` → **同一路径**（解释器内部用绝对路径） |
| 环境变量 | — | 环境的 `env:` 插在平台默认与工具 `env:` 之间 |
| 声明校验 | `tool validate` 拒绝未声明的 id（声明层，机器无关）；网关启动 warning；实例启动 `ForTool` 硬失败 | `tool validate` 拒绝未声明的 id；实例启动硬失败 |
| 宿主不可达时 | 警告（不阻断）+ 启动硬失败 | 警告（不阻断）+ 启动硬失败 |

`ro_mounts` + `env:` 仍保留为**逃生口**（单机、临时、工具自带二进制）。
完整示例与三条硬要求见 [`config/environments.example.yaml`](../config/environments.example.yaml)。

### 5.4.2 HTTP 面（工具 UI 与 agent 共用）

平台把工具契约和路径浏览暴露成三个只读 GET 与一个提交 POST。工具自建 UI 直接调它们即可，
不需要懂 SRCOS 的内部结构：

| 方法 | 路径 | 作用 |
|---|---|---|
| `GET` | `/api/tools` | 当前用户可见的工具目录 |
| `GET` | `/api/tools/<id>` | **机器可读的 `interface`** + 该工具可选的 storages |
| `GET` | `/api/paths?tool=&input=&path=&select=&limit=&storage=` | 列目录（沙箱路径空间） |
| `POST` | `/api/jobs` | 提交任务（写 `job.json` 到投递目录；网关的任务队列会自动执行一次） |
| `GET` | `/api/jobs?tool=&kind=` | 本用户的实例列表（含 service 的 endpoint/route） |
| `GET` | `/api/jobs/<id>` | 一个实例的状态 JSON（UI 轮询的权威来源；`links` 给出日志/产物/取消） |
| `GET` | `/api/jobs/<id>/logs` | 日志尾部；`?follow=1` 为 SSE |
| `GET` | `/api/jobs/<id>/artifacts` | 该任务声明的产物清单（含 `srcos://` 地址） |
| `POST` | `/api/jobs/<id>/cancel` | 停掉一个实例（幂等） |
| `POST` | `/api/flows/<id>/run` | 用 CSV 样本表展开并启动一个流程 |

> 工具自带页面与这些接口的完整交接协议（身份、幂等键、状态机、错误分类）见
> [`tool-ui-spec.md`](tool-ui-spec.md)。

**`/api/paths` 的安全约束（ADR-020 在 API 边缘的执行）**：可浏览的 storage 由
`tool` + `input` **推导**，不接受调用方自由指定。`storage=` 只能在**该 input 声明的**
`from` 列表内切换根，否则 403。所以「UI 能选到的」永远不可能超过「沙箱挂载的」。

`select` 缺省取自 input 的 `select`/`type`，因此 `select: directory` 的参数在 UI 里
根本看不到文件。`/api/paths?select=` 只影响**列举视图**（例如让预览看到文件），
不改变提交契约；**UI 不是安全边界**：`POST /api/jobs`、`srcos_start_service`、MCP
和 CLI 都会在写入路径调用 `runtime.ValidatePathParams`，再次检查：
- 带 `from` 的值必须落在其中一个声明的 storage 内（`storage.Resolve`，含 symlink 校验）；
- `file`/`directory`（及声明了 `select` 的 `path`）必须与文件系统实际类型一致；
- `files` 中的文件必须存在于选中的目录里。
因此“UI 能选到的”与“提交能通过的”一致；不能靠改 `select` 或直接调 API 绕开。
`files` 只能是目录内的纯文件名（注册期拒绝 `/`、`\`、`..`）。

## 5.5 工具 UI 怎么接

| 工具 UI 是什么 | 怎么接 |
|---|---|
| 用 SRCOS 自动生成的表单 | 什么都不做 —— 访问 `/tools/<id>` 或从 `/tools` 进入；`type: path` 自动渲染成路径选择器 |
| 自建 shiny / python / R 页面 | 一行 `<script src="/assets/srcos-path-picker.js">` + 一个 `<srcos-path-picker tool="<工具>" input="<参数名>" name="<参数名>">`，或直接调 `GET /api/paths?tool=…&input=…&path=…` |

**只读参考数据强制 `mode: ro`**；`rw` 的 storage 有配额，不要往共享盘写大中间文件（写 `/workspace`）。

---

## 6. `backend` 选择

| 工具内部 executor | 应声明的 `backend` | `work.sh` 跑在 | 资源请求 | 同步阻塞 |
|---|---|---|---|---|
| `local`（ata / xargs 并行） | **`sge`** | 计算节点 | `-pe smp N`（N = 聚合核数） | 是（前台） |
| `qsubsge`（annotask 提交） | **`local`** | 登录节点（提交器） | 1 核 / 少量内存 | **否** → 必须用 `doneWhen`（§7.3） |
| 无并行单命令 | 任意 | 任意 | 单样本需求 | 是 |

> ⚠️ **非法组合**：`internal.executor: qsubsge` + `backend: sge`。
> 大多数 SGE 站点**禁止计算节点上嵌套 `qsub`**，所以"用 annotask 投递"的工具**必须**在登录节点当提交器。
> 注册时会交叉校验并直接报错。

### 6.1 `backend: external` —— 转发一个已经跑着的后端

有些需求不是「给我起一个」，而是「这个服务已经在跑，给我一条受管、可授权的路径」：

```yaml
kind: service
backend: external
external: {host: 127.0.0.1, port: 3838}   # 目标后端（已经存在）
ingress: {healthcheck: {path: "/"}}
# 不需要 command/entry/environment/resources/lifecycle
```

SRCOS **只发布路由**，不启动、不停止、不回收：

- `command` / `entry` / `environment` / `requires_storages` / `agent` 在这里是**死配置**，
  注册期直接拒绝（没有人会去跑它们）；`lifecycle` 也不需要（生命周期不归 SRCOS 管）
- **`svc stop` 只撤路由 + 把记录标 `stopped`**，进程继续跑 —— SRCOS 不杀不是它起的进程
- **空闲回收不适用**（`idle_ttl`/`max_lifetime` 描述的是平台拥有的生命周期）
- 健康检查仍然做：探不到就启动失败（后端不在就是不在）
- 审计里记一条 `instance.forwarded`（带 endpoint）

**为什么它比静态卡片好**：同一条转发管线、同一个 `Grant` 授权模型、同一个审计流、同一个目录。
卡片仍然可用（用户可自助添加），但新东西应当写成工具。

**`external.host` 目前必须是回环**（`127.0.0.1` / `::1` / `localhost`）：路由表只收回环端点
（记录是本地进程可改的文件，回环限制是一道兵防线）。要转发**另一个主机**上的后端，
今天用静态卡片，或在前面放一个 `ssh -L` 转发器。

### 6.2 backend × 能力矩阵

同一个 `interface` 在不同 backend 上能强制的能力不同。`local(降级)` 指没有 user systemd
（plain child，ADR-014）；`external` 只转发，不拥有进程。

| 能力 | `local`(systemd) | `local`(降级) | `sge` | `external` |
|---|---|---|---|---|
| `lifecycle.restart`（崩溃重启） | ✓ systemd `Restart=` | ✗ 无 unit 可重启 | ✗ 调度器拥有 | ✗ 不是 SRCOS 的进程 |
| `lifecycle.max_lifetime` | ✓ reaper | ✓ reaper | ✓ reaper | ✗ |
| `lifecycle.idle_ttl`（空闲回收） | ✓ | ✓ | ✗ 改由 `h_rt`（ADR-015） | ✗ |
| 租约续期（`qalter h_rt`） | ✗ | ✗ | ✓ | ✗ |
| `resources.walltime`（task） | ✓ `RuntimeMaxSec` | ✓ watchdog | ✓ `h_rt` | ✗ 无 unit |
| `resources.gpu` | ✗ 未实现本地 | ✗ | ✓ `-l gpu=N` | ✗ |
| `requires_storages` / agent 凭据 | ✓（bwrap 挂载） | ✓（宿主路径） | ✓（同挂载表） | ✗ 注册期拒绝 |
| ingress 探活 | ✓ | ✓ | ✓ | ✓ |

> 降级模式是调试路径：没有命名空间隔离（`sandbox: none`）也没有 systemd unit，
> 资源上限靠 RLIMIT/watchdog，隔离靠 `Jail` 路径校验。生产推荐 user systemd + bwrap。

---

## 7. 完成判定

### 7.1 默认路径（推荐）

`work.sh` **同步阻塞到所有实际工作完成**，然后 `exit 0`。SRCOS 看到退出码 `0` 即标记成功。

### 7.2 为什么这条必须是硬规范

如果 `work.sh` 里是 `annotask qsubsge ...`（**提交器**），它会投递完立刻退出 `0`，
而 5 个样本的子作业还在跑 —— SRCOS 会**误判成功**。这是本文档里最容易踩的坑。

### 7.3 逃生口：`doneWhen` 探针

确实无法阻塞时（例如必须在登录节点投递后立刻释放），声明探针：

```yaml
completion:
  doneWhen: { type: file_exists, path: "/workspace/out/S001/_SUCCESS" }
  doneWhenTimeout: "12:00:00"
```

| `doneWhen.type` | 含义 |
|---|---|
| `file_exists` | `path` 存在即完成 |
| `dir_nonempty` | `path` 是非空目录即完成 |
| `exit_code` | 仅看退出码（等价于默认路径） |

语义：`work.sh` 退出码 `0` 只表示**投递成功**；SRCOS 进入 `submitted` 中间态并轮询探针，
探针满足才标记成功，超过 `doneWhenTimeout` 标记失败。

**要求**：完成标记必须在**所有子作业结束后**才出现（如 annotask 的 `.sign`）。

---

## 8. 沙箱内的文件系统视图

> **重要前提**：启动 `srcos serve` 的 **OS 用户** 与 SRCOS 的**注册用户**是两个概念。
> 注册用户没有系统账号、没有真实 home，其运行时视图完全由 SRCOS 构造。

| 沙箱内路径 | 内容 | 模式 | 来源 |
|---|---|---|---|
| `/workspace` | 本工具专属目录（跨任务持久） | rw | **内建** |
| `/home/<user>` | 虚拟 home（跨工具持久） | rw | **内建** |
| `/flow` | 本用户的流程运行目录（`runs/<run>/nodes/...`） | rw | **内建**（每用户一个） |
| `/tmp` | tmpfs（任务结束即丢） | rw | **内建** |
| `/opt/conda`、`/ref/GRCh38`… | `ro_mounts` 声明 | ro | **环境挂载** |
| `/data/share`、`/data/project`… | `requires_storages` 对应 | ro/rw | **数据 storage** |

**推论**：

- `$HOME` 是**虚拟 home**，所以 `.cache` / `.condarc` / `.config` / `.jupyter` 天然隔离
  —— 不会污染 OS 用户的真实 home，也不会在并发实例间互踩
- **不要指望系统用户目录**：`/home/seqyuan` 之类的真实路径在沙箱里**不存在**
- **临时文件优先放 `$TMPDIR`**（快且自动清理），大文件放 `/workspace`

**已知限制**：所有实例以同一个 OS 用户身份运行，隔离靠 mount namespace + 路径校验，**不靠 Unix UID**。
SRCOS 保证"每个实例只挂自己的 workspace + 自己声明的 storage，绝不挂父目录"；
但工具**不要试图猜测或访问其他实例的路径** —— 即使某些情况下能够到，那也是 bug 不是特性。

**网络**：`network: none`（`bwrap` 的 task 默认）给单元一个独立的 network namespace，
任务不能访问宿主 loopback、不能自己监听对外端口、也不能出网；需要下载/访问数据库的任务
显式写 `network: host`。`kind: service` 目前必须 `network: host`（gateway 要通过 loopback
探活与代理），因此同一 OS 用户的不同 service 之间仍可经 `127.0.0.1` 互访——这是已知限制，
不是 `network: none` 能解决的问题（需要 Unix-socket ingress 或每服务独立 netns）。

---

## 9. 校验规则（注册时会拒绝的配置）

| 规则 | 违反后果 |
|---|---|
| `tool.yaml` 出现**未知字段**（含已被移除的 `grants:`）或**拼错键名**（如 `maxLifetime`） | 拒绝注册（严格解码；不静默忽略） |
| `id` 全局唯一且合法 | 拒绝注册 |
| `version` 可选；只作为人类标签，不参与调度 | — |
| `root` 为绝对路径、不是 manifest 目录的祖先，或解析后不在 tools 目录下 | 拒绝注册/发现（包根逃逸） |
| `entry` 为绝对路径，或解析后逃逸包根 | 拒绝注册 |
| `command` 与 `entry` **恰好给一个**（都给/都不给都不行） | 拒绝注册 |
| `command[0]` 非空；`${...}` 只能引用 SRCOS 给这个 `kind` 注入的变量，括号必须闭合 | 拒绝注册（错在注册时，不是运行时） |
| `environment` 必须是 `config/environments.yaml` 里已声明的 id | 拒绝注册（机器无关，所以 CI 能拦） |
| `environment` 的 `root` 在本机不可读 / `provides` 缺失 | **警告**（不阻断）；启动实例时硬失败 |
| `kind: service` 必须有 `ingress` + `lifecycle`（`port` 可选；`backend: external` 免 `lifecycle`，它不归 SRCOS 管） | 拒绝注册 |
| `kind: service` 不得声明 `completion` / `interface.outputs` / `internal` —— 服务没有退出码可判、没有产物清单、没有样本级 fan-out（结果写 `/workspace` 后浏览） | 拒绝注册（静默无效的配置不接受） |
| `kind: task` 不能有 `ingress` / `lifecycle`，必须有 `resources.walltime` | 拒绝注册 |
| `ingress.backend_path` 必须绝对；`ingress.port` ≥ 0；`ingress.bwlimit` ≥ 0 | 拒绝注册 |
| `backend: external` 必须有 `external: {host, port}`，且 host 为回环、port 在范围内 | 拒绝注册 |
| `backend: external` 不得声明 `command`/`entry`/`environment`/`requires_storages`/`agent`/`resources`/`workspace`/`home`/`lifecycle` | 拒绝注册（跑了也没人用；被转发后端的资源与寿命归它自己） |
| `external` 只能配 `backend: external` | 拒绝注册 |
| `sandbox: apptainer` 必须有 `image` | 拒绝注册 |
| `sandbox: none` 不能有 `requires_storages` —— 声明的 storage 要 bind 进 mount namespace，而 `none` 不建 namespace | 拒绝注册 |
| `storages.host_root` / `ro_mounts.host` / `sandbox_path` 为 `/` | 拒绝注册/加载（bind 父目录 = 交出整个宿主；必须声明最小必要路径） |
| `network` 只能是 `host` / `none`；`network: none` 必须配 `bwrap`/`apptainer`（`sandbox: none` 无法强制） | 拒绝注册 |
| `kind: service` 不能 `network: none`（ingress 走 loopback；Unix-socket ingress 尚未实现） | 拒绝注册 |
| `agent` 只对 `kind: service` 合法（托管 agent 是长驻单元） | 拒绝注册 |
| `agent.mcp` 必须含 `read`/`submit` 至少一个；`agent.tools` 需同时含 `submit` | 拒绝注册 |
| `internal.executor: qsubsge` + `backend: sge` | 拒绝注册（§6） |
| `type: path` 必须有 `from` | 拒绝注册 |
| `interface.inputs[].files` 含路径分隔符 / `..` / 绝对路径 | 拒绝注册 |
| 提交的 `type: file/directory/path` 值落在 `from` 声明的 storage 之外，或实际类型不符 | 拒绝提交（`runtime.ValidatePathParams`） |
| `job.outputs` 落在只读挂载（如 `/tool`）或未挂载路径（如 `/etc`） | 拒绝运行（`runtime.ValidateOutputMounts`） |
| `from` 必须是 `requires_storages` 的子集 | 拒绝注册 |
| `requires_storages` 的 id 必须已在 `storages.yaml` 声明 | `tool validate` 拒绝（声明层，机器无关）；网关启动 warning；实例启动 `ForTool` 硬失败 |
| `type: enum` 必须有 `values` | 拒绝注册 |
| `interface` 的 `name` 在同一工具内唯一 | 拒绝注册 |
| `outputs[].type` 只能是 `file` / `directory`；`provides` 只能用于 directory | 拒绝注册 |
| `job.json.params` 含未声明的键 | 拒绝提交 |
| `job.json.resources` 超过 `Grant` 配额 | 拒绝提交 |
| `interface.inputs[].default` 不满足自己的 `type` / `min` / `max` / `values` | 拒绝注册 |
| `ro_mounts[].sandbox_path` 落在系统只读目录内（`/usr` `/bin` `/sbin` `/lib*`、`/etc` 白名单） | 拒绝运行（bubblewrap 无法在其中创建挂载点） |
| `MountSpec` 中出现嵌套/重叠的沙箱路径 | 拒绝运行（bind 父目录 = 交出父目录下所有 group-readable 内容） |
| `workspace.init_from` / `home.init_from` 指向不存在的目录 | 拒绝运行 |

---

## 10. 完整示例：`hello-fanout`

一个最小可跑的 `task` 工具，演示六条规范、样本级并行、`.sign` 幂等、产物声明。

```
srcos-tools/hello-fanout/
├── tool.yaml
├── work.sh
├── samples.txt
└── workspace-template/
    └── README.md
```

**`tool.yaml`**

```yaml
schemaVersion: 1
id: hello-fanout
version: 0.1.0
name: "Hello Fanout"
description: "最小示例：把 N 个样本各写一个文件，演示样本级并行与幂等"

kind: task
backend: sge                  # 内部用 local 并行（ata / xargs），所以投到计算节点
sandbox: bwrap
network: none                 # 任务不需要出网；bwrap 的默认值（需要网络写 host）
entry: work.sh

interface:
  inputs:
    - name: samples
      type: string
      label: "样本列表（逗号分隔）"
      required: true
      default: "S001,S002,S003,S004,S005"
    - name: parallel
      type: int
      label: "并行度"
      default: 5
      min: 1
      max: 20
  outputs:
    - name: outs
      type: directory
      label: "输出目录"
      provides: [S001.txt, S002.txt, S003.txt, S004.txt, S005.txt]

resources:
  cpu: 5                      # 聚合需求：5 个样本 × 1 核
  memory: "5Gi"
  walltime: "0:10:00"

internal:
  executor: local
  parallelism: 5

workspace:
  init_from: workspace-template/
```

**`work.sh`**

```bash
#!/usr/bin/env bash
set -euo pipefail

SAMPLES="${SRCOS_PARAM_SAMPLES:?samples is required}"
PARALLEL="${SRCOS_PARAM_PARALLEL:-5}"

OUT="${SRCOS_WORKSPACE}/out"
SIGN="${OUT}/.sign"
mkdir -p "${OUT}"

# 幂等：已完成则直接退出（规范 #1）
if [[ -f "${SIGN}" ]]; then
  echo "[skip] already done"
  exit 0
fi

# 生成任务清单
CMDS="$(mktemp)"
IFS=',' read -ra arr <<< "${SAMPLES}"
for s in "${arr[@]}"; do
  printf 'printf "hello %%s\\n" %q > %q\n' "${s}" "${OUT}/${s}.txt"
done > "${CMDS}"

# 样本级并行：优先用 ata，退化用 xargs（规范 #2 允许退化）
if command -v ata >/dev/null 2>&1; then
  echo "[run] ata -t ${PARALLEL}"
  ata -t "${PARALLEL}" -i "${CMDS}"
else
  echo "[run] xargs -P ${PARALLEL} (ata not found)"
  xargs -P "${PARALLEL}" -I{} bash -c '{}' < "${CMDS}"
fi
rm -f "${CMDS}"

# 完成标记：所有样本结束后才出现（规范 #1 的另一半）
touch "${SIGN}"
echo "[done] ${#arr[@]} samples → ${OUT}"
```

**触发方式**

```bash
# 方式一：CLI（等价于写 job.json）
srcos job submit -n "hello S001-S005" \
  --param samples=S001,S002,S003,S004,S005 \
  --param parallel=5 \
  --cpu 5 --mem 5G --time 0:10:00 \
  --output /workspace/out \
  --tag demo=1 \
  work.sh

# 方式二：宿主机上有文件权限的应用，往 hello-fanout 的投递目录写 job.json（+ 可选 work.sh）
#         <config>/data/ws/<user>/hello-fanout/jobs/<job-name>/

# 方式三：沙箱内的 UI —— POST $SRCOS_API/jobs（params 形式，不带自定义脚本）
#         curl -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
#              -d '{"tool":"hello-fanout","params":{"samples":"S001,S002"}}' \
#              $SRCOS_API/jobs
```

**预期结果**：任务列表出现一条 `hello S001-S005`，状态 `succeeded`，产物里有 `/workspace/out/S001.txt … S005.txt`，日志含 `[run]` 与 `[done]`。

---

## 11. 检查清单（提交前自查）

- [ ] `work.sh` 幂等吗？重跑第二次会不会重复计算或损坏产物？
- [ ] 所有可变值都从 `$SRCOS_PARAM_*` 取了吗？有没有硬编码 `/share/...` 这种宿主路径？
- [ ] 只写 `/workspace`（和虚拟 home）吗？有没有往 `/tmp` 写大文件？
- [ ] 退出码语义对吗？失败时返回非 0 吗？
- [ ] 日志走 stdout/stderr 吗？
- [ ] `work.sh` 会阻塞到所有工作完成吗？如果内部是提交器，声明 `doneWhen` 了吗？
- [ ] 没有 `&` / `nohup` 后台化吧？
- [ ] `resources` 是**聚合需求**吗（内部并行度乘过了）？
- [ ] 没有写平台不认识的键吧（尤其是 `grants:` —— 授权在 `config/grants.yaml`，不在 `tool.yaml`）？
      严格解码会在注册期报错，不会静默忽略。
- [ ] `backend` 与 `internal.executor` 的组合合法吗（§6）？
- [ ] `type: path` 的 `from` 在 `requires_storages` 里吗？
- [ ] 把目录单独拷给别人，对方能看懂它在干什么、需要什么吗？

---

## 12. CLI 速查（Phase 1 已实现）

```bash
# 校验工具包（不传目录则扫描整个 tools-dir）
srcos tool validate --tools-dir srcos-tools
srcos tool validate --tools-dir srcos-tools hello-fanout
srcos tool list     --tools-dir srcos-tools

# 提交任务（写 job.json 到 <workspace>/jobs/<job-id>/，目录即队列）
srcos job submit --tools-dir srcos-tools \
  -n "hello S001-S005" --tool hello-fanout \
  --param samples=S001,S002,S003,S004,S005 --param prefix=hi \
  --tag demo=1 --output /workspace/out \
  --cpu 3 --mem 3Gi --time 0:05:00 \
  [work.sh]          # 可选：把这份脚本作为本次任务的 work.sh 拷进任务目录

# 执行（扫描投递目录）
srcos job run --tools-dir srcos-tools --tool hello-fanout
srcos job run --tools-dir srcos-tools --tool hello-fanout --job <job-id> --force
srcos job run --tools-dir srcos-tools --tool hello-fanout --sandbox none   # 调试降级模式

# 查看
srcos job list
srcos job status <instance-id|job-id>
srcos job logs   <instance-id|job-id>
```

- `--config-dir` / `-d` 决定 `config/` 与 `data/` 的位置（默认在二进制旁边）。
- `--tools-dir` 默认取 `$SRCOS_TOOLS_DIR`，再取二进制旁边的 `srcos-tools/`，最后 `tools/`。
- `--user` 默认取 `$SRCOS_USER` → `$USER` → `$LOGNAME`。
- `<job-id>` 支持松匹配：完整 id、slug 前缀、或末尾的 8 位十六进制后缀都可以。

## 13. Phase 1 实现状态

已实现（`internal/tool`、`internal/job`、`internal/sandbox`、`internal/runtime`、`cmd_job.go`）：

| 能力 | 状态 |
|---|---|
| `tool.yaml` 加载 + 全部 §9 校验规则 | ✅ |
| `job.json` 加载 + 参数/资源校验 + 目录扫描 | ✅ |
| 工具级 `default` 填充进 `SRCOS_PARAM_*` | ✅ |
| `MountSpec` + 路径解析（含 symlink 逃逸防护） | ✅ |
| `sandbox: bwrap` 物化（含 `--clearenv` 与 `/opt/srcos/bin`） | ✅ |
| `sandbox: none` 降级（并在实例记录里标注） | ✅ |
| 资源限制：systemd 瞬时 unit（`systemd-run --user --unit`）优先，`prlimit` 兜底 | ✅ |
| 实例记录、日志分离、`--force`、松匹配 | ✅ |
| 按任务分派的产物与 `.sign`（幂等粒度） | ✅ |
| 数据 storage（`requires_storages`） | ⛔ Phase 2 —— 声明了会明确报错 |
| `sandbox: apptainer` | ✅ 已实现并真机验证（annuo / Singularity CE 4；SGE 上运行时在计算节点解析，工具须声明足量 memory） |
| `kind: service` 的 ingress/healthcheck/生命周期 | ⛔ Phase 2 |
| `doneWhen` 探针的轮询 | ⛔ Phase 2（字段已解析并校验） |
| `internal.executor: qsubsge` 的交叉校验 | ✅（注册期拒绝非法组合） |
