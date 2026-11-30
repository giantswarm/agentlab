package lab

import (
	"errors"
	"fmt"
	"slices"

	"gopkg.in/yaml.v3"

	"github.com/giantswarm/agentlab/internal/config"
)

// vmManagerAllowUnsignedFlag is the init container's `image pull` flag that
// accepts a guest image without a vm-manager release's signature, what the
// chart renders for guestImage.allowUnsigned.
const vmManagerAllowUnsignedFlag = "--allow-unsigned"

// vmManagerTakesAllowUnsigned reports whether the vm-manager chart the lab
// installs takes guestImage.allowUnsigned, the opt-out a local guest image
// build needs: a vm-manager that verifies the guest image's signature
// refuses the lab registry's unsigned copy without it, and a chart from
// before that check refuses the key (its guestImage block is closed). The
// chart decides, not a version: its component release is rendered once more,
// at the version it resolves to, with the key set, and takes it when the
// render passes and its init container pulls with --allow-unsigned.
func vmManagerTakesAllowUnsigned(cfg *config.Config, roster *platformRoster) (bool, error) {
	i := slices.IndexFunc(roster.releases, func(rel fluxRelease) bool { return rel.Name == vmManagerMCPServer })
	if i < 0 {
		return false, nil
	}
	probe := roster.releases[i]
	values, err := withGuestImageAllowUnsigned(probe.Values)
	if err != nil {
		return false, fmt.Errorf("the %s release's values: %w", vmManagerMCPServer, err)
	}
	probe.Values = values
	var rendered string
	err = retryUnreachable("rendering "+vmManagerMCPServer+" with guestImage.allowUnsigned", func() (err error) {
		rendered, _, err = renderFluxRelease(probe, componentAPIVersions(cfg))
		return err
	})
	var rejection *schemaRejection
	if errors.As(err, &rejection) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return renderedGuestImageAllowsUnsigned(rendered), nil
}

// withGuestImageAllowUnsigned is a release's inlined values with
// guestImage.allowUnsigned on.
func withGuestImageAllowUnsigned(raw []byte) ([]byte, error) {
	vals, err := helmValues(raw)
	if err != nil {
		return nil, err
	}
	guestImage, _ := vals["guestImage"].(map[string]any)
	if guestImage == nil {
		guestImage = map[string]any{}
	}
	guestImage["allowUnsigned"] = true
	vals["guestImage"] = guestImage
	return yaml.Marshal(vals)
}

// renderedGuestImageAllowsUnsigned reports whether the vm-manager component's
// render pulls its guest image with --allow-unsigned.
func renderedGuestImageAllowsUnsigned(rendered string) bool {
	for _, d := range renderedDeployments(rendered) {
		for _, c := range d.Spec.Template.Spec.InitContainers {
			if c.Name == vmManagerGuestImageInit && slices.Contains(c.Args, vmManagerAllowUnsignedFlag) {
				return true
			}
		}
	}
	return false
}
