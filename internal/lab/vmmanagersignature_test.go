package lab

import (
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/giantswarm/agentlab/internal/config"
)

// localBuildDigest is a local guest image build's digest in the probes' values.
const localBuildDigest = "sha256:0123"

// guestImageChart lays out a vm-manager-shaped chart: a Deployment whose
// guest-image init container pulls the configured image, adding
// --allow-unsigned for guestImage.allowUnsigned when flag is set, under a
// schema whose guestImage block is closed to every key but known.
func guestImageChart(t *testing.T, dir, name string, known []string, flag bool) string {
	t.Helper()
	props := ""
	for _, k := range known {
		props += `, "` + k + `": {}`
	}
	args := `["image", "pull", "{{ .Values.guestImage.registry }}/vm-manager-guest-image@{{ .Values.guestImage.digest }}"{{ if .Values.guestImage.plainHTTP }}, "--plain-http"{{ end }}`
	if flag {
		args += `{{ if .Values.guestImage.allowUnsigned }}, "--allow-unsigned"{{ end }}`
	}
	args += `]`
	return writeChartFiles(t, dir, name, map[string]string{
		chartYAML:   "apiVersion: v2\nname: vm-manager\nversion: 0.29.0\n",
		chartValues: "guestImage:\n  registry: gsoci.azurecr.io\n  digest: \"\"\n  plainHTTP: false\n",
		chartSchema: `{"$schema": "http://json-schema.org/schema#", "type": "object", "properties": {"guestImage": {"type": "object", "additionalProperties": false, "properties": {"registry": {}, "digest": {}, "plainHTTP": {}` + props + `}}}}`,
		"templates/deploy.yaml": `apiVersion: apps/v1
kind: Deployment
metadata:
  name: vm-manager
spec:
  template:
    spec:
      initContainers:
        - name: guest-image
          image: gsoci.azurecr.io/giantswarm/vm-manager:0.29.0
          args: ` + args + `
      containers:
        - name: vm-manager
          image: gsoci.azurecr.io/giantswarm/vm-manager:0.29.0
`,
	})
}

// TestVMManagerTakesAllowUnsigned: the chart decides. One whose closed
// guestImage block knows no allowUnsigned (before the signature check)
// refuses the key and is left without it; one that takes the key and renders
// --allow-unsigned gets it; one that takes the key but renders nothing for it
// is left without it too.
func TestVMManagerTakesAllowUnsigned(t *testing.T) {
	dir := isolateHelm(t)
	values := []byte("guestImage:\n  registry: agentlab-registry:5000\n  digest: sha256:0123\n  plainHTTP: true\n")
	for _, tc := range []struct {
		name  string
		known []string
		flag  bool
		want  bool
	}{
		{name: "before-check", want: false},
		{name: "with-check", known: []string{"allowUnsigned"}, flag: true, want: true},
		{name: "key-ignored", known: []string{"allowUnsigned"}, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roster := &platformRoster{releases: []fluxRelease{{
				Name: vmManagerMCPServer, Namespace: platformNamespace,
				URL: "oci://agentlab-registry:5000/charts/vm-manager", Version: "0.29.0",
				LocalChart: guestImageChart(t, dir, tc.name, tc.known, tc.flag),
				Values:     values,
			}}}
			got, err := vmManagerTakesAllowUnsigned(&config.Config{}, roster)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("takes allowUnsigned = %v, want %v", got, tc.want)
			}
		})
	}
	// No vm-manager release in the roster: nothing to take it.
	if got, err := vmManagerTakesAllowUnsigned(&config.Config{}, &platformRoster{}); err != nil || got {
		t.Errorf("without a vm-manager release: %v, %v", got, err)
	}
}

// TestWithGuestImageAllowUnsigned: the key joins the release's guestImage
// block, which keeps its other keys, or a new one.
func TestWithGuestImageAllowUnsigned(t *testing.T) {
	raw, err := withGuestImageAllowUnsigned([]byte("guestImage:\n  digest: sha256:0123\nother: left-alone\n"))
	if err != nil {
		t.Fatal(err)
	}
	vals, err := helmValues(raw)
	if err != nil {
		t.Fatal(err)
	}
	guestImage, _ := vals["guestImage"].(map[string]any)
	if guestImage["allowUnsigned"] != true || guestImage["digest"] != localBuildDigest || vals["other"] != "left-alone" {
		t.Errorf("values after the probe's change: %v", vals)
	}
	if raw, err = withGuestImageAllowUnsigned(nil); err != nil {
		t.Fatal(err)
	}
	if vals, err = helmValues(raw); err != nil {
		t.Fatal(err)
	}
	if guestImage, _ := vals["guestImage"].(map[string]any); guestImage["allowUnsigned"] != true {
		t.Errorf("empty values after the probe's change: %v", vals)
	}
}

// TestRenderedGuestImageAllowsUnsigned: the init container's flag is read
// off the render.
func TestRenderedGuestImageAllowsUnsigned(t *testing.T) {
	const ref = "agentlab-registry:5000/vm-manager-guest-image:dev@sha256:0123"
	if !renderedGuestImageAllowsUnsigned(guestImageRender(ref, "--plain-http", vmManagerAllowUnsignedFlag)) {
		t.Error("the flag was not read off the render")
	}
	if renderedGuestImageAllowsUnsigned(guestImageRender(ref, "--plain-http")) {
		t.Error("a render without the flag reads as allowing unsigned images")
	}
}

// TestVMManagerGuestImageAllowUnsignedValue: the lab's values carry
// guestImage.allowUnsigned for a local build only where the chart takes it.
func TestVMManagerGuestImageAllowUnsignedValue(t *testing.T) {
	cfg := config.Default()
	cfg.Platform.VMManager.Enabled = true
	for _, allow := range []bool{false, true} {
		out, err := renderTemplate(cfg, platformValuesTemplate, func(d *tmplData) {
			d.VMManagerGuestImage = &vmManagerGuestImage{Registry: "agentlab-registry:5000", Repository: vmManagerGuestImageRepository, Tag: vmManagerGuestImageTag, Digest: localBuildDigest, AllowUnsigned: allow}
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
		got, set := values.VMManager.GuestImage["allowUnsigned"]
		if set != allow || (allow && got != true) {
			t.Errorf("AllowUnsigned %v: guestImage %v", allow, values.VMManager.GuestImage)
		}
		if values.VMManager.GuestImage["plainHTTP"] != true {
			t.Errorf("AllowUnsigned %v: the block lost plainHTTP: %v", allow, values.VMManager.GuestImage)
		}
	}
}
