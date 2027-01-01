package lab

import (
	"context"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/agentlab/internal/config"
)

// The lab's OTLP receiver (otlp-gateway.yaml.tmpl): a stand-in for the
// collector an installation runs at the address the platform chart sends its
// telemetry to by default. It comes and goes with platform.observability
// (config.OTLPGatewayEnabled); without it the values empty the chart's
// endpoint, which turns every exporter off.
const (
	// otlpGatewayName and otlpGatewayPort are the host and the port of the
	// chart's default global.observability.traces.otlp.endpoint, in
	// kubeSystemNamespace.
	otlpGatewayName = "otlp-gateway"
	otlpGatewayPort = 4317
	// otlpGatewayImage takes all three signals over gRPC and is the fleet's
	// own copy.
	otlpGatewayImage    = "gsoci.azurecr.io/giantswarm/fluent-bit:5.2.2"
	otlpGatewayTemplate = "otlp-gateway.yaml.tmpl"
	otlpGatewayTimeout  = 2 * time.Minute
)

// otlpGatewayValues are the receiver's names as its template renders them.
type otlpGatewayValues struct {
	Name, Namespace, Image string
	Port                   int
}

// otlpGatewayUp applies the receiver and waits for it. Before the platform
// chart, whose exporters dial it from their first start.
func otlpGatewayUp(ctx context.Context, cfg *config.Config) error {
	step("Installing the OTLP receiver %s/%s (takes the platform's telemetry and keeps none)", kubeSystemNamespace, otlpGatewayName)
	// Best effort, like the charts' images: a miss is pulled in the node.
	sideloadImages(cfg, hostPullImages([]string{otlpGatewayImage}))
	manifest, _, err := renderManifest(cfg, otlpGatewayTemplate)
	if err != nil {
		return err
	}
	if _, err := applyManifests(ctx, manifest); err != nil {
		return err
	}
	return waitDeploymentRolledOut(ctx, kubeSystemNamespace, otlpGatewayName, otlpGatewayTimeout)
}

// otlpGatewayDown removes the receiver; nothing installed is no work.
func otlpGatewayDown(ctx context.Context) error {
	for _, gvr := range []schema.GroupVersionResource{corev1.SchemeGroupVersion.WithResource("services"), gvrDeployments, gvrConfigMaps} {
		if err := deleteObject(ctx, gvr, kubeSystemNamespace, otlpGatewayName, 0); err != nil {
			return err
		}
	}
	return nil
}
