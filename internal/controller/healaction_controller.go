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
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile 把 HealAction 的期望态对齐到现实：本周只实现 rollback。
func (r *HealActionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := logf.FromContext(ctx)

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
		return ctrl.Result{}, r.Status().Update(ctx, &ha)
	}

	// ④ 占住 Running（写 status 会再次触发 Reconcile，但会被 ②③ 挡住）
	if err := r.setRunning(ctx, &ha); err != nil {
		return ctrl.Result{}, err
	}

	// ⑤ 校验动作类型与参数
	if ha.Spec.Action.Type != "rollback" {
		return ctrl.Result{}, r.fail(ctx, &ha, "UnsupportedAction", fmt.Errorf("unsupported action type %q", ha.Spec.Action.Type))
	}
	containerName := ha.Spec.Action.Params["container"]
	targetTag := ha.Spec.Action.Params["targetTag"]
	if containerName == "" || targetTag == "" {
		return ctrl.Result{}, r.fail(ctx, &ha, "InvalidParams", fmt.Errorf("rollback requires params.container and params.targetTag"))
	}

	// ⑥ 取目标 Deployment
	var deploy appsv1.Deployment
	key := client.ObjectKey{Namespace: ha.Spec.Target.Namespace, Name: ha.Spec.Target.Name}
	if err := r.Get(ctx, key, &deploy); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, r.fail(ctx, &ha, "TargetNotFound", err)
		}
		return ctrl.Result{}, r.fail(ctx, &ha, "GetTargetFailed", err)
	}

	// ⑦ 找到目标容器，拼出新镜像（保留 registry/仓库前缀，只换 tag）
	idx := -1
	for i, c := range deploy.Spec.Template.Spec.Containers {
		if c.Name == containerName {
			idx = i
			break
		}
	}
	if idx < 0 {
		return ctrl.Result{}, r.fail(ctx, &ha, "ContainerNotFound", fmt.Errorf("container %q not found in deployment %s", containerName, key))
	}
	oldImage := deploy.Spec.Template.Spec.Containers[idx].Image
	newImage, oldTag, err := replaceImageTag(oldImage, targetTag)
	if err != nil {
		return ctrl.Result{}, r.fail(ctx, &ha, "InvalidImage", err)
	}

	// ⑧ 幂等：当前镜像已是目标 tag → 跳过，不重复 patch
	if oldImage == newImage {
		return ctrl.Result{}, r.skip(ctx, &ha, "AlreadyApplied")
	}

	// ⑨ dry-run：只算 diff，不真的改
	if ha.Spec.DryRun {
		logger.Info("dry-run: would rollback", "image", oldImage, "to", newImage)
		return ctrl.Result{}, r.skip(ctx, &ha, "DryRun")
	}

	// ⑩ 执行：只 patch pod template 里那一个容器的 image，不动其他字段
	base := deploy.DeepCopy()
	deploy.Spec.Template.Spec.Containers[idx].Image = newImage
	if err := r.Patch(ctx, &deploy, client.MergeFrom(base)); err != nil {
		if apierrors.IsConflict(err) {
			return ctrl.Result{}, r.fail(ctx, &ha, "Conflict", err) // 冲突不重试
		}
		return ctrl.Result{}, r.fail(ctx, &ha, "PatchFailed", err)
	}

	// ⑪ 收尾：留下审计证据
	if r.Recorder != nil {
		r.Recorder.Eventf(&ha, "Normal", "RolledBack", "rolled back %s container %s to %s (was %s)", key, containerName, targetTag, oldTag)
	}
	return ctrl.Result{}, r.succeed(ctx, &ha, oldTag)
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

// succeed 写入成功终态与 Condition
func (r *HealActionReconciler) succeed(ctx context.Context, ha *healv1alpha1.HealAction, previousTag string) error {
	base := ha.DeepCopy()
	ha.Status.Phase = phaseSucceeded
	ha.Status.Reason = "Applied"
	ha.Status.PreviousTag = previousTag
	ha.Status.Attempts++
	meta.SetStatusCondition(&ha.Status.Conditions, metav1.Condition{
		Type:               "Applied",
		Status:             metav1.ConditionTrue,
		Reason:             "RolledBack",
		Message:            "rollback applied successfully",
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
