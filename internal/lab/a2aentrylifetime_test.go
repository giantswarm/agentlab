package lab

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Only the token lifetime stage renders an expiry into the lab Dex, and the
// leftover check recognises exactly that render.
func TestDexIDTokenExpiry(t *testing.T) {
	cfg := a2aEntryConfig()
	for name, tc := range map[string]struct {
		expiry string
		want   bool
	}{
		"Dex's default":      {},
		"the stage's render": {expiry: a2aEntryShortExpiry.String(), want: true},
	} {
		t.Run(name, func(t *testing.T) {
			rendered, err := renderTemplate(cfg, "dex.yaml.tmpl", func(d *tmplData) { d.DexIDTokenExpiry = tc.expiry })
			require.NoError(t, err)
			raw := rawConfigOf(t, rendered, dexConfigSecret)
			require.Equal(t, tc.expiry, configOf(t, rendered, dexConfigSecret).Expiry.IDTokens)
			require.Equal(t, tc.want, dexConfigShortened([]byte(raw)))
		})
	}
}
