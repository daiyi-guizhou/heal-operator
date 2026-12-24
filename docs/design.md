# HealAction 设计说明

> 第 1 问由本人填写；第 2、3、5 问为参考答案（2026-12-24 补充，已与当前代码对齐）；**第 4 问留空**，待 20 次故障注入实验后按实测口径填写。规则：每问最多三句，写不出来就写「卡住：______」，不要写空话。
> 2026-12-24 已补充**实测事例**（第 6 节）：`k8s_cicd` 联动端到端回滚的真实命令与输出。事例不等于 20 次故障注入数字。

## 1. 我要消除哪一类具体的失败？

- 真实告警名（从告警记录里抄一个，不要写「告警处理」）：  发版后，服务不可用；
- 它发生在哪个服务 / 哪个集群： k8s_cicd, 真实的业务系统
- 如果没有 healing，人工实际做了什么动作（写命令或工单步骤）： 人工回滚上个版本；

## 2. 为什么现有方案不够？

- Alertmanager 静默为什么不够：`k8s_cicd` 的 Alertmanager 当前 `receiver: "null"`，静默只是「不再通知」，故障本身还在持续，恢复动作仍要人来做。
- 现有运维脚本为什么不够：`backend/apps/deploy/views.py` 的 `deploy_rollback` 是一次性同步命令，没有状态机、没有 `status` 回执、也不记录失败模式，出了异常只能翻日志。
- 人工值班为什么不够：依赖人盯告警与手工执行，响应是分钟级且操作不产生结构化审计记录，无法统计成功率与恢复耗时。

## 3. 动作失败怎么办？

至少覆盖 6 种，每种写一句「检测方式 + 处理动作」：

| 失败场景 | 检测方式 | 处理动作 |
|---|---|---|
| 目标对象不存在 | `r.Get` 返回 `IsNotFound` | 记 `Failed / TargetNotFound`、发 Warning Event，不重试，人工改 CR 后重开单（已实现，单测覆盖） |
| 权限不足（RBAC/API 拒绝） | `Patch` 返回 Forbidden / Unauthorized，归入 `PatchFailed` | 记 `Failed / PatchFailed` 与 `lastError`、发 Warning Event，不重试，按 `config/rbac/role.yaml` 补权限（已实现） |
| 重复触发（同一告警再次进来） | ① 终态 `isTerminal` 短路；② 当前 image 已等于 `targetTag` | 终态直接 no-op，已应用记 `Skipped / AlreadyApplied`，不重复 patch（已实现，12/24 实测 attempts 仍为 1） |
| 动作超时 | 当前**未覆盖**：Reconcile 无 `context.WithTimeout` | P1 加 30s 超时并记 `Failed / Timeout`、发 Warning Event；P0 明确不做 |
| 部分成功（多目标只成功一部分） | 当前**未覆盖**：单次只处理 1 个 Deployment 的 1 个容器 | 不存在「部分成功」，失败即整单 `Failed`；P1 若要多目标则拆多 CR 或步骤状态机 |
| 回滚失败 / 无法回滚 | 参数与对象校验 `InvalidParams` / `ContainerNotFound` / `InvalidImage` / `Conflict`；**镜像存在性未校验** | 记 `Failed` + `lastError` + Warning Event，不重试、不做二次自动回滚，改 CR spec 后重开单（已实现，单测覆盖） |

## 4. 怎么算成功？

- 注入次数（建议 20 次，可改）：
- 成功率阈值：
- 平均恢复耗时阈值：
- 误动作数上限（必须为 0 还是允许 >0）：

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
- 不是告警驱动：工单是人工 apply 的，Alertmanager 的 `receiver: "null"` 还没改（P0 红线，排在 12/22–1/08）。
- 没有做「发版后报错」的真实故障：目标是 `nginx:latest`，`targetTag: "1.27"` 是一次镜像 tag 变更验证，不是回退某个真实坏版本。

### 6.5 配套单测证据（同期）

`go build ./...` 通过；`go test ./...` 全绿：`internal/controller` 覆盖 rollback 4 个 case（目标不存在 / 参数缺失 / 幂等跳过 / 正常回滚）+ `replaceImageTag` 3 个 case。Windows 上原 kubebuilder envtest 脚手架因 `signal_windows.go` 冲突已替换为 fake client（见 `suite_test.go`）。
