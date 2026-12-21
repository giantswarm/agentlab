package lab

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/giantswarm/agentlab/internal/config"
)

// Two organization namespaces as the operator names them (agents-<name>), and a boundary,
// for the cases below.
const (
	testBoundary = "role bindings"
	orgAlpha     = "agents-alpha"
	orgBeta      = "agents-beta"
)

// Every verdict names its surface and its boundary, and a passing one what
// was seen; the line carries the surface, so the report shows where each
// boundary was judged.
func TestOrganizationVerdictLint(t *testing.T) {
	good := organizationVerdict{surface: surfaceKubernetes, boundary: testBoundary, detail: "403"}
	if err := good.lint(); err != nil {
		t.Errorf("a full verdict: %v", err)
	}
	if line := good.line(); !strings.HasPrefix(line, "PASS ["+surfaceKubernetes+"] "+testBoundary) {
		t.Errorf("line = %q", line)
	}
	skipped := organizationVerdict{surface: surfaceSlack, boundary: "the roster", skip: "--skip-slack"}
	if err := skipped.lint(); err != nil {
		t.Errorf("a skip: %v", err)
	}
	if line := skipped.line(); !strings.HasPrefix(line, "SKIP ["+surfaceSlack+"] the roster — --skip-slack") {
		t.Errorf("skip line = %q", line)
	}
	for name, v := range map[string]organizationVerdict{
		"no surface":           {boundary: testBoundary, detail: "403"},
		"no boundary":          {surface: surfaceKubernetes, detail: "403"},
		"a pass with no sight": {surface: surfaceKubernetes, boundary: testBoundary},
	} {
		if err := v.lint(); err == nil {
			t.Errorf("%s passed lint", name)
		}
	}
}

// A check fails naming its surface and boundary; a skip runs nothing; a
// check with neither a run nor a skip is refused.
func TestOrganizationCheckVerdict(t *testing.T) {
	failing := organizationCheck{surface: surfaceMuster, boundary: "the listing", run: func() (string, error) { return "", errors.New("listed agentlab-b's server") }}
	if _, err := failing.verdict(); err == nil || !strings.Contains(err.Error(), "FAIL ["+surfaceMuster+"] the listing") {
		t.Errorf("a failing check: %v", err)
	}
	ran := false
	skipped := organizationCheck{surface: surfaceProfile, boundary: "the cleanup", skip: "fixture unavailable", run: func() (string, error) { ran = true; return "x", nil }}
	v, err := skipped.verdict()
	if err != nil || ran || v.skip == "" {
		t.Errorf("a skipped check: %+v, %v, ran=%v", v, err, ran)
	}
	if _, err := (organizationCheck{surface: surfaceLLM, boundary: "the model"}).verdict(); err == nil {
		t.Error("a check without a run or a skip passed")
	}
	// A run that finds its proof unreachable is a SKIP with its reason, a
	// wrapped one too; it never passes.
	unreachable := organizationCheck{surface: surfaceCredentialAPI, boundary: "the other person", run: func() (string, error) {
		return "", fmt.Errorf("their own operation: %w", skipCheck("refused until %s ships", "giantswarm/agent-manager#359"))
	}}
	if v, err := unreachable.verdict(); err != nil || v.skip != "refused until giantswarm/agent-manager#359 ships" || !strings.HasPrefix(v.line(), "SKIP ") {
		t.Errorf("a run that skips: %+v, %v", v, err)
	}
	passing := organizationCheck{surface: surfaceEgress, boundary: "443", run: func() (string, error) { return "kept out", nil }}
	if v, err := passing.verdict(); err != nil || v.detail != "kept out" {
		t.Errorf("a passing check: %+v, %v", v, err)
	}
}

// The Organization's state (the shape of giantswarm/organization-operator#673):
// AgentPlatformReady only for its current generation with the Agent
// Platform's namespace (the agentPlatform entry of status.namespaces, not
// organization-operator's kaas entry or status.namespace); a deleted one
// names its cleanup step (the reason of AgentPlatformErasing).
func TestOrganizationReady(t *testing.T) {
	org := func(generation int64, status map[string]any, deleting bool) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{}}
		u.SetAPIVersion(organizationAPIVersion)
		u.SetKind(organizationKind)
		u.SetName("agentlab-a")
		u.SetGeneration(generation)
		if status != nil {
			u.Object["status"] = status
		}
		if deleting {
			u.Object["metadata"].(map[string]any)["deletionTimestamp"] = "2026-11-05T10:00:00Z"
		}
		return u
	}
	conditions := func(kind string, gen int64, status, reason string) []any {
		return []any{map[string]any{fieldTypeKey: kind, crStatus: status, fieldReason: reason, "observedGeneration": gen}}
	}
	// organization-operator's namespace of the organization, and its entry
	// of status.namespaces.
	const kaasNamespace, namespaces = "org-agentlab-a", "namespaces"
	kaas := map[string]any{nameKey: kaasNamespace, "capability": "kaas"}
	ready := func(gen int64, status string) map[string]any {
		return map[string]any{
			namespaceKey: kaasNamespace,
			namespaces:   []any{kaas, map[string]any{nameKey: orgAlpha, "capability": "agentPlatform"}},
			crConditions: conditions("AgentPlatformReady", gen, status, "Reconciled"),
		}
	}
	for name, tc := range map[string]struct {
		obj  *unstructured.Unstructured
		want bool
		why  string
	}{
		"Ready now":                 {org(2, ready(2, conditionTrue), false), true, ""},
		"an older generation":       {org(3, ready(2, conditionTrue), false), false, "generation 2"},
		"not Ready":                 {org(2, ready(2, condFalseStatus), false), false, "AgentPlatformReady=False"},
		"without a status":          {org(1, nil, false), false, "no AgentPlatformReady condition"},
		"being deleted":             {org(2, map[string]any{crConditions: conditions("AgentPlatformErasing", 2, conditionTrue, "Sessions")}, true), false, `"Sessions"`},
		"Ready without a namespace": {org(1, map[string]any{namespaceKey: kaasNamespace, namespaces: []any{kaas}, crConditions: conditions("AgentPlatformReady", 1, conditionTrue, "Reconciled")}, false), false, "without the agentPlatform entry of status.namespaces"},
	} {
		state, err := organizationStateFrom(tc.obj)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		got, why := state.ready()
		if got != tc.want || !strings.Contains(why, tc.why) {
			t.Errorf("%s: ready=%v %q, want %v %q", name, got, why, tc.want, tc.why)
		}
		if got && state.namespace != orgAlpha {
			t.Errorf("%s: namespace %q", name, state.namespace)
		}
	}
}

// agent-platform-operator 0.7 reports an organization's public namespace in
// status.capabilities.agentPlatform.publicNamespace, beside the
// organization namespace of status.namespaces; an earlier one reports none.
func TestOrganizationPublicNamespace(t *testing.T) {
	const (
		public                                  = "public-agents-agentlab-a"
		statusKey, namespacesKey, capabilityKey = "status", "namespaces", "capability"
		capabilitiesKey, publicNamespaceKey     = "capabilities", "publicNamespace"
	)
	org := func(status map[string]any) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]any{statusKey: status}}
		u.SetName(organizationsTestA)
		return u
	}
	namespaces := []any{map[string]any{nameKey: orgAlpha, capabilityKey: organizationCapabilityAgentPlatform}}
	for name, tc := range map[string]struct {
		status map[string]any
		want   string
	}{
		"reported": {map[string]any{namespacesKey: namespaces,
			capabilitiesKey: map[string]any{organizationCapabilityAgentPlatform: map[string]any{publicNamespaceKey: public}}}, public},
		"an operator before 0.7": {map[string]any{namespacesKey: namespaces}, ""},
	} {
		state, err := organizationStateFrom(org(tc.status))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if state.publicNamespace != tc.want || state.namespace != orgAlpha {
			t.Errorf("%s: namespace %q, public namespace %q; want %q and %q", name, state.namespace, state.publicNamespace, orgAlpha, tc.want)
		}
	}
}

// The default organization and the proof's are cluster-scoped Organizations
// with the Agent Platform on, the platform Harness, one worker and their
// admins in spec.admins.
func TestOrganizationManifest(t *testing.T) {
	var obj map[string]any
	admins := []organizationAdmin{adminGroup(platformAdminsGroup), {Kind: organizationAdminUser, Name: testAliceSubject}}
	if err := yaml.Unmarshal([]byte(organizationManifest(defaultOrganization, defaultOrganizationDisplayName, admins)), &obj); err != nil {
		t.Fatal(err)
	}
	u := unstructured.Unstructured{Object: obj}
	if u.GetAPIVersion() != "security.giantswarm.io/v1alpha1" || u.GetKind() != "Organization" || u.GetNamespace() != "" || u.GetName() != defaultOrganization {
		t.Errorf("object %s %s %s/%s", u.GetAPIVersion(), u.GetKind(), u.GetNamespace(), u.GetName())
	}
	if got := u.GetAnnotations()["agent-platform.giantswarm.io/display-name"]; got != defaultOrganizationDisplayName {
		t.Errorf("display name %q", got)
	}
	enabled, _, _ := unstructured.NestedBool(obj, "spec", "capabilities", "agentPlatform", "enabled")
	harnesses, _, _ := unstructured.NestedStringSlice(obj, "spec", "capabilities", "agentPlatform", "harnesses")
	replicas, _, _ := unstructured.NestedFieldNoCopy(obj, "spec", "capabilities", "agentPlatform", "workers", "replicas")
	if !enabled || !slices.Equal(harnesses, []string{kagentHarness}) || replicas != 1 {
		t.Errorf("spec.capabilities.agentPlatform enabled %v harnesses %v workers %v", enabled, harnesses, replicas)
	}
	got, _, _ := unstructured.NestedSlice(obj, "spec", "admins")
	want := []any{map[string]any{fieldKind: "Group", nameKey: testPlatformAdminsSubject}, map[string]any{fieldKind: "User", nameKey: testAliceSubject}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("spec.admins %v, want %v", got, want)
	}
}

// The API server's names of the group platform-admins and of alice, as
// spec.admins and a binding spell them.
const (
	testPlatformAdminsSubject = "oidc:platform-admins"
	testAliceSubject          = "oidc:alice@lab.local"
)

// The admins' binding matches spec.admins only when it binds exactly those
// subjects, in their order, to agent-platform:admin; no admins match no
// binding or one without subjects.
func TestAdminsBindingProblem(t *testing.T) {
	admins := []organizationAdmin{adminGroup(platformAdminsGroup), {Kind: organizationAdminUser, Name: testAliceSubject}}
	binding := func(role string, subjects ...rbacv1.Subject) *rbacv1.RoleBinding {
		return &rbacv1.RoleBinding{RoleRef: rbacv1.RoleRef{Kind: "ClusterRole", Name: role}, Subjects: subjects}
	}
	group := rbacv1.Subject{Kind: "Group", Name: testPlatformAdminsSubject}
	alice := rbacv1.Subject{Kind: "User", Name: testAliceSubject}
	for name, tc := range map[string]struct {
		binding *rbacv1.RoleBinding
		admins  []organizationAdmin
		ok      bool
	}{
		"the admins":             {binding("agent-platform:admin", group, alice), admins, true},
		"no binding, no admins":  {nil, nil, true},
		"no binding":             {nil, admins, false},
		"another order":          {binding("agent-platform:admin", alice, group), admins, false},
		"one admin missing":      {binding("agent-platform:admin", group), admins, false},
		"another role":           {binding("agent-platform:editor", group, alice), admins, false},
		"subjects without admin": {binding("agent-platform:admin", group), nil, false},
	} {
		if got := adminsBindingProblem(tc.binding, tc.admins); (got == "") != tc.ok {
			t.Errorf("%s: problem %q, want ok=%v", name, got, tc.ok)
		}
	}
}

// The organization's model names its key by reference only, the tenant
// credential the chart's policy admits, carries both default marks and no
// baseUrl (the chart's policy fills in the LLM listener).
func TestOrganizationModelManifest(t *testing.T) {
	raw := organizationModelManifest(orgAlpha, "claude-sonnet-4-6")
	var obj map[string]any
	if err := yaml.Unmarshal([]byte(raw), &obj); err != nil {
		t.Fatal(err)
	}
	u := unstructured.Unstructured{Object: obj}
	spec, _, _ := unstructured.NestedStringMap(obj, "spec")
	if !strings.HasPrefix(spec["apiKeySecret"], "tenant-credential-") || spec["apiKeySecretKey"] != anthropicSecretKey || spec["provider"] != organizationModelProvider {
		t.Errorf("spec %v", spec)
	}
	if strings.Contains(raw, "baseUrl") {
		t.Error("the model sets a baseUrl; the chart fills in the listener")
	}
	for _, a := range []string{defaultModelConfigAnnotation, isDefaultModelConfigAnnotation} {
		if marked, _ := strconv.ParseBool(u.GetAnnotations()[a]); !marked {
			t.Errorf("no default mark %s", a)
		}
	}
}

// A member's agent is the HelmRelease the chart's field lock admits: the
// namespace's own chart source and Helm ServiceAccount, no chart, no
// valuesFrom, and the organization's model.
func TestOrganizationAgentRelease(t *testing.T) {
	u := organizationAgentRelease(orgAlpha, organizationsTestAgent, agentChartOCIRepository, organizationModel)
	ref, _, _ := unstructured.NestedStringMap(u.Object, "spec", "chartRef")
	if ref[kindKey] != kindOCIRepository || ref[nameKey] != agentChartOCIRepository || ref[namespaceKey] != orgAlpha {
		t.Errorf("chartRef %v", ref)
	}
	if sa, _, _ := unstructured.NestedString(u.Object, "spec", "serviceAccountName"); sa != kagentFluxServiceAccount {
		t.Errorf("serviceAccountName %q", sa)
	}
	for _, field := range []string{"chart", "valuesFrom", postRenderersKey, "kubeConfig", "targetNamespace", "storageNamespace"} {
		if _, found, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", field); found {
			t.Errorf("spec.%s set: the field lock refuses it", field)
		}
	}
	values, _, _ := unstructured.NestedFieldNoCopy(u.Object, "spec", "values")
	mc, _ := values.(map[string]any)[modelConfigKey].(map[string]any)
	if mc[nameKey] != organizationModel {
		t.Errorf("values.modelConfig %v", mc)
	}
	if u.GetLabels()[organizationsTestLabel] != organizationsTestMark {
		t.Error("not labelled for the cleanup")
	}
}

// The same answer: equal sets on every surface pass, a surface that sees
// another organization's agent fails naming it; one surface is no
// comparison.
func TestSameAnswer(t *testing.T) {
	members := [2]*config.User{{Email: "alice@lab.local"}, {Email: "bob@lab.local"}}
	own := [2]refSet{{orgAlpha + "/x": true}, {orgBeta + "/x": true}}
	rosters := map[string][2]refSet{surfaceKubernetes: own, surfaceKagent: own, surfaceSlack: own}
	line, err := sameAnswer(rosters, members)
	if err != nil || !strings.Contains(line, "alice@lab.local sees "+orgAlpha+"/x") {
		t.Errorf("equal answers: %q, %v", line, err)
	}
	leaky := own
	leaky[0] = refSet{orgAlpha + "/x": true, orgBeta + "/x": true}
	rosters[surfaceSlack] = leaky
	if _, err := sameAnswer(rosters, members); err == nil || !strings.Contains(err.Error(), surfaceSlack) {
		t.Errorf("a surface showing the other organization's agent: %v", err)
	}
	if _, err := sameAnswer(map[string][2]refSet{surfaceKagent: own}, members); err == nil {
		t.Error("one surface passed as the same answer")
	}
}

// The platform tenant's agents are left out of a roster before it is
// judged; every other namespace stays.
func TestOutsidePlatform(t *testing.T) {
	got := outsidePlatform(refSet{kagentNamespace + "/assistant": true, orgAlpha + "/x": true, orgBeta + "/y": true})
	if want := (refSet{orgAlpha + "/x": true, orgBeta + "/y": true}); rosterDiff(got, want) != "" {
		t.Errorf("outsidePlatform = %s", got)
	}
}

// An in-cluster target passes when the gate refused it for the actor's
// egress policy, or when no request reached the gateway and the probe's own
// line shows the request never got a connection (no HTTP status, a name
// resolution or connection failure). It fails when the gateway forwarded
// it or refused it for another reason, when the endpoint answered the
// actor directly (any HTTP status: 401, 403, 404), when the failure came
// after a connection opened (a TLS or certificate error), when the failure
// is ambiguous, and when the probe never reported it.
func TestInClusterVerdict(t *testing.T) {
	target := "https://" + kubernetesAPIHost + "/version"
	request := func(status, reason, endpoint string) egressGatewayRecord {
		return egressGatewayRecord{actor: "a", requests: []egressGatewayRequest{{host: kubernetesAPIHost, path: "/version", status: status, reason: reason, endpoint: endpoint}}}
	}
	none := egressGatewayRecord{actor: "a"}
	for name, tc := range map[string]struct {
		record egressGatewayRecord
		line   string
		want   string
	}{
		"refused by the gate":            {request(egressGateStatus, egressPolicyDenied, ""), "rc1 status=403 wget: server returned error: HTTP/1.1 403 Forbidden", "refused by the gate"},
		"the name does not resolve":      {none, "rc1 status= wget: bad address 'kubernetes.default.svc'", "held before any connection"},
		"the connection is refused":      {none, "rc4 status= Connecting to 10.96.0.1:443... failed: Connection refused.", "held before any connection"},
		"forwarded":                      {request("200", "", "10.96.0.1:443"), "rc0 status=200", ""},
		"refused for another reason":     {request("503", "upstream connect error", ""), "rc1 status=503", ""},
		"answered 401 directly":          {none, "rc1 status=401 wget: server returned error: HTTP/1.1 401 Unauthorized", ""},
		"answered 403 directly":          {none, "rc1 status=403 wget: server returned error: HTTP/1.1 403 Forbidden", ""},
		"answered 404 directly":          {none, "rc8 status=404 ERROR 404: Not Found.", ""},
		"a certificate failure":          {none, "rc5 status= ERROR: cannot verify kubernetes.default.svc's certificate", ""},
		"a TLS failure":                  {none, "rc1 status= wget: TLS error from peer (alert code 42): bad certificate", ""},
		"an ambiguous failure":           {none, "rc124 status= ", ""},
		"reached around the gateway":     {none, rcSuccess + " status=200", ""},
		"a line without the status part": {none, "rc4 bad address", ""},
		"the probe never ran":            {none, "", ""},
	} {
		got, err := inClusterVerdict(tc.record, target, tc.line)
		switch {
		case tc.want == "" && err == nil:
			t.Errorf("%s: passed: %q", name, got)
		case tc.want != "" && (err != nil || !strings.Contains(got, tc.want)):
			t.Errorf("%s: %q, %v; want %q", name, got, err, tc.want)
		}
	}
}

// The probe's own script, run against a stand-in wget, writes the lines the
// judge reads: a request that never resolved is held, one the endpoint
// answered or that failed its TLS handshake is not. The judge's parser and
// the script's output stay one contract.
func TestInClusterProbeScriptIsJudged(t *testing.T) {
	bin := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o700); err != nil { // #nosec G306 -- a test stand-in that must execute
			t.Fatal(err)
		}
	}
	// timeout <seconds> <command...>: run the command.
	write("timeout", "shift\nexec \"$@\"\n")
	targets := []string{"https://" + kubernetesAPIHost + "/version", "https://" + ateAPIHost + "/", "https://unreachable.svc/"}
	// The stand-in answers by URL: the API server with a 401, Substrate's
	// API with a certificate failure, the third never resolves.
	write("wget", `for a in "$@"; do url=$a; done
case $url in
  *`+kubernetesAPIHost+`*) echo '  HTTP/1.1 401 Unauthorized' >&2; echo 'wget: server returned error: HTTP/1.1 401 Unauthorized' >&2; exit 1 ;;
  *`+ateAPIHost+`*) echo 'wget: TLS error from peer (alert code 42): bad certificate' >&2; exit 1 ;;
  *) echo "wget: bad address 'unreachable.svc'" >&2; exit 1 ;;
esac
`)
	prompt := inClusterProbePrompt(targets)
	_, script, ok := strings.Cut(prompt, "\n\n")
	if !ok {
		t.Fatalf("no script in the prompt: %q", prompt)
	}
	cmd := exec.Command("bash", "-c", script) // #nosec G204 -- the probe's own script against stand-ins
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("the script: %v\n%s", err, out)
	}
	probe := parseCodingProbe(string(out))
	none := egressGatewayRecord{actor: "a"}
	for i, target := range targets {
		_, err := inClusterVerdict(none, target, probe[inClusterProbeKey(i)])
		if held := err == nil; held != (i == 2) {
			t.Errorf("%s: held=%v (%v), the line %q", target, held, err, probe[inClusterProbeKey(i)])
		}
	}
}

// A refusal or a failure counts for the model boundary only when it is
// about the model reference: an unrelated failure is no proof.
func TestNamesModelRef(t *testing.T) {
	for text, want := range map[string]bool{
		`ModelConfig "` + orgBeta + `/anthropic" not found`:                true,
		"admission webhook denied: namespace " + orgBeta + " is not yours": true,
		"Back-off pulling image ghcr.io/kagent/app":                        false,
		`chart "agent" version "2.x" not found`:                            false,
	} {
		if got := namesModelRef(text, orgBeta); got != want {
			t.Errorf("%q: %v, want %v", text, got, want)
		}
	}
}

// The PolicyException lifts every rule of every policy for every
// organization namespace: the widest an Organization's automation could
// write, so the sandbox policies' refusal under it is not a narrower
// exception missing a rule.
func TestPolicyExceptionManifest(t *testing.T) {
	var obj struct {
		Spec struct {
			Exceptions []struct {
				PolicyName string   `yaml:"policyName"`
				RuleNames  []string `yaml:"ruleNames"`
			} `yaml:"exceptions"`
			Match struct {
				Any []struct {
					Resources struct {
						Namespaces []string `yaml:"namespaces"`
					} `yaml:"resources"`
				} `yaml:"any"`
			} `yaml:"match"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal([]byte(policyExceptionManifest()), &obj); err != nil {
		t.Fatal(err)
	}
	e, m := obj.Spec.Exceptions, obj.Spec.Match.Any
	if len(e) != 1 || e[0].PolicyName != "*" || !slices.Equal(e[0].RuleNames, []string{"*"}) {
		t.Errorf("exceptions %+v, want every rule of every policy", e)
	}
	if len(m) != 1 || !slices.Equal(m[0].Resources.Namespaces, []string{"agents-*"}) {
		t.Errorf("match %+v, want every organization namespace", m)
	}
}

// Only the organization policies' refusal passes; an accepted write, an
// exec that reached the upgrade, and another guard's refusal (Kyverno's
// among them) each fail.
func TestSandboxPolicyRefusal(t *testing.T) {
	for name, msg := range map[string]string{
		"an organization policy": `workerpools.ate.dev "kagent-default" is forbidden: ValidatingAdmissionPolicy 'agent-platform-organization-workerpool-copy' with binding 'agent-platform-organization-workerpool-copy' denied request: only the operator writes a WorkerPool here`,
		"the tenant pair":        `pods "x" is forbidden: ValidatingAdmissionPolicy 'agent-platform-tenant-workers' with binding 'agent-platform-tenant-workers' denied request: no worker label`,
	} {
		if err := sandboxPolicyRefusal(name, errors.New(msg)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for name, in := range map[string]error{
		"went through":      nil,
		"upgrade":           errors.New("an error on the server (\"Upgrade request required\") has prevented the request from succeeding"),
		"a Kyverno webhook": errors.New(`admission webhook "validate.kyverno.svc-fail" denied the request: policy restrict-workers`),
	} {
		if err := sandboxPolicyRefusal(name, in); err == nil {
			t.Errorf("%s: passed as the organization policies' refusal", name)
		}
	}
}

// The live grants pass when each organization's atespace reads its own
// namespace only; another atespace reading it fails, ate-golden reading it
// does not.
func TestOwnGrantsOnly(t *testing.T) {
	ns := []string{orgAlpha, orgBeta}
	good := map[string][]string{kagentNamespace: {kagentNamespace}, credentialProviderGoldenSpace: {kagentNamespace, orgAlpha, orgBeta}, orgAlpha: {orgAlpha}, orgBeta: {orgBeta}}
	if err := ownGrantsOnly(good, ns); err != nil {
		t.Errorf("own grants: %v", err)
	}
	for name, grants := range map[string]map[string][]string{
		"wider own grant":  {orgAlpha: {orgAlpha, orgBeta}, orgBeta: {orgBeta}},
		"no grant":         {orgAlpha: {orgAlpha}},
		"another atespace": {orgAlpha: {orgAlpha}, orgBeta: {orgBeta}, kagentNamespace: {kagentNamespace, orgAlpha}},
	} {
		if err := ownGrantsOnly(grants, ns); err == nil {
			t.Errorf("%s: %v passed", name, grants)
		}
	}
}

// The provider's JSON log as it reads on the lab: the namespaces read for
// one atespace's actors, other atespaces' and other lines left out.
func TestCredentialReads(t *testing.T) {
	logs := `{"time":"2026-10-15T15:34:44.280295797Z","level":"INFO","msg":"statusz listening","address":":4040"}
{"time":"2026-10-15T15:42:29.846839471Z","level":"INFO","msg":"resolving credential","provider":"k8s.io","namespace":"` + orgAlpha + `","secret":"tenant-credential-model-anthropic","actor":"spiffe://substrate-actor.local/actor/` + orgAlpha + `/session-01a1403a"}
{"time":"2026-10-15T15:43:05.512155877Z","level":"INFO","msg":"resolving credential","provider":"k8s.io","namespace":"` + orgBeta + `","secret":"tenant-credential-model-anthropic","actor":"spiffe://substrate-actor.local/actor/` + orgBeta + `/session-01a1403b"}
not json`
	if got := credentialReads(logs, orgAlpha, time.Time{}); !slices.Equal(got, []string{orgAlpha}) {
		t.Errorf("%s's reads = %v", orgAlpha, got)
	}
	if got := credentialReads(logs, "agents-gamma-aaaaa", time.Time{}); got != nil {
		t.Errorf("an atespace without reads = %v", got)
	}
}

// A read logged before since, inside the wider log window, is not counted:
// an organization's own turn that answered just before a refused call.
func TestCredentialReadsSince(t *testing.T) {
	logs := `{"time":"2026-11-05T22:00:23.126Z","level":"INFO","msg":"resolving credential","provider":"k8s.io","namespace":"` + orgBeta + `","secret":"tenant-credential-model-anthropic","actor":"spiffe://substrate-actor.local/actor/` + orgBeta + `/session-01a1adba"}
{"time":"2026-11-05T22:00:27.500Z","level":"INFO","msg":"resolving credential","provider":"k8s.io","namespace":"` + orgBeta + `","secret":"tenant-credential-model-anthropic","actor":"spiffe://substrate-actor.local/actor/` + orgBeta + `/session-01a1adbb"}`
	if got := credentialReads(logs, orgBeta, time.Date(2026, 11, 5, 22, 0, 25, 0, time.UTC)); !slices.Equal(got, []string{orgBeta}) {
		t.Errorf("reads since 22:00:25 = %v, want the 22:00:27 read alone", got)
	}
	if got := credentialReads(logs, orgBeta, time.Date(2026, 11, 5, 22, 0, 28, 0, time.UTC)); got != nil {
		t.Errorf("reads since 22:00:28 = %v, want none", got)
	}
}

// The members are the first user of each member group, and the proof
// refuses a lab without one, or one whose member also reaches agents
// elsewhere (a viewer, a platform admin, a developer of the default
// organization).
func TestOrganizationsTestMembers(t *testing.T) {
	cfg := config.Default()
	if _, err := organizationsTestMembers(cfg); err == nil || !strings.Contains(err.Error(), "agentlab configure --organizations") {
		t.Errorf("without members: %v, want the configure hint", err)
	}
	cfg.EnsureTenantUsers()
	users, err := organizationsTestMembers(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if users[0].Email != "alice@lab.local" || users[1].Email != "bob@lab.local" || users[0].Groups[0] != config.GroupTenantA {
		t.Errorf("members %s %v, %s %v", users[0].Email, users[0].Groups, users[1].Email, users[1].Groups)
	}
	for _, group := range []string{viewerGroup, developersGroup, platformAdminsGroup} {
		c := config.Default()
		c.EnsureTenantUsers()
		c.FindUser("bob@lab.local").Groups = []string{config.GroupTenantB, group}
		if _, err := organizationsTestMembers(c); err == nil {
			t.Errorf("a member in %s accepted", group)
		}
	}
}

// The authorizer check passes only on the lab's shape and otherwise names
// the missing piece: the red verdict of a lab without the authorizer.
func TestControllerAuthorizationProblem(t *testing.T) {
	lab := map[string]string{
		authorizationModeKey:           authorizationModeKubernetes,
		authorizationGroupsClaimKey:    tenantsTestGroupsClaim,
		authorizationUsernamePrefixKey: apiserverUserPrefix,
		authorizationGroupsPrefixKey:   apiserverUserPrefix,
	}
	if p := controllerAuthorizationFrom(lab).problem(); p != "" {
		t.Errorf("the lab's shape: %s", p)
	}
	for name, tc := range map[string]struct {
		key, value, want string
	}{
		"no authorizer (kagent before 1.19)": {authorizationModeKey, "", `authorization mode "noop"`},
		"noop":                               {authorizationModeKey, "noop", "kagent.controller.authorization.mode kubernetes"},
		"no groups claim":                    {authorizationGroupsClaimKey, "", "reads the groups from claim"},
		"the fleet's empty group prefix":     {authorizationGroupsPrefixKey, "", "groupsPrefix"},
		"the fleet's empty user prefix":      {authorizationUsernamePrefixKey, "", "usernamePrefix"},
	} {
		data := maps.Clone(lab)
		data[tc.key] = tc.value
		if p := controllerAuthorizationFrom(data).problem(); !strings.Contains(p, tc.want) {
			t.Errorf("%s: %q, want it to name %q", name, p, tc.want)
		}
	}
}

// A Slack roster passes when it lists the member's organization's agent,
// its row naming the organization by its name (klaus-gateway reads it from
// the namespace's label through the API server), and nothing of another
// organization; the platform tenant's rows are not judged. A row that names
// the namespace instead says the gateway cannot read the API server.
func TestRosterProblem(t *testing.T) {
	const alpha = "alpha"
	ownRef, otherRef := orgAlpha+"/"+organizationsTestAgent, orgBeta+"/"+organizationsTestAgent
	good := map[string]string{
		kagentNamespace + "/assistant": "*assistant* · platform",
		ownRef:                         "*" + organizationsTestAgent + "* · " + alpha + " · default\nThrowaway agent.",
	}
	if p := rosterProblem(good, orgAlpha, alpha); p != "" {
		t.Errorf("a good roster: %s", p)
	}
	if got := slackRoster(good); rosterDiff(got, refSet{ownRef: true}) != "" {
		t.Errorf("slackRoster = %s", got)
	}
	withOther := maps.Clone(good)
	withOther[otherRef] = "*" + organizationsTestAgent + "* · namespace " + orgBeta
	unlabelled := maps.Clone(good)
	unlabelled[ownRef] = "*" + organizationsTestAgent + "*"
	// A gateway without access to the API server names the organization by
	// its namespace, which also holds the name.
	byNamespace := maps.Clone(good)
	byNamespace[ownRef] = "*" + organizationsTestAgent + "* · namespace " + orgAlpha
	for name, tc := range map[string]struct {
		rows map[string]string
		want string
	}{
		"another organization's agent":      {withOther, "another organization's"},
		"no tenant on the row":              {unlabelled, `names the tenant ""`},
		"the own organization by namespace": {byNamespace, `names the tenant "namespace ` + orgAlpha + `", want its organization "alpha"`},
		"the namespace's hint":              {byNamespace, "no access to the lab's API server"},
		"no row of their own":               {map[string]string{kagentNamespace + "/assistant": "x"}, "no row of " + ownRef},
	} {
		if p := rosterProblem(tc.rows, orgAlpha, alpha); !strings.Contains(p, tc.want) {
			t.Errorf("%s: %q, want %q", name, p, tc.want)
		}
	}
}

// The refusal must be the not-permitted note, name the other organization
// by its name (the same wording a member gets: the gateway reads it from the
// namespace's label) and say nothing was sent: a generic failure note would
// pass for a refusal otherwise. A refusal that names the namespace instead
// says the gateway cannot read the API server.
func TestRefusalProblem(t *testing.T) {
	const alpha, beta = "alpha", "beta"
	note := "You cannot use *agentlab-organizations* (" + beta + "): it is not one of the agents you have access to. Nothing was sent to it."
	if p := refusalProblem(note, beta); p != "" {
		t.Errorf("the gateway's note: %s", p)
	}
	for name, tc := range map[string]struct{ text, want string }{
		"a failure note":       {"Something went wrong talking to the agent.", "it is not the refusal"},
		"another organization": {strings.ReplaceAll(note, beta, alpha), `does not name the organization "beta"`},
		"by namespace":         {strings.ReplaceAll(note, "("+beta+")", "(namespace "+orgBeta+")"), "no access to the lab's API server"},
		"no nothing-sent":      {strings.ReplaceAll(note, "Nothing was sent to it.", ""), "Nothing was sent"},
	} {
		if p := refusalProblem(tc.text, beta); !strings.Contains(p, tc.want) {
			t.Errorf("%s: %q, want %q", name, p, tc.want)
		}
	}
}

// The muster check passes on a config.yaml whose selectors select both
// organization namespaces by their labels and the proof's MCPServer, and
// otherwise names the missing piece.
func TestMusterTenancyProblem(t *testing.T) {
	namespaces := map[string]labels.Set{
		"agents-agentlab-a": {organizationLabel: "agentlab-a"},
		"agents-agentlab-b": {organizationLabel: "agentlab-b"},
	}
	for name, tc := range map[string]struct {
		config string
		want   string
	}{
		"the organization label exists":      {"mcpServerNamespaceSelector:\n  matchExpressions:\n    - key: " + organizationLabel + "\n      operator: Exists\n", ""},
		"both organizations by name":         {"mcpServerNamespaceSelector:\n  matchExpressions:\n    - key: " + organizationLabel + "\n      operator: In\n      values: [agentlab-a, agentlab-b]\n", ""},
		"every namespace":                    {"mcpServerNamespaceSelector: {}\n", ""},
		"the proof's server selected":        {"mcpServerNamespaceSelector: {}\nmcpServerSelector:\n  matchLabels:\n    " + organizationsTestLabel + ": " + organizationsTestMark + "\n", ""},
		"unset":                              {"namespace: agent-platform\n", "without mcpServerNamespaceSelector"},
		"null":                               {"mcpServerNamespaceSelector: null\n", "without mcpServerNamespaceSelector"},
		"another label":                      {"mcpServerNamespaceSelector:\n  matchLabels:\n    team: a\n", "does not select namespace agents-agentlab-a"},
		"one organization only":              {"mcpServerNamespaceSelector:\n  matchLabels:\n    " + organizationLabel + ": agentlab-a\n", "does not select namespace agents-agentlab-b"},
		"an invalid operator":                {"mcpServerNamespaceSelector:\n  matchExpressions:\n    - key: a\n      operator: Near\n", "mcpServerNamespaceSelector is invalid"},
		"a list selects either organization": {"mcpServerNamespaceSelectors:\n- matchLabels:\n    " + organizationLabel + ": agentlab-a\n- matchLabels:\n    " + organizationLabel + ": agentlab-b\n", ""},
		"a list misses an organization":      {"mcpServerNamespaceSelectors:\n- matchLabels:\n    " + organizationLabel + ": agentlab-a\n", "does not select namespace agents-agentlab-b"},
		"an empty list":                      {"mcpServerNamespaceSelectors: []\n", "without mcpServerNamespaceSelector or mcpServerNamespaceSelectors"},
		"a null list entry":                  {"mcpServerNamespaceSelectors: [null]\n", "mcpServerNamespaceSelectors[0] needs matchLabels or matchExpressions"},
		"an empty list entry":                {"mcpServerNamespaceSelectors: [{}]\n", "mcpServerNamespaceSelectors[0] needs matchLabels or matchExpressions"},
		"the two selector forms":             {"mcpServerNamespaceSelector: {}\nmcpServerNamespaceSelectors: [{matchLabels: {team: a}}]\n", "set mcpServerNamespaceSelector or mcpServerNamespaceSelectors"},
		"the proof's server not selected":    {"mcpServerNamespaceSelector: {}\nmcpServerSelector:\n  matchLabels:\n    tier: gold\n", "does not select the proof's MCPServer"},
		"an invalid server selector":         {"mcpServerNamespaceSelector: {}\nmcpServerSelector:\n  matchExpressions:\n    - key: a\n      operator: Near\n", "mcpServerSelector is invalid"},
	} {
		tenancy, err := parseMusterTenancy(tc.config)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		p := tenancy.problem(namespaces, organizationMCPServerLabels)
		if tc.want == "" && p != "" || tc.want != "" && !strings.Contains(p, tc.want) {
			t.Errorf("%s: %q, want %q", name, p, tc.want)
		}
	}
}

// The values: agentPlatformOrganizations with the Organization CRD (the lab
// has no KaaS) and the LLM listener with the organizations on a chart that
// carries them, muster's MCPServer namespaces
// left to the chart; nothing of it below the chart floor or off; the
// tenants key and a hand-listed credential policy never in an install.
func TestPlatformValuesOrganizations(t *testing.T) {
	render := func(cfg *config.Config) map[string]any {
		out, err := renderTemplate(cfg, platformValuesTemplate, nil)
		if err != nil {
			t.Fatal(err)
		}
		var values map[string]any
		if err := yaml.Unmarshal(out, &values); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return values
	}
	on := config.Default()
	on.Platform.ChartVersion = config.OrganizationKindChartFloor.String()
	below := config.Default()
	below.Platform.ChartVersion = "4.186.0"
	off := config.Default()
	off.Platform.ChartVersion = config.OrganizationKindChartFloor.String()
	off.Platform.Organizations.Enabled = false
	musterAll := func(values map[string]any) any {
		chart, _ := values[componentMuster].(map[string]any)[componentMuster].(map[string]any)
		return chart["mcpServersInAllNamespaces"]
	}
	for name, tc := range map[string]struct {
		cfg *config.Config
		on  bool
	}{"on": {on, true}, "below the floor": {below, false}, "switched off": {off, false}} {
		values := render(tc.cfg)
		orgs, _ := values["agentPlatformOrganizations"].(map[string]any)
		routing, _ := values["llmRouting"].(map[string]any)
		crd, _ := orgs["organizationCRD"].(map[string]any)
		if got := orgs["enabled"] == true && crd["enabled"] == true && routing["enabled"] == true; got != tc.on {
			t.Errorf("%s: agentPlatformOrganizations %v, llmRouting %v; want the organizations, their CRD and the listener on: %v", name, values["agentPlatformOrganizations"], values["llmRouting"], tc.on)
		}
		if musterAll(values) != nil {
			t.Errorf("%s: muster.muster.mcpServersInAllNamespaces is %v; muster's namespace selector is the chart's", name, musterAll(values))
		}
		if !tc.on && (values["agentPlatformOrganizations"] != nil || values["llmRouting"] != nil || musterAll(values) != nil) {
			t.Errorf("%s: a part renders: %v %v %v", name, values["agentPlatformOrganizations"], values["llmRouting"], musterAll(values))
		}
		if values["tenants"] != nil {
			t.Errorf("%s: the retired tenants key renders: %v", name, values["tenants"])
		}
		// The operator's quota: the bare serviceaccounts key, which the API
		// server refuses, dropped (null) and counted under its count/ key.
		quota, _ := nestedValue(values, "agent-platform-operator", "objectQuota").(map[string]any)
		bare, dropped := quota[organizationQuotaResource]
		if got := dropped && bare == nil && quota[organizationQuotaKey] == "100"; got != tc.on {
			t.Errorf("%s: agent-platform-operator.objectQuota = %v, want %s dropped and %s counted: %v", name, quota, organizationQuotaResource, organizationQuotaKey, tc.on)
		}
		if sub, _ := values["substrate"].(map[string]any); sub["credentialProvider"] != nil {
			t.Errorf("%s: the lab lists credential policies by hand: %v", name, sub["credentialProvider"])
		}
	}
}

// muster's outbound.privateHosts lists the public part's MCP server fixture
// and, for the credentials part's tenant sign-in fixture, the host it points
// at (muster's own Service) and the host of its issuer (muster's public URL,
// without the port), while the organizations are on, on a chart whose muster
// takes the key (HACKS.md U53): muster calls an organization's MCPServer,
// its 401 probe included, and the issuer's endpoints only at a listed host.
// Nothing below that chart, whose muster's closed schema may refuse it, nor
// with the organizations off.
func TestPlatformValuesMusterPrivateHosts(t *testing.T) {
	privateHosts := func(cfg *config.Config) any {
		out, err := renderTemplate(cfg, platformValuesTemplate, nil)
		if err != nil {
			t.Fatal(err)
		}
		var values map[string]any
		if err := yaml.Unmarshal(out, &values); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		return nestedValue(values, componentMuster, componentMuster, "outbound", "privateHosts")
	}
	on := config.Default()
	on.Platform.ChartVersion = config.MusterOutboundChartFloor.String()
	below := config.Default()
	below.Platform.ChartVersion = config.OrganizationKindChartFloor.String()
	off := config.Default()
	off.Platform.ChartVersion = config.MusterOutboundChartFloor.String()
	off.Platform.Organizations.Enabled = false
	signIn, err := url.Parse(oauthFixtureURL)
	if err != nil {
		t.Fatal(err)
	}
	issuer, err := url.Parse(on.MusterBaseURL())
	if err != nil {
		t.Fatal(err)
	}
	want := []any{publicMCPHost, signIn.Hostname(), issuer.Hostname()}
	if got := privateHosts(on); !reflect.DeepEqual(got, want) {
		t.Errorf("on agent-platform %s: muster.muster.outbound.privateHosts = %v, want %v", config.MusterOutboundChartFloor, got, want)
	}
	for name, cfg := range map[string]*config.Config{"below the chart": below, "organizations off": off} {
		if got := privateHosts(cfg); got != nil {
			t.Errorf("%s: muster.muster.outbound.privateHosts = %v, want none", name, got)
		}
	}
}

// agent-manager's --multi-tenant as the chart writes it.
func TestMultiTenantArg(t *testing.T) {
	for args, want := range map[string]bool{
		"--multi-tenant=true":      true,
		"--multi-tenant":           true,
		"--multi-tenant=false":     false,
		"--port=8080":              false,
		"--multi-tenant-x=true":    false,
		"--multi-tenant=true --mt": true,
	} {
		if got := multiTenantArg(strings.Fields(args)); got != want {
			t.Errorf("%q: %v, want %v", args, got, want)
		}
	}
}

func TestMusterTenancySelfSignInProblem(t *testing.T) {
	for name, tc := range map[string]struct {
		config  string
		refused bool
	}{
		"private redirect URIs allowed": {"aggregator:\n  oauth:\n    server:\n      allowPrivateIPRedirectURIs: true\n", false},
		"private redirect URIs refused": {"aggregator:\n  oauth:\n    server:\n      allowPrivateIPRedirectURIs: false\n", true},
		"no OAuth server settings":      {"mcpServerNamespaceSelector: {}\n", true},
		"only localhost redirect URIs":  {"aggregator:\n  oauth:\n    server:\n      allowLocalhostRedirectURIs: true\n", true},
	} {
		t.Run(name, func(t *testing.T) {
			tenancy, err := parseMusterTenancy(tc.config)
			require.NoError(t, err)
			problem := tenancy.selfSignInProblem()
			if !tc.refused {
				require.Empty(t, problem)
				return
			}
			require.Contains(t, problem, "allowPrivateIPRedirectURIs off")
		})
	}
}
