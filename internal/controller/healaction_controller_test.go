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
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	healv1alpha1 "github.com/daiyi-guizhou/heal-operator/api/v1alpha1"
)

func corePodTemplate(image string) corev1.PodTemplateSpec {
	return corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: image}},
		},
	}
}

func TestHealActionReconcileRollback(t *testing.T) {
	const (
		ns         = "default"
		haName     = "rollback-order-api"
		deployName = "order-api"
	)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: haName}}
	deployKey := types.NamespacedName{Namespace: ns, Name: deployName}

	newHA := func(params map[string]string) *healv1alpha1.HealAction {
		return &healv1alpha1.HealAction{
			ObjectMeta: metav1.ObjectMeta{Name: haName, Namespace: ns},
			Spec: healv1alpha1.HealActionSpec{
				AlertName: "HighErrorRate",
				Target: healv1alpha1.HealTarget{
					Kind:      "Deployment",
					Namespace: ns,
					Name:      deployName,
				},
				Action: healv1alpha1.HealActionParams{
					Type:   "rollback",
					Params: params,
				},
			},
		}
	}

	newDeploy := func(image string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: deployName, Namespace: ns},
			Spec: appsv1.DeploymentSpec{
				Template: corePodTemplate(image),
			},
		}
	}

	tests := []struct {
		name            string
		params          map[string]string
		withDeploy      bool
		currentImage    string
		wantPhase       string
		wantReason      string
		wantImage       string
		wantPreviousTag string
	}{
		{
			name:       "目标不存在",
			params:     map[string]string{"container": "app", "targetTag": "v1.2.3"},
			withDeploy: false,
			wantPhase:  phaseFailed,
			wantReason: "TargetNotFound",
		},
		{
			name:         "参数缺失",
			params:       map[string]string{"container": "app"},
			withDeploy:   true,
			currentImage: "order-api:v1.2.4",
			wantPhase:    phaseFailed,
			wantReason:   "InvalidParams",
			wantImage:    "order-api:v1.2.4",
		},
		{
			name:         "幂等跳过（当前已是目标 tag）",
			params:       map[string]string{"container": "app", "targetTag": "v1.2.3"},
			withDeploy:   true,
			currentImage: "order-api:v1.2.3",
			wantPhase:    phaseSkipped,
			wantReason:   "AlreadyApplied",
			wantImage:    "order-api:v1.2.3",
		},
		{
			name:            "正常回滚",
			params:          map[string]string{"container": "app", "targetTag": "v1.2.3"},
			withDeploy:      true,
			currentImage:    "order-api:v1.2.4",
			wantPhase:       phaseSucceeded,
			wantReason:      "Applied",
			wantImage:       "order-api:v1.2.3",
			wantPreviousTag: "v1.2.4",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			objs := []client.Object{newHA(tt.params)}
			if tt.withDeploy {
				objs = append(objs, newDeploy(tt.currentImage))
			}
			cl := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(objs...).
				WithStatusSubresource(&healv1alpha1.HealAction{}).
				Build()

			r := &HealActionReconciler{Client: cl, Scheme: cl.Scheme()}
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatalf("Reconcile 返回错误: %v", err)
			}

			var got healv1alpha1.HealAction
			if err := cl.Get(ctx, req.NamespacedName, &got); err != nil {
				t.Fatalf("读取 HealAction 失败: %v", err)
			}
			if got.Status.Phase != tt.wantPhase {
				t.Errorf("phase = %q, want %q (reason=%q, lastError=%q)", got.Status.Phase, tt.wantPhase, got.Status.Reason, got.Status.LastError)
			}
			if got.Status.Reason != tt.wantReason {
				t.Errorf("reason = %q, want %q", got.Status.Reason, tt.wantReason)
			}
			if got.Status.PreviousTag != tt.wantPreviousTag {
				t.Errorf("previousTag = %q, want %q", got.Status.PreviousTag, tt.wantPreviousTag)
			}

			if tt.withDeploy {
				var dep appsv1.Deployment
				if err := cl.Get(ctx, deployKey, &dep); err != nil {
					t.Fatalf("读取 Deployment 失败: %v", err)
				}
				if img := dep.Spec.Template.Spec.Containers[0].Image; img != tt.wantImage {
					t.Errorf("image = %q, want %q", img, tt.wantImage)
				}
			}
		})
	}
}

func TestReplaceImageTag(t *testing.T) {
	tests := []struct {
		image, tag, wantImage, wantOldTag string
	}{
		{"order-api:v1.2.4", "v1.2.3", "order-api:v1.2.3", "v1.2.4"},
		{"registry.example.com:5000/team/order-api:v1.2.4", "v1.2.3", "registry.example.com:5000/team/order-api:v1.2.3", "v1.2.4"},
		{"order-api", "v1.2.3", "order-api:v1.2.3", ""},
	}
	for _, tt := range tests {
		gotImage, gotOldTag, err := replaceImageTag(tt.image, tt.tag)
		if err != nil {
			t.Fatalf("replaceImageTag(%q,%q) 报错: %v", tt.image, tt.tag, err)
		}
		if gotImage != tt.wantImage || gotOldTag != tt.wantOldTag {
			t.Errorf("replaceImageTag(%q,%q) = (%q,%q), want (%q,%q)",
				tt.image, tt.tag, gotImage, gotOldTag, tt.wantImage, tt.wantOldTag)
		}
	}
}

func TestComputeTargetReplicas(t *testing.T) {
	tests := []struct {
		name        string
		current     int32
		replicasRaw string
		factorRaw   string
		want        int32
		wantErr     bool
	}{
		{"显式目标副本数", 2, "6", "", 6, false},
		{"扩容 1.5 倍", 2, "", "1.5", 3, false},
		{"缩容 0.5 倍", 4, "", "0.5", 2, false},
		{"扩容至少加 1", 1, "", "1.1", 2, false},
		{"缩容不低于 1", 1, "", "0.5", 1, false},
		{"倍率等于 1 目标不变", 3, "", "1", 3, false},
		{"副本数为 0 非法", 2, "0", "", 0, true},
		{"副本数超上限", 2, "101", "", 0, true},
		{"倍率超上限", 2, "", "6", 0, true},
		{"倍率为 0 非法", 2, "", "0", 0, true},
		{"倍数算完超上限直接报错", 50, "", "5", 0, true},
		{"非数字", 2, "", "abc", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := computeTargetReplicas(tt.current, tt.replicasRaw, tt.factorRaw)
			if (err != nil) != tt.wantErr {
				t.Fatalf("computeTargetReplicas(%d,%q,%q) err=%v, wantErr=%v", tt.current, tt.replicasRaw, tt.factorRaw, err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Errorf("target = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestHealActionReconcileScale(t *testing.T) {
	const (
		ns         = "default"
		haName     = "scale-order-api"
		deployName = "order-api"
	)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: haName}}
	deployKey := types.NamespacedName{Namespace: ns, Name: deployName}

	newHA := func(params map[string]string, dryRun bool) *healv1alpha1.HealAction {
		return &healv1alpha1.HealAction{
			ObjectMeta: metav1.ObjectMeta{Name: haName, Namespace: ns},
			Spec: healv1alpha1.HealActionSpec{
				AlertName: "HighResponseTime",
				Target: healv1alpha1.HealTarget{
					Kind:      "Deployment",
					Namespace: ns,
					Name:      deployName,
				},
				Action: healv1alpha1.HealActionParams{Type: "scale", Params: params},
				DryRun: dryRun,
			},
		}
	}

	newDeploy := func(replicas int32) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: deployName, Namespace: ns},
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Template: corePodTemplate("order-api:v1.2.3"),
			},
		}
	}

	tests := []struct {
		name            string
		params          map[string]string
		dryRun          bool
		withDeploy      bool
		currentReplicas int32
		wantPhase       string
		wantReason      string
		wantReplicas    int32
		wantPrevious    int32
	}{
		{
			name:       "目标不存在",
			params:     map[string]string{"factor": "1.5"},
			withDeploy: false,
			wantPhase:  phaseFailed,
			wantReason: "TargetNotFound",
		},
		{
			name:            "参数全缺失",
			params:          map[string]string{},
			withDeploy:      true,
			currentReplicas: 2,
			wantPhase:       phaseFailed,
			wantReason:      "InvalidParams",
			wantReplicas:    2,
		},
		{
			name:            "replicas 与 factor 同时给",
			params:          map[string]string{"replicas": "6", "factor": "1.5"},
			withDeploy:      true,
			currentReplicas: 2,
			wantPhase:       phaseFailed,
			wantReason:      "InvalidParams",
			wantReplicas:    2,
		},
		{
			name:            "倍率越界",
			params:          map[string]string{"factor": "6"},
			withDeploy:      true,
			currentReplicas: 2,
			wantPhase:       phaseFailed,
			wantReason:      "InvalidParams",
			wantReplicas:    2,
		},
		{
			name:            "扩容 1.5 倍（2→3）",
			params:          map[string]string{"factor": "1.5"},
			withDeploy:      true,
			currentReplicas: 2,
			wantPhase:       phaseSucceeded,
			wantReason:      "Applied",
			wantReplicas:    3,
			wantPrevious:    2,
		},
		{
			name:            "缩容 0.5 倍（4→2）",
			params:          map[string]string{"factor": "0.5"},
			withDeploy:      true,
			currentReplicas: 4,
			wantPhase:       phaseSucceeded,
			wantReason:      "Applied",
			wantReplicas:    2,
			wantPrevious:    4,
		},
		{
			name:            "显式 replicas（2→6）",
			params:          map[string]string{"replicas": "6"},
			withDeploy:      true,
			currentReplicas: 2,
			wantPhase:       phaseSucceeded,
			wantReason:      "Applied",
			wantReplicas:    6,
			wantPrevious:    2,
		},
		{
			name:            "幂等跳过（目标等于当前）",
			params:          map[string]string{"factor": "1"},
			withDeploy:      true,
			currentReplicas: 3,
			wantPhase:       phaseSkipped,
			wantReason:      "AlreadyApplied",
			wantReplicas:    3,
		},
		{
			name:            "缩容不低于 1",
			params:          map[string]string{"factor": "0.5"},
			withDeploy:      true,
			currentReplicas: 1,
			wantPhase:       phaseSkipped,
			wantReason:      "AlreadyApplied",
			wantReplicas:    1,
		},
		{
			name:            "dry-run 不改副本数",
			params:          map[string]string{"factor": "1.5"},
			dryRun:          true,
			withDeploy:      true,
			currentReplicas: 2,
			wantPhase:       phaseSkipped,
			wantReason:      "DryRun",
			wantReplicas:    2,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			objs := []client.Object{newHA(tt.params, tt.dryRun)}
			if tt.withDeploy {
				objs = append(objs, newDeploy(tt.currentReplicas))
			}
			cl := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(objs...).
				WithStatusSubresource(&healv1alpha1.HealAction{}, &appsv1.Deployment{}).
				Build()

			r := &HealActionReconciler{Client: cl, Scheme: cl.Scheme()}
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatalf("Reconcile 返回错误: %v", err)
			}

			var got healv1alpha1.HealAction
			if err := cl.Get(ctx, req.NamespacedName, &got); err != nil {
				t.Fatalf("读取 HealAction 失败: %v", err)
			}
			if got.Status.Phase != tt.wantPhase {
				t.Errorf("phase = %q, want %q (reason=%q, lastError=%q)", got.Status.Phase, tt.wantPhase, got.Status.Reason, got.Status.LastError)
			}
			if got.Status.Reason != tt.wantReason {
				t.Errorf("reason = %q, want %q", got.Status.Reason, tt.wantReason)
			}
			if got.Status.PreviousReplicas != tt.wantPrevious {
				t.Errorf("previousReplicas = %d, want %d", got.Status.PreviousReplicas, tt.wantPrevious)
			}

			if tt.withDeploy {
				var dep appsv1.Deployment
				if err := cl.Get(ctx, deployKey, &dep); err != nil {
					t.Fatalf("读取 Deployment 失败: %v", err)
				}
				if dep.Spec.Replicas == nil || *dep.Spec.Replicas != tt.wantReplicas {
					t.Errorf("replicas = %v, want %d", dep.Spec.Replicas, tt.wantReplicas)
				}
			}
		})
	}
}

func TestHealActionReconcileLabel(t *testing.T) {
	const (
		ns         = "default"
		haName     = "label-order-api"
		deployName = "order-api"
		labelKey   = "heal.daiyi.io/heal-lock"
	)

	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: haName}}
	deployKey := types.NamespacedName{Namespace: ns, Name: deployName}

	newHA := func(params map[string]string, dryRun bool) *healv1alpha1.HealAction {
		return &healv1alpha1.HealAction{
			ObjectMeta: metav1.ObjectMeta{Name: haName, Namespace: ns},
			Spec: healv1alpha1.HealActionSpec{
				AlertName: "HighErrorRate",
				Target: healv1alpha1.HealTarget{
					Kind:      "Deployment",
					Namespace: ns,
					Name:      deployName,
				},
				Action: healv1alpha1.HealActionParams{Type: "label", Params: params},
				DryRun: dryRun,
			},
		}
	}

	newDeploy := func(labels map[string]string) *appsv1.Deployment {
		replicas := int32(2)
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: deployName, Namespace: ns, Labels: labels},
			Spec: appsv1.DeploymentSpec{
				Replicas: &replicas,
				Template: corePodTemplate("order-api:v1.2.3"),
			},
		}
	}

	tests := []struct {
		name             string
		params           map[string]string
		dryRun           bool
		withDeploy       bool
		initialLabels    map[string]string
		wantPhase        string
		wantReason       string
		wantPrevious     string
		wantLabelExisted bool
		wantLabelValue   string
		wantAppLabel     string
	}{
		{
			name:       "目标不存在",
			params:     map[string]string{"key": labelKey, "value": "true"},
			withDeploy: false,
			wantPhase:  phaseFailed,
			wantReason: "TargetNotFound",
		},
		{
			name:          "缺少 key",
			params:        map[string]string{"value": "true"},
			withDeploy:    true,
			initialLabels: map[string]string{"app": "order-api"},
			wantPhase:     phaseFailed,
			wantReason:    "InvalidParams",
			wantAppLabel:  "order-api",
		},
		{
			name:          "key 不在允许前缀内",
			params:        map[string]string{"key": "app", "value": "hacked"},
			withDeploy:    true,
			initialLabels: map[string]string{"app": "order-api"},
			wantPhase:     phaseFailed,
			wantReason:    "InvalidParams",
			wantAppLabel:  "order-api",
		},
		{
			name:          "value 非法",
			params:        map[string]string{"key": labelKey, "value": "bad value"},
			withDeploy:    true,
			initialLabels: map[string]string{},
			wantPhase:     phaseFailed,
			wantReason:    "InvalidParams",
		},
		{
			name:          "remove 取值非法",
			params:        map[string]string{"key": labelKey, "remove": "yes"},
			withDeploy:    true,
			initialLabels: map[string]string{},
			wantPhase:     phaseFailed,
			wantReason:    "InvalidParams",
		},
		{
			name:             "正常打标（无旧标签）",
			params:           map[string]string{"key": labelKey, "value": "true"},
			withDeploy:       true,
			initialLabels:    map[string]string{"app": "order-api"},
			wantPhase:        phaseSucceeded,
			wantReason:       "Applied",
			wantPrevious:     "",
			wantLabelExisted: true,
			wantLabelValue:   "true",
		},
		{
			name:             "正常打标（覆盖旧值）",
			params:           map[string]string{"key": labelKey, "value": "true"},
			withDeploy:       true,
			initialLabels:    map[string]string{labelKey: "false"},
			wantPhase:        phaseSucceeded,
			wantReason:       "Applied",
			wantPrevious:     "false",
			wantLabelExisted: true,
			wantLabelValue:   "true",
		},
		{
			name:             "幂等跳过（已是目标值）",
			params:           map[string]string{"key": labelKey, "value": "true"},
			withDeploy:       true,
			initialLabels:    map[string]string{labelKey: "true"},
			wantPhase:        phaseSkipped,
			wantReason:       "AlreadyApplied",
			wantLabelExisted: true,
			wantLabelValue:   "true",
		},
		{
			name:             "dry-run 不改标签",
			params:           map[string]string{"key": labelKey, "value": "true"},
			dryRun:           true,
			withDeploy:       true,
			initialLabels:    map[string]string{"app": "order-api"},
			wantPhase:        phaseSkipped,
			wantReason:       "DryRun",
			wantLabelExisted: false,
		},
		{
			name:             "remove=true 删除已有标签",
			params:           map[string]string{"key": labelKey, "remove": "true"},
			withDeploy:       true,
			initialLabels:    map[string]string{labelKey: "true", "app": "order-api"},
			wantPhase:        phaseSucceeded,
			wantReason:       "Applied",
			wantPrevious:     "true",
			wantLabelExisted: false,
		},
		{
			name:             "remove=true 删除不存在标签",
			params:           map[string]string{"key": labelKey, "remove": "true"},
			withDeploy:       true,
			initialLabels:    map[string]string{},
			wantPhase:        phaseSkipped,
			wantReason:       "AlreadyApplied",
			wantLabelExisted: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			objs := []client.Object{newHA(tt.params, tt.dryRun)}
			if tt.withDeploy {
				objs = append(objs, newDeploy(tt.initialLabels))
			}
			cl := fake.NewClientBuilder().
				WithScheme(newTestScheme()).
				WithObjects(objs...).
				WithStatusSubresource(&healv1alpha1.HealAction{}).
				Build()

			r := &HealActionReconciler{Client: cl, Scheme: cl.Scheme()}
			if _, err := r.Reconcile(ctx, req); err != nil {
				t.Fatalf("Reconcile 返回错误: %v", err)
			}

			var got healv1alpha1.HealAction
			if err := cl.Get(ctx, req.NamespacedName, &got); err != nil {
				t.Fatalf("读取 HealAction 失败: %v", err)
			}
			if got.Status.Phase != tt.wantPhase {
				t.Errorf("phase = %q, want %q (reason=%q, lastError=%q)", got.Status.Phase, tt.wantPhase, got.Status.Reason, got.Status.LastError)
			}
			if got.Status.Reason != tt.wantReason {
				t.Errorf("reason = %q, want %q", got.Status.Reason, tt.wantReason)
			}
			if got.Status.PreviousLabelValue != tt.wantPrevious {
				t.Errorf("previousLabelValue = %q, want %q", got.Status.PreviousLabelValue, tt.wantPrevious)
			}

			if tt.withDeploy {
				var dep appsv1.Deployment
				if err := cl.Get(ctx, deployKey, &dep); err != nil {
					t.Fatalf("读取 Deployment 失败: %v", err)
				}
				val, ok := dep.Labels[labelKey]
				if ok != tt.wantLabelExisted {
					t.Errorf("label %s existed = %v, want %v", labelKey, ok, tt.wantLabelExisted)
				}
				if tt.wantLabelExisted && val != tt.wantLabelValue {
					t.Errorf("label %s = %q, want %q", labelKey, val, tt.wantLabelValue)
				}
				if tt.wantAppLabel != "" && dep.Labels["app"] != tt.wantAppLabel {
					t.Errorf("label app = %q, want %q (must not be touched)", dep.Labels["app"], tt.wantAppLabel)
				}
				// 只改 metadata.labels，不允许动 pod template 与副本数
				if img := dep.Spec.Template.Spec.Containers[0].Image; img != "order-api:v1.2.3" {
					t.Errorf("pod template image changed: %q", img)
				}
			}
		})
	}
}
