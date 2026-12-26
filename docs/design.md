# HealAction 设计说明

> 第 1 问由本人填写；第 2、3、5 问为参考答案（2026-12-24 补充，已与当前代码对齐）；**第 4 问留空**，待 20 次故障注入实验后按实测口径填写。规则：每问最多三句，写不出来就写「卡住：______」，不要写空话。
> 2026-12-24 已补充**实测事例**（第 6 节 rollback、第 7 节 scale、第 8 节 label）：`k8s_cicd` 联动端到端的真实命令与输出；2026-12-25 已补充**20 次故障注入实验**（第 9 节，原始记录见 `docs/e2e-20.md`）；2026-12-26 已补充 **L2 Alertmanager webhook 端到端演练**（第 10 节，原始记录见 `docs/e2e-webhook.md`）。

## 1. 我要消除哪一类具体的失败？

- 真实告警名（从告警记录里抄一个，不要写「告警处理」）：  发版后，服务不可用；
- 它发生在哪个服务 / 哪个集群： k8s_cicd, 真实的业务系统
- 如果没有 healing，人工实际做了什么动作（写命令或工单步骤）： 人工回滚上个版本；

## 2. 为什么现有方案不够？

- Alertmanager 静默为什么不够：静默只是「不再通知」，故障本身还在持续，恢复动作仍要人来做；2026-12-26 已接 L2 webhook 把白名单 firing 告警自动写成 `HealAction` CR，由 Controller 执行（见 §10），但告警分析与参数决策仍由开单人显式给出。
- 现有运维脚本为什么不够：`backend/apps/deploy/views.py` 的 `deploy_rollback` 是一次性同步命令，没有状态机、没有 `status` 回执、也不记录失败模式，出了异常只能翻日志。
- 人工值班为什么不够：依赖人盯告警与手工执行，响应是分钟级且操作不产生结构化审计记录，无法统计成功率与恢复耗时。

## 3. 动作失败怎么办？

至少覆盖 6 种，每种写一句「检测方式 + 处理动作」：

| 失败场景 | 检测方式 | 处理动作 |
|---|---|---|
| 目标对象不存在 | `r.Get` 返回 `IsNotFound` | 记 `Failed / TargetNotFound`、发 Warning Event，不重试，人工改 CR 后重开单（已实现，单测覆盖） |
| 权限不足（RBAC/API 拒绝） | `Patch` / `/scale` Update 返回 Forbidden / Unauthorized，归入 `PatchFailed` / `ScaleFailed` | 记 `Failed` 与 `lastError`、发 Warning Event，不重试，按 `config/rbac/role.yaml` 补权限（含 `deployments/scale`；已实现） |
| 重复触发（同一告警再次进来） | ① 终态 `isTerminal` 短路；② rollback 当前 image 已等于 `targetTag`，或 scale 目标副本数等于当前值 | 终态直接 no-op，已应用记 `Skipped / AlreadyApplied`，不重复写目标资源（已实现，12/24 实测 attempts 仍为 1） |
| 动作超时 | 当前**未覆盖**：Reconcile 无 `context.WithTimeout` | P1 加 30s 超时并记 `Failed / Timeout`、发 Warning Event；P0 明确不做 |
| 部分成功（多目标只成功一部分） | 当前**未覆盖**：单次只处理 1 个 Deployment 的 1 个容器 | 不存在「部分成功」，失败即整单 `Failed`；P1 若要多目标则拆多 CR 或步骤状态机 |
| 回滚失败 / 无法回滚 | 参数与对象校验 `InvalidParams` / `ContainerNotFound` / `InvalidImage` / `Conflict`；**镜像存在性未校验** | 记 `Failed` + `lastError` + Warning Event，不重试、不做二次自动回滚，改 CR spec 后重开单（已实现，单测覆盖） |
| 扩缩容参数越界 / 与 HPA 冲突 | `factor` ∉ (0,5]、`replicas` ∉ [1,100] 或两者同给 → `InvalidParams`；`/scale` Update 返回 `IsConflict` → `Conflict` | 记 `Failed` + `lastError` + Warning Event，不重试、不静默截断目标副本数，改 CR spec 后重开单（已实现，12/24 实测） |
| 标签 key 越权 / 值非法 | `key` 不以 `heal.daiyi.io/` 开头、`key`/`value` 不合法、`remove` 非 true/false、或写 value 缺失 → `InvalidParams` | 记 `Failed` + `lastError` + Warning Event，不改任何标签（已实现，12/24 实测 key=`app` 被拒） |

## 4. 怎么算成功？

- 注入次数（建议 20 次，可改）：20 次正向（rollback 10 + scale 扩容 4 + scale 缩容 3 + label 3）+ 6 次负向护栏对照；阈值在实验前写死在 `hack/e2e-20-inject.sh` 顶部。
- 成功率阈值：≥ 95%（20 次中至少 19 次恢复符合预期）；**实测 20/20（100%）**。
- 平均恢复耗时阈值：apply→`status.phase=Succeeded` ≤ 5000 ms，apply→rollout 完成 ≤ 30000 ms；**实测 694 ms / 3495 ms**（rollout 为 17 条有 rollout 的样本平均）。
- 误动作数上限（必须为 0 还是允许 >0）：必须为 0；**实测 0**（负向护栏 6/6 拦截正确）。
- 口径与原始记录见 `docs/e2e-20.md`：不含告警检测与开单时间；20 次为小样本工程验收，不是统计显著性检验。

## 5. 明确不做什么？

- 不做的三件事：① 不接生产集群，只在测试/演示 Deployment 上验证；② 不让 AI 进执行路径，`targetTag` 由工单显式给出，不查 `DeployHistory`、不调 LLM；③ 不做多目标编排与自动二次回滚，单次只处理 1 个 Deployment 的 1 个容器，失败即 `Failed` 等人工介入。
- 这条边界为什么现在不能破：P0 只有到 1/15 的窗口，任意一条都会把执行层拖进不可单测、不可复现的复杂度，且行动方案 §7.4 明确不增加学习线、不「完善系统」。

---

## 填写后的自检（填完再删掉这段）

1. 第 1 问里有没有一个可以直接贴到告警系统的字符串？没有就是还没具体。
2. 第 3 问六行是否都有「检测方式」和「处理动作」两列内容？空一行就算没做完。
3. 第 4 问的数字是否可以被一次注入实验证伪？不能就不是验收点，是感想。
4. 第 5 问是否包含「不接生产集群」？没有就说明边界还没划。

---

## 6. 实测事例（2026-12-24，与 k8s_cicd 联动端到端）

> 这是**实际执行过的事实记录**，不是设计答案。贴命令与原始输出，供填第 1、3、4 问时对照。
> 完整联动说明见 `D:\project\learning_tracker\00_主线_换工作\P0_与k8s_cicd联动.md`。

### 6.1 场景与对象

| 项 | 实际值 |
|---|---|
| 日期 / 集群 | 2026-12-24；Docker Desktop K8s `desktop-control-plane` Ready v1.36.1，经 `k8s-api-proxy` `https://127.0.0.1:16443` |
| kubeconfig | `D:\project\heal-operator\hack\kubeconfig-local.kubeconfig` |
| 目标应用 | `k8s_cicd` 的演示 Deployment `prd/prd-app`（来自 `D:\project\k8s_cicd\k8s_cicd\deploy\demo\01-prd-app.yaml`），容器 `nginx`，初始镜像 `nginx:latest` |
| 告警名（工单里填的） | `HighErrorRate`（`k8s_cicd` 的 `deploy/monitoring/02-prometheus.yaml` `alerts.yml` 第 303 行确有此规则；本次是**人工 apply 工单**，未真实触发 Prometheus 告警） |
| 开单方式 | 人工 `kubectl apply -f config/samples/heal_v1alpha1_healaction.yaml`，显式写 `targetTag: "1.27"`，未接 Alertmanager webhook |

### 6.2 命令与输出（按执行顺序）

```text
# 1. 部署 k8s_cicd 演示应用
kubectl apply -f D:/project/k8s_cicd/k8s_cicd/deploy/demo/01-prd-app.yaml
→ deployment.apps/prd-app created
  service/prd-app created
  ingress.networking.k8s.io/prd-app created

# 2. 更新 CRD 并启动 controller
kubectl apply -f config/crd/bases/heal.daiyi.io_healactions.yaml
→ customresourcedefinition.apiextensions.k8s.io/healactions.heal.daiyi.io configured
go run ./cmd/main.go
→ INFO Starting manager / Starting Controller {"controller":"healaction"} / Starting workers {"worker count":1}

# 3. 开回滚工单
kubectl apply -f config/samples/heal_v1alpha1_healaction.yaml
→ healaction.heal.daiyi.io/rollback-prd-app-nginx created

# 4. 工单终态
kubectl -n prd get healaction rollback-prd-app-nginx
→ NAME                     PHASE       ACTION     AGE
  rollback-prd-app-nginx   Succeeded   rollback   16s

kubectl -n prd get healaction rollback-prd-app-nginx -o jsonpath='{.status}'
→ {"attempts":1,"conditions":[{"lastTransitionTime":"2026-12-24T14:35:37Z",
   "message":"rollback applied successfully","reason":"RolledBack","status":"True","type":"Applied"}],
   "phase":"Succeeded","previousTag":"latest","reason":"Applied"}

# 5. 目标真的变了
kubectl -n prd get deploy prd-app -o jsonpath='{.spec.template.spec.containers[0].image}'
→ nginx:1.27

# 6. Event 留痕
kubectl -n prd get events
→ Normal  RolledBack  healaction/rollback-prd-app-nginx
  rolled back prd/prd-app container nginx to 1.27 (was latest)

# 7. 终态短路（重复 apply 同一 CR）
kubectl apply -f config/samples/heal_v1alpha1_healaction.yaml
→ healaction.heal.daiyi.io/rollback-prd-app-nginx unchanged
  重复后 phase 仍 Succeeded、attempts 仍为 1、image 仍 nginx:1.27
```

### 6.3 这次事例实际验证了哪些失败处理（对照第 3 问）

| 第 3 问的失败场景 | 代码中已实现 | 本次事例是否实测到 |
|---|---|---|
| 目标对象不存在 | `TargetNotFound` → `Failed` | 否（仅单测覆盖） |
| 权限不足（RBAC/API 拒绝） | `PatchFailed` → `Failed`（RBAC 见 `config/rbac/role.yaml`） | 否 |
| 重复触发（同一告警再次进来） | 终态短路 `isTerminal` + `AlreadyApplied` 幂等 | **是**（第 7 步 `unchanged`，attempts=1） |
| 动作超时 | **未覆盖**（无超时控制） | 否 |
| 部分成功（多目标只成功一部分） | **未覆盖**（单次只处理 1 个 Deployment 的 1 个容器） | 否 |
| 回滚失败 / 无法回滚 | `InvalidParams` / `ContainerNotFound` / `InvalidImage` / `Conflict` → `Failed`；**未做镜像存在性校验，未自动回滚二次动作** | 否（`InvalidParams` 仅单测覆盖） |

**这张表就是第 3 问的「未覆盖范围」清单**：动作超时、部分成功、镜像存在性校验、二次回滚均明确不做。填第 3 问时可以直接引用。

### 6.4 这次事例**不能**替代什么

- 不是 20 次故障注入：只有 1 次成功路径 + 1 次终态短路，没有成功率 / 平均恢复耗时 / 误动作数（第 4 问的数字仍要另做实验）。
- 不是告警驱动：本次 12/24 事例的工单是人工 apply 的；Alertmanager 白名单 webhook 于 12/26 才接入并另做演练（见 §10），不改变本事例的性质。
- 没有做「发版后报错」的真实故障：目标是 `nginx:latest`，`targetTag: "1.27"` 是一次镜像 tag 变更验证，不是回退某个真实坏版本。

### 6.5 配套单测证据（同期）

`go build ./...` 通过；`go test ./...` 全绿：`internal/controller` 覆盖 rollback 4 个 case（目标不存在 / 参数缺失 / 幂等跳过 / 正常回滚）+ `replaceImageTag` 3 个 case。Windows 上原 kubebuilder envtest 脚手架因 `signal_windows.go` 冲突已替换为 fake client（见 `suite_test.go`）。

---

## 7. scale 实测事例（2026-12-24，同集群 / 同靶子）

> 场景：流量变大、response_time 变长、5xx 增多 → 确诊 pod 不够用 → 扩到当前 1.5 倍；流量回落后按 0.5 倍缩容。
> 诊断结论由开单人写进 `params.factor`，Controller 只按比例执行，不做指标采集与决策。

### 7.1 命令与输出（按执行顺序）

```text
# 1. 更新 CRD（新增 status.previousReplicas）并启动 controller
kubectl apply -f config/crd/bases/heal.daiyi.io_healactions.yaml
→ customresourcedefinition.apiextensions.k8s.io/healactions.heal.daiyi.io configured
go run ./cmd/main.go

# 2. 扩容：当前 2 副本，factor=1.5 → 目标 3
kubectl -n prd get deploy prd-app -o jsonpath='{.spec.replicas}'
→ 2
kubectl apply -f config/samples/heal_v1alpha1_healaction_scale_up.yaml
→ healaction.heal.daiyi.io/scale-up-prd-app created

kubectl -n prd get healaction scale-up-prd-app
→ NAME               PHASE       ACTION   AGE
  scale-up-prd-app   Succeeded   scale    4s

kubectl -n prd get healaction scale-up-prd-app -o jsonpath='{.status}'
→ {"attempts":1,"conditions":[{"reason":"Scaled","status":"True","type":"Applied"}],
   "phase":"Succeeded","previousReplicas":2,"reason":"Applied"}

kubectl -n prd get deploy prd-app -o jsonpath='{.spec.replicas}'
→ 3
kubectl -n prd get events → Normal  Scaled            healaction/scale-up-prd-app
                             scaled prd/prd-app from 2 to 3 replicas
                           Normal  ScalingReplicaSet deployment/prd-app
                             Scaled up replica set prd-app-6799968789 from 2 to 3

# 3. 缩容：当前 3 副本，factor=0.5 → 目标 2
kubectl apply -f config/samples/heal_v1alpha1_healaction_scale_down.yaml
→ healaction.heal.daiyi.io/scale-down-prd-app created

kubectl -n prd get healaction scale-down-prd-app -o jsonpath='{.status}'
→ {"attempts":1,"conditions":[{"reason":"Scaled","status":"True","type":"Applied"}],
   "phase":"Succeeded","previousReplicas":3,"reason":"Applied"}

kubectl -n prd get deploy prd-app -o jsonpath='{.spec.replicas}'
→ 2
kubectl -n prd get events → Normal  Scaled            healaction/scale-down-prd-app
                             scaled prd/prd-app from 3 to 2 replicas
                           Normal  ScalingReplicaSet deployment/prd-app
                             Scaled down replica set prd-app-6799968789 from 3 to 2

# 4. 终态短路
kubectl apply -f config/samples/heal_v1alpha1_healaction_scale_up.yaml
→ healaction.heal.daiyi.io/scale-up-prd-app unchanged
  phase 仍 Succeeded、attempts 仍为 1、replicas 仍为 2

# 5. 失败分支（factor=6 超出上限 5）
→ {"phase":"Failed","reason":"InvalidParams","attempts":1,
   "lastError":"params.factor must be a finite number in (0, 5], got \"6\""}
```

### 7.2 护栏与未覆盖范围

- 已实现护栏：扩容至少 +1、缩容至少 -1 且永不低于 1 副本；`factor` ∈ (0, 5]、`replicas` ∈ [1, 100]；越界直接 `Failed / InvalidParams`，不静默截断。
- 走 `/scale` 子资源（RBAC `apps/deployments/scale`），与 HPA 并发修改时 `IsConflict` → `Failed / Conflict`，不重试。
- 未覆盖：不检测目标 Deployment 是否被 HPA 接管（与 HPA 同时扩缩容会互相覆盖）；不做指标采集与「是否该扩」的决策；不做多目标编排。
- 配套单测：`TestHealActionReconcileScale` 10 个 case（目标不存在 / 参数缺失 / 互斥参数 / 倍率越界 / 扩容 1.5 倍 / 缩容 0.5 倍 / 显式 replicas / 幂等跳过 / 不低于 1 / dry-run）+ `TestComputeTargetReplicas` 12 个 case，`go test ./...` 全绿。

---

## 8. label 实测事例（2026-12-24，同集群 / 同靶子）

> 场景：自愈中加锁，防止 `k8s_cicd` 发布流水线在自愈期间继续发版覆盖。
> 语义：只改 Deployment 对象自身的 `metadata.labels`，**不动 `spec.template`、不触发滚动更新、不影响 Service 流量**；key 只允许 `heal.daiyi.io/` 前缀。

### 8.1 命令与输出（按执行顺序）

```text
# 1. 打标（配置见 config/samples/heal_v1alpha1_healaction_label.yaml）
kubectl -n prd get deploy prd-app -o jsonpath='{.metadata.labels}'
→ {"app":"prd-app"}
kubectl apply -f config/samples/heal_v1alpha1_healaction_label.yaml
→ healaction.heal.daiyi.io/label-lock-prd-app created

kubectl -n prd get healaction label-lock-prd-app -o jsonpath='{.status}'
→ {"attempts":1,"conditions":[{"reason":"Labeled","status":"True","type":"Applied"}],
   "phase":"Succeeded","reason":"Applied"}

kubectl -n prd get deploy prd-app -o jsonpath='{.metadata.labels}'
→ {"app":"prd-app","heal.daiyi.io/heal-lock":"true"}
kubectl -n prd get deploy prd-app -o jsonpath='{.spec.template.metadata.labels}'
→ {"app":"prd-app"}            # pod template 未被改动
kubectl -n prd get events → Normal  Labeled  healaction/label-lock-prd-app
                             labeled prd/prd-app heal.daiyi.io/heal-lock=true (was )

# 2. 解锁 remove=true（配置见 heal_v1alpha1_healaction_unlabel.yaml）
kubectl apply -f config/samples/heal_v1alpha1_healaction_unlabel.yaml
→ healaction.heal.daiyi.io/unlabel-lock-prd-app created

kubectl -n prd get healaction unlabel-lock-prd-app -o jsonpath='{.status}'
→ {"attempts":1,"conditions":[{"reason":"Labeled","status":"True","type":"Applied"}],
   "phase":"Succeeded","previousLabelValue":"true","reason":"Applied"}

kubectl -n prd get deploy prd-app -o jsonpath='{.metadata.labels}'
→ {"app":"prd-app"}
kubectl -n prd get events → Normal  Labeled  healaction/unlabel-lock-prd-app
                             removed label heal.daiyi.io/heal-lock from prd/prd-app (was true)

# 3. 护栏：key 不在允许前缀内（key=app）
→ {"phase":"Failed","reason":"InvalidParams","attempts":1,
   "lastError":"params.key must start with \"heal.daiyi.io/\", got \"app\""}
  Deployment 的 app 标签仍为 prd-app，未被改动
```

### 8.2 四个真实场景与边界

1. **自愈中加锁，防止发版覆盖（最贴合 `k8s_cicd`）**：`rollback` 回滚后打 `heal.daiyi.io/heal-lock: "true"`；将来 `k8s_cicd` 发布流水线在 apply 前检查该标签为 `true` 就拒绝发版，避免自愈期间被新版本覆盖；确认稳定后用另一张 `remove: "true"` 的 CR 或人工清除。
2. **故障标记 / 告警降噪**：打 `heal.daiyi.io/incident: "true"`，Alertmanager 路由 / Prometheus 告警规则按标签把重复告警降级或静默，值班看板也能看出服务正在自愈中——补上第 2 问「Alertmanager 静默只是人手动关通知」的缺口。
3. **灰度 / 金丝雀标记**：打 `heal.daiyi.io/canary: "true"`，由 Nginx / OpenResty / Ingress 控制器读取标签调整路由权重或灰度分流。
4. **摘流隔离（P0 不做）**：真正摘流需要 Service selector 与 Pod 模板标签预留 `traffic: enabled` 之类的 key，故障时改 Pod 模板标签让 Service 不再选中这些 Pod——会触发滚动更新，风险与 `rollback` 同量级，且要同时改 Service 与应用编排模板，超出 P0「只收窄到 Deployment、不碰 Service」的边界。

### 8.3 护栏与未覆盖范围

- 已实现护栏：`key` 必须以 `heal.daiyi.io/` 开头并通过 `IsQualifiedName` 校验；`value` 通过 `IsValidLabelValue` 校验；`remove` 只能是 `true` / `false`；越界或缺失直接 `Failed / InvalidParams`，不修改任何标签。
- 幂等：当前值已等于目标值，或 `remove=true` 但标签本就不存在 → `Skipped / AlreadyApplied`；`dryRun` 沿用。
- 未覆盖：不写 `spec.template.metadata.labels`（不会触发滚动更新，也不会摘流）；不消费标签（发版门禁 / 告警路由 / 网关灰度由下游系统实现）；不做按前缀批量清理。
- 配套单测：`TestHealActionReconcileLabel` 11 个 case（目标不存在 / 缺 key / key 越权前缀 / value 非法 / remove 非法 / 正常打标无旧值 / 覆盖旧值 / 幂等跳过 / dry-run / remove 已有 / remove 不存在），并断言 pod template image 未被改动，`go test ./...` 全绿。
- 顺带修复：`Reconcile` 的 `Running→Interrupted` 转换在缓存滞后时会与已进入终态的服务端状态冲突（首次 label 实测日志出现一次），已改为冲突时直接返回、交给后续 watch 事件重新判定，不再打错误日志。

---

## 9. 20 次故障注入实验（2026-12-25）

> 脚本：`hack/e2e-20-inject.sh`（可重复执行：复位基线 → 注入故障 → apply 唯一命名的工单 → 0.2s 轮询到终态 → 计时 → 校验目标字段与无关字段 → 输出 Markdown）。
> 完整逐条记录：`docs/e2e-20.md`；阈值在脚本顶部预先设定，跑完不可调。

### 9.1 口径

- 正向 20 次：rollback 10 + scale 扩容 4 + scale 缩容 3 + label 3，计入成功率 / 平均恢复耗时 / 误动作数。
- 每次注入的故障都是 K8s 自身不会自动修复的：坏镜像 tag（`nginx:1.99-bad`）→ 压副本 `2→1` → 拉副本 `2→4` → 删锁或把锁改成 `false`。
- 恢复耗时两段：`apply→status.phase=Succeeded`（执行耗时）；`apply→kubectl rollout status` 成功（rollout 完成耗时，label 类不涉及）。
- 误动作判定：除目标字段外，`image` / `replicas` / `app` 标签 / pod template 的 `app` 标签任一被改动记误动作；负向 6 次（目标不存在、缺参、factor 越界、label 越权 key、重复 apply、dryRun）要求目标零变化。

### 9.2 结果（run ID `20261225-141040`）

| 指标 | 实测 | 阈值 | 判定 |
|---|---|---|---|
| 正向成功率 | 20/20（100%） | ≥ 95% | 达标 |
| 平均 apply→Succeeded | 694 ms | ≤ 5000 ms | 达标 |
| 平均 rollout 完成（17 条样本） | 3495 ms | ≤ 30000 ms | 达标 |
| 误动作数 | 0 | 0 | 达标 |
| 负向护栏拦截 | 6/6 | 全部拦截 | 达标 |

观察：执行耗时集中在 0.5–1.0 s（controller reconcile 本身）；rollout 明显分成两档——rollback / scale 缩容 / label 约 0.8–1.3 s，scale 扩容约 11.5 s（多起一个 Pod 等 Ready）。面试口径要把「执行」和「业务恢复」分开讲。

### 9.3 局限

- 20 次是小样本工程验收，不是统计显著性检验；用于覆盖主要路径、暴露偶发问题。
- 故障注入用「不存在的镜像 tag / 人为压副本 / 删改标签」模拟，本次实验未接真实 Prometheus 告警与 Alertmanager webhook（12/26 的 L2 演练见 §10，属另一条链路）。
- 耗时口径不含告警检测与开单时间；scale 扩容的 rollout 耗时受本地镜像与调度影响。
- 重复触发只验证了「同一 CR 重复 apply 终态短路」；新开同参数 scale 工单会按当前值再乘一次倍率，属于上游需按告警去重的已知局限（L2 webhook 用确定性 CR 名 + `AlreadyExists` 解决，见 §10）。

---

## 10. L2 Alertmanager webhook 端到端演练（2026-12-26）

设计者与实现口径见 `learning_tracker/00_主线_换工作/P0_与k8s_cicd联动.md` §11–§13；代码在 `cmd/webhook`、`internal/webhook`、`config/alert-webhook`，原始记录在 `docs/e2e-webhook.md`。

### 10.1 契约与边界

- 白名单只有 2 条：`HighErrorRate/warning → rollback nginx→1.27`、`SlowAPIResponses/warning → scale factor=1.5`；参数写死在映射表，不从 alert label 推断。
- 去重：CR 名 `alert-<小写告警名>-<fingerprint 前 8 位>`，`AlreadyExists` 返回 200 跳过；返回码 200（含忽略/重复）/ 400（坏 JSON）/ 500（创建失败让 AM 重试）。
- 适用范围：时间＝同步建 CR 即返回、不等待执行，去重不依赖时间窗口；空间＝只写 `prd` ns 的 `HealAction`；事务＝逐条 `Create`、无跨条事务，建单成功 ≠ 执行成功。

### 10.2 实测结果（run `20261226-173618`，5/5 PASS）

| 场景 | 证据 | 判定 |
|---|---|---|
| firing 白名单 `HighErrorRate` | `alert-higherrorrate-7da3dbb9` `Succeeded`，`image=nginx:1.27`，`previousTag=1.26` | PASS |
| 重复 fingerprint | `{"created":0,"skipped":1,"ignored":0}`，CR 数不变、image 不变 | PASS |
| resolved | AM 注入 resolved + 直投 webhook 均返回 `ignored:1`，CR 不增 | PASS |
| 非白名单 `HighNodeCPU` | AM 兜底 `null` + 直投 `ignored:1`，CR 不增 | PASS |
| firing 白名单 `SlowAPIResponses` | `alert-slowapiresponses-83dafb12` `Succeeded`，`replicas=3`，`previousReplicas=2` | PASS |

### 10.3 这次演练仍不能替代什么

- 告警由 `AM /api/v2/alerts` 合成注入，不是真实业务 5xx 流量触发；真实 Prometheus 规则→告警的端到端链路未演练。
- 只覆盖 2 条白名单告警；AI 诊断、多目标编排、动态参数开单不做。
- `repeat_interval: 1h` 决定演练窗口内 AM 不会重发同一 firing，S2 通过直投 webhook Service 验证去重（生产重发走同一 handler 路径）。
