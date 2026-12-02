package lab

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/giantswarm/agentlab/internal/config"
)

// The guest image registry: a TLS-only zot of its own beside the lab
// registry, for the vm-manager guest image alone. A local build is pushed
// there signed with this machine's build key, and the vm-manager pod pulls
// it verifying the registry's certificate (the guest registry's own CA, from
// a ConfigMap) and the signature: vm-manager reaches no registry over plain
// HTTP and accepts no unsigned guest image. The lab registry's other users —
// the charts Flux pulls, the Harness dev image — stay on the lab registry.
//
// Its CA is its own, not the lab CA: the lab CA's name constraints admit the
// platform domain and loopback only, and in-cluster every name under the
// domain resolves to the edge, while the pod reaches the registry by its
// container name on the kind network.
const (
	// guestRegistryCAConfigMap holds the guest registry's CA in the
	// platform namespace, key guestRegistryCAKey (the chart's
	// guestImage.registryCA).
	guestRegistryCAConfigMap = "vm-manager-guest-registry-ca"
	guestRegistryCAKey       = "ca.crt"
	// guestRegistryTLSDir is where the container sees guestRegistryTLSHostDir,
	// its TLS key pair and nothing else: the CA's key never enters it.
	guestRegistryTLSDir = "/etc/zot/tls"
	// guestRegistryLeafDays is the validity of its TLS certificate; the CA
	// outlives it by a year.
	guestRegistryLeafDays = 825
	// guestRegistryRemintBefore re-mints a certificate this close to its end.
	guestRegistryRemintBefore = 30 * 24 * time.Hour
)

// guestRegistryCertDir holds the guest registry's CA, under the lab's state,
// and its TLS key pair in guestRegistryTLSHostDir; guestRegistryConfigFile
// its zot configuration.
var (
	guestRegistryCertDir    = filepath.Join(StateDir, "guest-registry")
	guestRegistryConfigFile = filepath.Join(StateDir, "guest-registry-config.json")
)

// guestRegistryName is the guest registry container of the lab, on the kind
// network.
func guestRegistryName(cfg *config.Config) string { return cfg.ClusterName + "-guest-registry" }

// guestRegistryEndpoint is the guest registry as pods reach it: its
// container name and zot's port, over HTTPS.
func guestRegistryEndpoint(cfg *config.Config) string {
	return guestRegistryName(cfg) + ":" + strconv.Itoa(zotContainerPort)
}

// guestRegistryCAPath is the guest registry's CA certificate.
func guestRegistryCAPath() string { return filepath.Join(guestRegistryCertDir, "ca.crt") }

// guestRegistryTLSHostDir holds the TLS key pair alone, the directory the
// container mounts.
func guestRegistryTLSHostDir() string { return filepath.Join(guestRegistryCertDir, "tls") }

// guestRegistryNames are the names its TLS certificate carries: the
// container (the pod's pull), localhost and 127.0.0.1 (the host's push).
func guestRegistryNames(cfg *config.Config) ([]string, []net.IP) {
	return []string{guestRegistryName(cfg), localhostName}, []net.IP{net.IPv4(127, 0, 0, 1)}
}

// guestRegistryConfig is zot's configuration: the lab registry's, its API
// over TLS only, with the TLS files named by the certificate's digest so a
// re-minted certificate is a changed configuration, which recreates the
// container.
func guestRegistryConfig(certSum string) []byte {
	return []byte(`{
  "storage": { "rootDirectory": "` + zotStorageDir + `" },
  "http": {
    "address": "0.0.0.0", "port": "` + strconv.Itoa(zotContainerPort) + `", "compat": ["docker2s2"],
    "tls": { "cert": "` + guestRegistryTLSDir + `/tls-` + certSum + `.crt", "key": "` + guestRegistryTLSDir + `/tls-` + certSum + `.key" }
  },
  "log": { "level": "info" }
}
`)
}

// ensureGuestRegistry has the guest registry running — zot at the release the
// lab registry runs, so nothing new is pulled, TLS from its own CA — on the
// kind network and published on a loopback port docker picks, and returns
// that port once its API answers over TLS.
func ensureGuestRegistry(cfg *config.Config) (int, error) {
	certSum, err := ensureGuestRegistryCerts(cfg)
	if err != nil {
		return 0, err
	}
	configPath, err := filepath.Abs(guestRegistryConfigFile)
	if err != nil {
		return 0, err
	}
	tlsDir, err := filepath.Abs(guestRegistryTLSHostDir())
	if err != nil {
		return 0, err
	}
	pin := cfg.ZotVersion
	if pin == "" {
		pin = devRegistryRelease(cfg)
	}
	z := zotContainer{
		name:       guestRegistryName(cfg),
		what:       "the guest image registry",
		configPath: configPath,
		config:     guestRegistryConfig(certSum),
		flags:      []string{"-p", "127.0.0.1::" + strconv.Itoa(zotContainerPort), "-v", tlsDir + ":" + guestRegistryTLSDir + ":ro"},
		pin:        pin,
	}
	if _, _, err := z.ensure(); err != nil {
		return 0, err
	}
	port, err := devRegistryPublishedPort(z.name)
	if err != nil {
		return 0, err
	}
	client, err := guestRegistryClient()
	if err != nil {
		return 0, err
	}
	url := "https://127.0.0.1:" + strconv.Itoa(port) + "/v2/"
	if !waitFor(devRegistryWaitAttempts, time.Second, func() bool {
		resp, err := client.Get(url)
		if err != nil {
			return false
		}
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}) {
		return 0, fmt.Errorf("the guest image registry %s does not answer on %s (`docker logs %s`)", z.name, url, z.name)
	}
	return port, nil
}

// guestRegistryClient trusts the guest registry's CA alone.
func guestRegistryClient() (*http.Client, error) {
	ca, err := os.ReadFile(guestRegistryCAPath())
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, errors.New("the guest image registry's CA holds no certificate")
	}
	return &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}}}, nil
}

// removeGuestRegistry removes the guest registry container with its storage
// volume; best-effort, for `agentlab down`.
func removeGuestRegistry(cfg *config.Config) {
	removeZot(guestRegistryName(cfg), "the guest image registry")
}

// ensureGuestRegistryCerts has the guest registry's CA and a TLS certificate
// it signed for guestRegistryNames, minting what is missing, no longer covers
// the names or ends within guestRegistryRemintBefore; a CA that would end
// before a new leaf, or whose name constraints are not exactly the names, is
// replaced, which re-mints the leaf. It returns the short digest the TLS
// files are named by.
func ensureGuestRegistryCerts(cfg *config.Config) (string, error) {
	dns, ips := guestRegistryNames(cfg)
	caCert, caKey, err := readGuestRegistryCA()
	if err != nil || time.Until(caCert.NotAfter) < guestRegistryLeafDays*24*time.Hour+guestRegistryRemintBefore || !guestRegistryCAConstrainedTo(caCert, dns, ips) {
		if caCert, caKey, err = mintGuestRegistryCA(dns, ips); err != nil {
			return "", err
		}
	}
	if sum, ok := currentGuestRegistryLeaf(caCert, dns, ips); ok {
		return sum, nil
	}
	return mintGuestRegistryLeaf(caCert, caKey, dns, ips)
}

func readGuestRegistryCA() (*x509.Certificate, *ecdsa.PrivateKey, error) {
	cert, err := readPEMCert(guestRegistryCAPath())
	if err != nil {
		return nil, nil, err
	}
	raw, err := os.ReadFile(filepath.Join(guestRegistryCertDir, "ca.key")) // #nosec G304 -- the lab's own state
	if err != nil {
		return nil, nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, nil, errors.New("no PEM key")
	}
	key, err := x509.ParseECPrivateKey(block.Bytes)
	if err != nil {
		return nil, nil, err
	}
	return cert, key, nil
}

func readPEMCert(path string) (*x509.Certificate, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- the lab's own state
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("no PEM certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}

// guestRegistryCAConstrainedTo reports whether the CA may sign for the
// names and nothing else: its critical name constraints are exactly them.
func guestRegistryCAConstrainedTo(ca *x509.Certificate, dns []string, ips []net.IP) bool {
	if !ca.PermittedDNSDomainsCritical || !slices.Equal(ca.PermittedDNSDomains, dns) || len(ca.PermittedIPRanges) != len(ips) {
		return false
	}
	for i, r := range ca.PermittedIPRanges {
		if ones, bits := r.Mask.Size(); !r.IP.Equal(ips[i]) || ones != bits {
			return false
		}
	}
	return slices.Equal(ca.ExtKeyUsage, []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth})
}

// mintGuestRegistryCA writes a new CA for the guest registry, valid for the
// leaf's validity and a year beyond, signing server certificates for the
// registry's names only (critical name constraints): a vm-manager pod that
// trusts it trusts nothing else it might sign.
func mintGuestRegistryCA(dns []string, ips []net.IP) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	notBefore := time.Now().Add(-time.Hour)
	tmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: "agentlab guest image registry CA"},
		NotBefore:             notBefore,
		NotAfter:              notBefore.Add((guestRegistryLeafDays + 365) * 24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		// Exactly the leaf's names: a DNS constraint also admits its
		// subdomains, none of which the lab serves.
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         dns,
		PermittedIPRanges:           hostRanges(ips),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(guestRegistryCertDir, 0o700); err != nil {
		return nil, nil, err
	}
	if err := writePEM(filepath.Join(guestRegistryCertDir, "ca.key"), "EC PRIVATE KEY", keyDER, 0o600); err != nil {
		return nil, nil, err
	}
	if err := writePEM(guestRegistryCAPath(), pemTypeCert, der, 0o644); err != nil {
		return nil, nil, err
	}
	return cert, key, nil
}

// hostRanges are the single-address ranges of ips.
func hostRanges(ips []net.IP) []*net.IPNet {
	ranges := make([]*net.IPNet, 0, len(ips))
	for _, ip := range ips {
		if v4 := ip.To4(); v4 != nil {
			ip = v4
		}
		ranges = append(ranges, &net.IPNet{IP: ip, Mask: net.CIDRMask(8*len(ip), 8*len(ip))})
	}
	return ranges
}

// currentGuestRegistryLeaf reports the digest of the TLS certificate in
// place when it is the CA's, covers the names and is not about to end.
func currentGuestRegistryLeaf(ca *x509.Certificate, dns []string, ips []net.IP) (string, bool) {
	matches, _ := filepath.Glob(filepath.Join(guestRegistryTLSHostDir(), "tls-*.crt"))
	for _, path := range matches {
		cert, err := readPEMCert(path)
		if err != nil || cert.CheckSignatureFrom(ca) != nil || time.Until(cert.NotAfter) < guestRegistryRemintBefore {
			continue
		}
		if !slices.Equal(cert.DNSNames, dns) || len(cert.IPAddresses) != len(ips) {
			continue
		}
		sum := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "tls-"), ".crt")
		if _, err := os.Stat(filepath.Join(guestRegistryTLSHostDir(), "tls-"+sum+".key")); err == nil {
			return sum, true
		}
	}
	return "", false
}

// mintGuestRegistryLeaf writes a TLS key pair the CA signed for the names,
// named by the certificate's short digest, and removes the ones before it.
func mintGuestRegistryLeaf(ca *x509.Certificate, caKey *ecdsa.PrivateKey, dns []string, ips []net.IP) (string, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return "", err
	}
	notBefore := time.Now().Add(-time.Hour)
	der, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{
		SerialNumber: randomSerial(),
		Subject:      pkix.Name{CommonName: dns[0]},
		NotBefore:    notBefore,
		NotAfter:     notBefore.Add(guestRegistryLeafDays * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     dns,
		IPAddresses:  ips,
	}, ca, &key.PublicKey, caKey)
	if err != nil {
		return "", err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(der)
	sum := hex.EncodeToString(digest[:6])
	dir := guestRegistryTLSHostDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	old, _ := filepath.Glob(filepath.Join(dir, "tls-*"))
	if err := writePEM(filepath.Join(dir, "tls-"+sum+".key"), "EC PRIVATE KEY", keyDER, 0o600); err != nil {
		return "", err
	}
	if err := writePEM(filepath.Join(dir, "tls-"+sum+".crt"), pemTypeCert, der, 0o644); err != nil {
		return "", err
	}
	for _, f := range old {
		_ = os.Remove(f)
	}
	return sum, nil
}
