package lab

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agentlab/internal/config"
)

// TestExtraModelsTemplate renders the extra-models template across every
// provider shape and asserts the provider-specific spec blocks: the OpenAI
// baseUrl section, the Ollama host mapping, the secret reference wiring, and
// the tls escape hatch, the reasoning effort and the API format.
func TestExtraModelsTemplate(t *testing.T) {
	cfg := config.Default()
	cfg.Platform.ExtraModels = []config.ExtraModel{
		{Name: "qwen3-8-27b", Provider: config.ProviderOpenAI, Model: "qwen3-8-27b",
			BaseURL: "https://qwen.example.com/v1", InsecureTLS: true},
		{Name: "openrouter-deepseek", Provider: config.ProviderOpenAI, Model: "deepseek/deepseek-chat",
			BaseURL: "https://openrouter.ai/api/v1", APIKeyEnv: "OPENROUTER_API_KEY"}, // #nosec G101 -- env var NAME, not a credential
		{Name: "gemini-flash", Provider: config.ProviderGemini, Model: "gemini-2.5-flash", APIKeyEnv: "GEMINI_API_KEY"}, // #nosec G101 -- env var NAME, not a credential
		{Name: "local-llama", Provider: config.ProviderOllama, Model: "llama3.3", BaseURL: "http://192.168.1.10:11434"},
		{Name: "claude-proxy", Provider: config.ProviderAnthropic, Model: "claude-haiku-4-5", BaseURL: "https://proxy.example.com"},
		{Name: "ollama-v1", Provider: config.ProviderOpenAI, Model: "qwen3.5:2b", BaseURL: "http://172.21.0.1:11434/v1", ReasoningEffort: "none"},
		{Name: "gpt-low", Provider: config.ProviderOpenAI, Model: "gpt-5", ReasoningEffort: "low"},
		{Name: "gpt-codex", Provider: config.ProviderOpenAI, Model: "gpt-5-codex", APIFormat: "responses"},
		{Name: "ollama-native", Provider: config.ProviderOllama, Model: "qwen3.5:2b", BaseURL: "http://172.21.0.1:11434", Think: new(false)},
		chatGPTLoginModel("chatgpt-login"),
	}
	raw, err := renderTemplate(cfg, "extra-models.yaml.tmpl", nil)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	out := string(raw)

	for _, want := range []string{
		// the self-hosted vLLM: baseUrl under openAI, placeholder-backed secret, tls off
		"name: qwen3-8-27b",
		"apiKeySecret: kagent-qwen3-8-27b",
		"apiKeySecretKey: OPENAI_API_KEY",
		"baseUrl: https://qwen.example.com/v1",
		"disableVerify: true",
		// gemini: GOOGLE_API_KEY (the ADK's canonical name), no endpoint block
		"apiKeySecretKey: GOOGLE_API_KEY",
		// ollama: host, not baseUrl
		"host: http://192.168.1.10:11434",
		// anthropic override endpoint
		"apiKeySecretKey: ANTHROPIC_API_KEY",
		"baseUrl: https://proxy.example.com",
		renderedManagedByAgentlab,
		// the reasoning effort under openAI, with and without an endpoint
		"baseUrl: http://172.21.0.1:11434/v1\n    reasoningEffort: none",
		"name: gpt-low",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered extra-models missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "apiKeySecret: kagent-local-llama") {
		t.Errorf("Ollama must not reference a secret:\n%s", out)
	}
	if !strings.Contains(out, "model: gpt-5\n  apiKeySecret: kagent-gpt-low\n  apiKeySecretKey: OPENAI_API_KEY\n  openAI:\n    reasoningEffort: low") {
		t.Errorf("an OpenAI entry without baseUrl must still render its reasoningEffort:\n%s", out)
	}
	if strings.Count(out, "reasoningEffort:") != 2 {
		t.Errorf("reasoningEffort rendered for entries that set none:\n%s", out)
	}
	if !strings.Contains(out, "model: gpt-5-codex\n  apiKeySecret: kagent-gpt-codex\n  apiKeySecretKey: OPENAI_API_KEY\n  openAI:\n    apiFormat: responses") {
		t.Errorf("an OpenAI entry's apiFormat must render under openAI, with or without an endpoint:\n%s", out)
	}
	if strings.Count(out, "apiFormat:") != 2 {
		t.Errorf("apiFormat rendered for entries that set none:\n%s", out)
	}
	if !strings.Contains(out, "model: gpt-5.6-luna\n  apiKeySecret: kagent-chatgpt-login\n  openAI:\n    baseUrl: " + config.ChatGPTCodexBaseURL + "\n    apiFormat: responses\n") {
		t.Errorf("a ChatGPT login must name its Secret without apiKeySecretKey and render the Codex backend under openAI:\n%s", out)
	}
	if strings.Count(out, "credentialType:") != 0 {
		t.Errorf("credentialType rendered, which kagent 2.0 does not declare:\n%s", out)
	}
	if !strings.Contains(out, "ollama:\n    host: http://172.21.0.1:11434\n    think: false") {
		t.Errorf("an Ollama entry's think must render under ollama:\n%s", out)
	}
	if strings.Count(out, "think:") != 1 {
		t.Errorf("think rendered for entries that set none:\n%s", out)
	}
	if strings.Count(out, "kind: ModelConfig") != len(cfg.Platform.ExtraModels) {
		t.Errorf("want %d ModelConfigs:\n%s", len(cfg.Platform.ExtraModels), out)
	}

	// No extras -> comments only, nothing to apply (the lifecycle skips the
	// apply on an empty list).
	cfg.Platform.ExtraModels = nil
	raw, err = renderTemplate(cfg, "extra-models.yaml.tmpl", nil)
	if err != nil {
		t.Fatalf("render empty: %v", err)
	}
	if strings.Contains(string(raw), "kind:") {
		t.Errorf("empty extraModels rendered objects:\n%s", raw)
	}
}

// The extra ModelConfigs render at the apiVersion the lab serves
// (modelConfigGVR): api.kagent.dev/v1alpha3 on the kagent API v2 line,
// kagent.dev/v1alpha3 on 4.x, kagent.dev/v1alpha2 on a released 3.x chart —
// the ModelConfig spec is the same in all, so nothing but the apiVersion
// moves between the renders.
func TestExtraModelsAPIVersionFollowsChartLine(t *testing.T) {
	model := config.ExtraModel{Name: "local-vllm", Provider: config.ProviderOpenAI, Model: "mistral-small-3.2", BaseURL: "https://vllm.example.internal/v1"}
	cfg := config.Default()
	cfg.Platform.ExtraModels = []config.ExtraModel{model}
	render := func(apiVersion string) map[string]any {
		out, err := renderTemplate(cfg, extraModelsTemplate, func(d *tmplData) {
			d.ExtraModels = cfg.Platform.ExtraModels
			d.ModelConfigAPIVersion = apiVersion
		})
		if err != nil {
			t.Fatal(err)
		}
		var docs []map[string]any
		dec := yaml.NewDecoder(strings.NewReader(string(out)))
		for {
			var doc map[string]any
			if err := dec.Decode(&doc); err != nil {
				break
			}
			if doc != nil {
				docs = append(docs, doc)
			}
		}
		if len(docs) != 1 {
			t.Fatalf("rendered %d ModelConfigs, want 1:\n%s", len(docs), out)
		}
		return docs[0]
	}
	lines := []string{"api.kagent.dev/v1alpha3", "kagent.dev/v1alpha3", "kagent.dev/v1alpha2"}
	rendered := make([]map[string]any, 0, len(lines))
	for _, apiVersion := range lines {
		mc := render(apiVersion)
		if got := mc["apiVersion"]; got != apiVersion {
			t.Errorf("apiVersion = %v, want %s", got, apiVersion)
		}
		rendered = append(rendered, mc)
	}
	currentMC := rendered[0]
	if got := currentMC["kind"]; got != "ModelConfig" {
		t.Errorf("kind = %v, want ModelConfig", got)
	}
	metadata := currentMC["metadata"].(map[string]any)
	if metadata["name"] != model.Name || metadata["namespace"] != kagentNamespace {
		t.Errorf("metadata = %v, want %s/%s", metadata, kagentNamespace, model.Name)
	}
	spec := currentMC["spec"].(map[string]any)
	if spec["provider"] != model.Provider || spec["model"] != model.Model || spec["openAI"].(map[string]any)["baseUrl"] != model.BaseURL {
		t.Errorf("spec = %v, want provider %s, model %s, openAI.baseUrl %s", spec, model.Provider, model.Model, model.BaseURL)
	}

	// Nothing but the apiVersion differs between the lines.
	for _, mc := range rendered {
		delete(mc, "apiVersion")
	}
	for i, mc := range rendered[1:] {
		if !reflect.DeepEqual(currentMC, mc) {
			t.Errorf("the %s ModelConfig differs from the %s one beyond the apiVersion:\n--- %s\n%s\n--- %s\n%s", lines[i+1], lines[0], lines[0], mustYAML(t, currentMC), lines[i+1], mustYAML(t, mc))
		}
	}
}

// testKeyEnv is the env var NAME a test model entry reads its key from.
const testKeyEnv = "AGENTLAB_TEST_KEY" // #nosec G101 -- env var NAME, not a credential

// labelledModelConfig is a lab-owned ModelConfig seed (the label pruning
// selects by).
func labelledModelConfig(name string) *unstructured.Unstructured {
	return customObject(gvkModelConfig, kagentNamespace, name, map[string]string{managedByLabel: managedByAgentlabValue})
}

// TestWaitModelConfigAccepted: the poll ends on Accepted=True; an unaccepted
// ModelConfig reports the last status it read; a read that fails reports the
// failure with the apiserver's words — a NotFound stays one — instead of an
// empty status.
func TestWaitModelConfigAccepted(t *testing.T) {
	prev := modelConfigAcceptedPoll
	modelConfigAcceptedPoll = time.Millisecond
	t.Cleanup(func() { modelConfigAcceptedPoll = prev })
	unresolved := withCondition(labelledModelConfig("unresolved"), "Accepted", "True", "")
	conds, _, _ := unstructured.NestedSlice(unresolved.Object, fieldStatus, "conditions")
	_ = unstructured.SetNestedSlice(unresolved.Object, append(conds, map[string]any{fieldType: conditionResolvedRefs, fieldStatus: condFalse, fieldMessage: "secret placeholder not found"}), fieldStatus, "conditions")
	newFakeLab(t,
		withCondition(labelledModelConfig("ok"), "Accepted", "True", ""),
		withCondition(labelledModelConfig("nope"), "Accepted", condFalse, "no such provider"),
		unresolved,
	)
	if err := waitModelConfigAccepted("ok"); err != nil {
		t.Errorf("accepted without a ResolvedRefs condition (the 0.x line): %v", err)
	}
	if err := waitModelConfigAccepted("unresolved"); err == nil || !strings.Contains(err.Error(), "ResolvedRefs=False: secret placeholder not found") {
		t.Errorf("accepted but unresolved: %v", err)
	}
	err := waitModelConfigAccepted("nope")
	if err == nil || !strings.Contains(err.Error(), `ModelConfig nope never reached Accepted (last status: "False")`) {
		t.Errorf("unaccepted: %v", err)
	}
	err = waitModelConfigAccepted("absent")
	if err == nil || !apierrors.IsNotFound(err) || !strings.Contains(err.Error(), "modelconfigs kagent/absent") {
		t.Errorf("a failed read must surface the apiserver's words, got %v", err)
	}
	if err != nil && strings.Contains(err.Error(), "last status") {
		t.Errorf("a failed read must not pose as a status: %v", err)
	}
}

// TestPruneExtraModels: lab-labelled ModelConfigs not among the wanted
// entries go, with their key Secrets but a ChatGPT login; the wanted ones and
// the chart's own unlabelled default stay.
func TestPruneExtraModels(t *testing.T) {
	f := newFakeLab(t,
		labelledModelConfig("keep"), labelledModelConfig("drop"), labelledModelConfig("login"),
		customObject(gvkModelConfig, kagentNamespace, "default-model-config", nil),
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kagent-keep", Namespace: kagentNamespace}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kagent-drop", Namespace: kagentNamespace}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kagent-login", Namespace: kagentNamespace, Labels: map[string]string{config.ChatGPTLoginLabel: config.ChatGPTLoginLabelValue}}},
	)
	if err := pruneExtraModels([]config.ExtraModel{{Name: "keep"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.dyn.Tracker().Get(gvrModelConfigs, kagentNamespace, "login"); !apierrors.IsNotFound(err) {
		t.Errorf("the removed ChatGPT-login ModelConfig still there: %v", err)
	}
	f.stored(t, gvrSecrets, kagentNamespace, "kagent-login")
	if _, err := f.dyn.Tracker().Get(gvrModelConfigs, kagentNamespace, "drop"); !apierrors.IsNotFound(err) {
		t.Errorf("drop still there: %v", err)
	}
	if _, err := f.dyn.Tracker().Get(gvrSecrets, kagentNamespace, "kagent-drop"); !apierrors.IsNotFound(err) {
		t.Errorf("kagent-drop still there: %v", err)
	}
	for _, kept := range []string{"keep", "default-model-config"} {
		f.stored(t, gvrModelConfigs, kagentNamespace, kept)
	}
	f.stored(t, gvrSecrets, kagentNamespace, "kagent-keep")
}

// TestEnsureModelKeySecret: an existing key Secret is left alone; a missing
// one is applied with the env var's value under the provider's canonical
// key, or with the placeholder when the entry names no variable.
func TestEnsureModelKeySecret(t *testing.T) {
	f := newFakeLab(t, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kagent-existing", Namespace: kagentNamespace},
		Data: map[string][]byte{"OPENAI_API_KEY": []byte("old")}})
	if err := ensureModelKeySecret(config.ExtraModel{Name: "existing", Provider: config.ProviderOpenAI, APIKeyEnv: testKeyEnv}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := unstructured.NestedString(f.stored(t, gvrSecrets, kagentNamespace, "kagent-existing").Object, "data", "OPENAI_API_KEY"); got != "b2xk" {
		t.Errorf("the existing Secret was rewritten: data %q", got)
	}
	t.Setenv(testKeyEnv, "sk-test")
	if err := ensureModelKeySecret(config.ExtraModel{Name: "newkey", Provider: config.ProviderOpenAI, APIKeyEnv: testKeyEnv}); err != nil {
		t.Fatal(err)
	}
	fresh := f.stored(t, gvrSecrets, kagentNamespace, "kagent-newkey")
	if got, _, _ := unstructured.NestedString(fresh.Object, "data", "OPENAI_API_KEY"); got != "c2stdGVzdA==" {
		t.Errorf("kagent-newkey data = %q, want the env var's value", got)
	}
	if err := ensureModelKeySecret(config.ExtraModel{Name: "keyless", Provider: config.ProviderOpenAI}); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := unstructured.NestedString(f.stored(t, gvrSecrets, kagentNamespace, "kagent-keyless").Object, "data", "OPENAI_API_KEY"); got != "YWdlbnRsYWItcGxhY2Vob2xkZXI=" {
		t.Errorf("kagent-keyless data = %q, want the placeholder", got)
	}
	if err := ensureModelKeySecret(config.ExtraModel{Name: "ollama", Provider: config.ProviderOllama}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.dyn.Tracker().Get(gvrSecrets, kagentNamespace, "kagent-ollama"); !apierrors.IsNotFound(err) {
		t.Errorf("a keyless provider must get no Secret: %v", err)
	}
}

// chatGPTLoginModel is an extraModels entry on a ChatGPT login.
func chatGPTLoginModel(name string) config.ExtraModel {
	return config.ExtraModel{Name: name, Provider: config.ProviderOpenAI, Model: "gpt-5.6-luna",
		APIFormat: config.APIFormatResponses, CredentialType: config.CredentialTypeChatGPT}
}

// TestEnsureChatGPTLogin: agentlab never creates a ChatGPT login — an absent
// one leaves the ModelConfig waiting; a placed one is labelled for kagent's
// refresher, its data untouched; one lacking a login key is refused by name.
func TestEnsureChatGPTLogin(t *testing.T) {
	keys := map[string][]byte{"access_token": []byte("a"), "refresh_token": []byte("r"), "account_id": []byte("i")}
	f := newFakeLab(t,
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kagent-placed", Namespace: kagentNamespace}, Data: keys},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "kagent-partial", Namespace: kagentNamespace}, Data: map[string][]byte{"access_token": []byte("a")}},
	)
	if placed, err := ensureChatGPTLogin(chatGPTLoginModel("absent")); err != nil || placed {
		t.Errorf("absent login: placed %v, err %v; want waiting without an error", placed, err)
	}
	if _, err := f.dyn.Tracker().Get(gvrSecrets, kagentNamespace, "kagent-absent"); !apierrors.IsNotFound(err) {
		t.Errorf("agentlab created a login Secret: %v", err)
	}
	if placed, err := ensureChatGPTLogin(chatGPTLoginModel("placed")); err != nil || !placed {
		t.Fatalf("placed login: placed %v, err %v", placed, err)
	}
	stored := f.stored(t, gvrSecrets, kagentNamespace, "kagent-placed")
	if !config.IsChatGPTLoginSecret(stored.GetLabels()) {
		t.Errorf("placed login not labelled: %v", stored.GetLabels())
	}
	if got, _, _ := unstructured.NestedString(stored.Object, "data", "refresh_token"); got != "cg==" {
		t.Errorf("the login's data was rewritten: refresh_token %q", got)
	}
	if _, err := ensureChatGPTLogin(chatGPTLoginModel("partial")); err == nil || !strings.Contains(err.Error(), "lacks refresh_token, account_id") {
		t.Errorf("partial login: %v", err)
	}
}

// TestModelConfigGVR: the ModelConfig resolves to the group the lab's chart
// line serves — api.kagent.dev on the kagent API v2 line, kagent.dev on the
// released 4.x line — and a lab serving neither is refused by both names.
func TestModelConfigGVR(t *testing.T) {
	f := newFakeLab(t)
	if got, err := modelConfigGVR(); err != nil || got != gvrModelConfigs {
		t.Errorf("api.kagent.dev lab: %v, %v; want %v", got, err, gvrModelConfigs)
	}
	if got := modelConfigResourceName(gvrModelConfigs); got != "modelconfigs.api.kagent.dev" {
		t.Errorf("modelConfigResourceName = %q", got)
	}

	released := releasedKagentGroupVersion
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(released.WithKind("ModelConfig"), meta.RESTScopeNamespace)
	f.kubeClients.mapper = mapper
	if got, err := modelConfigGVR(); err != nil || got != released.WithResource("modelconfigs") {
		t.Errorf("kagent.dev lab: %v, %v; want %v", got, err, released.WithResource("modelconfigs"))
	}

	f.kubeClients.mapper = meta.NewDefaultRESTMapper(nil)
	_, err := modelConfigGVR()
	for _, want := range modelConfigResources {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("a lab serving no ModelConfig: %v, want an error naming %s", err, want)
		}
	}
	if f.resets == 0 {
		t.Error("a miss must reset the cached discovery once before refusing")
	}
}

// TestModelConfigGVRAfterCrossing: a discovery cache filled while the
// apiserver served kagent.dev only, before a platform roll moved the kagent
// line to api.kagent.dev, is not trusted for the older group — the mapper
// learns api.kagent.dev on its reset, and that is the group resolved. A read
// that fails names the group read and the groups served.
func TestModelConfigGVRAfterCrossing(t *testing.T) {
	f := newFakeLab(t)
	released := releasedKagentGroupVersion
	stale := meta.NewDefaultRESTMapper(nil)
	stale.Add(released.WithKind("ModelConfig"), meta.RESTScopeNamespace)
	both := meta.NewDefaultRESTMapper(nil)
	both.Add(released.WithKind("ModelConfig"), meta.RESTScopeNamespace)
	both.Add(gvkModelConfig, meta.RESTScopeNamespace)
	f.kubeClients.mapper = stale
	f.onReset = func(f *fakeLab) { f.kubeClients.mapper = both }

	if got, err := modelConfigGVR(); err != nil || got != gvrModelConfigs {
		t.Fatalf("after the crossing: %v, %v; want %v", got, err, gvrModelConfigs)
	}
	if f.resets != 1 {
		t.Errorf("resets = %d, want 1: a cache without the preferred group is reset once", f.resets)
	}

	resets := f.resets
	if got, err := modelConfigGVR(); err != nil || got != gvrModelConfigs {
		t.Errorf("a cache holding the preferred group: %v, %v", got, err)
	}
	if f.resets != resets {
		t.Error("a cache holding the preferred group must answer without a reset")
	}

	_, err := readModelConfig("default-model-config")
	if err == nil {
		t.Fatal("reading a ModelConfig that does not exist must fail")
	}
	for _, want := range []string{"read as modelconfigs.api.kagent.dev/" + gvrModelConfigs.Version, "serves the ModelConfig as modelconfigs.api.kagent.dev, modelconfigs.kagent.dev"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("read error %q, want it to name %q", err, want)
		}
	}
}

// TestResetLabDiscovery: a platform roll drops the bundle's cached discovery.
func TestResetLabDiscovery(t *testing.T) {
	f := newFakeLab(t)
	resetLabDiscovery()
	if f.resets != 0 {
		t.Errorf("no bundle built yet: resets = %d, want 0", f.resets)
	}
	if _, err := labKube(); err != nil {
		t.Fatal(err)
	}
	resetLabDiscovery()
	if f.resets != 1 {
		t.Errorf("resets = %d, want 1", f.resets)
	}
}
