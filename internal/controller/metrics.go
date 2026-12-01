package controller

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"
)

var inferenceServicePhase = prometheus.NewGaugeVec(prometheus.GaugeOpts{
	Name: "llm_platform_inferenceservice_phase",
	Help: "Current phase of each InferenceService; exactly one phase series per object is 1.",
}, []string{"namespace", "name", "phase"})

func init() { ctrlmetrics.Registry.MustRegister(inferenceServicePhase) }

func recordInferenceServicePhase(namespace, name, phase string) {
	inferenceServicePhase.DeletePartialMatch(map[string]string{"namespace": namespace, "name": name})
	if phase != "" {
		inferenceServicePhase.WithLabelValues(namespace, name, phase).Set(1)
	}
}
