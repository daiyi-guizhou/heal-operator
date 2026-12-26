# heal-operator

用 Go + kubebuilder 写的 K8s 自定义 Operator：通过 `HealAction` CRD 声明自愈工单，Controller 照单执行修复动作并记录状态。

## 项目说明

给 K8s 加一层「声明式自愈工单」——告警或人工创建一张 `HealAction` CR（声明对哪个资源做什么动作），Controller 通过 list-watch 发现后执行动作，并把 `空 → Running → Succeeded / Failed / Skipped / Interrupted` 的状态写回 CR 供审计（一次性工单，终态不再重做；`Pending` 未使用）。

- **CRD**：`HealAction`（`heal.daiyi.io/v1alpha1`），定义 `spec`（期望）与 `status`（结果）
- **作用对象**：刻意收窄到 Deployment；PV/PVC 等数据面资源明确不碰
- **动作**：
  - `rollback`（已实现）：工单显式写 `targetTag`，改 Deployment 容器镜像触发滚动更新，回滚发版后的坏代码
  - `scale`（已实现）：工单写 `factor`（如 `"1.5"` 扩容、`"0.5"` 缩容）或显式 `replicas`，通过 Deployment 的 `/scale` 子资源扩缩容；扩容至少 +1、缩容至少保留 1 副本、上限 100
  - `label`（已实现）：只改 Deployment 对象自身的 `metadata.labels`（如自愈加锁 `heal.daiyi.io/heal-lock=true`），不动 pod template、不触发滚动更新；`params.remove: "true"` 可清除标签；key 只允许 `heal.daiyi.io/` 前缀
- **与 AIOps 解耦**：只认 CR 工单，不依赖 LLM；AIOps / Alertmanager / 人工都只是开单人之一（诊断结论由开单人写入参数）
- **当前状态**：`rollback` / `scale` / `label` 均已实现，`go build ./...` 与 `go test ./...` 全绿；2026-12-24 与 `k8s_cicd` 的 `prd/prd-app` 完成集群端到端验证（`nginx:latest → nginx:1.27`，`previousTag=latest`；`scale` 扩容 `2→3`、缩容 `3→2`，`previousReplicas` 留痕；`label` 打标/解锁 `heal.daiyi.io/heal-lock`，`previousLabelValue` 留痕，pod template 未变）；2026-12-25 完成 20 次故障注入实验：**20/20 成功、平均执行 694 ms、平均 rollout 3495 ms、误动作 0、负向护栏 6/6 拦截**（见 [`docs/e2e-20.md`](docs/e2e-20.md)）；2026-12-26 接入 Alertmanager webhook（L2），合成告警端到端演练 **5/5 PASS**（见 [`docs/e2e-webhook.md`](docs/e2e-webhook.md)）

> 设计取舍、失败模式与实测细节见 [`docs/design.md`](docs/design.md)；CRD 字段与动作参数见 `api/v1alpha1/healaction_types.go`。

## 架构

```mermaid
flowchart LR
    P[Prometheus 告警规则] --> A[Alertmanager<br/>白名单路由]
    A -->|POST /alerts| W[heal-webhook<br/>开单人，显式映射表]
    U[人工 / k8s_cicd] -->|apply 工单| CR[HealAction CR<br/>spec: target + action]
    W -->|Create CR| CR
    CR --> C[heal-operator Controller<br/>Reconcile list-watch]
    C -->|rollback| D1[Deployment<br/>patch 容器镜像]
    C -->|scale| D2[Deployment /scale 子资源<br/>factor 倍数或 replicas]
    C -->|label| D3[Deployment metadata.labels<br/>仅 heal.daiyi.io/ 前缀]
    C -->|写回| S[status.phase / previous* / conditions<br/>+ Event 留痕]
```

状态机：`空 → Running → Succeeded / Failed / Skipped / Interrupted`，终态短路不重做；`Running → Interrupted` 用于进程崩溃后拒绝自动续跑。

## 运行日志（2026-12-24 实测）

> 环境：Docker Desktop K8s v1.36.1；靶子 `prd/prd-app`（初始 2 副本、`nginx:latest`）。以下均为真实命令输出，完整记录见 [`docs/design.md`](docs/design.md) §6–§8。

```text
# rollback：nginx:latest → nginx:1.27
$ kubectl -n prd get healaction rollback-prd-app-nginx
NAME                     PHASE       ACTION     AGE
rollback-prd-app-nginx   Succeeded   rollback   16s
$ kubectl -n prd get healaction rollback-prd-app-nginx -o jsonpath='{.status}'
{"attempts":1,"conditions":[{"reason":"RolledBack","status":"True","type":"Applied"}],
 "phase":"Succeeded","previousTag":"latest","reason":"Applied"}
$ kubectl -n prd get deploy prd-app -o jsonpath='{.spec.template.spec.containers[0].image}'
nginx:1.27

# scale：2 → 3（factor=1.5），再 3 → 2（factor=0.5）
$ kubectl -n prd get healaction scale-up-prd-app -o jsonpath='{.status}'
{"attempts":1,"conditions":[{"reason":"Scaled","status":"True","type":"Applied"}],
 "phase":"Succeeded","previousReplicas":2,"reason":"Applied"}
$ kubectl -n prd get deploy prd-app -o jsonpath='{.spec.replicas}'
3
$ kubectl -n prd get events | grep -E "Scaled|ScalingReplicaSet"
Normal  Scaled            healaction/scale-up-prd-app   scaled prd/prd-app from 2 to 3 replicas
Normal  ScalingReplicaSet deployment/prd-app            Scaled up replica set prd-app-6799968789 from 2 to 3

# label：只改 metadata.labels，pod template 不变
$ kubectl -n prd get healaction label-lock-prd-app -o jsonpath='{.status}'
{"attempts":1,"conditions":[{"reason":"Labeled","status":"True","type":"Applied"}],
 "phase":"Succeeded","reason":"Applied"}
$ kubectl -n prd get deploy prd-app -o jsonpath='{.metadata.labels}'
{"app":"prd-app","heal.daiyi.io/heal-lock":"true"}
$ kubectl -n prd get deploy prd-app -o jsonpath='{.spec.template.metadata.labels}'
{"app":"prd-app"}

# 终态短路：重复 apply 同一工单 → unchanged，attempts 仍为 1
$ kubectl apply -f config/samples/heal_v1alpha1_healaction_scale_up.yaml
healaction.heal.daiyi.io/scale-up-prd-app unchanged

# 失败分支：factor=6 超出上限 5 → Failed / InvalidParams
$ kubectl -n prd get healaction scale-invalid-factor -o jsonpath='{.status}'
{"attempts":1,"phase":"Failed","reason":"InvalidParams",
 "lastError":"params.factor must be a finite number in (0, 5], got \"6\""}
```

## 故障注入实验（20 次 + 6 次护栏）

脚本：`hack/e2e-20-inject.sh`（自动复位基线 → 注入故障 → apply 工单 → 轮询 status → 计时 → 校验误动作 → 输出 Markdown）。原始记录：[`docs/e2e-20.md`](docs/e2e-20.md)。

| 指标 | 实测（2026-12-25，run `20261225-141040`） | 阈值（实验前设定） |
|---|---|---|
| 正向成功率（rollback 10 + scale-up 4 + scale-down 3 + label 3） | 20/20（100%） | ≥ 95% |
| 平均 apply→status=Succeeded | 694 ms | ≤ 5000 ms |
| 平均 rollout 完成（17 条样本） | 3495 ms | ≤ 30000 ms |
| 误动作数 | 0 | 0 |
| 负向护栏（目标不存在 / 缺参 / factor 越界 / label 越权 / 重复 apply / dryRun） | 6/6 拦截正确 | 全部拦截 |

```bash
# 终端 1：启动 controller
go run ./cmd/main.go
# 终端 2：跑实验（可重复执行，会先清理上一次 exp=e2e20 的实验 CR）
bash hack/e2e-20-inject.sh
```

## L2 告警联动（Alertmanager webhook）

`cmd/webhook` + `internal/webhook` 是独立的「开单人」进程，部署在集群内 `prd/heal-webhook`（Deployment + Service + ServiceAccount/RBAC），只把白名单 firing 告警写成 `HealAction` CR，**不执行动作、不诊断、不读指标**。

| alertname | severity | 动作 | 参数 |
|---|---|---|---|
| `HighErrorRate` | `warning` | `rollback` | `container=nginx, targetTag=1.27` |
| `SlowAPIResponses` | `warning` | `scale` | `factor=1.5` |

- **去重**：CR 名 `alert-<小写告警名>-<fingerprint 前 8 位>`，`AlreadyExists` 返回 200 跳过，防止 `repeat_interval` 重发时把 `scale` 反复放大。
- **返回码**：忽略未知/resolved/重复返回 200，坏 JSON 400，创建失败 500（让 AM 重试）；AM 侧 `send_resolved: false`。
- **演练**：`hack/e2e-webhook.sh` → [`docs/e2e-webhook.md`](docs/e2e-webhook.md)，run `20261226-173618`，**5/5 PASS**（firing 回滚 1.26→1.27、重复 fingerprint 幂等、resolved 不开单、非白名单忽略、firing 扩容 2→3）。

```bash
docker build -f Dockerfile.webhook -t heal-webhook:local .
kubectl apply -f config/alert-webhook/webhook.yaml
# Alertmanager 配置见 k8s_cicd/deploy/monitoring/06-alertmanager-config.yaml
kubectl -n prd rollout restart deploy/heal-webhook deploy/alertmanager
kubectl -n prd port-forward svc/alertmanager 9093:9093
bash hack/e2e-webhook.sh
```

## 局限（P0 刻意不做）

- 只作用于 Deployment；不碰 StatefulSet / DaemonSet / Service / Ingress / PV / PVC。
- 只实现 `rollback` / `scale` / `label`；Alertmanager webhook 已接（L2 仅白名单 2 条告警、参数写死在映射表），未做 AI 诊断开单（L3）。
- 不做 AI 诊断，LLM 不在执行路径；`targetTag` / `factor` / `key` 等参数由开单人显式写入（webhook 来自映射表，人工来自 sample YAML）。
- 不接生产集群；20 次实验为小样本工程验收（不是统计显著性检验），故障注入用坏镜像 tag / 人为压副本 / 删改标签模拟；L2 演练用 AM `/api/v2/alerts` 合成告警，未接真实流量触发；耗时口径不含告警检测与开单时间。
- `scale` 不识别 HPA（并发修改返回 `Conflict` 不重试）；无超时控制、多目标编排、TTL 自动清理。
- `label` 只改 Deployment 对象 `metadata.labels`，不触发滚动更新、不摘流；下游消费（发版门禁 / 告警路由 / 网关灰度）未实现。
- 无 finalizer / ownerReference / TTL；历史 CR 需手动清理（保留作审计）。

## 与 k8s_cicd 的联动

`k8s_cicd` 是配套的发版与监控控制台，`heal-operator` 是它的下游自愈执行器，两者通过 `HealAction` CR 对接：

- `k8s_cicd` 的 `AppProject.app_name` / `namespace` → `spec.target.name` / `.namespace`；`DeployHistory` 上一个成功 `tag` → `spec.action.params.targetTag`（**显式写 tag**，不由本 Controller 查历史）；`alerts.yml` 的告警名 → `spec.alertName`。
- 示例工单 `config/samples/heal_v1alpha1_healaction.yaml`（回滚）、`heal_v1alpha1_healaction_scale_up.yaml`（1.5 倍扩容）、`heal_v1alpha1_healaction_scale_down.yaml`（0.5 倍缩容）、`heal_v1alpha1_healaction_label.yaml`（自愈加锁）、`heal_v1alpha1_healaction_unlabel.yaml`（解锁）均指向 `k8s_cicd` 的演示 Deployment `prd/prd-app`（容器 `nginx`），用于 P0 端到端验证。
- `label` 的联动点：`heal.daiyi.io/heal-lock=true` 作为发版门禁标记，将来 `k8s_cicd` 的发布流水线在 apply 前检查它，避免自愈期间被新版本覆盖。
- **L2 已打通**：`k8s_cicd` 的 `06-alertmanager-config.yaml` 增加 `heal-webhook` receiver 与白名单路由，告警可自动开 `HealAction` CR；L3 控制台入口与 AI 诊断开单留到 P1/P2。

## 快速开始

### 环境要求

- Go 1.24.6+（本机实测 1.26.4）
- Docker 17.03+
- kubectl 1.11.3+
- 一个可用的 Kubernetes 集群（本机通过 `k8s-api-proxy` 容器转发）

### Windows 本地开发（当前实测可用）

> 本机没有 `make`，以下为实测命令（在仓库根目录执行）。

**1. 设置 kubeconfig（每个新终端都要设）：**

```bash
export KUBECONFIG=$PWD/hack/kubeconfig-local.kubeconfig
kubectl get nodes
```

**2. 改完 `api/v1alpha1/healaction_types.go` 后重新生成 CRD、深拷贝代码与 RBAC：**

```bash
# 深拷贝代码（marker 在 api/v1alpha1）
"$HOME/go/bin/controller-gen" "object:headerFile=hack/boilerplate.go.txt,year=2026" "paths=./api/v1alpha1"
# CRD YAML（类型定义在 api/v1alpha1）
"$HOME/go/bin/controller-gen" crd webhook "paths=./api/v1alpha1" "output:crd:artifacts:config=config/crd/bases"
# RBAC（+kubebuilder:rbac marker 在 internal/controller/healaction_controller.go）
"$HOME/go/bin/controller-gen" "rbac:roleName=manager-role" "paths=./internal/controller"
go build ./...
go test ./... 2>&1 | tail -20
```

> Windows 坑：不能写 `paths=./...`（会报 `no Go files`），必须用精确包路径 `paths=./api/v1alpha1`。

**3. 安装 CRD 并创建一张工单：**

```bash
kubectl apply -f config/crd/bases/heal.daiyi.io_healactions.yaml
kubectl get crd healactions.heal.daiyi.io
kubectl apply -f config/samples/heal_v1alpha1_healaction.yaml         # 回滚：显式 targetTag
kubectl apply -f config/samples/heal_v1alpha1_healaction_scale_up.yaml   # 扩容：factor 1.5
kubectl apply -f config/samples/heal_v1alpha1_healaction_scale_down.yaml # 缩容：factor 0.5
kubectl apply -f config/samples/heal_v1alpha1_healaction_label.yaml      # 加锁：打 heal.daiyi.io/heal-lock
kubectl apply -f config/samples/heal_v1alpha1_healaction_unlabel.yaml    # 解锁：remove 该标签
kubectl get healaction -n prd                                  # 查看 status.phase
```

> `scale` 走 `/scale` 子资源，因此 `config/rbac/role.yaml` 需要 `apps/deployments/scale` 的 `get;update;patch` 权限（由 `healaction_controller.go` 的 `+kubebuilder:rbac` 注释生成）。

**4. 直接运行 controller（另一个终端，同样设 KUBECONFIG）：**

```bash
go run ./cmd/main.go
```

### 部署到集群（标准 make 方式，需 make 环境）

**构建并推送镜像到 `IMG` 指定的仓库：**

```sh
make docker-build docker-push IMG=<some-registry>/heal-operator:tag
```

> 注意：镜像必须推到可访问的仓库，且运行环境有拉取权限。

**安装 CRD：**

```sh
make install
```

**部署 Manager：**

```sh
make deploy IMG=<some-registry>/heal-operator:tag
```

> 若遇到 RBAC 报错，需要拥有 cluster-admin 权限或以管理员身份登录。

**创建实例（应用示例）：**

```sh
kubectl apply -k config/samples/
```

> 注意：示例文件需先填好有效字段。

### 卸载

**删除 CR 实例：**

```sh
kubectl delete -k config/samples/
```

**删除 CRD：**

```sh
make uninstall
```

**卸载 controller：**

```sh
make undeploy
```

## 文件地图（哪些要动，哪些不用管）

整个仓库大多数文件是 kubebuilder 自动生成的脚手架。核心手写文件如下，其余不用动、也不用懂。

### 一、要亲手写的（核心）

| 文件 | 作用 |
|---|---|
| `api/v1alpha1/healaction_types.go` | 定义 CRD 的 Spec / Status 字段 |
| `internal/controller/healaction_controller.go` | 写 Reconcile 业务逻辑（干活的地方） |
| `internal/controller/healaction_controller_test.go` | 写 fake-client 单测（≥3 个 case） |
| `internal/webhook/mapping.go`、`handler.go`、`handler_test.go` | L2 白名单映射表、Alertmanager webhook 开单逻辑与 httptest 单测 |
| `cmd/webhook/main.go`、`Dockerfile.webhook`、`config/alert-webhook/webhook.yaml` | L2 接收器入口、镜像构建与集群内部署清单（SA/RBAC/Deployment/Service） |
| `config/samples/heal_v1alpha1_healaction*.yaml` | 回滚 / 扩容 / 缩容 / 打标 / 解锁五张真实工单，用于 `kubectl apply` 测试 |
| `docs/design.md` | 回答 5 个设计问题（含 ≥6 条失败模式）与实测事例，第 4 问已填 20 次实验结果 |
| `docs/e2e-20.md`、`docs/e2e-webhook.md` | 20 次故障注入实验与 L2 合成告警演练的原始记录 |

### 二、自动生成、绝对不要手改（2 个）

| 文件 | 由谁生成 |
|---|---|
| `config/crd/bases/heal.daiyi.io_healactions.yaml` | `controller-gen` 从 `healaction_types.go` 生成 |
| `api/v1alpha1/zz_generated.deepcopy.go` | `controller-gen` 生成的深拷贝方法 |

改完 `*_types.go` 必须重新生成；手改会被下次生成覆盖。

### 三、程序入口（了解即可）

- `cmd/main.go`：controller 启动入口，注册 scheme、启动 manager、运行 Reconcile
- `api/v1alpha1/groupversion_info.go`：声明 API 组版本 `heal.daiyi.io/v1alpha1`

### 四、`config/` 部署清单（基本不用动）

| 子目录 | 作用 | 要不要动 |
|---|---|---|
| `config/crd/` | CRD 清单与 kustomize 配置 | 只动 `bases/` 里的生成物 |
| `config/rbac/` | 权限：`role.yaml` 由 `controller.go` 的 `+kubebuilder:rbac` 注释生成；另有 admin/editor/viewer 角色、leader election、metrics 权限 | 改权限要改 Go 注释再生成，不手改 YAML |
| `config/manager/manager.yaml` | controller 跑成 Pod 的部署定义 | 不用动 |
| `config/default/` | 总装配 | 不用动 |
| `config/prometheus/`、`config/network-policy/`、`config/default/metrics_service.yaml` | 监控指标、网络策略 | P0 完全不用 |
| `config/samples/kustomization.yaml` | sample 索引 | 新增 sample 时登记 |

### 五、测试脚手架

- `internal/controller/suite_test.go`：`newTestScheme()` 提供单测用 Scheme。原 kubebuilder 的 envtest 脚手架已移除——Windows 上 controller-runtime v0.25 的 envtest 存在 `signal_windows.go` 冲突，改用 fake client 单测，`go test ./...` 已全绿
- `test/e2e/`、`test/utils/`：kubebuilder 生成的 e2e 测试骨架，P0 不用

### 六、构建 / 工具 / CI 配置（完全不用管）

`Makefile`（Windows 无 `make`，用操作卡里的 `controller-gen` 命令代替）、`Dockerfile`、`.dockerignore`、`PROJECT`、`go.mod` / `go.sum`、`.golangci.yml`、`.custom-gcl.yml`、`.github/workflows/`、`.devcontainer/`、`AGENTS.md`、`.gitignore`；`README.md` 即本文档。

### 七、`hack/` 本地环境（重要）

- `hack/kubeconfig-local.kubeconfig`：连本机 `k8s-api-proxy` 集群的 kubeconfig，操作前 `export KUBECONFIG=...`
- `hack/e2e-20-inject.sh`：20 次故障注入实验脚本，输出 `docs/e2e-20.md`
- `hack/e2e-webhook.sh`：L2 合成告警端到端演练脚本，输出 `docs/e2e-webhook.md`
- `hack/boilerplate.go.txt`：生成代码时附加的版权头

> 一句话：`types.go`（定字段）→ 生成 → `controller.go`（写执行逻辑）+ `internal/webhook/`（写开单逻辑）+ 两套单测 + `design.md`（写设计）+ `sample.yaml`（填工单测试）；其余多为脚手架、生成物或部署配置。

## 发布方式

以下为 kubebuilder 提供的两种标准发布方式（当前 P0 阶段暂不用）。

### 方式一：打包为单个 YAML 安装文件

1. 构建安装文件：

```sh
make build-installer IMG=<some-registry>/heal-operator:tag
```

该命令会在 `dist` 目录生成 `install.yaml`，包含用 Kustomize 构建的全部资源，无需额外依赖即可安装。

2. 使用安装文件：

```sh
kubectl apply -f https://raw.githubusercontent.com/<org>/heal-operator/<tag or branch>/dist/install.yaml
```

### 方式二：生成 Helm Chart

1. 使用 helm 插件生成 chart：

```sh
kubebuilder edit --plugins=helm/v2-alpha
```

2. 生成的 chart 位于 `dist/chart` 目录。

> 注意：项目变更后需重新执行上述命令同步 Helm Chart；若新增了 webhook，需加 `--force` 参数，并手工恢复此前对 `dist/chart/values.yaml` 或 `dist/chart/manager/manager.yaml` 的自定义修改。

## 贡献说明

当前为个人 P0 项目，暂不开放外部贡献。开发命令可用 `make help` 查看（Windows 无 `make` 时参见「快速开始」中的实测命令）。

更多 kubebuilder 用法见 [Kubebuilder 官方文档](https://book.kubebuilder.io/introduction.html)。

## 许可证

本项目采用 Apache License 2.0（以下为许可证英文原文）：

Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.

