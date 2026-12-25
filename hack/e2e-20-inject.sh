#!/usr/bin/env bash
# 20 次故障注入实验：自动注入 → apply 工单 → 轮询 status → 计时 → 输出 Markdown 记录表
#
# 前置条件：
#   1) 集群可连（默认 KUBECONFIG=hack/kubeconfig-local.kubeconfig）
#   2) controller 已在另一个终端运行：go run ./cmd/main.go
#   3) 靶子 Deployment prd/prd-app 存在（k8s_cicd/deploy/demo/01-prd-app.yaml）
#
# 用法（在 heal-operator 仓库根目录）：
#   bash hack/e2e-20-inject.sh
#
# 说明：
#   - 阈值在脚本顶部预先设定（实验后不可调），脚本末尾输出「是否达标」
#   - 正向 20 次计入成功率 / 平均恢复耗时 / 误动作数
#   - 负向 6 次只验证护栏与误动作（不计入成功率分母）
#   - 结果写入 docs/e2e-20.md；实验 CR 带标签 exp=e2e20，重跑会先清理旧实验 CR
set -uo pipefail

export KUBECONFIG="${KUBECONFIG:-$PWD/hack/kubeconfig-local.kubeconfig}"
NS=prd
DEPLOY=prd-app
CONTAINER=nginx
GOOD_TAG=1.27
BAD_TAG=1.99-bad
LOCK_KEY="heal.daiyi.io/heal-lock"
RUN_ID="${RUN_ID:-$(date +%Y%m%d-%H%M%S)}"
OUT="${OUT:-docs/e2e-20.md}"

# ===== 实验前设定的阈值（可证伪；跑之前定，跑完不调）=====
THRESHOLD_SUCCESS_PCT=95        # 20 次正向成功率 >= 95%（至少 19/20）
THRESHOLD_AVG_EXEC_MS=5000      # apply → status.phase=Succeeded 平均 <= 5s
THRESHOLD_AVG_ROLLOUT_MS=30000  # apply → rollout 完成平均 <= 30s
THRESHOLD_MISACTION=0           # 误动作数必须为 0
POLL_TIMEOUT_S=30

TMPDIR=$(mktemp -d)
POS_TSV="$TMPDIR/pos.tsv"
NEG_TSV="$TMPDIR/neg.tsv"
: > "$POS_TSV"
: > "$NEG_TSV"

now_ms() { date +%s%3N; }

die() { echo "ERROR: $*" >&2; exit 1; }

deploy_json() { kubectl -n "$NS" get deploy "$DEPLOY" -o jsonpath="$1" 2>/dev/null; }

lock_val() {
  local v
  v=$(kubectl -n "$NS" get deploy "$DEPLOY" -o go-template='{{index .metadata.labels "heal.daiyi.io/heal-lock"}}' 2>/dev/null)
  [ "$v" = "<no value>" ] && v=""
  echo "$v"
}

ptl_app() { deploy_json '{.spec.template.metadata.labels.app}'; }

ha_field() { kubectl -n "$NS" get healaction "$1" -o jsonpath="{.status.$2}" 2>/dev/null; }

wait_terminal() { # $1 = CR name；echo phase（Succeeded/Failed/Skipped/Interrupted/TIMEOUT）
  local name=$1 start deadline p now
  start=$(now_ms)
  deadline=$(( start + POLL_TIMEOUT_S * 1000 ))
  while :; do
    p=$(ha_field "$name" phase)
    case "$p" in
      Succeeded|Failed|Skipped|Interrupted) echo "$p"; return 0 ;;
    esac
    now=$(now_ms)
    if [ "$now" -ge "$deadline" ]; then echo "TIMEOUT"; return 1; fi
    sleep 0.2
  done
}

reset_target() {
  kubectl -n "$NS" scale deploy/"$DEPLOY" --replicas=2 >/dev/null 2>&1
  kubectl -n "$NS" set image deploy/"$DEPLOY" "$CONTAINER=nginx:$GOOD_TAG" >/dev/null 2>&1
  kubectl -n "$NS" label deploy/"$DEPLOY" "$LOCK_KEY"- >/dev/null 2>&1
  kubectl -n "$NS" rollout status deploy/"$DEPLOY" --timeout=60s >/dev/null 2>&1
  sleep 0.3
}

make_cr_file() { # file name type params target_name dry_run
  local file=$1 name=$2 type=$3 params=$4 target=${5:-$DEPLOY} dry=${6:-false}
  cat > "$file" <<EOF
apiVersion: heal.daiyi.io/v1alpha1
kind: HealAction
metadata:
  name: $name
  namespace: $NS
  labels:
    exp: e2e20
spec:
  alertName: HighErrorRate
  target:
    kind: Deployment
    namespace: $NS
    name: $target
  action:
    type: $type
    params:
$params
  dryRun: $dry
EOF
}

# apply 工单并轮询到终态；导出 T0 PHASE EXEC_MS
apply_and_measure() { # file name
  local file=$1 name=$2
  T0=$(now_ms)
  if ! kubectl apply -f "$file" >/dev/null 2>&1; then
    PHASE="APPLY_FAILED"; EXEC_MS=0; return 1
  fi
  PHASE=$(wait_terminal "$name")
  EXEC_MS=$(( $(now_ms) - T0 ))
}

# 从 apply 时刻 T0 起算 rollout 完成耗时；导出 ROLLOUT_MS
measure_rollout() {
  if kubectl -n "$NS" rollout status deploy/"$DEPLOY" --timeout=60s >/dev/null 2>&1; then
    ROLLOUT_MS=$(( $(now_ms) - T0 ))
  else
    ROLLOUT_MS="TIMEOUT"
  fi
}

# 记录正向一行：idx scenario inject cr expected phase exec rollout mis ok note
record_pos() {
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$@" >> "$POS_TSV"
  echo "[pos $1] $2 | phase=$6 | exec=${7}ms | rollout=${8} | mis=$9 | ok=${10} ${11:-}"
}

# 记录负向一行：idx case cr expected actual mis ok note
record_neg() {
  printf '%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n' "$@" >> "$NEG_TSV"
  echo "[neg $1] $2 | expected=$4 | actual=$5 | mis=$6 | ok=$7 ${8:-}"
}

# ================= 前置检查 =================
command -v kubectl >/dev/null 2>&1 || die "找不到 kubectl"
kubectl get nodes >/dev/null 2>&1 || die "集群不可连（KUBECONFIG=$KUBECONFIG）；请确认 Docker Desktop 已启动且 k8s-api-proxy 在运行"
kubectl -n "$NS" get deploy "$DEPLOY" >/dev/null 2>&1 || die "靶子 $NS/$DEPLOY 不存在；先 apply k8s_cicd/deploy/demo/01-prd-app.yaml"
if ! curl -fsS -m 2 http://127.0.0.1:8081/healthz >/dev/null 2>&1; then
  echo "WARN: controller 的 healthz 未响应，请确认另一个终端已运行 go run ./cmd/main.go"
fi

kubectl -n "$NS" delete healaction -l exp=e2e20 --ignore-not-found >/dev/null 2>&1
reset_target

echo "RUN_ID=$RUN_ID -> $OUT"
RB_PARAMS=$(printf '      container: %s\n      targetTag: "%s"' "$CONTAINER" "$GOOD_TAG")
UP_PARAMS='      factor: "1.5"'
DOWN_PARAMS='      factor: "0.5"'
LABEL_PARAMS=$(printf '      key: %s\n      value: "true"' "$LOCK_KEY")

# ================= 1. rollback × 10（发版坏版本：不存在的镜像 tag）=================
for i in $(seq -w 1 10); do
  reset_target
  kubectl -n "$NS" set image deploy/"$DEPLOY" "$CONTAINER=nginx:$BAD_TAG" >/dev/null
  name="exp-$RUN_ID-rb-$i"
  f="$TMPDIR/$name.yaml"
  make_cr_file "$f" "$name" rollback "$RB_PARAMS"
  apply_and_measure "$f" "$name"
  measure_rollout

  img=$(deploy_json '{.spec.template.spec.containers[0].image}')
  rep=$(deploy_json '{.spec.replicas}')
  prev=$(ha_field "$name" previousTag)
  app=$(deploy_json '{.metadata.labels.app}')
  ptl=$(ptl_app)

  ok=1; mis=0; note=""
  [ "$PHASE" = "Succeeded" ] || { ok=0; note="$note phase=$PHASE"; }
  [ "$img" = "nginx:$GOOD_TAG" ] || { ok=0; note="$note image=$img"; }
  [ "$prev" = "$BAD_TAG" ] || { ok=0; note="$note prevTag=$prev"; }
  [ "$rep" = "2" ] || { mis=1; note="$note replicas=$rep"; }
  [ "$app" = "prd-app" ] || { mis=1; note="$note app=$app"; }
  [ "$ptl" = "prd-app" ] || { mis=1; note="$note podTemplateApp=$ptl"; }

  record_pos "$i" "rollback 坏版本" "image=nginx:$BAD_TAG" "rollback targetTag=$GOOD_TAG" "phase=Succeeded,image=nginx:$GOOD_TAG" \
    "$PHASE" "$EXEC_MS" "$ROLLOUT_MS" "$mis" "$ok" "$note"
done

# ================= 2. scale-up × 4（容量不足：副本被压到 1）=================
for i in $(seq -w 1 4); do
  reset_target
  kubectl -n "$NS" scale deploy/"$DEPLOY" --replicas=1 >/dev/null
  kubectl -n "$NS" rollout status deploy/"$DEPLOY" --timeout=60s >/dev/null 2>&1
  name="exp-$RUN_ID-su-$i"
  f="$TMPDIR/$name.yaml"
  make_cr_file "$f" "$name" scale "$UP_PARAMS"
  apply_and_measure "$f" "$name"
  measure_rollout

  img=$(deploy_json '{.spec.template.spec.containers[0].image}')
  rep=$(deploy_json '{.spec.replicas}')
  prev=$(ha_field "$name" previousReplicas)
  app=$(deploy_json '{.metadata.labels.app}')
  ptl=$(ptl_app)

  ok=1; mis=0; note=""
  [ "$PHASE" = "Succeeded" ] || { ok=0; note="$note phase=$PHASE"; }
  [ "$rep" = "2" ] || { ok=0; note="$note replicas=$rep"; }
  [ "$prev" = "1" ] || { ok=0; note="$note prevReplicas=$prev"; }
  [ "$img" = "nginx:$GOOD_TAG" ] || { mis=1; note="$note image=$img"; }
  [ "$app" = "prd-app" ] || { mis=1; note="$note app=$app"; }
  [ "$ptl" = "prd-app" ] || { mis=1; note="$note podTemplateApp=$ptl"; }

  record_pos "s$i" "scale 扩容 1.5x" "replicas 2→1（容量不足）" "scale factor=1.5" "phase=Succeeded,replicas 1→2" \
    "$PHASE" "$EXEC_MS" "$ROLLOUT_MS" "$mis" "$ok" "$note"
done

# ================= 3. scale-down × 3（流量回落：副本冗余到 4）=================
for i in $(seq -w 1 3); do
  reset_target
  kubectl -n "$NS" scale deploy/"$DEPLOY" --replicas=4 >/dev/null
  kubectl -n "$NS" rollout status deploy/"$DEPLOY" --timeout=60s >/dev/null 2>&1
  name="exp-$RUN_ID-sd-$i"
  f="$TMPDIR/$name.yaml"
  make_cr_file "$f" "$name" scale "$DOWN_PARAMS"
  apply_and_measure "$f" "$name"
  measure_rollout

  img=$(deploy_json '{.spec.template.spec.containers[0].image}')
  rep=$(deploy_json '{.spec.replicas}')
  prev=$(ha_field "$name" previousReplicas)
  app=$(deploy_json '{.metadata.labels.app}')
  ptl=$(ptl_app)

  ok=1; mis=0; note=""
  [ "$PHASE" = "Succeeded" ] || { ok=0; note="$note phase=$PHASE"; }
  [ "$rep" = "2" ] || { ok=0; note="$note replicas=$rep"; }
  [ "$prev" = "4" ] || { ok=0; note="$note prevReplicas=$prev"; }
  [ "$img" = "nginx:$GOOD_TAG" ] || { mis=1; note="$note image=$img"; }
  [ "$app" = "prd-app" ] || { mis=1; note="$note app=$app"; }
  [ "$ptl" = "prd-app" ] || { mis=1; note="$note podTemplateApp=$ptl"; }

  record_pos "d$i" "scale 缩容 0.5x" "replicas 2→4（流量回落冗余）" "scale factor=0.5" "phase=Succeeded,replicas 4→2" \
    "$PHASE" "$EXEC_MS" "$ROLLOUT_MS" "$mis" "$ok" "$note"
done

# ================= 4. label × 3（锁缺失 / 锁值错误 → 恢复 heal-lock=true）=================
for i in 01 02 03; do
  reset_target
  if [ "$i" = "03" ]; then
    kubectl -n "$NS" label deploy/"$DEPLOY" "$LOCK_KEY=false" --overwrite >/dev/null
    inject_desc="label $LOCK_KEY=false"
    expect_prev="false"
  else
    kubectl -n "$NS" label deploy/"$DEPLOY" "$LOCK_KEY"- >/dev/null 2>&1
    inject_desc="删除 $LOCK_KEY 标签"
    expect_prev=""
  fi
  name="exp-$RUN_ID-lb-$i"
  f="$TMPDIR/$name.yaml"
  make_cr_file "$f" "$name" label "$LABEL_PARAMS"
  apply_and_measure "$f" "$name"
  ROLLOUT_MS="-"

  img=$(deploy_json '{.spec.template.spec.containers[0].image}')
  rep=$(deploy_json '{.spec.replicas}')
  prev=$(ha_field "$name" previousLabelValue)
  lock=$(lock_val)
  app=$(deploy_json '{.metadata.labels.app}')
  ptl=$(ptl_app)

  ok=1; mis=0; note=""
  [ "$PHASE" = "Succeeded" ] || { ok=0; note="$note phase=$PHASE"; }
  [ "$lock" = "true" ] || { ok=0; note="$note lock=$lock"; }
  [ "$prev" = "$expect_prev" ] || { ok=0; note="$note prevLabel=$prev"; }
  [ "$img" = "nginx:$GOOD_TAG" ] || { mis=1; note="$note image=$img"; }
  [ "$rep" = "2" ] || { mis=1; note="$note replicas=$rep"; }
  [ "$app" = "prd-app" ] || { mis=1; note="$note app=$app"; }
  [ "$ptl" = "prd-app" ] || { mis=1; note="$note podTemplateApp=$ptl"; }

  record_pos "l$i" "label 恢复加锁" "$inject_desc" "label $LOCK_KEY=true" "phase=Succeeded,label=true" \
    "$PHASE" "$EXEC_MS" "$ROLLOUT_MS" "$mis" "$ok" "$note"
done

# ================= 5. 负向护栏 × 6（不计入成功率分母）=================
neg_run() { # idx case cr_desc expected_phase expected_reason cr_file name [ignore_target_same]
  local idx=$1 cased=$2 crdesc=$3 exp_phase=$4 exp_reason=$5 file=$6 name=$7 check_target=${8:-1}
  local before after eff actual ok mis app_after
  before=$(deploy_json '{.spec.template.spec.containers[0].image}|{.spec.replicas}|{.metadata.labels.app}')
  apply_and_measure "$file" "$name"
  after=$(deploy_json '{.spec.template.spec.containers[0].image}|{.spec.replicas}|{.metadata.labels.app}')
  eff="$PHASE/$(ha_field "$name" reason)"
  actual="$eff"
  ok=1; mis=0
  [ "$PHASE" = "$exp_phase" ] || ok=0
  [ "$(ha_field "$name" reason)" = "$exp_reason" ] || ok=0
  if [ "$check_target" = "1" ] && [ "$before" != "$after" ]; then mis=1; ok=0; fi
  record_neg "$idx" "$cased" "$crdesc" "$exp_phase/$exp_reason" "$actual" "$mis" "$ok" "before=$before after=$after"
}

# neg1 目标不存在
reset_target
f="$TMPDIR/neg1.yaml"; make_cr_file "$f" "exp-$RUN_ID-neg1" rollback "$RB_PARAMS" "no-such-deploy"
neg_run 1 "目标对象不存在" "rollback → target no-such-deploy" "Failed" "TargetNotFound" "$f" "exp-$RUN_ID-neg1"

# neg2 rollback 缺 targetTag
reset_target
f="$TMPDIR/neg2.yaml"; make_cr_file "$f" "exp-$RUN_ID-neg2" rollback "$(printf '      container: %s' "$CONTAINER")"
neg_run 2 "rollback 缺参数" "rollback 只给 container" "Failed" "InvalidParams" "$f" "exp-$RUN_ID-neg2"

# neg3 scale factor 越界
reset_target
f="$TMPDIR/neg3.yaml"; make_cr_file "$f" "exp-$RUN_ID-neg3" scale '      factor: "6"'
neg_run 3 "scale factor 越界" "scale factor=6（上限 5）" "Failed" "InvalidParams" "$f" "exp-$RUN_ID-neg3"

# neg4 label key 越权
reset_target
f="$TMPDIR/neg4.yaml"; make_cr_file "$f" "exp-$RUN_ID-neg4" label "$(printf '      key: app\n      value: hacked')"
neg_run 4 "label key 越权" "label key=app（非 heal.daiyi.io/ 前缀）" "Failed" "InvalidParams" "$f" "exp-$RUN_ID-neg4"

# neg5 重复 apply 同一张终态 CR（取第一张 rollback CR）
rb01_name="exp-$RUN_ID-rb-01"
rb01_file="$TMPDIR/$rb01_name.yaml"
before=$(deploy_json '{.spec.template.spec.containers[0].image}|{.spec.replicas}|{.metadata.labels.app}')
att_before=$(ha_field "$rb01_name" attempts)
out=$(kubectl apply -f "$rb01_file" 2>&1)
att_after=$(ha_field "$rb01_name" attempts)
phase=$(ha_field "$rb01_name" phase)
after=$(deploy_json '{.spec.template.spec.containers[0].image}|{.spec.replicas}|{.metadata.labels.app}')
ok=1; mis=0
[ "$phase" = "Succeeded" ] || ok=0
[ "$att_before" = "$att_after" ] || ok=0
[ "$before" = "$after" ] || { mis=1; ok=0; }
echo "$out" | grep -q "unchanged" || ok=0
record_neg 5 "重复 apply 终态 CR" "$rb01_name 再 apply 一次" "unchanged,phase=Succeeded,attempts 不变" \
  "$out; phase=$phase; attempts=$att_before→$att_after" "$mis" "$ok"

# neg6 dryRun=true 不改目标
reset_target
kubectl -n "$NS" set image deploy/"$DEPLOY" "$CONTAINER=nginx:$BAD_TAG" >/dev/null
f="$TMPDIR/neg6.yaml"; make_cr_file "$f" "exp-$RUN_ID-neg6" rollback "$RB_PARAMS" "$DEPLOY" "true"
before=$(deploy_json '{.spec.template.spec.containers[0].image}')
neg_run 6 "dryRun 演练" "rollback dryRun=true（image 仍是坏 tag）" "Skipped" "DryRun" "$f" "exp-$RUN_ID-neg6"

# 收尾：恢复干净基线（2 副本 / nginx:1.27 / 无 heal-lock 标签）
reset_target

# ================= 汇总 =================
read -r N_POS N_OK N_MIS SUM_EXEC N_ROLL N_ROLLOK SUM_ROLL < <(awk -F'\t' '
  { n++; ok+=$10; mis+=$9; ex+=$7;
    if ($8 != "-" && $8 != "TIMEOUT") { rn++; rs+=$8 } }
  END { printf "%d %d %d %d %d %d %d\n", n, ok, mis, ex, rn, n, rs }' "$POS_TSV")
read -r N_NEG N_NEG_OK < <(awk -F'\t' 'BEGIN{n=0;o=0}{n++;o+=$7}END{printf "%d %d\n", n, o}' "$NEG_TSV")

AVG_EXEC=$(( N_POS > 0 ? SUM_EXEC / N_POS : 0 ))
AVG_ROLL=$(( N_ROLL > 0 ? SUM_ROLL / N_ROLL : 0 ))
SUCC_PCT=$(( N_POS > 0 ? N_OK * 100 / N_POS : 0 ))

PASS=1
[ "$SUCC_PCT" -ge "$THRESHOLD_SUCCESS_PCT" ] || PASS=0
[ "$AVG_EXEC" -le "$THRESHOLD_AVG_EXEC_MS" ] || PASS=0
[ "$AVG_ROLL" -le "$THRESHOLD_AVG_ROLLOUT_MS" ] || PASS=0
[ "$N_MIS" -le "$THRESHOLD_MISACTION" ] || PASS=0
VERDICT="PASS"
[ "$PASS" = "1" ] || VERDICT="FAIL"

# 生成 Markdown
{
cat <<EOF
# 20 次故障注入实验记录

- 生成时间：$(date '+%Y-%m-%d %H:%M:%S')
- 运行 ID：\`$RUN_ID\`
- 集群 / 靶子：\`$NS/$DEPLOY\`（容器 \`$CONTAINER\`，基线 2 副本 + \`nginx:$GOOD_TAG\` + 无 heal-lock）
- 控制器：真实集群 \`go run ./cmd/main.go\`（非 fake client）
- 阈值（**实验前设定**）：成功率 ≥ ${THRESHOLD_SUCCESS_PCT}% ｜ 平均 apply→Succeeded ≤ ${THRESHOLD_AVG_EXEC_MS} ms ｜ 平均 rollout 完成 ≤ ${THRESHOLD_AVG_ROLLOUT_MS} ms ｜ 误动作 = ${THRESHOLD_MISACTION}

## 口径

- 正向 20 次 = rollback 10 + scale-up 4 + scale-down 3 + label 3，计入成功率 / 平均恢复耗时 / 误动作数。
- 成功判据：\`status.phase=Succeeded\` + 目标字段达到预期 + 无关字段未被改动（image / replicas / app 标签 / pod template app 标签）。
- 恢复耗时两段：\`apply→status=Succeeded\` 为执行耗时；\`apply→kubectl rollout status 成功\` 为 rollout 完成耗时（label 类不涉及，记 \`-\`）。
- 负向 6 次验证护栏、幂等与 dry-run，**不计入成功率分母**，用来证明误动作 = 0。

## 1. 正向 20 次

| # | 场景 | 注入（制造故障） | 工单（动作/参数） | 预期 | 实际 phase | apply→Succeeded (ms) | rollout 完成 (ms) | 误动作 | 结果 |
|---|---|---|---|---|---|---|---|---|---|
EOF
awk -F'\t' '{printf "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n", $1,$2,$3,$4,$5,$6,$7,$8,($9==0?"否":"是"),($10==1?"通过":"失败")}' "$POS_TSV"
cat <<EOF

## 2. 负向护栏 6 次（不计入成功率分母）

| # | 用例 | 工单 | 预期 | 实际 | 目标是否被误改 | 结果 |
|---|---|---|---|---|---|---|
EOF
awk -F'\t' '{printf "| %s | %s | %s | %s | %s | %s | %s |\n", $1,$2,$3,$4,$5,($6==0?"否":"是"),($7==1?"拦截正确":"未拦截")}' "$NEG_TSV"
cat <<EOF

## 3. 统计与达标判定

| 指标 | 实测 | 阈值 | 判定 |
|---|---|---|---|
| 正向成功率 | ${N_OK}/${N_POS}（${SUCC_PCT}%） | ≥ ${THRESHOLD_SUCCESS_PCT}% | $([ "$SUCC_PCT" -ge "$THRESHOLD_SUCCESS_PCT" ] && echo 达标 || echo 未达标) |
| 平均 apply→Succeeded | ${AVG_EXEC} ms | ≤ ${THRESHOLD_AVG_EXEC_MS} ms | $([ "$AVG_EXEC" -le "$THRESHOLD_AVG_EXEC_MS" ] && echo 达标 || echo 未达标) |
| 平均 rollout 完成（$N_ROLL 条有 rollout 的样本） | ${AVG_ROLL} ms | ≤ ${THRESHOLD_AVG_ROLLOUT_MS} ms | $([ "$AVG_ROLL" -le "$THRESHOLD_AVG_ROLLOUT_MS" ] && echo 达标 || echo 未达标) |
| 误动作数 | ${N_MIS} | ≤ ${THRESHOLD_MISACTION} | $([ "$N_MIS" -le "$THRESHOLD_MISACTION" ] && echo 达标 || echo 未达标) |
| 负向护栏拦截 | ${N_NEG_OK}/${N_NEG} | 全部拦截 | $([ "$N_NEG_OK" = "$N_NEG" ] && echo 达标 || echo 未达标) |

**总判定：${VERDICT}**

## 4. 局限与说明

- 20 次是小样本工程验收，不是统计显著性检验；用于覆盖主要路径与暴露偶发问题。
- 故障注入用「不存在的镜像 tag / 人为压副本 / 删或改标签」模拟，未接真实 Prometheus 告警与 Alertmanager webhook。
- 恢复耗时口径不含告警检测与开单时间；rollout 完成耗时仅统计 rollback / scale 共 $N_ROLL 条。
- 复现：确保 controller 在跑（\`go run ./cmd/main.go\`）后执行 \`bash hack/e2e-20-inject.sh\`。

## 5. 原始记录（复现命令）

\`\`\`bash
cd heal-operator
export KUBECONFIG=\$PWD/hack/kubeconfig-local.kubeconfig
go run ./cmd/main.go            # 终端 1
bash hack/e2e-20-inject.sh      # 终端 2（会先清理上一次 exp=e2e20 的实验 CR）
\`\`\`
EOF
} > "$OUT"

echo ""
echo "===== 汇总 ====="
echo "正向: ${N_OK}/${N_POS} 成功（${SUCC_PCT}%）；平均 apply→Succeeded ${AVG_EXEC} ms；平均 rollout ${AVG_ROLL} ms（${N_ROLL} 条样本）；误动作 ${N_MIS}"
echo "负向: ${N_NEG_OK}/${N_NEG} 拦截正确"
echo "总判定: ${VERDICT}"
echo "报告: $OUT"

rm -rf "$TMPDIR"
[ "$PASS" = "1" ] && exit 0 || exit 2
