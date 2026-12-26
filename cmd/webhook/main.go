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

// cmd/webhook 是 Alertmanager webhook 接收器入口：收到白名单 firing 告警后创建 HealAction CR。
// 它直连 API Server 创建 CR，不启动 controller，不等待执行结果。
package main

import (
	"errors"
	"flag"
	"net/http"
	"os"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"

	healv1alpha1 "github.com/daiyi-guizhou/heal-operator/api/v1alpha1"
	alertwebhook "github.com/daiyi-guizhou/heal-operator/internal/webhook"
)

func main() {
	var listenAddr string
	var namespace string
	flag.StringVar(&listenAddr, "listen", ":8088", "Address the Alertmanager webhook listens on.")
	flag.StringVar(&namespace, "namespace", "prd", "Namespace where HealAction CRs are created.")
	opts := zap.Options{Development: true}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	logger := zap.New(zap.UseFlagOptions(&opts))
	ctrl.SetLogger(logger)

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(healv1alpha1.AddToScheme(scheme))

	cfg, err := ctrl.GetConfig()
	if err != nil {
		logger.Error(err, "Failed to load kubeconfig")
		os.Exit(1)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		logger.Error(err, "Failed to create Kubernetes client")
		os.Exit(1)
	}

	h := alertwebhook.NewHandler(c, namespace, alertwebhook.DefaultMappings,
		logger.WithName("alertmanager-webhook"))
	mux := http.NewServeMux()
	mux.Handle("/alerts", h)
	mux.Handle("/healthz", h)

	srv := &http.Server{
		Addr:              listenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
	}

	logger.Info("Starting Alertmanager webhook", "addr", listenAddr,
		"namespace", namespace, "whitelist", []string{"HighErrorRate", "SlowAPIResponses"})
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Error(err, "Alertmanager webhook server stopped")
		os.Exit(1)
	}
}
