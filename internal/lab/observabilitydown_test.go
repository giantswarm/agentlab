package lab

import (
	"context"
	"strings"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/giantswarm/agentlab/internal/config"
)

// observabilityLeftover is what a run with platform.observability on leaves
// on the cluster: the observability namespace, the mcp-prometheus
// HelmRelease and its OCIRepository, the OTLP receiver, and a bystander in
// the platform namespace.
func observabilityLeftover() []runtime.Object {
	return []runtime.Object{
		namespaceObject(observabilityNamespace),
		&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: otlpGatewayName}},
		&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: otlpGatewayName}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: kubeSystemNamespace, Name: otlpGatewayName}},
		fluxObject(fluxHelmReleaseGVK, platformNamespace, mcpPrometheusRelease, ""),
		fluxObject(fluxOCIRepositoryGVK, platformNamespace, mcpPrometheusRelease, ""),
		fluxObject(fluxHelmReleaseGVK, platformNamespace, componentMuster, platformRelease),
	}
}

// TestObservabilityDown: observability off removes the stack an earlier run
// installed, and leaves the platform's own releases.
func TestObservabilityDown(t *testing.T) {
	newFakeLab(t, observabilityLeftover()...)
	ctx := context.Background()
	if err := observabilityDown(ctx); err != nil {
		t.Fatal(err)
	}
	if exists, _ := objectExists(ctx, gvrNamespaces, "", observabilityNamespace); exists {
		t.Errorf("namespace %s must be gone", observabilityNamespace)
	}
	if mcpPrometheusReleaseExists(ctx) {
		t.Errorf("HelmRelease %s must be gone", mcpPrometheusRelease)
	}
	if exists, _ := objectExists(ctx, fluxOCIRepositoryGVR, platformNamespace, mcpPrometheusRelease); exists {
		t.Errorf("OCIRepository %s must be gone", mcpPrometheusRelease)
	}
	for _, gvr := range []schema.GroupVersionResource{gvrDeployments, gvrConfigMaps, corev1.SchemeGroupVersion.WithResource("services")} {
		if exists, _ := objectExists(ctx, gvr, kubeSystemNamespace, otlpGatewayName); exists {
			t.Errorf("%s %s/%s must be gone", gvr.Resource, kubeSystemNamespace, otlpGatewayName)
		}
	}
	if exists, _ := objectExists(ctx, fluxHelmReleaseGVR, platformNamespace, componentMuster); !exists {
		t.Error("the platform's own HelmReleases must be left alone")
	}
	// A second run finds nothing to do.
	if err := observabilityDown(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestObservabilityStatus: status names a stack left over while the switch
// is off, and agrees with a lab that runs what it configures.
func TestObservabilityStatus(t *testing.T) {
	ctx := context.Background()
	on := &config.Config{Platform: config.Platform{Enabled: true, Observability: true}}
	off := &config.Config{Platform: config.Platform{Enabled: true}}

	newFakeLab(t, observabilityLeftover()...)
	for _, c := range []struct {
		cfg  *config.Config
		want string
	}{
		{on, "on (platform.observability)"},
		{off, "off, but left over from an earlier run: namespace monitoring, HelmRelease mcp-prometheus; `agentlab platform` removes it"},
	} {
		s, err := readObservabilityStatus(ctx, c.cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := s.String(); got != c.want {
			t.Errorf("status\n got %q\nwant %q", got, c.want)
		}
	}

	newFakeLab(t)
	s, err := readObservabilityStatus(ctx, off)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.String(); got != "off (platform.observability)" {
		t.Errorf("a lab without the stack: got %q", got)
	}
	var out strings.Builder
	if err := PrintStatus(&out, &Status{Name: teardownCluster, Observability: s}, false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "    prometheus  off (platform.observability)\n") {
		t.Errorf("PrintStatus must carry the observability line, got:\n%s", out.String())
	}
}
