#!/usr/bin/env bash
# L2 Alertmanager webhook 端到端合成告警演练
#   链路：AM /api/v2/alerts → Alertmanager 路由 → heal-webhook Service → HealAction CR → controller 执行
#
# 前置条件：
#   1) 集群可连（默认 KUBECONFIG=hack/kubeconfig-local.kubeconfig）
#   2) controller 已运行（./hack/heal-operator-bin.exe）
#   3) config/alert-webhook/webhook.yaml 已 apply，Alertmanager 已加载白名单路由
#   4) kubectl -n prd port-forward svc/alertmanager 9093:9093 已启动
#
# 用法（在 heal-operator 仓库根目录）：bash hack/e2e-webhook.sh
# 结果写入 docs/e2e-webhook.md；脚本开始前会 resolve 旧的 e2e 合成告警。
set -uo pipefail

export KUBECONFIG="${KUBECONFIG:-$PWD/hack/kubeconfig-local.kubeconfig}"
NS=prd
DEPLOY=prd-app
CONTAINER=nginx
GOOD_TAG=1.27
BAD_TAG=1.26
AM_URL="${AM_URL:-http://127.0.0.1:9093}"
RUN_ID="${RUN_ID:-$(date +%Y%m%d-%H%M%S)}"
OUT="${OUT:-docs/e2e-webhook.md}"
WAIT_GROUP_S=14
POLL_TIMEOUT_S=30

TMPDIR=$(mktemp -d)
ROWS="$TMPDIR/rows.tsv"
EVIDENCE="$TMPDIR/evidence.txt"
: > "$ROWS"
: > "$EVIDENCE"

die() { echo "ERROR: $*" >&2; exit 1; }
now_ms() { date +%s%3N; }
now_rfc() { date -u +%Y-%m-%dT%H:%M:%SZ; }
end_rfc() { date -u -d '+10 minutes' +%Y-%m-%dT%H:%M:%SZ; }

record() { # $1=场景 $2=期望 $3=实际 $4=判定 $5=证据
  local ev
  ev=$(printf '%s' "$5" | tr '\n\r\t' '   ')
  printf '%s\t%s\t%s\t%s\t%s\n' "$1" "$2" "$3" "$4" "$ev" >> "$ROWS"
  printf '[%s] %s | expect=%s | got=%s | evidence=%s\n' "$4" "$1" "$2" "$3" "$ev" | tee -a "$EVIDENCE"
}

cr_count() { kubectl -n "$NS" get healactions -l source=alertmanager --no-headers 2>/dev/null | wc -l | tr -d ' '; }
image_now() { kubectl -n "$NS" get deploy "$DEPLOY" -o jsonpath="{.spec.template.spec.containers[?(@.name=='$CONTAINER')].image}" 2>/dev/null; }
replicas_now() { kubectl -n "$NS" get deploy "$DEPLOY" -o jsonpath='{.spec.replicas}' 2>/dev/null; }
ha_field() { kubectl -n "$NS" get healaction "$1" -o jsonpath="{.status.$2}" 2>/dev/null; }

curl_am() { curl -s --max-time 10 -XPOST "$AM_URL/api/v2/alerts" -H 'Content-Type: application/json' -d "$1"; }

# 常驻探针 Pod + exec curl，避免每次 run --rm 产生 "pod deleted" 噪音与启动抖动
PROBE="webhook-probe-$RUN_ID"
setup_probe() {
  kubectl -n "$NS" run "$PROBE" --image=curlimages/curl --restart=Never -- sleep 3600 >/dev/null 2>&1
  kubectl -n "$NS" wait --for=condition=Ready "pod/$PROBE" --timeout=60s >/dev/null 2>&1 || die "探针 Pod 未就绪"
}
cleanup_probe() { kubectl -n "$NS" delete pod "$PROBE" --ignore-not-found >/dev/null 2>&1; }
trap cleanup_probe EXIT

# 直接向集群内 webhook Service 投递 payload，绕过 AM 路由以精确验证 handler 行为
curl_webhook_svc() {
  kubectl -n "$NS" exec -i "$PROBE" -- curl -s --max-time 10 -XPOST \
    -H 'Content-Type: application/json' --data-binary @- \
    http://heal-webhook.prd.svc:8088/alerts
}

wait_am_fingerprint() { # $1=instance label；echo fingerprint
  local inst=$1 deadline fp
  deadline=$(( $(now_ms) + 15000 ))
  while :; do
    fp=$(curl -s --max-time 5 "$AM_URL/api/v2/alerts" | python -c "
import sys,json
try:
    d=json.load(sys.stdin)
except Exception:
    d=[]
for a in d:
    if a.get('labels',{}).get('instance')=='$inst':
        print(a['fingerprint']); break
")
    if [ -n "$fp" ]; then echo "$fp"; return 0; fi
    if [ "$(now_ms)" -ge "$deadline" ]; then echo ""; return 1; fi
    sleep 0.5
  done
}

wait_terminal() { # $1=CR name
  local name=$1 deadline p
  deadline=$(( $(now_ms) + POLL_TIMEOUT_S * 1000 ))
  while :; do
    p=$(ha_field "$name" phase)
    case "$p" in
      Succeeded|Failed|Skipped|Interrupted) echo "$p"; return 0 ;;
    esac
    if [ "$(now_ms)" -ge "$deadline" ]; then echo "TIMEOUT"; return 1; fi
    sleep 0.2
  done
}

firing_payload() { # $1=alertname $2=instance
  local now end
  now=$(now_rfc); end=$(end_rfc)
  echo "[{\"labels\":{\"alertname\":\"$1\",\"severity\":\"warning\",\"instance\":\"$2\"},\"annotations\":{\"summary\":\"e2e-webhook-$RUN_ID\"},\"startsAt\":\"$now\",\"endsAt\":\"$end\"}]"
}

resolve_old_e2e_alerts() {
  local now
  now=$(now_rfc)
  curl -s --max-time 10 "$AM_URL/api/v2/alerts" | python -c "
import sys,json
try:
    d=json.load(sys.stdin)
except Exception:
    d=[]
for a in d:
    inst=a.get('labels',{}).get('instance','')
    if inst.startswith('prd-app-e2e'):
        print(json.dumps({'labels':a['labels'],'startsAt':a['startsAt'],'endsAt':'$now'}))
" | while IFS= read -r line; do curl_am "$line" >/dev/null; done
}

# ===== 前置检查 =====
curl -sf --max-time 5 "$AM_URL/-/ready" >/dev/null || die "Alertmanager 未就绪：$AM_URL/-/ready"
kubectl -n "$NS" get deploy heal-webhook >/dev/null 2>&1 || die "heal-webhook Deployment 不存在"
curl -sf --max-time 5 http://127.0.0.1:8081/healthz >/dev/null || die "controller 未运行（healthz :8081）"
setup_probe
resolve_old_e2e_alerts

echo "=== L2 webhook 端到端演练 run=$RUN_ID ==="

# ===== 场景 1：firing 白名单 HighErrorRate → 建 CR、回滚 1.26→1.27 =====
BEFORE=$(cr_count)
kubectl -n "$NS" set image deploy/"$DEPLOY" "$CONTAINER=nginx:$BAD_TAG" >/dev/null
kubectl -n "$NS" scale deploy/"$DEPLOY" --replicas=2 >/dev/null
INST1="prd-app-e2e-$RUN_ID-1"
curl_am "$(firing_payload HighErrorRate "$INST1")" >/dev/null
FP1=$(wait_am_fingerprint "$INST1" || true)
CR1="alert-higherrorrate-${FP1:0:8}"
PHASE1=$(wait_terminal "$CR1" || true)
IMG1=$(image_now)
PREV1=$(ha_field "$CR1" previousTag)
AFTER1=$(cr_count)
EV1="cr=$CR1 phase=$PHASE1 image=$IMG1 previousTag=$PREV1 cr_count $BEFORE->$AFTER1"
if [ "$PHASE1" = "Succeeded" ] && [ "$IMG1" = "nginx:$GOOD_TAG" ] && [ "$PREV1" = "$BAD_TAG" ] && [ "$AFTER1" -eq "$((BEFORE + 1))" ]; then
  record "S1 firing 白名单 HighErrorRate→rollback" "Succeeded, 1.26→1.27, CR+1" "PASS($EV1)" "PASS" "$EV1"
else
  record "S1 firing 白名单 HighErrorRate→rollback" "Succeeded, 1.26→1.27, CR+1" "FAIL($EV1)" "FAIL" "$EV1"
fi

# ===== 场景 2：重复 fingerprint → 同名 CR 跳过，不二次动作 =====
DUP_RESP=$(echo "{\"status\":\"firing\",\"alerts\":[{\"status\":\"firing\",\"labels\":{\"alertname\":\"HighErrorRate\",\"severity\":\"warning\",\"instance\":\"$INST1\"},\"fingerprint\":\"$FP1\"}]}" | curl_webhook_svc)
AFTER2=$(cr_count)
IMG2=$(image_now)
EV2="resp=$DUP_RESP cr_count=$AFTER2 image=$IMG2"
if echo "$DUP_RESP" | grep -q '"skipped":1' && [ "$AFTER2" -eq "$AFTER1" ] && [ "$IMG2" = "nginx:$GOOD_TAG" ]; then
  record "S2 重复告警幂等" "skipped=1, CR 不增, image 不变" "PASS($EV2)" "PASS" "$EV2"
else
  record "S2 重复告警幂等" "skipped=1, CR 不增, image 不变" "FAIL($EV2)" "FAIL" "$EV2"
fi

# ===== 场景 3：resolved 不开单 =====
NOW=$(now_rfc)
RESOLVED_AM="[{\"labels\":{\"alertname\":\"HighErrorRate\",\"severity\":\"warning\",\"instance\":\"prd-app-e2e-$RUN_ID-3\"},\"startsAt\":\"$NOW\",\"endsAt\":\"$NOW\"}]"
curl_am "$RESOLVED_AM" >/dev/null
sleep "$WAIT_GROUP_S"
RESOLVED_SVC=$(echo "{\"status\":\"resolved\",\"alerts\":[{\"status\":\"resolved\",\"labels\":{\"alertname\":\"HighErrorRate\",\"severity\":\"warning\"},\"fingerprint\":\"deadbeef00000000\"}]}" | curl_webhook_svc)
AFTER3=$(cr_count)
EV3="am_resolved_posted=1 svc_resp=$RESOLVED_SVC cr_count=$AFTER3"
if echo "$RESOLVED_SVC" | grep -q '"ignored":1' && [ "$AFTER3" -eq "$AFTER2" ]; then
  record "S3 resolved 不开单" "ignored=1, CR 不增" "PASS($EV3)" "PASS" "$EV3"
else
  record "S3 resolved 不开单" "ignored=1, CR 不增" "FAIL($EV3)" "FAIL" "$EV3"
fi

# ===== 场景 4：非白名单 HighNodeCPU 不开单 =====
INST4="prd-app-e2e-$RUN_ID-4"
curl_am "$(firing_payload HighNodeCPU "$INST4")" >/dev/null
sleep "$WAIT_GROUP_S"
UNKNOWN_SVC=$(echo "{\"status\":\"firing\",\"alerts\":[{\"status\":\"firing\",\"labels\":{\"alertname\":\"HighNodeCPU\",\"severity\":\"warning\"},\"fingerprint\":\"cafebabe00000000\"}]}" | curl_webhook_svc)
AFTER4=$(cr_count)
EV4="am_firing_posted=1 svc_resp=$UNKNOWN_SVC cr_count=$AFTER4"
if echo "$UNKNOWN_SVC" | grep -q '"ignored":1' && [ "$AFTER4" -eq "$AFTER3" ]; then
  record "S4 非白名单 HighNodeCPU 忽略" "ignored=1, CR 不增" "PASS($EV4)" "PASS" "$EV4"
else
  record "S4 非白名单 HighNodeCPU 忽略" "ignored=1, CR 不增" "FAIL($EV4)" "FAIL" "$EV4"
fi

# ===== 场景 5：firing 白名单 SlowAPIResponses → scale 1.5 倍（2→3） =====
kubectl -n "$NS" scale deploy/"$DEPLOY" --replicas=2 >/dev/null
BEFORE5=$(cr_count)
INST5="prd-app-e2e-$RUN_ID-5"
curl_am "$(firing_payload SlowAPIResponses "$INST5")" >/dev/null
FP5=$(wait_am_fingerprint "$INST5" || true)
CR5="alert-slowapiresponses-${FP5:0:8}"
PHASE5=$(wait_terminal "$CR5" || true)
REP5=$(replicas_now)
PREV5=$(ha_field "$CR5" previousReplicas)
AFTER5=$(cr_count)
EV5="cr=$CR5 phase=$PHASE5 replicas=$REP5 previousReplicas=$PREV5 cr_count $BEFORE5->$AFTER5"
if [ "$PHASE5" = "Succeeded" ] && [ "$REP5" = "3" ] && [ "$PREV5" = "2" ] && [ "$AFTER5" -eq "$((BEFORE5 + 1))" ]; then
  record "S5 firing 白名单 SlowAPIResponses→scale" "Succeeded, 2→3, CR+1" "PASS($EV5)" "PASS" "$EV5"
else
  record "S5 firing 白名单 SlowAPIResponses→scale" "Succeeded, 2→3, CR+1" "FAIL($EV5)" "FAIL" "$EV5"
fi
kubectl -n "$NS" scale deploy/"$DEPLOY" --replicas=2 >/dev/null

# ===== 汇总与报告 =====
PASS_N=$(awk -F'\t' '$4=="PASS"' "$ROWS" | wc -l | tr -d ' ')
FAIL_N=$(awk -F'\t' '$4=="FAIL"' "$ROWS" | wc -l | tr -d ' ')
VERDICT="PASS"
[ "$FAIL_N" -gt 0 ] && VERDICT="FAIL"

{
  echo "# L2 Alertmanager webhook 端到端演练"
  echo
  echo "- run_id: \`$RUN_ID\`"
  echo "- 时间：$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "- 链路：\`AM /api/v2/alerts → Alertmanager 白名单路由 → heal-webhook.prd.svc:8088/alerts → HealAction CR → controller\`"
  echo "- 判定：**$VERDICT**（$PASS_N PASS / $FAIL_N FAIL）"
  echo
  echo "## 逐条结果"
  echo
  echo "| 场景 | 期望 | 实际 | 判定 | 证据 |"
  echo "|---|---|---|---|---|"
  while IFS=$'\t' read -r s exp got verdict ev; do
    echo "| $s | $exp | \`$got\` | $verdict | \`$ev\` |"
  done < "$ROWS"
  echo
  echo "## 边界说明"
  echo
  echo "- Alertmanager 的 \`group_wait: 10s\` 决定 firing 告警约 10s 后才投递；脚本等待 \`${WAIT_GROUP_S}s\`。"
  echo "- \`repeat_interval: 1h\` 决定演练窗口内 AM 不会重发同一 firing；S2 通过直投 webhook Service 验证确定性 CR 名去重，生产重发走同一路径。"
  echo "- 白名单只含 \`HighErrorRate\` 与 \`SlowAPIResponses\`（severity=warning），其余告警由兜底 \`null\` receiver 接收。"
  echo "- 演练 CR 保留在 \`prd\` 命名空间并带 \`source=alertmanager\` 标签，可用 \`kubectl -n prd get healactions -l source=alertmanager\` 复核。"
} > "$OUT"

echo "=== 汇总：$VERDICT（$PASS_N PASS / $FAIL_N FAIL）→ $OUT ==="
[ "$VERDICT" = "PASS" ]
