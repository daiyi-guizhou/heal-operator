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

package webhook

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
)

// ActionTemplate 是白名单告警对应的工单模板。
// 参数显式写死在模板里，webhook 不从 alert label/annotation 推断执行动作。
type ActionTemplate struct {
	TargetNamespace string
	TargetName      string
	Type            string
	Params          map[string]string
}

// Mapping 定义一条「告警 → 工单」白名单规则。
type Mapping struct {
	AlertName string
	Severity  string // 空表示不限 severity
	Action    ActionTemplate
}

// DefaultMappings 是 Step 0 契约定稿的白名单（见 P0_与k8s_cicd联动.md §12.1）。
var DefaultMappings = []Mapping{
	{
		AlertName: "HighErrorRate",
		Severity:  "warning",
		Action: ActionTemplate{
			TargetNamespace: "prd",
			TargetName:      "prd-app",
			Type:            "rollback",
			Params:          map[string]string{"container": "nginx", "targetTag": "1.27"},
		},
	},
	{
		AlertName: "SlowAPIResponses",
		Severity:  "warning",
		Action: ActionTemplate{
			TargetNamespace: "prd",
			TargetName:      "prd-app",
			Type:            "scale",
			Params:          map[string]string{"factor": "1.5"},
		},
	},
}

// FindMapping 按 alertname + severity 精确匹配白名单；返回 Params 的副本避免共享修改。
func FindMapping(mappings []Mapping, alertName, severity string) (ActionTemplate, bool) {
	for _, m := range mappings {
		if m.AlertName != alertName {
			continue
		}
		if m.Severity != "" && m.Severity != severity {
			continue
		}
		params := make(map[string]string, len(m.Action.Params))
		for k, v := range m.Action.Params {
			params[k] = v
		}
		action := m.Action
		action.Params = params
		return action, true
	}
	return ActionTemplate{}, false
}

// CRName 生成确定性工单名：alert-<清洗后的告警名>-<fingerprint 前 8 位>。
// Alertmanager 的 alertname 可能含大写（如 HighErrorRate），直接拼进 metadata.name 会被 API Server 拒绝。
func CRName(alertName, fingerprint string, labels map[string]string) string {
	fp := cleanFingerprint(fingerprint)
	if fp == "" {
		fp = hashLabels(labels)
	}
	return "alert-" + sanitizeDNS(alertName, 40) + "-" + fp
}

func cleanFingerprint(fp string) string {
	fp = strings.ToLower(strings.TrimSpace(fp))
	if len(fp) > 8 {
		fp = fp[:8]
	}
	for _, r := range fp {
		if !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')) {
			return ""
		}
	}
	return fp
}

func hashLabels(labels map[string]string) string {
	b, err := json.Marshal(labels)
	if err != nil {
		b = []byte("{}")
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])[:8]
}

// sanitizeDNS 生成符合 DNS-1123 标签片段的小写字符串，首尾不含 '-'。
func sanitizeDNS(s string, max int) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	for strings.Contains(out, "--") {
		out = strings.ReplaceAll(out, "--", "-")
	}
	if len(out) > max {
		out = strings.TrimRight(out[:max], "-")
	}
	if out == "" {
		return "unknown"
	}
	return out
}

// sanitizeLabelValue 生成符合 K8s label value 约束的字符串（长度 ≤ 63，首尾为字母数字）。
func sanitizeLabelValue(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '.' || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-_.")
	if len(out) > 63 {
		out = strings.TrimRight(out[:63], "-_.")
	}
	return out
}
