#!/usr/bin/env bash
#
# scripts/e2e.sh — SRCOS 端到端回归网（`make e2e`）
#
# 覆盖一条真实链路：
#   提交（job submit）→ 队列消费（网关内，ADR-022）→ 执行（systemd 瞬时 unit）
#   → 判定（<log>.verdict，ADR-022）→ 日志 → 实例记录 → 资源查看（HTTP /api/resources）
#   外加第二认证面：agent token（Bearer）打 /api/tools。
#
# 全部在临时目录 + 临时端口里跑，不碰仓库的 config/ 与 data/，退出时清理。
#
# 环境：
#   SRCOS_E2E_SANDBOX=none   在没有 bwrap 的机器上跑（默认 bwrap）
#   SRCOS_E2E_TIMEOUT=60     等待实例成功的秒数
#   SRCOS_E2E_KEEP=1         保留临时目录（排错用）
#
# 依赖：go（先跑 make build）、curl、bwrap（默认）、python3（可选，仅用于挑空闲端口）
#
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
BIN="$ROOT/srcos"

USER_NAME=alice
ADMIN_USER=e2eops
PASSWORD=e2e-pass
TOOL=e2e-ticker
SVC=e2e-web
ASK=e2e-ask
EXT=e2e-ext
SCRIPT_TOOL=e2e-script
ENV_TOOL=e2e-env
ENV_ID=e2e-env
PATH_TOOL=e2e-path
SANDBOX="${SRCOS_E2E_SANDBOX:-bwrap}"
TIMEOUT="${SRCOS_E2E_TIMEOUT:-60}"

TMP="$(mktemp -d "${TMPDIR:-/tmp}/srcos-e2e.XXXXXX")"
CFG="$TMP/config"
TOOLS="$TMP/tools"
DATA="$TMP/data"
JOB_ID=""
GATEWAY_PID=""

info()  { printf '\033[36m▸\033[0m %s\n' "$1"; }
pass()  { printf '\033[32m  ✓\033[0m %s\n' "$1"; }
step()  { info "[$1] $2"; }

# These scripts run under `set -o pipefail`, which makes `A | grep -q X` a trap:
# grep exits at the first match, A then fails to write the rest (SIGPIPE /
# "Failed writing body") and the *pipeline* reports failure even though the text
# was found. That produced a genuine CI failure and a flaky local step, so every
# "does this body contain X" check here avoids the pipe entirely.

# contains VAR NEEDLE — substring test on an already-captured body.
contains() {
  [[ $1 == *"$2"* ]]
}

# matches VAR REGEX — regex test on an already-captured body.
matches() {
  [[ $1 =~ $2 ]]
}

# http_contains NEEDLE CURL_ARGS... — fetch, then substring-test the body.
http_contains() {
  local needle="$1"; shift
  local body
  body="$(curl -fsS "$@")" || return 1
  contains "$body" "$needle"
}

# http_matches REGEX CURL_ARGS... — same, for line-anchored checks (^ok).
http_matches() {
  local re="$1"; shift
  local body
  body="$(curl -fsS "$@")" || return 1
  [[ $body =~ $re ]]
}

fail() {
  printf '\033[31m  ✗ %s\033[0m\n' "$1" >&2
  if [ -f "$TMP/gateway.log" ]; then
    echo "--- gateway.log (tail 30) ---" >&2
    tail -30 "$TMP/gateway.log" >&2 || true
  fi
  exit 1
}

cleanup() {
  local rc=$?
  # Stop only the transient units *this* run created — never a blanket 'srcos-*'
  # (the developer machine may be serving real instances).
  if [ -d "$DATA/instances" ]; then
    for f in "$DATA/instances"/*.yaml; do
      [ -e "$f" ] || continue
      local id; id="$(basename "$f" .yaml)"
      systemctl --user stop "srcos-$id" >/dev/null 2>&1 || true
      systemctl --user reset-failed "srcos-$id" >/dev/null 2>&1 || true
    done
  fi
  if [ -n "$GATEWAY_PID" ]; then
    kill "$GATEWAY_PID" >/dev/null 2>&1 || true
    wait "$GATEWAY_PID" 2>/dev/null || true
  fi
  if [ -n "$COLLECTOR_PID" ]; then
    kill "$COLLECTOR_PID" >/dev/null 2>&1 || true
    wait "$COLLECTOR_PID" 2>/dev/null || true
  fi
  if [ -n "$UPSTREAM_PID" ]; then
    kill "$UPSTREAM_PID" >/dev/null 2>&1 || true
    wait "$UPSTREAM_PID" 2>/dev/null || true
  fi
  if [ "${SRCOS_E2E_KEEP:-0}" = "1" ]; then
    echo "[e2e] kept temp dir: $TMP"
  else
    rm -rf "$TMP"
  fi
  exit "$rc"
}
trap cleanup EXIT INT TERM

[ -x "$BIN" ] || { echo "srcos not built — run 'make build' first" >&2; exit 2; }
command -v curl >/dev/null 2>&1 || { echo "curl is required" >&2; exit 2; }

mkdir -p "$CFG" "$TOOLS"

PORT="$(python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1]);s.close()' 2>/dev/null || true)"
[ -n "$PORT" ] || PORT=$(( 28000 + ($$ % 2000) ))
BASE="http://127.0.0.1:$PORT"

# An external audit collector, when python3 is available: the forwarding path is
# where bugs hide, so the e2e exercises config -> state.yaml -> forwarder ->
# collector, not just the forwarder's unit tests.
COLLECTOR_LOG="$TMP/collector.jsonl"
COLLECTOR_PID=""
COLLECTOR_PORT=""
# An upstream that already runs, so the `external` backend (forwarding, not
# starting) is covered too.
UPSTREAM_DIR="$TMP/upstream"
UPSTREAM_PID=""
UPSTREAM_PORT=""
if command -v python3 >/dev/null 2>&1; then
  mkdir -p "$UPSTREAM_DIR"
  echo "upstream-ok" > "$UPSTREAM_DIR/index.html"
  UPSTREAM_PORT="$(python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1]);s.close()')"
  (cd "$UPSTREAM_DIR" && exec python3 -m http.server "$UPSTREAM_PORT" --bind 127.0.0.1) >/dev/null 2>&1 &
  UPSTREAM_PID=$!
fi
if command -v python3 >/dev/null 2>&1; then
  COLLECTOR_PORT="$(python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1]);s.close()')"
  python3 - "$COLLECTOR_PORT" "$COLLECTOR_LOG" <<'PY' >/dev/null 2>&1 &
import sys, http.server, socketserver
port = int(sys.argv[1]); out = sys.argv[2]
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(self):
        n = int(self.headers.get('Content-Length') or 0)
        body = self.rfile.read(n)
        with open(out, 'ab') as f:
            f.write(body + b"\n")
        self.send_response(204); self.end_headers()
    def log_message(self, *a): pass
socketserver.TCPServer.allow_reuse_address = True
with socketserver.TCPServer(("127.0.0.1", port), H) as srv:
    srv.serve_forever()
PY
  COLLECTOR_PID=$!
  mkdir -p "$CFG"
  cat > "$CFG/state.yaml" <<YAML
audit:
  forward_url: http://127.0.0.1:$COLLECTOR_PORT/audit
YAML
fi

info "SRCOS e2e  temp=$TMP  port=$PORT  sandbox=$SANDBOX  collector=${COLLECTOR_PORT:-none}"

# A flow run whose owner process is gone, written before the gateway starts:
# the startup pass must mark it interrupted instead of leaving "running" forever.
mkdir -p "$DATA/flows/$USER_NAME/runs/e2e-run-interrupted"
cat > "$DATA/flows/$USER_NAME/runs/e2e-run-interrupted/flowrun.yaml" <<YAML
flow_id: e2e-flow
user: $USER_NAME
id: e2e-run-interrupted
samples: 1
state: running
started_at: 2026-10-25T00:00:00Z
owner_pid: 999999
owner_start: 1
nodes:
  - id: count
    state: running
YAML

# A named environment for A3. Its root only has to exist here: with
# sandbox: none the environment's env: entries are still injected, which is
# exactly what proves the gateway resolved the provider.
ENV_ROOT="$TMP/envs/$ENV_ID"
mkdir -p "$ENV_ROOT/bin" "$CFG"
cat > "$CFG/environments.yaml" <<YAML
environments:
  - id: $ENV_ID
    name: "E2E environment"
    root: $ENV_ROOT
    env:
      - "E2E_ENV_MARK=from-env"
YAML

# A shared-data root for the path-input tool. It must be declared before the
# gateway starts: the storage provider is loaded once at startup.
STORAGE_ROOT="$TMP/shared"
mkdir -p "$STORAGE_ROOT/ref/nested"
echo "reference" > "$STORAGE_ROOT/ref/genes.tsv"
cat > "$CFG/storages.yaml" <<YAML
storages:
  - id: data
    name: "E2E shared data"
    type: posix
    host_root: $STORAGE_ROOT
    sandbox_path: /data
    mode: ro
YAML

# ── 1. 工具包（临时，不进 srcos-tools/）────────────────────────────────
step 1 "写入临时工具 $TOOL（sandbox=$SANDBOX）"
mkdir -p "$TOOLS/$TOOL"
cat > "$TOOLS/$TOOL/tool.yaml" <<YAML
schemaVersion: 1
id: $TOOL
version: 0.0.1
name: "E2E Ticker"
description: "端到端回归用的最小任务：打印 N 行并写一个产物"
kind: task
backend: local
sandbox: $SANDBOX
entry: work.sh

interface:
  inputs:
    - name: ticks
      type: int
      label: "行数"
      required: true
      default: 3
      min: 1
      max: 10
  outputs:
    - name: outs
      type: directory
      provides: [result.txt]

requires_storages: []

resources:
  cpu: 1
  memory: "1Gi"
  walltime: "0:05:00"
YAML

cat > "$TOOLS/$TOOL/work.sh" <<'SH'
#!/usr/bin/env bash
# 六条硬规范的最小实现：幂等 / 参数化 / 只写 workspace / 退出码 / 日志 / 同步阻塞。
set -euo pipefail
TICKS="${SRCOS_PARAM_TICKS:-3}"
# ADR-032: the output directory is the platform contract — explicit path,
# default /workspace/out/outs, or the flow's per-sample path.
OUT="${SRCOS_OUTPUT_OUTS:?SRCOS_OUTPUT_OUTS not injected}"
SIGN="${OUT}/.sign.${SRCOS_TASK_ID:-manual}"
mkdir -p "${OUT}"
if [[ -f "${SIGN}" ]]; then
  echo "[skip] ${SIGN} exists — already done"
  exit 0
fi
for i in $(seq 1 "${TICKS}"); do echo "tick ${i}"; done
echo "e2e-ok" > "${OUT}/result.txt"
touch "${SIGN}"
echo "[done] ticks=${TICKS} -> ${OUT}/result.txt"
SH
chmod +x "$TOOLS/$TOOL/work.sh"

# A service tool, so the e2e also covers the path the task tool cannot: start
# (via the admin API), a published route, and a stop.
mkdir -p "$TOOLS/$SVC"
cat > "$TOOLS/$SVC/tool.yaml" <<YAML
schemaVersion: 1
id: $SVC
version: 0.0.1
name: "E2E Web"
description: "端到端回归用的最小 service：监听分配到的端口"
kind: service
backend: local
sandbox: none
entry: work.sh
resources:
  cpu: 1
  memory: "256Mi"
ingress: {healthcheck: {path: "/"}}   # no port: local assigns SRCOS_PORT
lifecycle: {max_lifetime: "5m", idle_ttl: "2m"}
# A hosted agent (A1): SRCOS mints an instance credential at start and revokes
# it at stop, so the agent never needs a user-level token.
agent: {mcp: [read]}
YAML
cat > "$TOOLS/$SVC/work.sh" <<'SH'
#!/usr/bin/env bash
# A service is a unit that keeps running: listen on the port SRCOS assigned.
set -euo pipefail
: "${SRCOS_PORT:?SRCOS_PORT not set}"
exec python3 -m http.server "${SRCOS_PORT}" --bind 127.0.0.1
SH
chmod +x "$TOOLS/$SVC/work.sh"

# A tool alice does NOT have and CAN ask for (requestable), so the e2e exercises
# the request -> approve -> access path.
mkdir -p "$TOOLS/$ASK"
cat > "$TOOLS/$ASK/tool.yaml" <<YAML
schemaVersion: 1
id: $ASK
version: 0.0.1
name: "E2E Ask"
description: "可申请但未授权的工具（B3 用）"
kind: task
backend: local
sandbox: none
entry: work.sh
resources:
  cpu: 1
  memory: "256Mi"
  walltime: "0:05:00"
YAML
printf '#!/usr/bin/env bash\nexit 0\n' > "$TOOLS/$ASK/work.sh"
chmod +x "$TOOLS/$ASK/work.sh"

# A2: submitted with an explicit work.sh. The tool's own entry stays trivial; the
# point is that the submission dir must contain exactly one job.json.
mkdir -p "$TOOLS/$SCRIPT_TOOL"
cat > "$TOOLS/$SCRIPT_TOOL/tool.yaml" <<YAML
schemaVersion: 1
id: $SCRIPT_TOOL
version: 0.0.1
name: "E2E Script"
description: "用 --script 提交的任务只产生一个 job"
kind: task
backend: local
sandbox: none
entry: work.sh
interface:
  outputs:
    - name: outs
      type: directory
requires_storages: []
resources:
  cpu: 1
  memory: "256Mi"
  walltime: "0:05:00"
YAML
printf '#!/usr/bin/env bash\necho "tool entry should not run" >&2\nexit 9\n' > "$TOOLS/$SCRIPT_TOOL/work.sh"
chmod +x "$TOOLS/$SCRIPT_TOOL/work.sh"

# A3: a task that resolves a named environment. Its work.sh fails loudly when
# the provider was not wired, so success proves the env vars were applied.
mkdir -p "$TOOLS/$ENV_TOOL"
cat > "$TOOLS/$ENV_TOOL/tool.yaml" <<YAML
schemaVersion: 1
id: $ENV_TOOL
version: 0.0.1
name: "E2E Environment"
description: "网关提交的 task 必须能解析 environment"
kind: task
backend: local
sandbox: none
environment: $ENV_ID
entry: work.sh
requires_storages: []
resources:
  cpu: 1
  memory: "256Mi"
  walltime: "0:05:00"
YAML
cat > "$TOOLS/$ENV_TOOL/work.sh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
: "${E2E_ENV_MARK:?E2E_ENV_MARK missing — the environment provider was not wired}"
echo "env-mark=${E2E_ENV_MARK}"
SH
chmod +x "$TOOLS/$ENV_TOOL/work.sh"

if [ "$SANDBOX" = "bwrap" ]; then
# Path input: the browsable range must come from this task tool's storage
# closure, and the value must survive into the sandbox as /data/...
mkdir -p "$TOOLS/$PATH_TOOL"
cat > "$TOOLS/$PATH_TOOL/tool.yaml" <<YAML
schemaVersion: 1
id: $PATH_TOOL
version: 0.0.1
name: "E2E Path"
description: "type: path + requires_storages: [data]"
kind: task
backend: local
sandbox: bwrap
network: none
entry: work.sh
requires_storages: [data]
interface:
  inputs:
    - {name: input_dir, type: path, from: data, select: directory, required: true}
resources:
  cpu: 1
  memory: "256Mi"
  walltime: "0:05:00"
YAML
cat > "$TOOLS/$PATH_TOOL/work.sh" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
: "${SRCOS_PARAM_INPUT_DIR:?input_dir is required}"
[ -d "${SRCOS_PARAM_INPUT_DIR}" ] || { echo "not a directory: ${SRCOS_PARAM_INPUT_DIR}" >&2; exit 2; }
echo "input-dir=${SRCOS_PARAM_INPUT_DIR}"
ls -1A "${SRCOS_PARAM_INPUT_DIR}" | head -5
SH
chmod +x "$TOOLS/$PATH_TOOL/work.sh"
else
  info "  (sandbox=$SANDBOX: skipping the path/storage tool — storage requires bwrap)"
fi

if [ -n "$UPSTREAM_PORT" ]; then
  mkdir -p "$TOOLS/$EXT"
  cat > "$TOOLS/$EXT/tool.yaml" <<YAML
schemaVersion: 1
id: $EXT
version: 0.0.1
name: "E2E External"
description: "转发一个已经跑着的后端（external backend）"
kind: service
backend: external
external: {host: 127.0.0.1, port: $UPSTREAM_PORT}
ingress: {healthcheck: {path: "/", timeout: "10s"}}
YAML
fi

"$BIN" tool validate -d "$CFG" --tools-dir "$TOOLS" >/dev/null || fail "tool validate failed"
pass "tool package valid"

# P1-4: requires_storages is a declaration-level check — a tool referencing an
# undeclared storage fails tool validate (host-independent, so CI catches it).
BADTOOLS="$TMP/bad-storages-tools"
mkdir -p "$BADTOOLS/badstore"
cat > "$BADTOOLS/badstore/tool.yaml" <<YAML
schemaVersion: 1
id: badstore
name: "Bad Storage"
kind: task
backend: local
sandbox: bwrap
entry: work.sh
requires_storages: [no-such-storage]
resources: {cpu: 1, memory: "256Mi", walltime: "0:01:00"}
YAML
printf '#!/bin/sh\nexit 0\n' > "$BADTOOLS/badstore/work.sh"
if "$BIN" tool validate -d "$CFG" --tools-dir "$BADTOOLS" > "$TMP/badstore.log" 2>&1; then
  fail "tool validate accepted an undeclared requires_storages"
fi
contains "$(cat "$TMP/badstore.log")" 'NOT declared' || fail "validate error must name the undeclared storage"
pass "requires_storages 未声明 → tool validate 拒绝"

# ── 2. 用户 + 授权 ──────────────────────────────────────────────────────
step 2 "创建用户 $USER_NAME + 管理员，并授权 $TOOL"
printf '%s\n%s\n' "$PASSWORD" "$PASSWORD" | "$BIN" user "$USER_NAME" -d "$CFG" >/dev/null \
  || fail "user create failed"
printf '%s\n%s\n' "$PASSWORD" "$PASSWORD" | "$BIN" user "$ADMIN_USER" -d "$CFG" >/dev/null \
  || fail "admin user create failed"
cat > "$CFG/grants.yaml" <<YAML
admins: [$ADMIN_USER]
grants:
  - tool: $TOOL
    users: [$USER_NAME]
    quota:
      max_cpu: 4
      max_memory: 4Gi
      max_instances: 2
  - tool: $SVC
    users: [$USER_NAME]
    quota:
      max_cpu: 2
      max_memory: 1Gi
      max_instances: 1
  - tool: $EXT
    users: [$USER_NAME]
  - tool: $ASK
    users: [$ADMIN_USER]
    requestable: true
  - tool: $SCRIPT_TOOL
    users: [$USER_NAME]
  - tool: $ENV_TOOL
    users: [$USER_NAME]
  - tool: $PATH_TOOL
    users: [$USER_NAME]
YAML
pass "users + grants ready (default-deny lifted for $TOOL; $ADMIN_USER is admin)"

# ── 3. 启动网关（队列消费者默认开启）────────────────────────────────────
step 3 "启动网关（$BASE，只用 SRCOS_TOOLS_DIR、不传 --tools-dir）"
# A1: the documented default (env var / beside the binary) must enable the task
# queue. Passing --tools-dir here would hide exactly the regression this covers.
SRCOS_TOOLS_DIR="$TOOLS" "$BIN" serve -d "$CFG" --host 127.0.0.1 --port "$PORT" \
  --title "srcos-e2e" > "$TMP/gateway.log" 2>&1 &
GATEWAY_PID=$!

ready=0
for _ in $(seq 1 100); do
  code="$(curl -s -o /dev/null -w '%{http_code}' "$BASE/login" 2>/dev/null || true)"
  [ "$code" = "200" ] && { ready=1; break; }
  kill -0 "$GATEWAY_PID" 2>/dev/null || fail "gateway exited during startup"
  sleep 0.2
done
[ "$ready" = "1" ] || fail "gateway did not become ready in 20s"
grep -q "task queue: 4 worker(s), tools dir $TOOLS" "$TMP/gateway.log" \
  || fail "gateway did not enable the task queue from SRCOS_TOOLS_DIR"
pass "gateway ready (pid $GATEWAY_PID), task queue wired from the resolved tools dir"

# ── 4. 提交（写投递目录 = 入队）─────────────────────────────────────────
step 4 "提交任务（job submit）"
SUBMIT_OUT="$("$BIN" job submit -d "$CFG" --tools-dir "$TOOLS" --user "$USER_NAME" \
  -n "e2e $(date +%H:%M:%S)" --tool "$TOOL" --param ticks=3 --output /workspace/out)" \
  || fail "job submit failed"
JOB_ID="$(printf '%s\n' "$SUBMIT_OUT" | awk '/^submitted /{print $2; exit}')"
[ -n "$JOB_ID" ] || fail "could not read job id from submit output"
pass "submitted job $JOB_ID"

# ── 5. 等队列把它跑完（网关进程自己消费，无人敲 CLI）──────────────────
step 5 "等待网关队列把任务跑完（最多 ${TIMEOUT}s）"
INSTANCE=""
for _ in $(seq 1 $((TIMEOUT * 2))); do
  for f in "$DATA"/instances/*.yaml; do
    [ -e "$f" ] || continue
    if grep -q '^state: succeeded' "$f"; then
      INSTANCE="$(basename "$f" .yaml)"; break 2
    fi
    if grep -qE '^state: (failed|stopped)' "$f"; then
      fail "instance ended as $(grep '^state:' "$f") — $(grep '^error:' "$f" || true)"
    fi
  done
  kill -0 "$GATEWAY_PID" 2>/dev/null || fail "gateway died while the queue was running"
  sleep 0.5
done
[ -n "$INSTANCE" ] || fail "timed out waiting for a succeeded instance"
pass "instance $INSTANCE succeeded (state from its own record)"

# The authoritative lease lives outside the tool-writable job directory; the
# old marker must not be created by the new code.
[ -f "$DATA/claims/$USER_NAME/$TOOL/$JOB_ID.lock" ] \
  || fail "no control-directory lease for $JOB_ID"
[ ! -e "$DATA/ws/$USER_NAME/$TOOL/jobs/$JOB_ID/.srcos-claimed" ] \
  || fail "the new claim path still writes the legacy marker"
pass "claim lease lives in data/claims (not the job directory)"

# ── 6. 判定文件（ADR-022：退出码活得比等待者长）───────────────────────
step 6 "校验 systemd 判定文件与日志"
LOGDIR="$DATA/logs/$USER_NAME/$TOOL"
VERDICT_FILE="$(ls "$LOGDIR"/*.log.verdict 2>/dev/null | head -1 || true)"
# Judge by the limiter the instance actually used, not by whether the
# systemd-run binary exists: on a CI runner the binary is present but there is
# no user manager, so the runtime legitimately falls back to prlimit and
# writes no verdict.
LIMITER="$(grep -m1 '^limiter:' "$DATA/instances/$INSTANCE.yaml" | awk '{print $2}')"
if [ -n "$VERDICT_FILE" ]; then
  verdict="$(cat "$VERDICT_FILE")"
  [ "$verdict" = "0 success" ] || fail "verdict = '$verdict' (want '0 success')"
  pass "verdict: $verdict (limiter=$LIMITER)"
elif [ "$LIMITER" = "systemd-run" ]; then
  fail "limiter=systemd-run but no <log>.verdict (ADR-022 regression)"
else
  info "  (limiter=${LIMITER:-none} — degraded mode, verdict assertion skipped)"
fi

grep -q 'tick 3' "$LOGDIR"/*.log 2>/dev/null || fail "log does not contain 'tick 3'"
pass "log contains the tool's output"

[ -f "$DATA/ws/$USER_NAME/$TOOL/out/result.txt" ] || fail "declared output not written"
pass "produced $DATA/ws/$USER_NAME/$TOOL/out/result.txt"

# ── 7. 资源查看（HTTP + session cookie）─────────────────────────────────
step 7 "资源查看（/api/resources）"
CJ="$TMP/cookies"
code="$(curl -s -o /dev/null -w '%{http_code}' -c "$CJ" -X POST "$BASE/login" \
  -H "Origin: $BASE" --data-urlencode "username=$USER_NAME" \
  --data-urlencode "password=$PASSWORD")"
case "$code" in 200|302) ;; *) fail "login returned $code" ;; esac
pass "session login ok"

http_contains 'workspace' -b "$CJ" "$BASE/api/resources" \
  || fail "/api/resources did not list the workspace scope"
pass "resource roots listed"

ADDR="srcos%3A%2F%2Ffile%2Fworkspace%2Fout%2Fresult.txt%3Ftool%3D$TOOL"
http_contains 'result.txt' -b "$CJ" "$BASE/api/resources?src=$ADDR" \
  || fail "resource metadata missing result.txt"
RAW="$(curl -fsS -b "$CJ" "$BASE/api/resources/raw?src=$ADDR")"
[ "$RAW" = "e2e-ok" ] || fail "raw content = '$RAW' (want 'e2e-ok')"
pass "read artifact through srcos:// ($RAW)"

# ── 8. agent token（第二认证面）───────────────────────────────────────
step 8 "agent token 认证"
TOK="$("$BIN" token create -d "$CFG" --user "$USER_NAME" --label e2e 2>/dev/null \
  | grep -o 'srcos_[a-z2-7]*\.[A-Za-z0-9_-]*' | head -1 || true)"
[ -n "$TOK" ] || fail "token create produced no plaintext"
code="$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $TOK" "$BASE/api/tools")"
[ "$code" = "200" ] || fail "agent token /api/tools = $code"
pass "Bearer token accepted (200)"
code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ" "$BASE/api/tools")"
[ "$code" = "200" ] || fail "session /api/tools = $code"
pass "session and Bearer both accepted"

# ── 9. 审计流（结构化落盘 + 拒绝事件）───────────────────────────────
step 9 "审计流（data/audit）"
# A read-only token must be refused a write — and the refusal is audited.
code="$(curl -s -o /dev/null -w '%{http_code}' -X POST -H "Authorization: Bearer $TOK" \
  -H 'Content-Type: application/json' -d "{\"tool\":\"$TOOL\"}" "$BASE/api/jobs")"
[ "$code" = "403" ] || fail "read-only token write = $code, want 403"

AUDDIR="$DATA/audit"
grep -rq '"action":"submit"' "$AUDDIR" 2>/dev/null || fail "no submit event in the audit stream"
grep -rq '"action":"scope"' "$AUDDIR" 2>/dev/null || fail "no scope denial in the audit stream"
grep -rq '"action":"instance.done"' "$AUDDIR" 2>/dev/null || fail "no instance.done (lifecycle) in the audit stream"
AUDIT_LIST="$("$BIN" audit list -d "$CFG")"
contains "$AUDIT_LIST" 'submit' || fail "srcos audit list read nothing"
AUDIT_VERIFY="$("$BIN" audit verify -d "$CFG")"
contains "$AUDIT_VERIFY" 'ok' || fail "audit hash chain does not verify"
pass "submit allow + scope deny + instance.done recorded, readable, chain verifies"

# ── 10. 管理端审计页 / API（仅管理员）──────────────────────────────
step 10 "管理端审计流（/admin/audit + /api/admin/audit）"
CJ2="$TMP/cookies-admin"
code="$(curl -s -o /dev/null -w '%{http_code}' -c "$CJ2" -X POST "$BASE/login" \
  -H "Origin: $BASE" --data-urlencode "username=$ADMIN_USER" \
  --data-urlencode "password=$PASSWORD")"
case "$code" in 200|302) ;; *) fail "admin login returned $code" ;; esac

http_contains '"decision":"deny"' -b "$CJ2" "$BASE/api/admin/audit?decision=deny" \
  || fail "/api/admin/audit did not return the denial"
pass "admin audit API returns the denial"

http_contains '审计流' -b "$CJ2" "$BASE/admin/audit?decision=deny" \
  || fail "/admin/audit page did not render"
http_contains '链校验通过' -b "$CJ2" "$BASE/admin/audit" \
  || fail "/admin/audit did not report a verified chain"
pass "admin audit page renders, chain verified"

# A non-admin must not read the audit stream.
code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ" "$BASE/api/admin/audit")"
[ "$code" = "403" ] || fail "non-admin /api/admin/audit = $code, want 403"
pass "non-admin refused (403)"

# ── 11. 管理员启动 service（能停也能起）──────────────────────────
step 11 "管理端启动 service（POST /api/admin/instances）"
code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ2" -X POST "$BASE/api/admin/instances" \
  -H "Origin: $BASE" -H 'Content-Type: application/json' \
  -d "{\"user\":\"$USER_NAME\",\"tool\":\"$SVC\"}")"
[ "$code" = "201" ] || fail "admin start service = $code, want 201"

# The route must be reachable through the proxy as that user.
code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ" "$BASE/proxy/$USER_NAME/$SVC/")"
[ "$code" = "200" ] || fail "proxied service = $code, want 200"
pass "service running and reachable at /proxy/$USER_NAME/$SVC/"

# A hosted agent (A1): the credential is minted outside the shared home and
# bind-mounted into this instance only, it authenticates, and stopping the
# instance revokes it.
AGENT_TOK_FILE="$DATA/instance-credentials/$USER_NAME-$SVC-svc/agent-token"
[ -f "$AGENT_TOK_FILE" ] || fail "no agent credential was minted"
AGENT_TOK="$(tr -d '\n' < "$AGENT_TOK_FILE")"
code="$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $AGENT_TOK" "$BASE/api/tools")"
[ "$code" = "200" ] || fail "instance credential rejected: $code"
pass "实例凭证已签发（per-instance，不在 home）且可用"

grep -rq '"action":"instance.started"' "$AUDDIR" 2>/dev/null || fail "admin service start not audited"

SVC_INST="$("$BIN" job list -d "$CFG" 2>/dev/null | awk -v t="$SVC" '$2==t{print $1}' | head -1)"
[ -n "$SVC_INST" ] || fail "could not find the service instance id"
code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ2" -X POST "$BASE/api/admin/instances/$SVC_INST/stop" \
  -H "Origin: $BASE")"
[ "$code" = "200" ] || fail "admin stop = $code, want 200"
grep -rq '"action":"instance.stopped"' "$AUDDIR" 2>/dev/null || fail "admin service stop not audited"
# The credential's lifetime is the instance's.
code="$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $AGENT_TOK" "$BASE/api/tools")"
[ "$code" = "401" ] || fail "the instance credential survived its instance: $code"
grep -rq '"action":"agenttoken.revoke"' "$AUDDIR" 2>/dev/null || fail "credential revocation not audited"
pass "started and stopped, both audited; 实例凭证随之失效"

# ── 12. 申请 → 审批（B3）──────────────────────────────────────────
step 12 "工具访问申请/审批"
# alice asks for the requestable tool she does not have.
RESP="$(curl -s -w '\n%{http_code}' -b "$CJ" -X POST "$BASE/api/requests" \
  -H "Origin: $BASE" -H 'Content-Type: application/json' \
  -d "{\"tool\":\"$ASK\",\"reason\":\"e2e\"}")"
code="$(printf '%s' "$RESP" | tail -1)"
[ "$code" = "201" ] || fail "request create = $code: $(printf '%s' "$RESP" | head -1)"

REQ_ID="$(curl -fsS -b "$CJ" "$BASE/api/requests" | grep -o '"id":"req-[^"]*"' | head -1 | cut -d'"' -f4)"
[ -n "$REQ_ID" ] || fail "could not read the request id"

# A tool alice already has needs no request.
code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ" -X POST "$BASE/api/requests" \
  -H "Origin: $BASE" -H 'Content-Type: application/json' -d "{\"tool\":\"$TOOL\"}")"
[ "$code" = "400" ] || fail "already-granted request = $code, want 400"

# The admin sees it pending, and a non-admin cannot read the queue.
http_contains "$REQ_ID" -b "$CJ2" "$BASE/api/admin/requests?state=pending" \
  || fail "admin does not see the pending request"
code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ" "$BASE/api/admin/requests")"
[ "$code" = "403" ] || fail "non-admin request queue = $code, want 403"

# Approve: access becomes real, and both acts are audited.
code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ2" -X POST "$BASE/api/admin/requests/$REQ_ID/approve" \
  -H "Origin: $BASE" -H 'Content-Type: application/json' -d '{}')"
[ "$code" = "200" ] || fail "approve = $code, want 200"
http_contains "\"id\":\"$ASK\"" -b "$CJ" "$BASE/api/tools" \
  || fail "approved tool is still not visible to alice"
grep -rq '"action":"request.create"' "$AUDDIR" 2>/dev/null || fail "request.create not audited"
grep -rq '"action":"request.approve"' "$AUDDIR" 2>/dev/null || fail "request.approve not audited"
pass "申请 → 待审 → 批准 → 可用，且入审计"

# ── 13. 幂等键（A2）──────────────────────────────────────────
step 13 "提交幂等键"
sub() {
  curl -fsS -b "$CJ" -X POST "$BASE/api/jobs" -H "Origin: $BASE" -H 'Content-Type: application/json' \
    -d "{\"tool\":\"$TOOL\",\"params\":{\"ticks\":\"1\"},\"idempotencyKey\":\"e2e-$1\"}" \
    | grep -o '"jobId":"[^"]*"' | head -1 | cut -d'"' -f4
}
J1="$(sub key)"
J2="$(sub key)"
[ -n "$J1" ] && [ "$J1" = "$J2" ] || fail "idempotency key did not dedupe: $J1 vs $J2"
J3="$(sub other)"
[ "$J3" != "$J1" ] || fail "a different key must be a different job"
pass "同一 key → 同一 job（$J1）；不同 key → 新 job"

# ── 14. 审计外发（信任锚）──────────────────────────────────────────
step 14 "审计外发到采集端"
if [ -n "$COLLECTOR_PID" ]; then
  got=0
  for _ in $(seq 1 40); do
    if grep -q '"action":"submit"' "$COLLECTOR_LOG" 2>/dev/null; then got=1; break; fi
    sleep 0.5
  done
  [ "$got" = "1" ] || fail "collector received no events (forwarder may be stuck)"
  # The forwarded copy carries prev/hash, so a remote collector can verify too.
  grep -q '"hash":"' "$COLLECTOR_LOG" || fail "forwarded events lost their chain fields"
  pass "事件已外发，且带链字段"
else
  info "  （无 python3，跳过采集端验证）"
fi

# ── 15. external backend：转发一个已经跑着的后端 ──────────────────
step 15 "转发已跑着的后端（external backend）"
if [ -n "$UPSTREAM_PORT" ]; then
  code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ2" -X POST "$BASE/api/admin/instances" \
    -H "Origin: $BASE" -H 'Content-Type: application/json' \
    -d "{\"user\":\"$USER_NAME\",\"tool\":\"$EXT\"}")"
  [ "$code" = "201" ] || fail "start forward = $code, want 201"

  body="$(curl -fsS -b "$CJ" "$BASE/proxy/$USER_NAME/$EXT/")"
  # The body also carries the proxy's <base> + polyfill injection — the same
  # rewriting a static card gets, which is the point (one forwarding pipeline).
  case "$body" in *upstream-ok*) ;; *) fail "forwarded body = '$body', want it to contain upstream-ok" ;; esac

  code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ2" -X POST "$BASE/api/admin/instances/$USER_NAME-$EXT-svc/stop" \
    -H "Origin: $BASE")"
  [ "$code" = "200" ] || fail "stop forward = $code, want 200"
  # SRCOS stops nothing it did not start.
  [ "$(curl -fsS "http://127.0.0.1:$UPSTREAM_PORT/")" = "upstream-ok" ] \
    || fail "SRCOS stopped an upstream it does not own"
  grep -rq '"action":"instance.forwarded"' "$AUDDIR" 2>/dev/null || fail "forwarding not audited"
  pass "转发可用；停止只撤路由，上游不受影响；入审计"
else
  info "  （无 python3，跳过 external 验证）"
fi

# ── 16. 普通用户自助启动 service + 周期存活对账 ─────────────────
step 16 "普通用户自助启动 service（POST /api/tools/<id>/start）+ 周期存活对账"
if [ -n "$UPSTREAM_PORT" ]; then
  # Start as alice (a normal user's session cookie), not as the admin.
  RESP="$(curl -s -w '\n%{http_code}' -b "$CJ" -X POST "$BASE/api/tools/$SVC/start" \
    -H "Origin: $BASE" -H 'Content-Type: application/json' -d '{}')"
  code="$(printf '%s' "$RESP" | tail -1)"
  [ "$code" = "201" ] || fail "user start service = $code: $(printf '%s' "$RESP" | head -1)"
  USVC_INST="$(printf '%s' "$RESP" | head -1 | grep -o '"instanceId":"[^"]*"' | head -1 | cut -d'"' -f4)"
  [ -n "$USVC_INST" ] || fail "could not read the instance id from the start response"
  contains "$(printf '%s' "$RESP" | head -1)" '"state":"running"' \
    || fail "self-service start did not report running: $(printf '%s' "$RESP" | head -1)"
  code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ" "$BASE/proxy/$USER_NAME/$SVC/")"
  [ "$code" = "200" ] || fail "self-started service = $code, want 200"
  grep -rq '"action":"instance.started"' "$AUDDIR" 2>/dev/null || fail "self-service start not audited"
  pass "普通用户可自助启动并访问（$USVC_INST）"

  # ADR-033: same params -> no-op (no second process), different params -> 409,
  # restart -> a new process under the same deterministic id, audited.
  RESP2="$(curl -s -w '\n%{http_code}' -b "$CJ" -X POST "$BASE/api/tools/$SVC/start" \
    -H "Origin: $BASE" -H 'Content-Type: application/json' -d '{}')"
  [ "$(printf '%s' "$RESP2" | tail -1)" = "201" ] || fail "same-param start failed"
  contains "$(printf '%s' "$RESP2" | head -1)" '"noOp":true' || fail "same-param start must be a no-op"
  code3="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ" -X POST "$BASE/api/tools/$SVC/start" \
    -H "Origin: $BASE" -H 'Content-Type: application/json' -d '{"resources":{"memory":"1Mi"}}')"
  [ "$code3" = "409" ] || fail "different-param start = $code3, want 409"
  RESP4="$(curl -s -w '\n%{http_code}' -b "$CJ" -X POST "$BASE/api/tools/$SVC/restart" \
    -H "Origin: $BASE" -H 'Content-Type: application/json' -d '{}')"
  [ "$(printf '%s' "$RESP4" | tail -1)" = "201" ] || fail "restart = $(printf '%s' "$RESP4" | tail -1): $(printf '%s' "$RESP4" | head -1)"
  contains "$(printf '%s' "$RESP4" | head -1)" "\"instanceId\":\"$USVC_INST\"" || fail "restart must keep the instance id"
  grep -rq '"action":"instance.restarted"' "$AUDDIR" 2>/dev/null || fail "restart not audited"
  pass "同参 no-op / 不同参 409 / restart 同 id 且入审计"

  # The stop button on the pages uses the cancel endpoint; cover it too.
  code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ" -X POST "$BASE/api/jobs/$USVC_INST/cancel" \
    -H "Origin: $BASE" -H 'Content-Type: application/json' -d '{}')"
  [ "$code" = "200" ] || fail "user cancel = $code, want 200"
  pass "普通用户可自助停止"

  # Liveness: start again, then kill the process behind SRCOS's back. The
  # periodic reconcile must settle the record (no gateway restart required).
  curl -s -o /dev/null -b "$CJ" -X POST "$BASE/api/tools/$SVC/start" \
    -H "Origin: $BASE" -H 'Content-Type: application/json' -d '{}' || fail "restart for liveness failed"
  REC="$DATA/instances/$USVC_INST.yaml"
  limiter="$(grep -m1 '^limiter:' "$REC" | awk '{print $2}')"
  if [ "$limiter" = "systemd-run" ] && command -v systemctl >/dev/null 2>&1; then
    systemctl --user stop "srcos-$USVC_INST" >/dev/null 2>&1 || true
  else
    # Degraded mode: the recorded pid is the only handle.
    pid="$(grep -m1 '^pid:' "$REC" | awk '{print $2}')"
    [ -n "$pid" ] && kill -9 "$pid" 2>/dev/null || true
  fi
  settled=0
  for _ in $(seq 1 60); do
    if grep -q '^state: stopped' "$REC" 2>/dev/null; then settled=1; break; fi
    sleep 0.5
  done
  [ "$settled" = "1" ] || fail "the periodic reconcile did not settle a dead service in 30s"
  # The record is written before the audit line; give the auditor a moment so a
  # fast settle cannot make this assertion flaky.
  orphan_audited=0
  for _ in $(seq 1 20); do
    if grep -rq '"action":"instance.orphaned"' "$AUDDIR" 2>/dev/null; then orphan_audited=1; break; fi
    sleep 0.1
  done
  [ "$orphan_audited" = "1" ] || fail "service orphan not audited"
  pass "服务死后被周期对账结算为 stopped（无需重启网关）"
else
  info "  （无 python3，跳过自助启动与存活对账）"
fi

# ── 17. script 提交只产生一个 job（A2）──────────────────────────
step 17 "job submit <script> 只产生一个 job"
PROVIDED="$TMP/provided-work.sh"
cat > "$PROVIDED" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
: "${SRCOS_WORKSPACE:?}"
OUT="${SRCOS_WORKSPACE}/out"
mkdir -p "$OUT"
echo "script-submit-ok"
echo "from-provided-script" > "$OUT/result.txt"
SH
chmod +x "$PROVIDED"

SUBMIT_OUT="$("$BIN" job submit -d "$CFG" --tools-dir "$TOOLS" --user "$USER_NAME" \
  -n "script $(date +%H:%M:%S)" --tool "$SCRIPT_TOOL" --output /workspace/out "$PROVIDED")" \
  || fail "script job submit failed"
SJOB="$(printf '%s\n' "$SUBMIT_OUT" | awk '/^submitted /{print $2; exit}')"
[ -n "$SJOB" ] || fail "could not read the script job id"
SINST="$USER_NAME-$SCRIPT_TOOL-$SJOB"
JOBCOUNT="$(find "$DATA/ws/$USER_NAME/$SCRIPT_TOOL/jobs" -name job.json 2>/dev/null | wc -l | tr -d ' ')"
[ "$JOBCOUNT" = "1" ] || fail "script submit created $JOBCOUNT job.json files, want exactly 1"
for _ in $(seq 1 $((TIMEOUT * 2))); do
  if grep -q '^state: succeeded' "$DATA/instances/$SINST.yaml" 2>/dev/null; then break; fi
  if grep -qE '^state: (failed|stopped)' "$DATA/instances/$SINST.yaml" 2>/dev/null; then
    fail "script job ended as $(grep '^state:' "$DATA/instances/$SINST.yaml")"
  fi
  sleep 0.5
done
grep -q '^state: succeeded' "$DATA/instances/$SINST.yaml" 2>/dev/null \
  || fail "script job did not succeed"
grep -q 'script-submit-ok' "$DATA/logs/$USER_NAME/$SCRIPT_TOOL/$SJOB.log" \
  || fail "the provided script did not run (tool entry should not have been used)"
pass "one job.json, provided script ran, succeeded ($SINST)"

# ── 18. Task UI 交接：状态 JSON + 产物清单（B1/B2）─────────────
step 18 "GET /api/jobs/<id> 与 /artifacts"
STATUS_JSON="$(curl -fsS -b "$CJ" "$BASE/api/jobs/$SINST")" \
  || fail "status endpoint failed"
contains "$STATUS_JSON" '"state":"succeeded"' \
  || fail "status is not succeeded: $STATUS_JSON"
contains "$STATUS_JSON" '"exitCode":0' \
  || fail "status has no exitCode 0: $STATUS_JSON"
contains "$STATUS_JSON" "\"artifacts\":\"/api/jobs/$SINST/artifacts\"" \
  || fail "status links are missing the artifacts endpoint: $STATUS_JSON"
pass "status JSON answers state/exitCode/links"

ARTS_JSON="$(curl -fsS -b "$CJ" "$BASE/api/jobs/$SINST/artifacts")" \
  || fail "artifacts endpoint failed"
contains "$ARTS_JSON" '"path":"/workspace/out"' \
  || fail "artifacts missing /workspace/out: $ARTS_JSON"
contains "$ARTS_JSON" '"exists":true' \
  || fail "artifact is not reported as existing: $ARTS_JSON"
contains "$ARTS_JSON" "srcos://file/workspace/out?tool=$SCRIPT_TOOL" \
  || fail "artifact has no viewer address: $ARTS_JSON"
# The old log endpoint keeps working alongside the new ones.
http_contains 'script-submit-ok' -b "$CJ" "$BASE/api/jobs/$SINST/logs" \
  || fail "log endpoint stopped working"
pass "artifacts carry exists + srcos:// addr; /logs unchanged"

# ── 19. 网关提交的 task 解析 environment（A3）────────────────────
step 19 "网关提交带 environment 的 task"
RESP="$(curl -s -w '\n%{http_code}' -b "$CJ" -X POST "$BASE/api/jobs" \
  -H "Origin: $BASE" -H 'Content-Type: application/json' \
  -d "{\"tool\":\"$ENV_TOOL\"}")"
code="$(printf '%s' "$RESP" | tail -1)"
[ "$code" = "201" ] || fail "environment task submit = $code: $(printf '%s' "$RESP" | head -1)"
EINST="$(printf '%s' "$RESP" | head -1 | grep -o '"instanceId":"[^"]*"' | head -1 | cut -d'"' -f4)"
[ -n "$EINST" ] || fail "could not read the environment task instance id"
for _ in $(seq 1 $((TIMEOUT * 2))); do
  if grep -q '^state: succeeded' "$DATA/instances/$EINST.yaml" 2>/dev/null; then break; fi
  if grep -qE '^state: (failed|stopped)' "$DATA/instances/$EINST.yaml" 2>/dev/null; then
    fail "environment task ended as $(grep '^state:' "$DATA/instances/$EINST.yaml") — $(grep '^error:' "$DATA/instances/$EINST.yaml" || true)"
  fi
  sleep 0.5
done
grep -q '^state: succeeded' "$DATA/instances/$EINST.yaml" 2>/dev/null \
  || fail "environment task did not succeed"
grep -rq 'env-mark=from-env' "$DATA/logs/$USER_NAME/$ENV_TOOL/" 2>/dev/null \
  || fail "the environment's variables were not applied"
pass "gateway-submitted task resolved $ENV_ID and succeeded ($EINST)"


if [ "$SANDBOX" = "bwrap" ]; then
# ── 20. type: path / /api/paths 的 storage 闭包（B6）────────────
step 20 "type: path + /api/paths 的 storage 闭包"
PATHS_JSON="$(curl -fsS -b "$CJ" "$BASE/api/paths?tool=$PATH_TOOL&input=input_dir")" \
  || fail "/api/paths failed"
contains "$PATHS_JSON" '"path":"/data"' \
  || fail "path listing did not start at /data: $PATHS_JSON"
contains "$PATHS_JSON" '"name":"ref"' \
  || fail "path listing is missing ref/: $PATHS_JSON"

RESP="$(curl -s -w '\n%{http_code}' -b "$CJ" -X POST "$BASE/api/jobs" \
  -H "Origin: $BASE" -H 'Content-Type: application/json' \
  -d "{\"tool\":\"$PATH_TOOL\",\"params\":{\"input_dir\":\"/data/ref\"}}")"
code="$(printf '%s' "$RESP" | tail -1)"
[ "$code" = "201" ] || fail "path submit = $code: $(printf '%s' "$RESP" | head -1)"
PINST="$(printf '%s' "$RESP" | head -1 | grep -o '"instanceId":"[^"]*"' | head -1 | cut -d'"' -f4)"
[ -n "$PINST" ] || fail "could not read the path task instance id"
for _ in $(seq 1 $((TIMEOUT * 2))); do
  if grep -q '^state: succeeded' "$DATA/instances/$PINST.yaml" 2>/dev/null; then break; fi
  if grep -qE '^state: (failed|stopped)' "$DATA/instances/$PINST.yaml" 2>/dev/null; then
    fail "path task ended as $(grep '^state:' "$DATA/instances/$PINST.yaml") — $(grep '^error:' "$DATA/instances/$PINST.yaml" || true)"
  fi
  sleep 0.5
done
grep -q '^state: succeeded' "$DATA/instances/$PINST.yaml" 2>/dev/null \
  || fail "path task did not succeed"
grep -rq 'input-dir=/data/ref' "$DATA/logs/$USER_NAME/$PATH_TOOL/" 2>/dev/null \
  || fail "the path value did not reach the sandbox as /data/ref"
grep -rq 'genes.tsv' "$DATA/logs/$USER_NAME/$PATH_TOOL/" 2>/dev/null \
  || fail "the tool could not read the mounted storage"

# A path outside the declared storage must be refused at the write path.
code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ" -X POST "$BASE/api/jobs" \
  -H "Origin: $BASE" -H 'Content-Type: application/json' \
  -d "{\"tool\":\"$PATH_TOOL\",\"params\":{\"input_dir\":\"/workspace/out\"}}")"
[ "$code" = "400" ] || fail "out-of-storage path = $code, want 400"
pass "picker range is /data, /data/ref runs, /workspace/out is refused ($PINST)"

else
  info "  (sandbox=$SANDBOX: skipped — type: path requires a storage mount, which needs bwrap)"
fi

# ── 21. flow run 重启对账（C3）────────────────────────────────
step 21 "flow run 的 owner 已死 → interrupted"
grep -q '^state: interrupted' "$DATA/flows/$USER_NAME/runs/e2e-run-interrupted/flowrun.yaml" \
  || fail "the orphaned flow run was not marked interrupted"
grep -q 'flow resume' "$DATA/flows/$USER_NAME/runs/e2e-run-interrupted/flowrun.yaml" \
  || fail "the interrupted flow run has no recovery hint"
FLOW_STATUS="$("$BIN" flow status -d "$CFG" --tools-dir "$TOOLS" --user "$USER_NAME")"
contains "$FLOW_STATUS" 'interrupted' || fail "flow status does not show the interrupted run"
pass "orphaned flow run marked interrupted with a resume hint"

# ── 22. 运维面：healthz / readyz / metrics ─────────────────────
step 22 "healthz / readyz / metrics（无需认证）"
[ "$(curl -s -o /dev/null -w '%{http_code}' "$BASE/-/healthz")" = "200" ] \
  || fail "/-/healthz is not 200"
http_matches '^ok' "$BASE/-/healthz" || fail "/-/healthz body"
curl -fsS -D - -o /dev/null "$BASE/-/healthz" >/dev/null 2>&1 || true
curl -fsS -D "$TMP/hz-headers" -o /dev/null "$BASE/-/healthz"
grep -qi '^X-Request-ID:' "$TMP/hz-headers" || fail "/-/healthz has no X-Request-ID"
[ "$(curl -fsS -D - -o /dev/null -H 'X-Request-ID: e2e-trace-1' "$BASE/-/healthz" | tr -d '\r' | awk -F': ' 'tolower($1)=="x-request-id"{print $2}')" = "e2e-trace-1" ] \
  || fail "a valid X-Request-ID was not echoed"
READY_JSON="$(curl -fsS "$BASE/-/readyz")" || fail "/-/readyz is not 200"
contains "$READY_JSON" '"ready":true' || fail "readyz is not ready: $READY_JSON"
METRICS="$(curl -fsS "$BASE/-/metrics")" || fail "/-/metrics is not 200"
contains "$METRICS" 'srcos_up 1' || fail "metrics has no srcos_up line"
contains "$METRICS" 'srcos_build_info' || fail "metrics has no build info"
matches "$METRICS" 'srcos_instances\{state="succeeded"\} [0-9]+' || fail "metrics has no instance states"
pass "healthz/readyz/metrics answer without a session"

# ── 23. srcos doctor（离线自检）────────────────────────────────
step 23 "srcos doctor 离线自检"
"$BIN" doctor -d "$CFG" --tools-dir "$TOOLS" --flows-dir "$TMP/flows" > "$TMP/doctor.log" 2>&1 \
  || fail "doctor reported a failure: $(cat "$TMP/doctor.log")"
grep -q 'OK   claims' "$TMP/doctor.log" || fail "doctor did not check the claim lease"
grep -q 'OK   storages' "$TMP/doctor.log" || fail "doctor did not check storages"
pass "doctor checks config/data/claims/tools/storages/environments/flows"

# ── 24. svc reconcile 的部分失败必须非零退出 ──────────────────
step 24 "svc reconcile 的部分失败必须非零退出"
# A record whose tool package does not exist is configuration drift: reconcile
# cannot adopt or settle it, so an ops script must see a non-zero exit instead
# of a warning.
cat > "$DATA/instances/alice-ghost-svc.yaml" <<'YAML'
id: alice-ghost-svc
user: alice
tool: ghost
kind: service
state: running
backend: local
sandbox: none
endpoint: 127.0.0.1:20999
route_path: /proxy/alice/ghost
log_path: /tmp/ghost.log
work_dir: /tmp
started_at: 2026-01-01T00:00:00Z
YAML
if "$BIN" svc reconcile -d "$CFG" --tools-dir "$TOOLS" --user "$USER_NAME" \
  >"$TMP/reconcile.out" 2>"$TMP/reconcile.err"; then
  fail "svc reconcile 带着一个缺工具包的实例仍退出 0"
fi
grep -q ghost "$TMP/reconcile.err" || fail "stderr 必须点名 ghost（实际：$(cat "$TMP/reconcile.err")"
rm -f "$DATA/instances/alice-ghost-svc.yaml"
pass "reconcile 先打印结果，再报错并退出非零"

# ── 25. job list 的 --user/--tool 真的过滤 ─────────────────────
step 25 "job list --user/--tool 真的过滤"
JOB_LIST="$("$BIN" job list -d "$CFG" --user "$USER_NAME" --tool "$TOOL")"
contains "$JOB_LIST" "$INSTANCE" || fail "--user/--tool 把目标实例过滤掉了"
contains "$("$BIN" job list -d "$CFG" --user nobody-here)" 'no instances match' || fail "--user 没有生效（不存在的用户仍列出了实例）"
contains "$("$BIN" job list -d "$CFG" --tool ghost-tool)" 'no instances match' || fail "--tool 没有生效"
pass "job list 按 user/tool 过滤，空结果给出明确提示"

# ── 26. 提交事实入记录 + 同参数重跑（ADR-030）──────────────────
step 26 "提交事实入记录 + 同参数重跑（ADR-030）"
STATUS_JSON="$(curl -fsS -b "$CJ" "$BASE/api/jobs/$INSTANCE")" \
  || fail "status endpoint failed for submission facts"
contains "$STATUS_JSON" '"params":{"ticks":"3"}' \
  || fail "status JSON lacks the recorded params: $STATUS_JSON"
contains "$STATUS_JSON" '"toolVersion":"0.0.1"' \
  || fail "status JSON lacks the recorded tool version: $STATUS_JSON"
http_contains '同参数重跑' -b "$CJ" "$BASE/tasks/$INSTANCE" \
  || fail "detail page has no rerun button for a finished interface task"
http_contains '提交参数' -b "$CJ" "$BASE/tasks/$INSTANCE" \
  || fail "detail page has no params section"
pass "详情与 API 都展示记录的参数/版本"

RESP="$(curl -s -w '\n%{http_code}' -b "$CJ" -X POST "$BASE/api/jobs/$INSTANCE/rerun" \
  -H "Origin: $BASE" -H 'Content-Type: application/json' -d '{}')"
code="$(printf '%s' "$RESP" | tail -1)"
[ "$code" = "201" ] || fail "rerun = $code: $(printf '%s' "$RESP" | head -1)"
RINST="$(printf '%s' "$RESP" | head -1 | grep -o '"instanceId":"[^"]*"' | head -1 | cut -d'"' -f4)"
[ -n "$RINST" ] && [ "$RINST" != "$INSTANCE" ] || fail "rerun did not create a new instance"
for _ in $(seq 1 $((TIMEOUT * 2))); do
  if grep -q '^state: succeeded' "$DATA/instances/$RINST.yaml" 2>/dev/null; then break; fi
  if grep -qE '^state: (failed|stopped)' "$DATA/instances/$RINST.yaml" 2>/dev/null; then
    fail "rerun ended as $(grep '^state:' "$DATA/instances/$RINST.yaml")"
  fi
  sleep 0.5
done
grep -q '^state: succeeded' "$DATA/instances/$RINST.yaml" 2>/dev/null || fail "rerun did not succeed"
grep -q 'params:' "$DATA/instances/$RINST.yaml" || fail "rerun record lacks params"
grep -rq '"rerun_of"' "$AUDDIR" 2>/dev/null || fail "rerun not linked in audit (rerun_of)"
pass "重跑产生新实例并成功，审计带 rerun_of（$RINST）"

# A script submission's work.sh is tool-writable: rerun must refuse it.
RESP="$(curl -s -w '\n%{http_code}' -b "$CJ" -X POST "$BASE/api/jobs/$SINST/rerun" \
  -H "Origin: $BASE" -H 'Content-Type: application/json' -d '{}')"
code="$(printf '%s' "$RESP" | tail -1)"
[ "$code" = "400" ] || fail "script-job rerun = $code, want 400"
contains "$(printf '%s' "$RESP" | head -1)" 'script' || fail "script refusal must say why"
pass "脚本作业拒绝重跑（work.sh 工具可写）"

# Log search / error jump (UI review P2): the filter runs server-side over the
# same bounded tail, and the counts travel as headers so the body stays `| grep`-able.
LOG_TAIL="$(curl -fsS -b "$CJ" "$BASE/api/jobs/$INSTANCE/logs")"
contains "$LOG_TAIL" 'tick 1' || fail "the plain log tail lost its lines"
LOG_MATCH="$(curl -fsS -D "$TMP/log-h" -b "$CJ" "$BASE/api/jobs/$INSTANCE/logs?q=TICK")"
contains "$LOG_MATCH" 'tick' || fail "the case-insensitive query found nothing"
grep -qi '^X-SRCOS-Log-Matches: [1-9]' "$TMP/log-h" || fail "filtered tail has no match count header"
contains "$LOG_MATCH" 'start' && fail "the filter kept a non-matching line"
LOG_ERR="$(curl -fsS -D "$TMP/err-h" -b "$CJ" "$BASE/api/jobs/$INSTANCE/logs?errors=1")"
grep -qi '^X-SRCOS-Log-Lines: [1-9]' "$TMP/err-h" || fail "errors-only tail has no line count"
http_contains '只看出错行' -b "$CJ" "$BASE/tasks/$INSTANCE" || fail "the task page has no log search form"
http_contains '匹配' -b "$CJ" "$BASE/tasks/$INSTANCE?q=tick" || fail "a filtered page shows no match count"
pass "日志可搜索/过滤，不受 pipefail 影响"

# Upload (UI review P2): the write half of the resource protocol. The security
# design is docs/plans/2026-12-12-upload-security-review.md.
UP_FILE="$TMP/upload-me.txt"
printf 'uploaded one\n' > "$UP_FILE"
RESP="$(curl -s -w '\n%{http_code}' -b "$CJ" -X POST "$BASE/api/resources/upload" \
  -H "Origin: $BASE" \
  -F 'src=srcos://file/home' -F "file=@$UP_FILE")"
code="$(printf '%s' "$RESP" | tail -1)"
[ "$code" = "201" ] || fail "upload = $code: $(printf '%s' "$RESP" | head -1)"
contains "$(printf '%s' "$RESP" | head -1)" '"bytes":13' || fail "upload did not report the byte count"
http_contains 'uploaded one' -b "$CJ" "$BASE/api/resources/raw?src=srcos%3A%2F%2Ffile%2Fhome%2Fupload-me.txt" \
  || fail "the uploaded file is not readable through the viewer"
# 0644, never executable.
UP_MODE="$(stat -c '%a' "$DATA/homes/$USER_NAME/upload-me.txt" 2>/dev/null || stat -f '%Lp' "$DATA/homes/$USER_NAME/upload-me.txt")"
[ "$UP_MODE" = "644" ] || fail "uploaded file mode = $UP_MODE, want 644"
# Collision is a 409 unless overwrite is explicit.
code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ" -X POST "$BASE/api/resources/upload" \
  -H "Origin: $BASE" -F 'src=srcos://file/home' -F "file=@$UP_FILE")"
[ "$code" = "409" ] || fail "second upload = $code, want 409"
code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ" -X POST "$BASE/api/resources/upload" \
  -H "Origin: $BASE" -F 'src=srcos://file/home' -F 'overwrite=1' -F "file=@$UP_FILE")"
[ "$code" = "201" ] || fail "overwrite upload = $code, want 201"
# A read-only storage refuses the write (the mount mode is the authority).
code="$(curl -s -o /dev/null -w '%{http_code}' -b "$CJ" -X POST "$BASE/api/resources/upload" \
  -H "Origin: $BASE" -F 'src=srcos://file/data/ref' -F "file=@$UP_FILE")"
[ "$code" = "403" ] || fail "upload into a ro storage = $code, want 403"
# And it is audited.
grep -rq '"action":"upload"' "$AUDDIR" 2>/dev/null || fail "upload not audited"
pass "上传：201/409/覆盖/只读拒绝/0644/审计"

# Resource chooser (UI review G9): never-used workspaces collapse, entry counts
# and the recent-file list are real (bounded walks, not decoration).
http_contains '空工作区' -b "$CJ" "$BASE/view" || fail "empty workspaces are not collapsed"
http_contains '最近文件' -b "$CJ" "$BASE/view" || fail "the chooser has no recent files section"
http_contains 'upload-me.txt' -b "$CJ" "$BASE/view" || fail "the uploaded file is not among the recent files"
pass "资源页折叠空工作区并列出最近文件"

# ── 27. 首页聚合（P0-2）───────────────────────────────────
step 27 "首页聚合：最近任务 + 工具入口"
# The home page reads the scan-tick snapshot (10s tick, 30s TTL), so a just-
# finished instance can lag by one tick by design. Poll instead of demanding
# read-your-writes from a cached surface.
HOME_HTML=""
for _ in $(seq 1 30); do
  HOME_HTML="$(curl -fsS -b "$CJ" "$BASE/")" || fail "dashboard fetch failed"
  if contains "$HOME_HTML" "/tasks/$RINST" && contains "$HOME_HTML" 'pf-chip'; then break; fi
  sleep 0.5
done
contains "$HOME_HTML" '最近任务' || fail "dashboard has no recent-tasks block"
contains "$HOME_HTML" "/tasks/$RINST" || fail "recent tasks miss the rerun instance (even after a tick)"
contains "$HOME_HTML" 'pf-chip' || fail "dashboard has no tool quick links"
contains "$HOME_HTML" '工具目录' || fail "empty/CTA guidance must point at the tool catalogue"
pass "首页展示最近任务与工具入口（快照最终一致，≤一个 tick）"

# ── 28. 表单配额可见 + 高级选项（P0-3）──────────────────────
step 28 "表单配额可见 + 资源高级选项"
FORM_HTML="$(curl -fsS -b "$CJ" "$BASE/tools/$TOOL")" || fail "tool form fetch failed"
contains "$FORM_HTML" '当前占用 / 配额' || fail "form has no quota line"
contains "$FORM_HTML" '核' || fail "quota line lacks the CPU dimension"
contains "$FORM_HTML" '高级选项' || fail "resources are not under an advanced section"
pass "表单显示配额/占用，资源收进高级选项"

# ── 29. 用户侧流程运行页 + resume/cancel（ADR-031）──────────────
step 29 "用户侧 /flows 页面与 resume/cancel 端点（ADR-031）"
# A run WITH an archived definition: the page must draw the graph from it.
ARUN=e2e-run-archived
mkdir -p "$DATA/flows/$USER_NAME/runs/$ARUN/nodes/count"
cat > "$DATA/flows/$USER_NAME/runs/$ARUN/flowrun.yaml" <<YAML
flow_id: e2e-flow
flow_version: 1.0.0
user: $USER_NAME
id: $ARUN
samples: 1
state: failed
started_at: 2026-12-01T00:00:00Z
ended_at: 2026-12-01T00:01:00Z
nodes:
  - id: count
    state: succeeded
    attempts: 1
  - id: qc
    state: failed
    attempts: 2
YAML
mkdir -p "$DATA/flow-defs/$USER_NAME/$ARUN"
cat > "$DATA/flow-defs/$USER_NAME/$ARUN/flow.yaml" <<YAML
schemaVersion: 1
id: e2e-flow
version: 1.0.0
name: E2E flow
nodes:
  - {id: count, tool: demo}
  - {id: qc, tool: demo, depends_on: [count]}
YAML

FLOWS_HTML="$(curl -fsS -b "$CJ" "$BASE/flows")" || fail "/flows is not 200"
contains "$FLOWS_HTML" "$ARUN" || fail "/flows does not list the archived run"
RUN_HTML="$(curl -fsS -b "$CJ" "$BASE/flows/$ARUN")" || fail "/flows/<id> is not 200"
contains "$RUN_HTML" '<svg' || fail "the run page does not draw the DAG"
contains "$RUN_HTML" '定义未归档' && fail "an archived run must not claim the definition is missing"
pass "归档的运行画出执行图"

# The interrupted run written at setup has NO archive: the page must say so and
# must not draw a graph from today's flow.yaml.
NARCH_HTML="$(curl -fsS -b "$CJ" "$BASE/flows/e2e-run-interrupted")" || fail "/flows/<interrupted> is not 200"
contains "$NARCH_HTML" '定义未归档' || fail "an unarchived run must say the definition is not archived"
contains "$NARCH_HTML" '<svg' && fail "an unarchived run must not draw a graph"
pass "未归档的运行不画图，并说明原因"

# Cancel a (dead-owner) running run through the web endpoint: the flag lands,
# the record is cancelled, and the audit records it.
CRUN=e2e-run-to-cancel
mkdir -p "$DATA/flows/$USER_NAME/runs/$CRUN"
cat > "$DATA/flows/$USER_NAME/runs/$CRUN/flowrun.yaml" <<YAML
flow_id: e2e-flow
user: $USER_NAME
id: $CRUN
samples: 1
state: running
started_at: 2026-12-01T00:00:00Z
owner_pid: 999999
owner_start: 1
nodes:
  - id: count
    state: running
YAML
RESP="$(curl -s -w '\n%{http_code}' -b "$CJ" -X POST "$BASE/api/flows/runs/$CRUN/cancel" \
  -H "Origin: $BASE" -H 'Content-Type: application/json' -d '{}')"
code="$(printf '%s' "$RESP" | tail -1)"
[ "$code" = "202" ] || fail "flow cancel = $code: $(printf '%s' "$RESP" | head -1)"
grep -q '^state: cancelled' "$DATA/flows/$USER_NAME/runs/$CRUN/flowrun.yaml" \
  || fail "the cancelled run was not marked cancelled"
grep -rq '"action":"cancel_flow"' "$AUDDIR" 2>/dev/null || fail "flow cancel not audited"
pass "网页 cancel 写标志并标记记录，且入审计"

# Resume on a cancelled run must be refused by the shared rule (its cancel flag
# stays); the API surfaces that as a 400 with the reason.
RESP="$(curl -s -w '\n%{http_code}' -b "$CJ" -X POST "$BASE/api/flows/runs/$CRUN/resume" \
  -H "Origin: $BASE" -H 'Content-Type: application/json' -d '{}')"
code="$(printf '%s' "$RESP" | tail -1)"
[ "$code" = "400" ] || fail "resume of a cancelled run = $code, want 400"
RERUN_ERR="$(printf '%s' "$RESP" | head -1)"
shopt -s nocasematch
contains "$RERUN_ERR" 'cancel' || fail "the refusal must name the cancel flag"
shopt -u nocasematch
pass "已取消的运行拒绝 resume（与 CLI 同一条规则）"

# ── 30. 任务状态可见性（notification plan §2）────────────────────
step 30 "任务状态可见性：标题计数 + 产物入口"
# A sleep task gives a deterministic "unfinished" window: while it runs, the
# /tasks tab title must carry the count (the 30s refresh makes it observable).
SLEEP_SH="$TMP/sleep-work.sh"
cat > "$SLEEP_SH" <<'SH'
#!/usr/bin/env bash
set -euo pipefail
: "${SRCOS_WORKSPACE:?}"
mkdir -p "${SRCOS_WORKSPACE}/out"
sleep 2
echo "sleep-done" > "${SRCOS_WORKSPACE}/out/result.txt"
SH
chmod +x "$SLEEP_SH"
SUBMIT_OUT="$("$BIN" job submit -d "$CFG" --tools-dir "$TOOLS" --user "$USER_NAME" \
  -n "notify sleep" --tool "$SCRIPT_TOOL" --output /workspace/out "$SLEEP_SH")" \
  || fail "sleep job submit failed"
NJID="$(printf '%s\n' "$SUBMIT_OUT" | awk '/^submitted /{print $2; exit}')"
[ -n "$NJID" ] || fail "could not read the sleep job id"
NINST="$USER_NAME-$SCRIPT_TOOL-$NJID"
# The instance record appears when the queue claims the job; poll until the
# title shows it (snapshot consumers are eventually consistent, ≤ one tick).
for _ in $(seq 1 $((TIMEOUT * 2))); do
  TASKS_HTML="$(curl -fsS -b "$CJ" "$BASE/tasks")" || fail "/tasks fetch failed"
  if contains "$TASKS_HTML" '<title>任务（'; then break; fi
  sleep 0.5
done
contains "$TASKS_HTML" '<title>任务（' || fail "live list title carries no unfinished count"
for _ in $(seq 1 $((TIMEOUT * 2))); do
  if grep -q '^state: succeeded' "$DATA/instances/$NINST.yaml" 2>/dev/null; then break; fi
  if grep -qE '^state: (failed|stopped)' "$DATA/instances/$NINST.yaml" 2>/dev/null; then
    fail "sleep job ended as $(grep '^state:' "$DATA/instances/$NINST.yaml")"
  fi
  sleep 0.5
done
grep -q '^state: succeeded' "$DATA/instances/$NINST.yaml" 2>/dev/null || fail "sleep job did not succeed"
# Everything else in this script has finished by now, so the count must drop
# (the site title is config-driven, so assert the shape, not a hardcoded name).
TASKS_HTML="$(curl -fsS -b "$CJ" "$BASE/tasks")" || fail "/tasks fetch failed"
contains "$TASKS_HTML" '<title>任务（' && fail "finished list must drop the count from the title"
contains "$TASKS_HTML" '<title>任务 — ' || fail "finished list must keep the plain title"
contains "$TASKS_HTML" "href=\"/tasks/$NINST#artifacts\"" || fail "artifacts cell is not a link to #artifacts"
http_contains 'id="artifacts"' -b "$CJ" "$BASE/tasks/$NINST" || fail "detail page has no artifacts anchor"
pass "标题计数随生命周期出现/消失，产物列可点且有锚点"

# ── 31. 默认产物路径（ADR-032）：不带 --output 的提交也有产物 ─────────────
step 31 "默认产物路径：不声明 outputs → /workspace/out/<name> + SRCOS_OUTPUT_*"
DEF_OUT="$("$BIN" job submit -d "$CFG" --tools-dir "$TOOLS" --user "$USER_NAME" \
  -n "e2e default outputs" --tool "$TOOL" --param ticks=2)" \
  || fail "job submit without --output failed"
DJID="$(printf '%s\n' "$DEF_OUT" | awk '/^submitted /{print $2; exit}')"
[ -n "$DJID" ] || fail "could not read the default-output job id"
DINST="$USER_NAME-$TOOL-$DJID"
for _ in $(seq 1 $((TIMEOUT * 2))); do
  if grep -q '^state: succeeded' "$DATA/instances/$DINST.yaml" 2>/dev/null; then break; fi
  if grep -qE '^state: (failed|stopped)' "$DATA/instances/$DINST.yaml" 2>/dev/null; then
    fail "default-output job ended as $(grep '^state:' "$DATA/instances/$DINST.yaml") — $(grep '^error:' "$DATA/instances/$DINST.yaml" || true)"
  fi
  sleep 0.5
done
grep -q '^state: succeeded' "$DATA/instances/$DINST.yaml" 2>/dev/null || fail "default-output job did not succeed"
contains "$(cat "$DATA/instances/$DINST.yaml")" '/workspace/out/outs' \
  || fail "the record does not carry the default output path"
[ -f "$DATA/ws/$USER_NAME/$TOOL/out/outs/result.txt" ] \
  || fail "the tool did not write via \$SRCOS_OUTPUT_OUTS into the default location"
# The written job.json is self-describing: the platform filled the defaults.
contains "$(cat "$DATA/ws/$USER_NAME/$TOOL/jobs/$DJID/job.json")" '/workspace/out/outs' \
  || fail "job.json was not written with the effective outputs"
pass "不声明 outputs 的提交：默认路径入记录、产物真写出、job.json 自描述"

# ── 32. 流程产物走 $SRCOS_OUTPUT_*（ADR-032）：provides 与下游同路径 ────────
step 32 "流程节点写 \$SRCOS_OUTPUT_OUTS → provides 通过、产物在流程路径"
mkdir -p "$TMP/flows/e2e-tick-flow"
cat > "$TMP/flows/e2e-tick-flow/flow.yaml" <<YAML
schemaVersion: 1
id: e2e-tick-flow
version: 1.0.0
name: E2E tick flow
nodes:
  - {id: tick, tool: $TOOL}
bindings: []
expose:
  - {node: tick, input: ticks, from: sample.ticks}
YAML
printf 'sample_id,ticks\nS001,2\n' > "$TMP/flow-samples.csv"
"$BIN" flow run e2e-tick-flow -d "$CFG" --tools-dir "$TOOLS" --flows-dir "$TMP/flows" \
  --user "$USER_NAME" --samples "$TMP/flow-samples.csv" --run e2e-tick-run \
  > "$TMP/flow-run.log" 2>&1 || fail "flow run failed: $(tail -5 "$TMP/flow-run.log")"
FLOW_OUT="$DATA/flows/$USER_NAME/runs/e2e-tick-run/nodes/tick/s01-s001/outs/result.txt"
[ -f "$FLOW_OUT" ] || fail "the flow node did not write via \$SRCOS_OUTPUT_OUTS to the flow path ($FLOW_OUT)"
contains "$(cat "$DATA/flows/$USER_NAME/runs/e2e-tick-run/flowrun.yaml")" 'succeeded' \
  || fail "the flow run record does not show success (provides should have passed)"
pass "同一份 work.sh 在流程里写对了路径，provides 通过"

# ── 33. walltime 超时被杀（P0-4 / P1-5）──────────────────────────────
step 33 "walltime 超时的任务被杀并报 exceeded walltime"
WT_SH="$TMP/walltime-work.sh"
printf '#!/bin/sh\nsleep 30\n' > "$WT_SH"
WT_OUT="$("$BIN" job submit -d "$CFG" --tools-dir "$TOOLS" --user "$USER_NAME" \
  -n "e2e walltime" --tool "$SCRIPT_TOOL" --time 0:00:01 "$WT_SH")" \
  || fail "walltime job submit failed"
WTJID="$(printf '%s\n' "$WT_OUT" | awk '/^submitted /{print $2; exit}')"
[ -n "$WTJID" ] || fail "could not read the walltime job id"
WTINST="$USER_NAME-$SCRIPT_TOOL-$WTJID"
for _ in $(seq 1 $((TIMEOUT * 2))); do
  if grep -qE '^state: (failed|stopped|succeeded)' "$DATA/instances/$WTINST.yaml" 2>/dev/null; then break; fi
  sleep 0.5
done
grep -q '^state: failed' "$DATA/instances/$WTINST.yaml" 2>/dev/null \
  || fail "a task outliving its walltime must end failed: $(grep '^state:' "$DATA/instances/$WTINST.yaml" || true)"
contains "$(cat "$DATA/instances/$WTINST.yaml")" 'exceeded walltime' \
  || fail "the verdict must say exceeded walltime: $(grep '^error:' "$DATA/instances/$WTINST.yaml" || true)"
pass "walltime 超时被杀，判决为 exceeded walltime"

echo
printf '\033[32m[e2e] PASS\033[0m  提交 → 队列 → 执行 → 判定 → 日志 → 资源查看 → agent token → 审计 → 管理端 → 启动服务 → 申请审批 → 幂等键 → 审计外发 → 转发 → 自助启动/停止 → 存活对账 → script 单 job → UI 状态/产物 → environment → path 闭包 → flow 重启对账 → healthz/readyz/metrics → doctor → svc reconcile 退出码 → job list 过滤 → 提交事实/重跑 → 日志搜索 → 上传 → 资源页降噪 → 首页聚合 → 表单配额 → 流程运行页 → 任务状态可见性 → 默认产物路径 → 流程产物契约 → walltime 超时\n'
