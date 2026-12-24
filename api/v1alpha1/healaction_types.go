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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

// HealActionSpec 声明"我要做什么"（期望态，由开单人写）
type HealActionSpec struct {
	// 触发这次修复的告警名，便于审计；将来接 Alertmanager webhook 时自动填
	// +kubebuilder:validation:MinLength=1
	AlertName string `json:"alertName"`

	// 对谁动手
	Target HealTarget `json:"target"`

	// 做什么动作
	Action HealActionParams `json:"action"`

	// 只算变更、不实际修改目标（dry-run 走 Plan 不走 Execute）
	// +kubebuilder:default=false
	// +optional
	DryRun bool `json:"dryRun,omitempty"`
}

// HealTarget 指明目标资源
type HealTarget struct {
	// 本周刻意只支持 Deployment，其余资源不碰
	// +kubebuilder:validation:Enum=Deployment
	Kind string `json:"kind"`
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
}

// HealActionParams 指明动作类型和参数
type HealActionParams struct {
	// 三种动作；P0 已实现 rollback、scale 与 label
	// +kubebuilder:validation:Enum=rollback;label;scale
	Type string `json:"type"`

	// 动作参数，按 type 区分：
	//   rollback: {"container":"app", "targetTag":"v1.2.3"}
	//   scale:    {"factor":"1.5"} 扩容到当前 1.5 倍；{"factor":"0.5"} 缩容到当前一半；
	//             也可显式写 {"replicas":"6"}，两者互斥
	//   label:    {"key":"heal.daiyi.io/heal-lock", "value":"true"} 只允许 heal.daiyi.io/ 前缀；
	//             清除标签写 {"key":"heal.daiyi.io/heal-lock", "remove":"true"}
	// +optional
	Params map[string]string `json:"params,omitempty"`
}

// HealActionStatus 记录"实际怎么样"（观测态，由 Controller 写）
type HealActionStatus struct {
	// 状态机：空（创建时未设）/ Running / Succeeded / Failed / Skipped / Interrupted；Pending 预留未使用
	// +optional
	Phase string `json:"phase,omitempty"`

	// 机器可读的原因：TargetNotFound / Conflict / AlreadyApplied / InvalidParams / ScaleFailed ...
	// +optional
	Reason string `json:"reason,omitempty"`

	// 执行次数
	// +optional
	Attempts int32 `json:"attempts,omitempty"`

	// 最后一次错误（人可读）
	// +optional
	LastError string `json:"lastError,omitempty"`

	// 回滚前的镜像 tag，留作审计
	// +optional
	PreviousTag string `json:"previousTag,omitempty"`

	// 扩缩容前的副本数，留作审计；0 表示本次不是 scale 动作
	// +optional
	PreviousReplicas int32 `json:"previousReplicas,omitempty"`

	// 打标签前的旧标签值，留作审计；空表示之前不存在该标签或本次不是 label 动作
	// +optional
	PreviousLabelValue string `json:"previousLabelValue,omitempty"`

	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Action",type=string,JSONPath=`.spec.action.type`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// HealAction 是自愈工单的 Schema
type HealAction struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is a standard object metadata
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of HealAction
	// +required
	Spec HealActionSpec `json:"spec"`

	// status defines the observed state of HealAction
	// +optional
	Status HealActionStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// HealActionList 包含一组 HealAction
type HealActionList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []HealAction `json:"items"`
}

func init() {
	SchemeBuilder.Register(func(s *runtime.Scheme) error {
		s.AddKnownTypes(SchemeGroupVersion, &HealAction{}, &HealActionList{})
		return nil
	})
}
