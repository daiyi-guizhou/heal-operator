# L2 Alertmanager webhook 端到端演练

- run_id: `20261226-173618`
- 时间：2026-12-26T09:37:08Z
- 链路：`AM /api/v2/alerts → Alertmanager 白名单路由 → heal-webhook.prd.svc:8088/alerts → HealAction CR → controller`
- 判定：**PASS**（5 PASS / 0 FAIL）

## 逐条结果

| 场景 | 期望 | 实际 | 判定 | 证据 |
|---|---|---|---|---|
| S1 firing 白名单 HighErrorRate→rollback | Succeeded, 1.26→1.27, CR+1 | `PASS(cr=alert-higherrorrate-7da3dbb9 phase=Succeeded image=nginx:1.27 previousTag=1.26 cr_count 3->4)` | PASS | `cr=alert-higherrorrate-7da3dbb9 phase=Succeeded image=nginx:1.27 previousTag=1.26 cr_count 3->4` |
| S2 重复告警幂等 | skipped=1, CR 不增, image 不变 | `PASS(resp={"created":0,"skipped":1,"ignored":0} cr_count=4 image=nginx:1.27)` | PASS | `resp={"created":0,"skipped":1,"ignored":0} cr_count=4 image=nginx:1.27` |
| S3 resolved 不开单 | ignored=1, CR 不增 | `PASS(am_resolved_posted=1 svc_resp={"created":0,"skipped":0,"ignored":1} cr_count=4)` | PASS | `am_resolved_posted=1 svc_resp={"created":0,"skipped":0,"ignored":1} cr_count=4` |
| S4 非白名单 HighNodeCPU 忽略 | ignored=1, CR 不增 | `PASS(am_firing_posted=1 svc_resp={"created":0,"skipped":0,"ignored":1} cr_count=4)` | PASS | `am_firing_posted=1 svc_resp={"created":0,"skipped":0,"ignored":1} cr_count=4` |
| S5 firing 白名单 SlowAPIResponses→scale | Succeeded, 2→3, CR+1 | `PASS(cr=alert-slowapiresponses-83dafb12 phase=Succeeded replicas=3 previousReplicas=2 cr_count 4->5)` | PASS | `cr=alert-slowapiresponses-83dafb12 phase=Succeeded replicas=3 previousReplicas=2 cr_count 4->5` |

## 边界说明

- Alertmanager 的 `group_wait: 10s` 决定 firing 告警约 10s 后才投递；脚本等待 `14s`。
- `repeat_interval: 1h` 决定演练窗口内 AM 不会重发同一 firing；S2 通过直投 webhook Service 验证确定性 CR 名去重，生产重发走同一路径。
- 白名单只含 `HighErrorRate` 与 `SlowAPIResponses`（severity=warning），其余告警由兜底 `null` receiver 接收。
- 演练 CR 保留在 `prd` 命名空间并带 `source=alertmanager` 标签，可用 `kubectl -n prd get healactions -l source=alertmanager` 复核。
