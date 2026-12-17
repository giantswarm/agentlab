package lab

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestValidLabelValue(t *testing.T) {
	for v, ok := range map[string]bool{"s7": true, "s7-pre": true, "-seed": false, "seed-": false, "Seed": false, "a_b": false, "": true} {
		require.Equal(t, ok, validLabelValue(v) == "", v)
	}
	require.NotEmpty(t, validLabelValue("a123456789012345678901234567890123456789x"))
}

// TestSeedManifestRoundTrip: the manifest reads back as written, the share
// tokens stay out of it in their own 0600 file.
func TestSeedManifestRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "manifests", "m.json")
	at := time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)
	m := SeedManifest{Run: "seed", Kagent: "1.34.0", CreatedAt: at, Items: []SeedItem{
		{ID: "share/read_only", Kind: "SessionShare", ExpiresAt: &at, Result: seedSeeded},
		{ID: "agent/codex", Kind: seedKindAgent, Result: seedSkipped, Reason: "no Harness"},
		{ID: "memory/kagent", Kind: "Memory", Result: seedFailed, Reason: "the step failed"},
	}}
	require.NoError(t, writeSeedManifest(path, m, map[string]string{"share/read_only": "secret-token"}))

	got, err := ReadSeedManifest(path)
	require.NoError(t, err)
	require.Equal(t, m, got)
	raw, err := os.ReadFile(path) //nolint:gosec // the test's own temporary file
	require.NoError(t, err)
	require.NotContains(t, string(raw), "secret-token")

	info, err := os.Stat(seedTokensFile(path))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o600), info.Mode().Perm())

	seeded, skipped, failedItems := got.counts()
	require.Equal(t, 1, seeded)
	require.Equal(t, 1, skipped)
	require.Equal(t, []string{"memory/kagent"}, failedItems)
}

func TestReadSeedManifestRefusesOtherJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"lab":"x"}`), 0o600))
	_, err := ReadSeedManifest(path)
	require.ErrorContains(t, err, "not a seed manifest")
}

func TestWriteFixtureBinaryIsWorldExecutable(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	path := filepath.Join(t.TempDir(), "seed.json.fixture")
	require.NoError(t, os.WriteFile(path, []byte("old"), 0o600))
	require.NoError(t, writeFixtureBinary(path, []byte("new")))
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o755), info.Mode().Perm())
}
