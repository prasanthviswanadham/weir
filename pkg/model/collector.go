package model

// CollectorTier is the role of a collector in the pipeline.
type CollectorTier string

const (
	TierAgent   CollectorTier = "agent"
	TierGateway CollectorTier = "gateway"
	TierUnknown CollectorTier = "unknown"
)

// CollectorConfig is what Weir learns from one collector config file
// read from the config repo (FR-50).
type CollectorConfig struct {
	Path string        `json:"path"`
	Tier CollectorTier `json:"tier"`
	// MetricsPipelines lists metrics pipeline names.
	MetricsPipelines []string `json:"metricsPipelines"`
	// WiredFilter / WiredTransform are true when filter/weir and
	// transform/weir appear in every metrics pipeline.
	WiredFilter    bool     `json:"wiredFilter"`
	WiredTransform bool     `json:"wiredTransform"`
	Exporters      []string `json:"exporters"`
	// RoutesByMetric is true when a loadbalancing exporter routes by metric,
	// a precondition for cross-instance aggregation at the gateway.
	RoutesByMetric bool `json:"routesByMetric"`
	// HasK8sAttributes is true when the k8sattributes processor runs
	// before the Weir processors.
	HasK8sAttributes bool `json:"hasK8sAttributes"`
	// TranslationStrategy captures exporter name translation hints
	// (for example "UnderscoreEscapingWithSuffixes").
	TranslationStrategy string   `json:"translationStrategy,omitempty"`
	AddMetricSuffixes   bool     `json:"addMetricSuffixes"`
	Warnings            []string `json:"warnings,omitempty"`
}

// CollectorTopology is every collector config Weir found.
type CollectorTopology struct {
	Configs []CollectorConfig `json:"configs"`
}

// HasTier reports whether any wired collector has the given tier.
func (t *CollectorTopology) HasTier(tier CollectorTier) bool {
	if t == nil {
		return false
	}
	for _, c := range t.Configs {
		if c.Tier == tier && c.WiredFilter {
			return true
		}
	}
	return false
}

// GatewayAggregationReady reports whether a gateway has the Weir transform
// processor wired and the agents in front of it load-balance by metric
// (the precondition for cross-instance aggregation, "case 2").
func (t *CollectorTopology) GatewayAggregationReady() bool {
	if t == nil {
		return false
	}
	gateway, routed := false, false
	for _, c := range t.Configs {
		if c.Tier == TierGateway && c.WiredTransform {
			gateway = true
		}
		if c.RoutesByMetric {
			routed = true
		}
	}
	return gateway && routed
}

// TransformWired reports whether any collector has transform/weir wired.
func (t *CollectorTopology) TransformWired() bool {
	if t == nil {
		return false
	}
	for _, c := range t.Configs {
		if c.WiredTransform {
			return true
		}
	}
	return false
}
