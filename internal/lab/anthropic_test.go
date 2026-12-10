package lab

import (
	"context"
	"encoding/base64"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"

	"github.com/giantswarm/agentlab/internal/config"
)

// The keys the tests seed and expect: a real one, the vault's, the
// variable's — test values, no credential.
const (
	testRealKey  = "sk-ant-real"  // #nosec G101 -- a test value, not a credential
	testVaultKey = "sk-ant-vault" // #nosec G101 -- a test value, not a credential
	testEnvKey   = "sk-ant-env"   // #nosec G101 -- a test value, not a credential
	// testKeySource is the reference the tests record as aiKey.source.
	testKeySource = "op://lab/anthropic/credential"
	// testOpVersion is what a fake op reports.
	testOpVersion = "2.41.1"
	// testReaderFailure is what the fake reader answers for a source it
	// does not hold: the 1Password CLI without a signed-in account.
	testReaderFailure = "op read --no-newline: exit status 1: [ERROR] not signed in"
)

// anthropicSecretWith is a kagent/kagent-anthropic seed carrying value under
// the key.
func anthropicSecretWith(value string) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: anthropicSecret, Namespace: kagentNamespace},
		Data: map[string][]byte{anthropicSecretKey: []byte(value)}}
}

// storedAnthropicKey is the key the fake apiserver holds, decoded.
func storedAnthropicKey(t *testing.T, f *fakeLab) string {
	t.Helper()
	encoded, _, _ := unstructured.NestedString(f.stored(t, gvrSecrets, kagentNamespace, anthropicSecret).Object, "data", anthropicSecretKey)
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// fakeSecretSources replaces the source reader for a test: each source
// answers its value from values, one it does not hold fails as op does
// without a signed-in account, and every read is recorded. The placement
// itself runs for real against the fake lab.
func fakeSecretSources(t *testing.T, values map[string]string) *[]string {
	t.Helper()
	var reads []string
	prevRead := readSecretSource
	readSecretSource = func(_ context.Context, source string) ([]byte, error) {
		reads = append(reads, source)
		v, ok := values[source]
		if !ok {
			return nil, errors.New(testReaderFailure)
		}
		return []byte(v), nil
	}
	t.Cleanup(func() { readSecretSource = prevRead })
	return &reads
}

// TestEnsureAnthropicSecretPlaceholder: with neither a source nor the
// variable the Secret is created with the placeholder, so the default
// ModelConfig resolves; a re-run leaves it; a real key is left alone too.
func TestEnsureAnthropicSecretPlaceholder(t *testing.T) {
	t.Setenv(AnthropicKeyEnv, "")
	reads := fakeSecretSources(t, nil)
	f := newFakeLab(t)
	cfg := config.Default()
	wrote, err := ensureAnthropicSecret(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !wrote || storedAnthropicKey(t, f) != placeholderAPIKey {
		t.Errorf("a fresh lab without a key must get the placeholder: wrote %v, key %q", wrote, storedAnthropicKey(t, f))
	}
	wrote, err = ensureAnthropicSecret(cfg)
	if err != nil || wrote {
		t.Errorf("a re-run must leave the placeholder as it is: wrote %v, %v", wrote, err)
	}
	if len(*reads) != 0 {
		t.Errorf("no source, nothing read: %v", *reads)
	}

	real := newFakeLab(t, anthropicSecretWith(testRealKey))
	wrote, err = ensureAnthropicSecret(cfg)
	if err != nil || wrote {
		t.Errorf("a real key is left alone: wrote %v, %v", wrote, err)
	}
	if storedAnthropicKey(t, real) != testRealKey {
		t.Errorf("the real key was rewritten")
	}
}

// TestEnsureAnthropicSecretFromEnv: the variable creates the Secret, replaces
// the placeholder and a different key (a rotated one), and leaves the same
// key alone.
func TestEnsureAnthropicSecretFromEnv(t *testing.T) {
	t.Setenv(AnthropicKeyEnv, testEnvKey)
	fakeSecretSources(t, nil)
	cfg := config.Default()
	for _, tc := range []struct {
		name      string
		seed      *corev1.Secret
		wantWrote bool
		wantKey   string
	}{
		{name: "no Secret", wantWrote: true, wantKey: testEnvKey},
		{name: "over the placeholder", seed: anthropicSecretWith(placeholderAPIKey), wantWrote: true, wantKey: testEnvKey},
		{name: "a different key is replaced", seed: anthropicSecretWith(testRealKey), wantWrote: true, wantKey: testEnvKey},
		{name: "the same key stays", seed: anthropicSecretWith(testEnvKey), wantKey: testEnvKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *fakeLab
			if tc.seed != nil {
				f = newFakeLab(t, tc.seed)
			} else {
				f = newFakeLab(t)
			}
			wrote, err := ensureAnthropicSecret(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if wrote != tc.wantWrote || storedAnthropicKey(t, f) != tc.wantKey {
				t.Errorf("wrote %v, key %q; want wrote %v, key %q", wrote, storedAnthropicKey(t, f), tc.wantWrote, tc.wantKey)
			}
		})
	}
}

// TestEnsureAnthropicSecretFromSource: a recorded source is read in
// agentlab's process and its value placed into
// kagent/kagent-anthropic/ANTHROPIC_API_KEY — on a fresh lab (the restore
// after down and up) and over the placeholder — the output naming the reader
// and the length, never the value; a real key already there is left alone
// without a read; the variable is ignored while a source is recorded.
func TestEnsureAnthropicSecretFromSource(t *testing.T) {
	t.Setenv(AnthropicKeyEnv, testEnvKey)
	const source = testKeySource
	cfg := config.Default()
	cfg.AIKey.Source = source

	for _, tc := range []struct {
		name string
		seed *corev1.Secret
	}{
		{name: "fresh lab"},
		{name: "over the placeholder", seed: anthropicSecretWith(placeholderAPIKey)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var f *fakeLab
			if tc.seed != nil {
				f = newFakeLab(t, tc.seed)
			} else {
				f = newFakeLab(t)
			}
			reads := fakeSecretSources(t, map[string]string{source: testVaultKey})
			var wrote bool
			var err error
			out := stdoutOf(t, func() { wrote, err = ensureAnthropicSecret(cfg) })
			if err != nil {
				t.Fatal(err)
			}
			if !wrote {
				t.Error("the placement must count as a write")
			}
			if !reflect.DeepEqual(*reads, []string{source}) {
				t.Errorf("sources read %v, want %s once", *reads, source)
			}
			if got := storedAnthropicKey(t, f); got != testVaultKey {
				t.Errorf("key %q, want the source's (never the variable's)", got)
			}
			if strings.Contains(out, testVaultKey) || !strings.Contains(out, "12 bytes") || !strings.Contains(out, "read through op") {
				t.Errorf("output %q: want the reader and the length, never the value", out)
			}
		})
	}

	t.Run("real key stays", func(t *testing.T) {
		f := newFakeLab(t, anthropicSecretWith(testRealKey))
		reads := fakeSecretSources(t, nil)
		wrote, err := ensureAnthropicSecret(cfg)
		if err != nil || wrote {
			t.Errorf("wrote %v, %v", wrote, err)
		}
		if len(*reads) != 0 || storedAnthropicKey(t, f) != testRealKey {
			t.Errorf("a real key is left alone, the source not read: %v", *reads)
		}
	})
}

// TestEnsureAnthropicSecretSourceFailureIsNoPlaceholder: a source that
// cannot be read fails the run, naming the Secret, the source and what the
// reader said, and nothing is written — a lab whose configuration says where
// the key is never runs on a placeholder; the same for a source naming an
// empty value, and for one naming the placeholder, which the Secret then
// still lacks a value for.
func TestEnsureAnthropicSecretSourceFailureIsNoPlaceholder(t *testing.T) {
	t.Setenv(AnthropicKeyEnv, "")
	cfg := config.Default()
	cfg.AIKey.Source = testKeySource

	f := newFakeLab(t)
	fakeSecretSources(t, nil)
	_, err := ensureAnthropicSecret(cfg)
	for _, want := range []string{"secret kagent/kagent-anthropic key ANTHROPIC_API_KEY", "aiKey.source op://lab/anthropic/credential", "not signed in", "re-run `agentlab platform`"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want the failure naming %q, got %v", want, err)
		}
	}
	if _, err := f.dyn.Tracker().Get(gvrSecrets, kagentNamespace, anthropicSecret); !apierrors.IsNotFound(err) {
		t.Errorf("no placeholder behind a failed source: %v", err)
	}

	f = newFakeLab(t)
	fakeSecretSources(t, map[string]string{testKeySource: ""})
	if _, err = ensureAnthropicSecret(cfg); err == nil || !strings.Contains(err.Error(), "empty value") {
		t.Errorf("an empty value is a failure: %v", err)
	}
	if _, err := f.dyn.Tracker().Get(gvrSecrets, kagentNamespace, anthropicSecret); !apierrors.IsNotFound(err) {
		t.Errorf("nothing written for an empty value: %v", err)
	}

	newFakeLab(t)
	fakeSecretSources(t, map[string]string{testKeySource: placeholderAPIKey})
	_, err = ensureAnthropicSecret(cfg)
	if err == nil || !strings.Contains(err.Error(), "still lacks a value") {
		t.Errorf("a placement that leaves no key is a failure: %v", err)
	}
}

// TestClassifyAnthropicKey: no key, an empty one, the placeholder, a value.
func TestClassifyAnthropicKey(t *testing.T) {
	seed := func(data map[string][]byte) *unstructured.Unstructured {
		raw := map[string]any{}
		for k, v := range data {
			raw[k] = base64.StdEncoding.EncodeToString(v)
		}
		u := &unstructured.Unstructured{Object: map[string]any{fieldMetadata: map[string]any{nameKey: anthropicSecret, fieldNamespace: kagentNamespace}}}
		if data != nil {
			u.Object["data"] = raw
		}
		return u
	}
	for _, tc := range []struct {
		name string
		data map[string][]byte
		want anthropicKeyState
	}{
		{name: "no data", want: anthropicKeyMissing},
		{name: "other key", data: map[string][]byte{"OPENAI_API_KEY": []byte("x")}, want: anthropicKeyMissing},
		{name: "the key empty", data: map[string][]byte{anthropicSecretKey: nil}, want: anthropicKeyMissing},
		{name: "the placeholder", data: map[string][]byte{anthropicSecretKey: []byte(placeholderAPIKey)}, want: anthropicKeyPlaceholder},
		{name: "a value", data: map[string][]byte{anthropicSecretKey: []byte(testRealKey)}, want: anthropicKeyReal},
	} {
		if got := classifyAnthropicKey(seed(tc.data)); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestPreflightAsksForASourcesReader: a recorded source adds its reader to
// the verdict when it is missing — one line per reader, naming the sources,
// their Secrets and where the reader comes from; a k8s:// source needs none,
// and without a source no reader is asked for.
func TestPreflightAsksForASourcesReader(t *testing.T) {
	const sopsSource = "/lab/agents.sops.yaml#stringData.private-key"
	sources := []SecretSource{
		{Field: "aiKey.source", Source: testKeySource, Secret: kagentNamespace + "/" + anthropicSecret},
		{Field: "githubApp.privateKeySource", Source: sopsSource, Secret: platformNamespace + "/" + gitHubAppSecret},
		{Field: gitHubTokenSourceField, Source: "k8s://kind-other/agent-platform/token/" + GitHubTokenEnv, Secret: platformNamespace + "/" + gitHubTokenSecret},
	}
	d := &Discovery{Tools: toolVersions("29.7.2"), Sources: sources, SecretReaders: map[string]string{opBin: "", sopsBin: ""}}
	err := d.Preflight()
	for _, want := range []string{
		"op is not on PATH", "aiKey.source " + testKeySource + " (Secret kagent/kagent-anthropic)", secretReaderInstall[opBin],
		"sops is not on PATH", "githubApp.privateKeySource " + sopsSource, secretReaderInstall[sopsBin],
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want the refusal naming %q, got %v", want, err)
		}
	}
	if err != nil && strings.Contains(err.Error(), "k8s://") {
		t.Errorf("a k8s:// source needs no reader: %v", err)
	}
	d.SecretReaders = map[string]string{opBin: testOpVersion, sopsBin: "3.13.3"}
	if err := d.Preflight(); err != nil {
		t.Errorf("with the readers answering: %v", err)
	}
	if err := (&Discovery{Tools: toolVersions("29.7.2")}).Preflight(); err != nil {
		t.Errorf("without a source no reader is asked for: %v", err)
	}
}

// TestReportAnthropicKeyLine: the report says where the key comes from —
// the source with its reader's version, the variable, or the placeholder
// with the command that places the key.
func TestReportAnthropicKeyLine(t *testing.T) {
	cfg := config.Default()
	keyLine := func(d *Discovery) string {
		for _, l := range strings.Split(d.Report(cfg), "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), "Anthropic key") {
				return l
			}
		}
		return ""
	}
	tools := toolVersions("29.7.2")
	if line := keyLine(&Discovery{Tools: tools, KeySource: testKeySource, SecretReaders: map[string]string{opBin: testOpVersion}}); !strings.Contains(line, "aiKey.source "+testKeySource+" — agentlab reads it through op "+testOpVersion+" and places it into the Secret kagent/kagent-anthropic") {
		t.Errorf("source line %q", line)
	}
	if line := keyLine(&Discovery{Tools: tools, KeySource: "k8s://kind-agentlab/kagent/kagent-anthropic/ANTHROPIC_API_KEY"}); !strings.Contains(line, "agentlab reads it through the kubeconfig context kind-agentlab") {
		t.Errorf("k8s:// source line %q", line)
	}
	if line := keyLine(&Discovery{Tools: tools, KeySource: testKeySource, SecretReaders: map[string]string{opBin: ""}}); !strings.Contains(line, "op is not on PATH") {
		t.Errorf("source without its reader %q", line)
	}
	if line := keyLine(&Discovery{Tools: tools, AnthropicKey: true}); !strings.Contains(line, "$ANTHROPIC_API_KEY is set") {
		t.Errorf("variable line %q", line)
	}
	line := keyLine(&Discovery{Tools: tools})
	for _, want := range []string{"placeholder", "agentlab place-secret <ref> kagent/kagent-anthropic/ANTHROPIC_API_KEY", "--ai-key-source"} {
		if !strings.Contains(line, want) {
			t.Errorf("placeholder line %q lacks %q", line, want)
		}
	}
}

// TestWaitDefaultModelConfigResolved: the wait outlives the controller's
// resync — a ResolvedRefs that turns True on a later look passes, one that
// stays False fails with its message after the looks, a status without the
// condition (the 0.x line) passes at once. The model waited on is the marked
// one, which must carry the default annotation.
func TestWaitDefaultModelConfigResolved(t *testing.T) {
	cfg := labConfig(true, true, false, false, false)
	if !cfg.DefaultModelChart() {
		t.Fatalf("the default chart %s is below the default model floor", cfg.Platform.ChartVersion)
	}
	prevAccepted, prevResolved, prevLooks := modelConfigAcceptedPoll, modelConfigResolvedPoll, modelConfigResolvedLooks
	modelConfigAcceptedPoll, modelConfigResolvedPoll, modelConfigResolvedLooks = time.Millisecond, time.Millisecond, 5
	t.Cleanup(func() {
		modelConfigAcceptedPoll, modelConfigResolvedPoll, modelConfigResolvedLooks = prevAccepted, prevResolved, prevLooks
	})
	accepted := func() *unstructured.Unstructured {
		mc := customObject(gvkModelConfig, kagentNamespace, config.DefaultModelConfig, nil)
		mc.SetAnnotations(map[string]string{defaultModelAnnotation: defaultModelAnnotationValue})
		return withCondition(mc, "Accepted", conditionTrue, "")
	}
	resolvedRefs := func(mc *unstructured.Unstructured, status, message string) *unstructured.Unstructured {
		conds, _, _ := unstructured.NestedSlice(mc.Object, fieldStatus, "conditions")
		_ = unstructured.SetNestedSlice(mc.Object, append(conds, map[string]any{fieldType: conditionResolvedRefs, fieldStatus: status, fieldMessage: message}), fieldStatus, "conditions")
		return mc
	}

	newFakeLab(t, accepted())
	if err := waitDefaultModelConfigResolved(cfg); err != nil {
		t.Errorf("no ResolvedRefs condition (the 0.x line): %v", err)
	}

	unmarked := accepted()
	unmarked.SetAnnotations(nil)
	newFakeLab(t, unmarked)
	if err := waitDefaultModelConfigResolved(cfg); err == nil || !strings.Contains(err.Error(), "is not annotated "+defaultModelAnnotation) {
		t.Errorf("an Accepted model without the annotation: %v", err)
	}

	below := labConfig(true, true, false, false, false)
	below.Platform.ChartVersion = "4.174.3"
	newFakeLab(t, withCondition(customObject(gvkModelConfig, kagentNamespace, config.KagentChartDefaultModelConfig, nil), "Accepted", conditionTrue, ""))
	if err := waitDefaultModelConfigResolved(below); err != nil {
		t.Errorf("the kagent chart's own default below the floor: %v", err)
	}

	f := newFakeLab(t, resolvedRefs(accepted(), condFalseStatus, "secret kagent-anthropic not found"))
	err := waitDefaultModelConfigResolved(cfg)
	if err == nil || !strings.Contains(err.Error(), "ResolvedRefs=False after 5ms: secret kagent-anthropic not found") {
		t.Errorf("a False that stays: %v", err)
	}

	// Stale right after the Secret landed, True on a later look — the
	// controller's resync, played by a reactor on the third read.
	looks := 0
	f.dyn.PrependReactor("get", "modelconfigs", func(clienttesting.Action) (bool, runtime.Object, error) {
		if looks++; looks == 3 {
			_ = f.dyn.Tracker().Update(gvrModelConfigs, resolvedRefs(accepted(), conditionTrue, "All referenced secrets resolved"), kagentNamespace)
		}
		return false, nil, nil
	})
	if err := waitDefaultModelConfigResolved(cfg); err != nil {
		t.Errorf("a False that turns True within the looks: %v", err)
	}
}

// TestEnsurePortalAnthropicSecret: the portal's copy lands in its own
// namespace by the agents' rules — the variable on a fresh lab, the recorded
// source read and placed into agent-platform/agentlab-anthropic — and the
// agents' Secret is not touched.
func TestEnsurePortalAnthropicSecret(t *testing.T) {
	stored := func(t *testing.T, f *fakeLab) string {
		t.Helper()
		encoded, _, _ := unstructured.NestedString(f.stored(t, gvrSecrets, platformNamespace, portalAnthropicSecret).Object, "data", anthropicSecretKey)
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}

	t.Run("from the variable", func(t *testing.T) {
		t.Setenv(AnthropicKeyEnv, testEnvKey)
		fakeSecretSources(t, nil)
		f := newFakeLab(t)
		wrote, err := ensurePortalAnthropicSecret(config.Default())
		if err != nil || !wrote {
			t.Fatalf("wrote %v, %v", wrote, err)
		}
		if got := stored(t, f); got != testEnvKey {
			t.Errorf("key %q, want the variable's", got)
		}
		if _, err := f.dyn.Tracker().Get(gvrSecrets, kagentNamespace, anthropicSecret); !apierrors.IsNotFound(err) {
			t.Errorf("the agents' Secret was written: %v", err)
		}
		if wrote, err := ensurePortalAnthropicSecret(config.Default()); err != nil || wrote {
			t.Errorf("a re-run leaves the key: wrote %v, %v", wrote, err)
		}
	})

	t.Run("from the source", func(t *testing.T) {
		t.Setenv(AnthropicKeyEnv, "")
		cfg := config.Default()
		cfg.AIKey.Source = testKeySource
		f := newFakeLab(t)
		reads := fakeSecretSources(t, map[string]string{testKeySource: testVaultKey})
		wrote, err := ensurePortalAnthropicSecret(cfg)
		if err != nil || !wrote {
			t.Fatalf("wrote %v, %v", wrote, err)
		}
		if !reflect.DeepEqual(*reads, []string{testKeySource}) {
			t.Errorf("sources read %v, want %s once", *reads, testKeySource)
		}
		if got := stored(t, f); got != testVaultKey {
			t.Errorf("key %q, want the source's", got)
		}
	})

	t.Run("placeholder", func(t *testing.T) {
		t.Setenv(AnthropicKeyEnv, "")
		fakeSecretSources(t, nil)
		f := newFakeLab(t)
		if wrote, err := ensurePortalAnthropicSecret(config.Default()); err != nil || !wrote {
			t.Fatalf("wrote %v, %v", wrote, err)
		}
		if got := stored(t, f); got != placeholderAPIKey {
			t.Errorf("key %q, want the placeholder, so the portal's envFrom resolves", got)
		}
	})
}
