package lab

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/giantswarm/vm-manager/pkg/guestimage"
	"gopkg.in/yaml.v3"

	"github.com/giantswarm/agentlab/internal/config"
)

// isolateGuestRegistry points the guest registry's state at a temporary
// directory.
func isolateGuestRegistry(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	certDir, configFile := guestRegistryCertDir, guestRegistryConfigFile
	guestRegistryCertDir, guestRegistryConfigFile = filepath.Join(dir, "guest-registry"), filepath.Join(dir, "guest-registry-config.json")
	t.Cleanup(func() { guestRegistryCertDir, guestRegistryConfigFile = certDir, configFile })
}

// TestGuestRegistryCerts: the CA signs a TLS certificate for the container
// name, localhost and 127.0.0.1 and can sign for nothing else; the directory
// the container mounts holds the TLS key pair, never the CA's key; an
// unchanged lab keeps it, a missing one or other names mint a new one under a
// new file name.
func TestGuestRegistryCerts(t *testing.T) {
	isolateGuestRegistry(t)
	cfg := config.Default()
	cfg.ClusterName = "lab-a"
	sum, err := ensureGuestRegistryCerts(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := readPEMCert(guestRegistryCAPath())
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := readPEMCert(filepath.Join(guestRegistryTLSHostDir(), "tls-"+sum+".crt"))
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	_, ips := guestRegistryNames(cfg)
	for _, name := range []string{"lab-a-guest-registry", "localhost", ips[0].String()} {
		if _, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: name}); err != nil {
			t.Errorf("the certificate does not serve %s: %v", name, err)
		}
	}
	mounted, err := os.ReadDir(guestRegistryTLSHostDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range mounted {
		if f.Name() != "tls-"+sum+".crt" && f.Name() != "tls-"+sum+".key" {
			t.Errorf("the directory the container mounts holds %s", f.Name())
		}
	}
	// The CA key cannot vouch for another name: its name constraints refuse it.
	caCert, caKey, err := readGuestRegistryCA()
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: randomSerial(), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, DNSNames: []string{"gsoci.azurecr.io"},
	}, caCert, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	forged, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := forged.Verify(x509.VerifyOptions{Roots: pool, DNSName: "gsoci.azurecr.io"}); err == nil {
		t.Error("a certificate the CA signed for another name verifies")
	}
	again, err := ensureGuestRegistryCerts(cfg)
	if err != nil || again != sum {
		t.Errorf("an unchanged lab re-minted: %s → %s (%v)", sum, again, err)
	}
	cfg.ClusterName = "lab-b"
	other, err := ensureGuestRegistryCerts(cfg)
	if err != nil || other == sum {
		t.Errorf("another name kept the certificate: %s (%v)", other, err)
	}
	if _, err := os.Stat(filepath.Join(guestRegistryTLSHostDir(), "tls-"+sum+".crt")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the replaced certificate is still there: %v", err)
	}
	if !strings.Contains(string(guestRegistryConfig(other)), `"cert": "/etc/zot/tls/tls-`+other+`.crt"`) {
		t.Errorf("the configuration does not name the certificate by its digest:\n%s", guestRegistryConfig(other))
	}
	if !strings.Contains(string(guestRegistryConfig(other)), `"tls": {`) {
		t.Error("the guest registry serves without TLS")
	}
}

// TestCheckGuestImageTrust: a local guest image needs a vm-manager dev image
// that trusts the build key; none, or one that trusts another key, is
// refused with the fix.
func TestCheckGuestImageTrust(t *testing.T) {
	const fp = "aa11"
	saved := imageTrustedKeys
	t.Cleanup(func() { imageTrustedKeys = saved })
	cfg := config.Default()
	if err := checkGuestImageTrust(cfg, fp); err == nil || !strings.Contains(err.Error(), "platform.devImages.vm-manager is unset") {
		t.Errorf("no dev image: %v", err)
	}
	cfg.Platform.DevImages = map[string]string{vmManagerMCPServer: "vm-manager:dev-x"}
	imageTrustedKeys = func(string) ([]string, error) { return []string{"bb22"}, nil }
	if err := checkGuestImageTrust(cfg, fp); err == nil || !strings.Contains(err.Error(), "does not trust this machine's build key") {
		t.Errorf("another key: %v", err)
	}
	imageTrustedKeys = func(string) ([]string, error) { return []string{"bb22", fp}, nil }
	if err := checkGuestImageTrust(cfg, fp); err != nil {
		t.Errorf("the trusted key: %v", err)
	}
}

func TestParseTrustedKeys(t *testing.T) {
	keys, err := parseTrustedKeys(`{"keys":["aa11"],"release":"issuer https://oidc.circleci.com"}` + "\n")
	if err != nil || len(keys) != 1 || keys[0] != "aa11" {
		t.Errorf("keys %v, %v", keys, err)
	}
	if keys, err := parseTrustedKeys(`{"keys":[],"release":"x"}`); err != nil || len(keys) != 0 {
		t.Errorf("a release: %v, %v", keys, err)
	}
	if _, err := parseTrustedKeys("Error: unknown command \"trust\""); err == nil {
		t.Error("a vm-manager without `image trust` read as trusting something")
	}
}

// TestReadBuildKey: the key buildKeyEnv names is read; a missing one says
// how to make it.
func TestReadBuildKey(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(buildKeyEnv, filepath.Join(dir, "dev-signing.key"))
	if _, _, err := readBuildKey(); err == nil || !strings.Contains(err.Error(), "make dev-signing-key") {
		t.Errorf("missing key: %v", err)
	}
	keyPEM, _, err := guestimage.GenerateSigningKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dev-signing.key"), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if key, path, err := readBuildKey(); err != nil || key == nil || path != filepath.Join(dir, "dev-signing.key") {
		t.Errorf("key %v at %s: %v", key, path, err)
	}
}

// TestVMManagerGuestImageValues: the lab's values pin the guest image
// registry's copy by digest with its CA, over HTTPS, signed: no plain HTTP
// and no opt-out of the signature.
func TestVMManagerGuestImageValues(t *testing.T) {
	cfg := config.Default()
	cfg.Platform.VMManager.Enabled = true
	out, err := renderTemplate(cfg, platformValuesTemplate, func(d *tmplData) {
		d.VMManagerGuestImage = &vmManagerGuestImage{Registry: guestRegistryEndpoint(cfg), Repository: vmManagerGuestImageRepository, Tag: vmManagerGuestImageTag, Digest: "sha256:4567", CAConfigMap: guestRegistryCAConfigMap}
	})
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		VMManager struct {
			GuestImage map[string]any `yaml:"guestImage"`
		} `yaml:"vm-manager"`
	}
	if err := yaml.Unmarshal(out, &values); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	g := values.VMManager.GuestImage
	if g["registry"] != guestRegistryEndpoint(cfg) || g["digest"] != "sha256:4567" {
		t.Errorf("guestImage %v", g)
	}
	if ca, _ := g["registryCA"].(map[string]any); ca["configMap"] != guestRegistryCAConfigMap {
		t.Errorf("guestImage.registryCA %v", g["registryCA"])
	}
	for _, key := range []string{"plainHTTP", "allowUnsigned"} {
		if _, set := g[key]; set {
			t.Errorf("guestImage still sets %s", key)
		}
	}
}
