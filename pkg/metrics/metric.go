package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

var (
	fieldValue = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "field_values",
			Help: "field values",
		},
		[]string{"group", "version", "kind", "namespace", "name", "field"},
	)
	fieldCount = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "field_counts",
			Help: "field counts",
		},
		[]string{"group", "version", "kind", "namespace", "name", "field", "from", "to"},
	)
)

func GetMetricsFieldValues() *prometheus.GaugeVec {
	return fieldValue
}

func GetMetricsFieldCounters() *prometheus.CounterVec {
	return fieldCount
}

func init() {
	metrics.Registry.MustRegister(fieldValue)
	metrics.Registry.MustRegister(fieldCount)
}
