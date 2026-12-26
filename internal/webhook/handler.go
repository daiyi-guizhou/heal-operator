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

// Package webhook 实现 Alertmanager webhook 接收器：只负责「开单」，不执行动作。
// 与 Kubernetes admission webhook 无关，不要和 controller-runtime/pkg/webhook 混淆。
package webhook

import (
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	healv1alpha1 "github.com/daiyi-guizhou/heal-operator/api/v1alpha1"
)

const (
	// maxBodyBytes 防止异常大的 webhook payload 打满接收器内存
	maxBodyBytes = 1 << 20

	labelSource   = "source"
	labelAlert    = "alertname"
	labelSeverity = "severity"
	sourceValue   = "alertmanager"
)

// Alert 是 Alertmanager webhook v4 单条告警的子集。
type Alert struct {
	Status      string            `json:"status"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	Fingerprint string            `json:"fingerprint"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt"`
}

// Payload 是 Alertmanager webhook v4 的请求体子集。
type Payload struct {
	Version  string  `json:"version"`
	GroupKey string  `json:"groupKey"`
	Status   string  `json:"status"`
	Alerts   []Alert `json:"alerts"`
}

// Result 是一次 webhook 请求的处理统计，便于日志与演练核对。
type Result struct {
	Created int `json:"created"`
	Skipped int `json:"skipped"`
	Ignored int `json:"ignored"`
}

// Handler 把白名单告警转换为 HealAction CR。
type Handler struct {
	Client    client.Client
	Namespace string
	Mappings  []Mapping
	Logger    logr.Logger
}

// NewHandler 构造接收器；mappings 为空时使用 DefaultMappings。
func NewHandler(c client.Client, namespace string, mappings []Mapping, logger logr.Logger) *Handler {
	if len(mappings) == 0 {
		mappings = DefaultMappings
	}
	if logger.GetSink() == nil {
		logger = logr.Discard()
	}
	return &Handler{
		Client:    c,
		Namespace: namespace,
		Mappings:  mappings,
		Logger:    logger,
	}
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/healthz":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	case r.Method == http.MethodPost && r.URL.Path == "/alerts":
		h.HandleAlerts(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// HandleAlerts 解析 payload 并逐条开单。
// 未知告警与 resolved 忽略（200）；AlreadyExists 视为幂等成功（200）；创建失败返回 500 让 AM 重试。
func (h *Handler) HandleAlerts(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()
	body := http.MaxBytesReader(w, r.Body, maxBodyBytes)

	var payload Payload
	if err := json.NewDecoder(body).Decode(&payload); err != nil {
		http.Error(w, fmt.Sprintf("invalid payload: %v", err), http.StatusBadRequest)
		return
	}

	var res Result
	for _, alert := range payload.Alerts {
		alertName := alert.Labels["alertname"]
		severity := alert.Labels["severity"]

		if alert.Status != "firing" {
			h.Logger.Info("Ignored non-firing alert", "alertname", alertName, "status", alert.Status)
			res.Ignored++
			continue
		}
		template, ok := FindMapping(h.Mappings, alertName, severity)
		if !ok {
			h.Logger.Info("Ignored non-whitelisted alert", "alertname", alertName, "severity", severity)
			res.Ignored++
			continue
		}

		crName := CRName(alertName, alert.Fingerprint, alert.Labels)
		ha := buildCR(h.Namespace, crName, alertName, severity, template)

		if err := h.Client.Create(r.Context(), ha); err != nil {
			if apierrors.IsAlreadyExists(err) {
				h.Logger.Info("Skipped duplicate alert", "alertname", alertName, "cr", crName)
				res.Skipped++
				continue
			}
			h.Logger.Error(err, "Failed to create HealAction", "cr", crName)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":  "create HealAction failed",
				"result": res,
			})
			return
		}
		h.Logger.Info("Created HealAction", "cr", crName, "alertname", alertName,
			"action", template.Type, "target", template.TargetNamespace+"/"+template.TargetName)
		res.Created++
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(res)
}

func buildCR(namespace, crName, alertName, severity string, template ActionTemplate) *healv1alpha1.HealAction {
	return &healv1alpha1.HealAction{
		ObjectMeta: metav1.ObjectMeta{
			Name:      crName,
			Namespace: namespace,
			Labels: map[string]string{
				labelSource:   sourceValue,
				labelAlert:    sanitizeLabelValue(alertName),
				labelSeverity: sanitizeLabelValue(severity),
			},
		},
		Spec: healv1alpha1.HealActionSpec{
			AlertName: alertName,
			Target: healv1alpha1.HealTarget{
				Kind:      "Deployment",
				Namespace: template.TargetNamespace,
				Name:      template.TargetName,
			},
			Action: healv1alpha1.HealActionParams{
				Type:   template.Type,
				Params: template.Params,
			},
		},
	}
}
