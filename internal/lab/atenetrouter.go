package lab

import (
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
)

// atenet-router accepts one client: the kagent controller's pod identity, a
// certificate only the kubelet requests, for a pod running as its
// ServiceAccount. The proof runs such a pod beside the controller, reads the
// certificate off it into memory and sends its requests through the
// port-forward with it: the router's own authorization stays as shipped.
const (
	// routerClientServiceAccount is the identity the router's
	// networkAuthorization names; routerUnauthorizedServiceAccount one of the same
	// signer it does not.
	routerClientServiceAccount       = "kagent-controller"
	routerUnauthorizedServiceAccount = "default"

	routerClientPodPrefix = substrateTunnelActor + "-as-"
	routerClientCertDir   = "/run/podidentity"
	routerClientCertFile  = "credential-bundle.pem"
	routerClientPodWait   = time.Minute
	// routerRefusalTimeout bounds a request the router must refuse.
	routerRefusalTimeout = 10 * time.Second
)

// routerEndpoint is atenet-router's HTTPS port behind a port-forward: its
// local base URL and the TLS configuration that verifies the router.
type routerEndpoint struct {
	url string
	tls *tls.Config
}

// client is an HTTP client that presents the certificates given, speaking
// HTTP/2 or HTTP/1.1 alone.
func (e routerEndpoint) client(timeout time.Duration, http2 bool, certs ...tls.Certificate) *http.Client {
	config := e.tls.Clone()
	config.Certificates = certs
	protocols := new(http.Protocols)
	protocols.SetHTTP1(!http2)
	protocols.SetHTTP2(http2)
	return &http.Client{Timeout: timeout, Transport: &http.Transport{TLSClientConfig: config, Protocols: protocols}}
}

// forwardAtenetRouter port-forwards to the HTTPS port of atenet-router's
// Service on a Ready pod — the container port the Service's port targets.
func forwardAtenetRouter(ctx context.Context) (routerEndpoint, func(), error) {
	k, err := labKube()
	if err != nil {
		return routerEndpoint{}, nil, err
	}
	roots, err := signerTrustPool(ctx, serviceDNSSignerName)
	if err != nil {
		return routerEndpoint{}, nil, err
	}
	svc, err := k.clientset.CoreV1().Services(substrateNamespace).Get(ctx, atenetRouterDeployment, metav1.GetOptions{})
	if err != nil {
		return routerEndpoint{}, nil, fmt.Errorf("the Service %s/%s: %w", substrateNamespace, atenetRouterDeployment, err)
	}
	pods, err := k.targetPods(ctx, substrateNamespace, "deploy/"+atenetRouterDeployment)
	if err != nil {
		return routerEndpoint{}, nil, fmt.Errorf("atenet-router: %w", err)
	}
	for i := range pods {
		if !podReady(&pods[i]) {
			continue
		}
		target, err := serviceTargetPort(svc, &pods[i], atenetRouterHTTPSPort)
		if err != nil {
			return routerEndpoint{}, nil, err
		}
		port, stop, err := portForwardPod(ctx, substrateNamespace, pods[i].Name, target)
		if err != nil {
			return routerEndpoint{}, nil, err
		}
		note("atenet-router: Service port %d (pod %s port %d) on 127.0.0.1:%d", atenetRouterHTTPSPort, pods[i].Name, target, port)
		return routerEndpoint{
			url: fmt.Sprintf("https://127.0.0.1:%d", port),
			tls: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: atenetRouterDeployment + "." + substrateNamespace + ".svc"},
		}, stop, nil
	}
	return routerEndpoint{}, nil, fmt.Errorf("no Ready pod of deployment/%s in %s", atenetRouterDeployment, substrateNamespace)
}

// routerClientPod is a pod that does nothing but hold the pod identity of the
// ServiceAccount.
func routerClientPod(serviceAccount string) *corev1.Pod {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: routerClientPodPrefix + serviceAccount, Namespace: kagentNamespace},
		Spec: corev1.PodSpec{
			ServiceAccountName:            serviceAccount,
			AutomountServiceAccountToken:  new(false),
			TerminationGracePeriodSeconds: new(int64(0)),
			Containers: []corev1.Container{{
				Name:         probeContainer,
				Image:        workspacesActorImage,
				Command:      []string{"sleep", "600"},
				VolumeMounts: []corev1.VolumeMount{{Name: "podidentity", MountPath: routerClientCertDir, ReadOnly: true}},
			}},
			Volumes: []corev1.Volume{{Name: "podidentity", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
				Sources: []corev1.VolumeProjection{{PodCertificate: &corev1.PodCertificateProjection{
					SignerName: podIdentitySignerName, KeyType: "ECDSAP256", CredentialBundlePath: routerClientCertFile,
				}}},
			}}}},
		},
	}
	restrictPodSecurity(pod)
	return pod
}

// routerClientCertificate runs the ServiceAccount's pod, reads its
// certificate and removes the pod. The key is held in memory only.
func routerClientCertificate(ctx context.Context, serviceAccount string) (tls.Certificate, error) {
	k, err := labKube()
	if err != nil {
		return tls.Certificate{}, err
	}
	pods := k.clientset.CoreV1().Pods(kagentNamespace)
	pod := routerClientPod(serviceAccount)
	remove := func() {
		_ = pods.Delete(context.Background(), pod.Name, metav1.DeleteOptions{GracePeriodSeconds: new(int64(0))})
	}
	fail := func(err error) (tls.Certificate, error) {
		return tls.Certificate{}, fmt.Errorf("the pod identity of ServiceAccount %s/%s: %w", kagentNamespace, serviceAccount, err)
	}
	remove()
	defer remove()
	var last error
	err = wait.PollUntilContextTimeout(ctx, time.Second, routerClientPodWait, true, func(ctx context.Context) (bool, error) {
		_, last = pods.Create(ctx, pod, metav1.CreateOptions{})
		return last == nil, nil
	})
	if err != nil {
		return fail(fmt.Errorf("creating pod %s: %w", pod.Name, last))
	}
	phase := ""
	err = wait.PollUntilContextTimeout(ctx, time.Second, routerClientPodWait, true, func(ctx context.Context) (bool, error) {
		p, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return false, nil
		}
		phase = string(p.Status.Phase)
		return podReady(p), nil
	})
	if err != nil {
		return fail(fmt.Errorf("pod %s is %s, not Ready: %w", pod.Name, phase, err))
	}
	bundle, err := readPodFile(ctx, k, pod, path.Join(routerClientCertDir, routerClientCertFile))
	if err != nil {
		return fail(err)
	}
	cert, err := tls.X509KeyPair(bundle, bundle)
	if err != nil {
		return fail(err)
	}
	return cert, nil
}

// readPodFile is the content of a file in the pod's first container.
func readPodFile(ctx context.Context, k *kubeClients, pod *corev1.Pod, file string) ([]byte, error) {
	url := k.clientset.CoreV1().RESTClient().Post().Resource("pods").Namespace(pod.Namespace).Name(pod.Name).SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{Container: pod.Spec.Containers[0].Name, Command: []string{"cat", file}, Stdout: true, Stderr: true}, scheme.ParameterCodec).URL()
	exec, err := remotecommand.NewSPDYExecutor(k.cfg, http.MethodPost, url)
	if err != nil {
		return nil, err
	}
	var out, errOut bytes.Buffer
	if err := exec.StreamWithContext(ctx, remotecommand.StreamOptions{Stdout: &out, Stderr: &errOut}); err != nil {
		return nil, fmt.Errorf("reading %s in pod %s: %w %s", file, pod.Name, err, excerpt(errOut.String(), 200))
	}
	return out.Bytes(), nil
}

// judgeRouterRefusal is the verdict on a request from a client the router
// does not name: refused before it reaches the actor.
func judgeRouterRefusal(who string, a routerAnswer) error {
	if a.err == nil {
		return fmt.Errorf("atenet-router answered %s: %s, want the connection refused: it accepts the kagent controller's identity alone", who, a)
	}
	for _, refusal := range []string{"certificate required", "connection reset", "EOF", "bad certificate", "handshake failure", "broken pipe"} {
		if strings.Contains(a.err.Error(), refusal) {
			return nil
		}
	}
	return fmt.Errorf("%s got no answer from atenet-router, but not by a refusal: %w", who, a.err)
}
