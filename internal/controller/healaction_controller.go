/*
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
*/

package controller

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	healv1alpha1 "github.com/daiyi-guizhou/heal-operator/api/v1alpha1"
)

// 状态机常量（HealActionStatus.Phase）
const (
	phaseRunning     = "Running"
	phaseSucceeded   = "Succeeded"
	phaseFailed      = "Failed"
	phaseSkipped     = "Skipped"
	phaseInterrupted = "Interrupted"
)

// scale 护栏：P0 只做可逆、有上限的扩缩容，避免一次误操作打挂服务或打爆集群
const (
	minReplicas    int32   = 1
	maxReplicas    int32   = 100
	maxScaleFactor float64 = 5
)

// label 护栏：只允许本项目的标签前缀，避免误改 app / app.kubernetes.io/* 等被 Service selector 或控制器依赖的标签
const labelKeyPrefix = "heal.daiyi.io/"

// HealActionReconciler reconciles a HealAction object
type HealActionReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

// +kubebuilder:rbac:groups=heal.daiyi.io,resources=healactions,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=heal.daiyi.io,resources=healactions/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=heal.daiyi.io,resources=healactions/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;patch;update
// +kubebuilder:rbac:groups=apps,resources=deployments/scale,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile 把 HealAction 的期望态对齐到现实：P0 已实现 rollback、scale 与 label。
func (r *HealActionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// ① 取 CR
	var ha healv1alpha1.HealAction
	if err := r.Get(ctx, req.NamespacedName, &ha); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// ② 终态短路：Succeeded / Failed / Skipped / Interrupted 不再重做
	if isTerminal(ha.Status.Phase) {
		return ctrl.Result{}, nil
	}

	// ③ 崩溃恢复：Running 说明上次进程崩了，绝不自动续跑（没有每动作幂等保证）
	if ha.Status.Phase == phaseRunning {
		ha.Status.Phase = phaseInterrupted
		ha.Status.Reason = "ControllerRestarted"
		if err := r.Status().Update(ctx, &ha); err != nil {
			// 冲突说明缓存滞后、服务端已进入别的状态；交给后续 watch 事件重新判定，不覆盖
			if apierrors.IsConflict(err) {
				return ctrl.Result{}, nil
			}
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// ④ 占住 Running（写 status 会再次触发 Reconcile，但会被 ②③ 挡住）
	if err := r.setRunning(ctx, &ha); err != nil {
		return ctrl.Result{}, err
	}

	// ⑤ 按动作类型分派；Controller 只执行工单，不做诊断
	switch ha.Spec.Action.Type {
	case "rollback":
		return ctrl.Result{}, r.reconcileRollback(ctx, &ha)
	case "scale":
		return ctrl.Result{}, r.reconcileScale(ctx, &ha)
	case "label":
		return ctrl.Result{}, r.reconcileLabel(ctx, &ha)
	default:
		return ctrl.Result{}, r.fail(ctx, &ha, "UnsupportedAction", fmt.Errorf("unsupported action type %q", ha.Spec.Action.Type))
	}
}

// reconcileRollback 显式写 targetTag → 改 Deployment 容器镜像 → 触发滚动更新
func (r *HealActionReconciler) reconcileRollback(ctx context.Context, ha *healv1alpha1.HealAction) error {
	logger := logf.FromContext(ctx)
	containerName := ha.Spec.Action.Params["container"]
	targetTag := ha.Spec.Action.Params["targetTag"]
	if containerName == "" || targetTag == "" {
		return r.fail(ctx, ha, "InvalidParams", fmt.Errorf("rollback requires params.container and params.targetTag"))
	}

	var deploy appsv1.Deployment
	key := client.ObjectKey{Namespace: ha.Spec.Target.Namespace, Name: ha.Spec.Target.Name}
	if err := r.Get(ctx, key, &deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return r.fail(ctx, ha, "TargetNotFound", err)
		}
		return r.fail(ctx, ha, "GetTargetFailed", err)
	}

	idx := -1
	for i, c := range deploy.Spec.Template.Spec.Containers {
		if c.Name == containerName {
			idx = i
			break
		}
	}
	if idx < 0 {
		return r.fail(ctx, ha, "ContainerNotFound", fmt.Errorf("container %q not found in deployment %s", containerName, key))
	}
	oldImage := deploy.Spec.Template.Spec.Containers[idx].Image
	newImage, oldTag, err := replaceImageTag(oldImage, targetTag)
	if err != nil {
		return r.fail(ctx, ha, "InvalidImage", err)
	}

	// 幂等：当前镜像已是目标 tag → 跳过，不重复 patch
	if oldImage == newImage {
		return r.skip(ctx, ha, "AlreadyApplied")
	}

	if ha.Spec.DryRun {
		logger.Info("dry-run: would rollback", "image", oldImage, "to", newImage)
		return r.skip(ctx, ha, "DryRun")
	}

	// 只 patch pod template 里那一个容器的 image，不动其他字段
	base := deploy.DeepCopy()
	deploy.Spec.Template.Spec.Containers[idx].Image = newImage
	if err := r.Patch(ctx, &deploy, client.MergeFrom(base)); err != nil {
		if apierrors.IsConflict(err) {
			return r.fail(ctx, ha, "Conflict", err) // 冲突不重试
		}
		return r.fail(ctx, ha, "PatchFailed", err)
	}

	if r.Recorder != nil {
		r.Recorder.Eventf(ha, "Normal", "RolledBack", "rolled back %s container %s to %s (was %s)", key, containerName, targetTag, oldTag)
	}
	return r.succeed(ctx, ha, appliedRecord{previousTag: oldTag, reason: "RolledBack"})
}

// reconcileScale 走 Deployment 的 /scale 子资源：按 factor 倍率或显式 replicas 扩缩容。
// 触发条件由上游诊断给出（如流量涨、response_time 变长、5xx 增多 → pod 不够用），Controller 只按比例执行。
func (r *HealActionReconciler) reconcileScale(ctx context.Context, ha *healv1alpha1.HealAction) error {
	logger := logf.FromContext(ctx)
	params := ha.Spec.Action.Params
	replicasRaw, factorRaw := params["replicas"], params["factor"]
	if (replicasRaw == "" && factorRaw == "") || (replicasRaw != "" && factorRaw != "") {
		return r.fail(ctx, ha, "InvalidParams", fmt.Errorf("scale requires exactly one of params.replicas or params.factor"))
	}

	var deploy appsv1.Deployment
	key := client.ObjectKey{Namespace: ha.Spec.Target.Namespace, Name: ha.Spec.Target.Name}
	if err := r.Get(ctx, key, &deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return r.fail(ctx, ha, "TargetNotFound", err)
		}
		return r.fail(ctx, ha, "GetTargetFailed", err)
	}

	var scale autoscalingv1.Scale
	if err := r.SubResource("scale").Get(ctx, &deploy, &scale); err != nil {
		return r.fail(ctx, ha, "GetScaleFailed", err)
	}
	current := scale.Spec.Replicas
	if current < minReplicas {
		current = minReplicas
	}

	target, err := computeTargetReplicas(current, replicasRaw, factorRaw)
	if err != nil {
		return r.fail(ctx, ha, "InvalidParams", err)
	}

	if target == current {
		return r.skip(ctx, ha, "AlreadyApplied")
	}
	if ha.Spec.DryRun {
		logger.Info("dry-run: would scale", "from", current, "to", target, "replicas", replicasRaw, "factor", factorRaw)
		return r.skip(ctx, ha, "DryRun")
	}

	scale.Spec.Replicas = target
	if err := r.SubResource("scale").Update(ctx, &deploy, client.WithSubResourceBody(&scale)); err != nil {
		if apierrors.IsConflict(err) {
			return r.fail(ctx, ha, "Conflict", err) // 冲突不重试（如 HPA 同时在改）
		}
		return r.fail(ctx, ha, "ScaleFailed", err)
	}

	if r.Recorder != nil {
		r.Recorder.Eventf(ha, "Normal", "Scaled", "scaled %s from %d to %d replicas", key, current, target)
	}
	return r.succeed(ctx, ha, appliedRecord{previousReplicas: current, reason: "Scaled"})
}

// computeTargetReplicas 把工单参数换算成目标副本数。
// replicas 显式指定；factor 按当前副本数换算，扩容至少 +1、缩容至少 -1 且永不低于 1，超上限直接报错不静默截断。
func computeTargetReplicas(current int32, replicasRaw, factorRaw string) (int32, error) {
	if replicasRaw != "" {
		v, err := strconv.ParseInt(replicasRaw, 10, 32)
		if err != nil || v < int64(minReplicas) || v > int64(maxReplicas) {
			return 0, fmt.Errorf("params.replicas must be an integer in [%d, %d], got %q", minReplicas, maxReplicas, replicasRaw)
		}
		return int32(v), nil
	}

	f, err := strconv.ParseFloat(factorRaw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 || f > maxScaleFactor {
		return 0, fmt.Errorf("params.factor must be a finite number in (0, %g], got %q", maxScaleFactor, factorRaw)
	}
	target := int32(math.Round(float64(current) * f))
	if f > 1 && target < current+1 {
		target = current + 1
	}
	if f < 1 && target > current-1 {
		target = current - 1
	}
	if target < minReplicas {
		target = minReplicas
	}
	if target > maxReplicas {
		return 0, fmt.Errorf("scale target %d exceeds maxReplicas %d", target, maxReplicas)
	}
	return target, nil
}

// reconcileLabel 只改 Deployment 对象自身的 metadata.labels，不动 pod template、不触发滚动更新。
// 标签由下游系统消费（发版门禁 / 告警路由 / 网关灰度），Controller 只负责打标与留痕。
func (r *HealActionReconciler) reconcileLabel(ctx context.Context, ha *healv1alpha1.HealAction) error {
	logger := logf.FromContext(ctx)
	params := ha.Spec.Action.Params
	labelKey, labelValue := params["key"], params["value"]
	removeRaw := params["remove"]

	if labelKey == "" {
		return r.fail(ctx, ha, "InvalidParams", fmt.Errorf("label requires params.key"))
	}
	if !strings.HasPrefix(labelKey, labelKeyPrefix) {
		return r.fail(ctx, ha, "InvalidParams", fmt.Errorf("params.key must start with %q, got %q", labelKeyPrefix, labelKey))
	}
	if errs := validation.IsQualifiedName(labelKey); len(errs) > 0 {
		return r.fail(ctx, ha, "InvalidParams", fmt.Errorf("invalid params.key %q: %s", labelKey, strings.Join(errs, "; ")))
	}

	var remove bool
	switch removeRaw {
	case "", "false":
		if labelValue == "" {
			return r.fail(ctx, ha, "InvalidParams", fmt.Errorf("label requires params.value unless params.remove is true"))
		}
		if errs := validation.IsValidLabelValue(labelValue); len(errs) > 0 {
			return r.fail(ctx, ha, "InvalidParams", fmt.Errorf("invalid params.value %q: %s", labelValue, strings.Join(errs, "; ")))
		}
	case "true":
		remove = true
	default:
		return r.fail(ctx, ha, "InvalidParams", fmt.Errorf("params.remove must be \"true\" or \"false\", got %q", removeRaw))
	}

	var deploy appsv1.Deployment
	key := client.ObjectKey{Namespace: ha.Spec.Target.Namespace, Name: ha.Spec.Target.Name}
	if err := r.Get(ctx, key, &deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return r.fail(ctx, ha, "TargetNotFound", err)
		}
		return r.fail(ctx, ha, "GetTargetFailed", err)
	}

	oldValue, existed := deploy.Labels[labelKey]
	if remove {
		if !existed {
			return r.skip(ctx, ha, "AlreadyApplied")
		}
	} else if existed && oldValue == labelValue {
		return r.skip(ctx, ha, "AlreadyApplied")
	}

	if ha.Spec.DryRun {
		logger.Info("dry-run: would label", "key", labelKey, "value", labelValue, "remove", remove, "was", oldValue)
		return r.skip(ctx, ha, "DryRun")
	}

	base := deploy.DeepCopy()
	if remove {
		delete(deploy.Labels, labelKey)
	} else {
		if deploy.Labels == nil {
			deploy.Labels = map[string]string{}
		}
		deploy.Labels[labelKey] = labelValue
	}
	if err := r.Patch(ctx, &deploy, client.MergeFrom(base)); err != nil {
		if apierrors.IsConflict(err) {
			return r.fail(ctx, ha, "Conflict", err) // 冲突不重试
		}
		return r.fail(ctx, ha, "PatchFailed", err)
	}

	if r.Recorder != nil {
		if remove {
			r.Recorder.Eventf(ha, "Normal", "Labeled", "removed label %s from %s (was %s)", labelKey, key, oldValue)
		} else {
			r.Recorder.Eventf(ha, "Normal", "Labeled", "labeled %s %s=%s (was %s)", key, labelKey, labelValue, oldValue)
		}
	}
	return r.succeed(ctx, ha, appliedRecord{previousLabel: oldValue, reason: "Labeled"})
}

// SetupWithManager sets up the controller with the Manager.
func (r *HealActionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&healv1alpha1.HealAction{}).
		Named("healaction").
		Complete(r)
}

// isTerminal 判断是否为终态
func isTerminal(phase string) bool {
	switch phase {
	case phaseSucceeded, phaseFailed, phaseSkipped, phaseInterrupted:
		return true
	default:
		return false
	}
}

// replaceImageTag 只替换镜像的 tag，保留 registry/仓库前缀。
// 例："order-api:v1.2.4" + "v1.2.3" → ("order-api:v1.2.3", "v1.2.4")
func replaceImageTag(image, targetTag string) (string, string, error) {
	slash := strings.LastIndex(image, "/")
	colon := strings.LastIndex(image, ":")
	if colon <= slash {
		// 没有 tag（如 "nginx" 或 "localhost:5000/app"）
		return image + ":" + targetTag, "", nil
	}
	return image[:colon+1] + targetTag, image[colon+1:], nil
}

// setRunning 写入 Running 状态
func (r *HealActionReconciler) setRunning(ctx context.Context, ha *healv1alpha1.HealAction) error {
	base := ha.DeepCopy()
	ha.Status.Phase = phaseRunning
	ha.Status.Reason = ""
	ha.Status.LastError = ""
	return r.Status().Patch(ctx, ha, client.MergeFrom(base))
}

// appliedRecord 汇总动作成功时要写回 status 的审计字段
type appliedRecord struct {
	previousTag      string
	previousReplicas int32
	previousLabel    string
	reason           string
}

// succeed 写入成功终态与 Condition
func (r *HealActionReconciler) succeed(ctx context.Context, ha *healv1alpha1.HealAction, rec appliedRecord) error {
	base := ha.DeepCopy()
	ha.Status.Phase = phaseSucceeded
	ha.Status.Reason = "Applied"
	ha.Status.PreviousTag = rec.previousTag
	ha.Status.PreviousReplicas = rec.previousReplicas
	ha.Status.PreviousLabelValue = rec.previousLabel
	ha.Status.Attempts++
	meta.SetStatusCondition(&ha.Status.Conditions, metav1.Condition{
		Type:               "Applied",
		Status:             metav1.ConditionTrue,
		Reason:             rec.reason,
		Message:            "action applied successfully",
		LastTransitionTime: metav1.Now(),
	})
	return r.Status().Patch(ctx, ha, client.MergeFrom(base))
}

// skip 写入跳过终态
func (r *HealActionReconciler) skip(ctx context.Context, ha *healv1alpha1.HealAction, reason string) error {
	base := ha.DeepCopy()
	ha.Status.Phase = phaseSkipped
	ha.Status.Reason = reason
	ha.Status.Attempts++
	return r.Status().Patch(ctx, ha, client.MergeFrom(base))
}

// fail 写入失败终态与错误原因
func (r *HealActionReconciler) fail(ctx context.Context, ha *healv1alpha1.HealAction, reason string, err error) error {
	logf.FromContext(ctx).Error(err, "heal action failed", "reason", reason)
	base := ha.DeepCopy()
	ha.Status.Phase = phaseFailed
	ha.Status.Reason = reason
	if err != nil {
		ha.Status.LastError = err.Error()
	}
	ha.Status.Attempts++
	meta.SetStatusCondition(&ha.Status.Conditions, metav1.Condition{
		Type:               "Applied",
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            ha.Status.LastError,
		LastTransitionTime: metav1.Now(),
	})
	if r.Recorder != nil {
		r.Recorder.Eventf(ha, "Warning", reason, "%s", ha.Status.LastError)
	}
	return r.Status().Patch(ctx, ha, client.MergeFrom(base))
}
