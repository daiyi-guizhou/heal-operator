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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	healv1alpha1 "github.com/daiyi-guizhou/heal-operator/api/v1alpha1"
)

func newTestHandler(t *testing.T, funcs interceptor.Funcs) (*Handler, client.Client) {
	t.Helper()
	s := runtime.NewScheme()
	if err := healv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(s).WithInterceptorFuncs(funcs).Build()
	return NewHandler(c, "prd", DefaultMappings, logr.Discard()), c
}

func postPayload(t *testing.T, h *Handler, body []byte) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/alerts", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func postJSON(t *testing.T, h *Handler, payload Payload) *httptest.ResponseRecorder {
	t.Helper()
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return postPayload(t, h, b)
}

func firingAlert(name, severity, fp string) Alert {
	return Alert{
		Status:      "firing",
		Labels:      map[string]string{"alertname": name, "severity": severity},
		Fingerprint: fp,
	}
}

func listCRs(t *testing.T, c client.Client) []healv1alpha1.HealAction {
	t.Helper()
	var list healv1alpha1.HealActionList
	if err := c.List(context.Background(), &list); err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func TestHandleAlerts_FiringWhitelistCreatesRollbackCR(t *testing.T) {
	h, c := newTestHandler(t, interceptor.Funcs{})
	rec := postJSON(t, h, Payload{Version: "4", Status: "firing", Alerts: []Alert{
		firingAlert("HighErrorRate", "warning", "abc1234567890"),
	}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body=%s", rec.Code, rec.Body.String())
	}
	var got Result
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got != (Result{Created: 1}) {
		t.Fatalf("result = %+v, want Created=1", got)
	}

	items := listCRs(t, c)
	if len(items) != 1 {
		t.Fatalf("CR count = %d, want 1", len(items))
	}
	ha := items[0]
	if ha.Name != "alert-higherrorrate-abc12345" {
		t.Errorf("name = %q, want alert-higherrorrate-abc12345", ha.Name)
	}
	if ha.Namespace != "prd" {
		t.Errorf("namespace = %q, want prd", ha.Namespace)
	}
	if ha.Spec.AlertName != "HighErrorRate" {
		t.Errorf("spec.alertName = %q, want raw HighErrorRate", ha.Spec.AlertName)
	}
	if ha.Labels["source"] != "alertmanager" || ha.Labels["alertname"] != "HighErrorRate" || ha.Labels["severity"] != "warning" {
		t.Errorf("unexpected labels: %+v", ha.Labels)
	}
	if ha.Spec.Target.Kind != "Deployment" || ha.Spec.Target.Namespace != "prd" || ha.Spec.Target.Name != "prd-app" {
		t.Errorf("unexpected target: %+v", ha.Spec.Target)
	}
	if ha.Spec.Action.Type != "rollback" || ha.Spec.Action.Params["container"] != "nginx" || ha.Spec.Action.Params["targetTag"] != "1.27" {
		t.Errorf("unexpected action: %+v", ha.Spec.Action)
	}
	if ha.Status.Phase != "" {
		t.Errorf("webhook must not set status.phase, got %q", ha.Status.Phase)
	}
}

func TestHandleAlerts_SlowAPIResponsesCreatesScaleCR(t *testing.T) {
	h, c := newTestHandler(t, interceptor.Funcs{})
	rec := postJSON(t, h, Payload{Status: "firing", Alerts: []Alert{
		firingAlert("SlowAPIResponses", "warning", "deadbeef0000"),
	}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	items := listCRs(t, c)
	if len(items) != 1 {
		t.Fatalf("CR count = %d, want 1", len(items))
	}
	if items[0].Spec.Action.Type != "scale" || items[0].Spec.Action.Params["factor"] != "1.5" {
		t.Errorf("unexpected scale action: %+v", items[0].Spec.Action)
	}
}

func TestHandleAlerts_IgnoreUnknownResolvedAndSeverityMismatch(t *testing.T) {
	h, c := newTestHandler(t, interceptor.Funcs{})
	resolved := firingAlert("HighErrorRate", "warning", "11111111aaaa")
	resolved.Status = "resolved"
	rec := postJSON(t, h, Payload{Status: "firing", Alerts: []Alert{
		firingAlert("HighNodeCPU", "warning", "22222222bbbb"),
		resolved,
		firingAlert("HighErrorRate", "critical", "33333333cccc"),
	}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	var got Result
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Created != 0 || got.Ignored != 3 {
		t.Fatalf("result = %+v, want Created=0 Ignored=3", got)
	}
	if items := listCRs(t, c); len(items) != 0 {
		t.Fatalf("CR count = %d, want 0", len(items))
	}
}

func TestHandleAlerts_DuplicateFingerprintIsIdempotent(t *testing.T) {
	h, c := newTestHandler(t, interceptor.Funcs{})
	payload := Payload{Status: "firing", Alerts: []Alert{firingAlert("HighErrorRate", "warning", "abcd1234efgh")}}
	first := postJSON(t, h, payload)
	second := postJSON(t, h, payload)
	if first.Code != http.StatusOK || second.Code != http.StatusOK {
		t.Fatalf("status first=%d second=%d, want both 200", first.Code, second.Code)
	}
	var r2 Result
	if err := json.Unmarshal(second.Body.Bytes(), &r2); err != nil {
		t.Fatal(err)
	}
	if r2 != (Result{Skipped: 1}) {
		t.Fatalf("second result = %+v, want Skipped=1", r2)
	}
	if items := listCRs(t, c); len(items) != 1 {
		t.Fatalf("CR count = %d, want 1", len(items))
	}
}

func TestHandleAlerts_MultipleAlertsInGroup(t *testing.T) {
	h, c := newTestHandler(t, interceptor.Funcs{})
	rec := postJSON(t, h, Payload{Status: "firing", Alerts: []Alert{
		firingAlert("HighErrorRate", "warning", "aaaa1111"),
		firingAlert("HighErrorRate", "warning", "bbbb2222"),
	}})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if items := listCRs(t, c); len(items) != 2 {
		t.Fatalf("CR count = %d, want 2", len(items))
	}
}

func TestHandleAlerts_BadJSONReturns400(t *testing.T) {
	h, _ := newTestHandler(t, interceptor.Funcs{})
	rec := postPayload(t, h, []byte("{not json"))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestHandleAlerts_CreateFailureReturns500(t *testing.T) {
	h, _ := newTestHandler(t, interceptor.Funcs{
		Create: func(_ context.Context, _ client.WithWatch, _ client.Object, _ ...client.CreateOption) error {
			return errors.New("api server unavailable")
		},
	})
	rec := postJSON(t, h, Payload{Status: "firing", Alerts: []Alert{
		firingAlert("HighErrorRate", "warning", "cccc3333"),
	}})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
}

func TestServeHTTP_HealthzAndMethodNotAllowed(t *testing.T) {
	h, _ := newTestHandler(t, interceptor.Funcs{})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "ok\n" {
		t.Fatalf("healthz: code=%d body=%q", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/alerts"},
		{http.MethodPost, "/healthz"},
		{http.MethodDelete, "/alerts"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: code=%d, want 405", tc.method, tc.path, rec.Code)
		}
	}
}

func TestCRNameAndFindMapping(t *testing.T) {
	name := CRName("HighErrorRate", "ABCDEF1234567890", map[string]string{"alertname": "HighErrorRate"})
	if name != "alert-higherrorrate-abcdef12" {
		t.Errorf("CRName = %q", name)
	}
	if got := CRName("HighErrorRate", "", map[string]string{"alertname": "HighErrorRate"}); len(got) > 55 || got == name {
		t.Errorf("fallback CRName = %q, want deterministic hash-based name <=55", got)
	}
	if got := sanitizeLabelValue("bad/value:with.dots"); got != "bad-value-with.dots" {
		t.Errorf("sanitizeLabelValue = %q", got)
	}
	tpl, ok := FindMapping(DefaultMappings, "HighErrorRate", "warning")
	if !ok {
		t.Fatal("expected HighErrorRate mapping")
	}
	tpl.Params["targetTag"] = "mutated"
	tpl2, _ := FindMapping(DefaultMappings, "HighErrorRate", "warning")
	if tpl2.Params["targetTag"] != "1.27" {
		t.Errorf("mapping params shared across calls: %q", tpl2.Params["targetTag"])
	}
}
