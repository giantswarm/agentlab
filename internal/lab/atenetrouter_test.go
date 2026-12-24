package lab

import (
	"crypto/tls"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestJudgeRouterRefusal(t *testing.T) {
	for _, tt := range []struct {
		name   string
		answer routerAnswer
		want   string // "" passes; else a part of the error
	}{
		{"no certificate", routerAnswer{err: errors.New("remote error: tls: certificate required")}, ""},
		{"connection closed", routerAnswer{err: errors.New("Get: EOF")}, ""},
		{"answered", routerAnswer{proto: "HTTP/1.1", status: http.StatusOK}, "want the connection refused"},
		{"router down", routerAnswer{err: errors.New("connect: connection refused")}, "not by a refusal"},
		{"client gave up", routerAnswer{err: errors.New("Client.Timeout exceeded")}, "not by a refusal"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := judgeRouterRefusal("a client", tt.answer)
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("judgeRouterRefusal(%s) = %v, want a pass", tt.answer, err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("judgeRouterRefusal(%s) = %v, want an error carrying %q", tt.answer, err, tt.want)
			}
		})
	}
}

// The pod carries the pod identity and nothing else: no API token, no label a
// Service of the ServiceAccount's own workload could select.
func TestRouterClientPod(t *testing.T) {
	pod := routerClientPod(routerClientServiceAccount)
	if pod.Spec.ServiceAccountName != routerClientServiceAccount || pod.Namespace != kagentNamespace {
		t.Errorf("pod runs as %s/%s", pod.Namespace, pod.Spec.ServiceAccountName)
	}
	if token := pod.Spec.AutomountServiceAccountToken; token == nil || *token {
		t.Error("the pod mounts the ServiceAccount's API token")
	}
	if len(pod.Labels) != 0 {
		t.Errorf("labels = %v, want none", pod.Labels)
	}
	sources := pod.Spec.Volumes[0].Projected.Sources
	if len(pod.Spec.Volumes) != 1 || len(sources) != 1 || sources[0].PodCertificate == nil || sources[0].PodCertificate.SignerName != podIdentitySignerName {
		t.Errorf("volumes = %v, want the pod identity alone", pod.Spec.Volumes)
	}
}

func TestRouterEndpointClient(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	roots := server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	endpoint := routerEndpoint{url: server.URL, tls: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots}}
	for http2, want := range map[bool]string{true: http2Proto, false: "HTTP/1.1"} {
		if a := routerRequest(t.Context(), endpoint.client(5*time.Second, http2), http.MethodGet, server.URL, "a/b", ""); a.err != nil || a.proto != want {
			t.Errorf("http2=%v: %s, want %s", http2, a, want)
		}
	}
}

// A tunnel the actor's close does not end keeps the call waiting until its
// client gives up, which the proof fails; one that ends is answered at once.
func TestTunnelCloseThroughRouter(t *testing.T) {
	stop := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(targetActorHeader) == "kagent/held" {
			select {
			case <-stop:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Grpc-Status", "14")
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	defer close(stop)
	roots := server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	endpoint := routerEndpoint{url: server.URL, tls: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots}}
	run := &substrateTunnelRun{opts: SubstrateTunnelOptions{ClientTimeout: 500 * time.Millisecond, Promptly: 400 * time.Millisecond}}
	if err := run.tunnelClose(t.Context(), endpoint, tls.Certificate{}, "kagent/closed"); err != nil {
		t.Errorf("a tunnel that ends: %v, want a pass", err)
	}
	err := run.tunnelClose(t.Context(), endpoint, tls.Certificate{}, "kagent/held")
	if err == nil || !strings.Contains(err.Error(), "waited out its client's timeout") {
		t.Errorf("a tunnel held open: %v, want the client's timeout", err)
	}
}

func TestSubstrateTunnelTestRefusesOldSubstrate(t *testing.T) {
	if _, err := tunnelSubstrate("1.11.4"); err == nil || !strings.Contains(err.Error(), "2.0 or newer") {
		t.Errorf("tunnelSubstrate(1.11.4) = %v, want a refusal", err)
	}
	if v, err := tunnelSubstrate("v2.0.0-rc.3"); err != nil || v.String() != "2.0.0-rc.3" {
		t.Errorf("tunnelSubstrate(v2.0.0-rc.3) = %v, %v", v, err)
	}
}
