package lab

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/agentlab/internal/config"
)

// TestMintLeafValidityWithinAppleCap pins the leaf's validity to at most
// 825 days in a zone with a DST change inside that span: AddDate on the
// local clock, plus the one-hour backdate, came out at 825 days and two
// hours, which macOS rejects as "not standards compliant".
func TestMintLeafValidityWithinAppleCap(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	orig := time.Local
	time.Local = berlin
	t.Cleanup(func() { time.Local = orig })

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(1, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	certPath := filepath.Join(dir, "tls.crt")
	if err := mintLeaf(ca, key, "leaf", []string{localhostName}, nil, certPath, filepath.Join(dir, "tls.key")); err != nil {
		t.Fatal(err)
	}
	leaf := readCertFile(certPath)
	if leaf == nil {
		t.Fatal("minted leaf does not parse")
	}
	if got, limit := leaf.NotAfter.Sub(leaf.NotBefore), leafValidityDays*24*time.Hour; got > limit {
		t.Errorf("leaf validity %v exceeds Apple's cap %v", got, limit)
	}
	if reason := leafRemintReason(leaf, ca, []string{localhostName}); reason != "" {
		t.Errorf("fresh leaf flagged for re-mint: %q", reason)
	}
}

// TestLeafRemintReasonOverCap re-mints a leaf even a couple of hours over the
// cap, the shape older labs minted across a DST change.
func TestLeafRemintReasonOverCap(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          randomSerial(),
		Subject:               pkix.Name{CommonName: "self"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(-time.Hour).Add(leafValidityDays*24*time.Hour + 2*time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		DNSNames:              []string{localhostName},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	if got := leafRemintReason(cert, cert, []string{localhostName}); got != "validity exceeded Apple's 825-day cap" {
		t.Errorf("leafRemintReason = %q, want the cap reason", got)
	}
}

// TestEgressCABundle pins the egress gateway's bundle: the first readable
// file of the host's public roots, then the lab CA, so upstreamCABundle,
// which replaces the gateway's roots, keeps public origins verifying.
func TestEgressCABundle(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, GenCerts("lab.example.test", false))
	lab, err := os.ReadFile(caCertPath)
	require.NoError(t, err)

	roots := filepath.Join(t.TempDir(), "roots.pem")
	require.NoError(t, os.WriteFile(roots, []byte("PUBLIC ROOTS"), 0o600))
	saved := systemRootsFiles
	t.Cleanup(func() { systemRootsFiles = saved })

	systemRootsFiles = []string{filepath.Join(t.TempDir(), "missing.pem"), roots}
	bundle, err := egressCABundle(config.Default())
	require.NoError(t, err)
	require.Equal(t, "PUBLIC ROOTS\n"+string(lab), bundle)

	systemRootsFiles = []string{filepath.Join(t.TempDir(), "missing.pem")}
	_, err = egressCABundle(config.Default())
	require.ErrorContains(t, err, "no public roots on this host")
}
