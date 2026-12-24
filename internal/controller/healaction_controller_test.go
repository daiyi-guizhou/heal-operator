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
