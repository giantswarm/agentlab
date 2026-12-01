package lab

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	gpmrender "github.com/giantswarm/giantswarm-platform-manager/render"
	gpm "github.com/giantswarm/giantswarm-platform-manager/render/agentplatform"
	"gopkg.in/yaml.v3"
	rbacv1 "k8s.io/api/rbac/v1"

	"github.com/giantswarm/agentlab/internal/config"
)

// The A2A entry's Dex configuration and platform values come from
// giantswarm-platform-manager's agent-platform renderer, the code that
// renders them for an installation: the lab hands it an installation record
// shaped like the lab (a private installation on the 4 chart line, the lab's
// two issuers and its proof applications) and takes the dex-app patch and
// the agent-platform values it returns. Two values cannot be an
// installation's and are rewritten, nothing else:
//
//   - the installation's own issuer: gpm knows it as https://dex.<baseDomain>,
//     the lab Dex is https://dex.<domain>:<dexPort>/dex;
//   - the Kubernetes API server's audience: gpm names dex-k8s-authenticator,
//     the lab API server checks the client id kubernetes (--oidc-client-id,
//     fixed when the cluster is created).
//
// The lab adds its CA to the exchange connectors (both issuers serve lab-CA
// leaves, an installation's serve publicly trusted ones), and the fixtures
// gpm has no input for: the outside issuer itself and a client the entry
// does not accept.

const (
	// gpmA2AApplicationAudience is the audience gpm gives the installation
	// Dex's applications' tokens.
	gpmA2AApplicationAudience = "klaus-gateway-app"
	// gpmAPIServerAudience is the API server audience gpm renders for an
	// installation.
	gpmAPIServerAudience = config.DexK8sAuthenticatorClientID
	// gpmStaffConnector is the lab Dex's connector for its own people.
	gpmStaffConnector = "local"
	// gpmMusterClientKey and gpmAPIServerClientKey are dex-app's keys of the
	// clients the lab has under its own ids.
	gpmMusterClientKey    = componentMuster
	gpmAPIServerClientKey = "dexK8SAuthenticator"
	// gpmKagentSecret is the lab's secret of the kagent UI's Dex client gpm
	// renders; the lab runs no kagent UI login, the client is an audience.
	gpmKagentSecret     = "kagent-lab-secret" // #nosec G101 -- static throwaway lab credential, by design
	gpmKagentSecretName = "dex-client-kagent" // #nosec G101 -- the Secret's name gpm references
)

// gpmDexPatch is the part of gpm's dex-app values patch the lab uses.
type gpmDexPatch struct {
	OIDC struct {
		GrantTypes    []string `yaml:"grantTypes"`
		StaticClients map[string]struct {
			AllowedConnectors []string `yaml:"allowedConnectors"`
			TrustedPeers      []string `yaml:"trustedPeers"`
		} `yaml:"staticClients"`
		ExtraStaticClients yaml.Node `yaml:"extraStaticClients"`
		GiantSwarm         struct {
			Connectors yaml.Node `yaml:"connectors"`
		} `yaml:"giantswarm"`
	} `yaml:"oidc"`
}

type gpmClient struct {
	Name      string `yaml:"name"`
	SecretRef struct {
		Name string `yaml:"name"`
	} `yaml:"secretRef"`
	Public            bool     `yaml:"public"`
	RedirectURIs      []string `yaml:"redirectURIs"`
	GrantTypes        []string `yaml:"grantTypes"`
	AllowedConnectors []string `yaml:"allowedConnectors"`
	TrustedPeers      []string `yaml:"trustedPeers"`
}

type gpmConnector struct {
	ConnectorType string         `yaml:"connectorType"`
	ConnectorName string         `yaml:"connectorName"`
	GrantTypes    []string       `yaml:"grantTypes"`
	Config        map[string]any `yaml:"config"`
}

// a2aEntryDex is what dex.yaml.tmpl renders of the entry: gpm's grant
// types, connectors and clients as Dex config, and the additions to the
// lab's own clients.
type a2aEntryDex struct {
	GrantTypes []string
	// Connectors and Clients are YAML lists, one Dex connector or static
	// client per item, unindented.
	Connectors, Clients string
	// Musters and APIServer are gpm's additions to the clients the lab runs
	// under its own ids: agent-platform (muster's) and kubernetes (the API
	// server's).
	Muster, APIServer gpmClientPatch
}

type gpmClientPatch struct {
	AllowedConnectors, TrustedPeers []string
}

// The installation record gpm renders the lab's entry from, in the shape
// of its agent-platform definition's input (definitions/agent-platform).
type gpmInput struct {
	Installation           gpmInstallation `json:"installation"`
	Organizations          gpmEnabled      `json:"organizations"`
	Tenants                gpmTenants      `json:"tenants"`
	MusterMCPServerViewers []gpmSubject    `json:"musterMcpServerViewers"`
	KlausGateway           gpmKlausGateway `json:"klausGateway"`
}

type gpmInstallation struct {
	Name                    string        `json:"name"`
	BaseDomain              string        `json:"baseDomain"`
	Customer                string        `json:"customer"`
	Provider                string        `json:"provider"`
	Private                 bool          `json:"private"`
	ChartLine               string        `json:"chartLine"`
	MusterClientID          string        `json:"musterClientId"`
	KubernetesUsernameClaim string        `json:"kubernetesUsernameClaim"`
	PodCertificateRequest   bool          `json:"podCertificateRequest"`
	Federation              gpmFederation `json:"federation"`
}

type gpmFederation struct {
	Hubs    []string `json:"hubs"`
	Targets []string `json:"targets"`
}

type gpmEnabled struct {
	Enabled bool `json:"enabled"`
}

type gpmTenants struct {
	Platform struct {
		Users []gpmSubject `json:"users"`
	} `json:"platform"`
}

type gpmSubject struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type gpmKlausGateway struct {
	A2AServer gpm.A2AEntry `json:"a2aServer"`
}

// a2aEntryGPMInput is the installation record gpm renders the lab's entry
// from: a private installation on the 4 chart line on the lab's domain,
// usernames from email as the lab API server takes them, the lab's two
// issuers and its applications.
func a2aEntryGPMInput(cfg *config.Config, staff []string, apps []a2aEntryApp) gpmInput {
	in := gpmInput{
		Installation: gpmInstallation{
			Name: cfg.ClusterName, BaseDomain: cfg.Platform.Domain, Customer: "giantswarm", Provider: "capa",
			Private: true, ChartLine: "4", MusterClientID: config.AgentPlatformClientID,
			KubernetesUsernameClaim: emailClaim, PodCertificateRequest: true,
			Federation: gpmFederation{Hubs: []string{}, Targets: []string{}},
		},
		Organizations:          gpmEnabled{Enabled: true},
		MusterMCPServerViewers: []gpmSubject{{Kind: rbacv1.GroupKind, Name: "developers"}},
	}
	in.Tenants.Platform.Users = []gpmSubject{}
	labDex := &tmplData{Config: cfg}
	entry := gpm.A2AEntry{
		Enabled:           true,
		StaffConnectors:   staff,
		ExchangeSecretRef: gpm.A2ASecretRef{Name: a2aEntryExchangeSecretName, Key: a2aEntryExchangeSecretKey},
		Issuers: []gpm.A2AIssuer{
			{
				Name: a2aEntryLabIssuerName, Issuer: gpmOwnIssuer(cfg), Audience: gpmA2AApplicationAudience,
				ConnectorID: a2aEntryLabConnector, AllowedClients: a2aEntryAllowedClients(apps),
				JWKS: gpmJWKS(labDex.DexJWKSHost(), labDex.DexJWKSPort(), "/dex/keys"),
				Card: map[string]string{"tokenUrl": cfg.Issuer() + "/token"},
			},
			{
				Name: a2aEntryOutsideIssuerName, Issuer: cfg.GatewayURL(a2aEntryIdPPrefix), Audience: a2aEntryAudience,
				ConnectorID: a2aEntryOutsideConnector, AllowedClients: a2aEntryAllowedClients(a2aEntryOutsideApps),
				JWKS:               gpmJWKS(a2aEntryIdPPrefix+"."+cfg.Platform.Domain, 443, "/keys"),
				Card:               map[string]string{"tokenUrl": cfg.GatewayURL(a2aEntryIdPPrefix) + "/token"},
				TrustAssertedEmail: true,
			},
		},
	}
	for _, a := range apps {
		entry.Applications = append(entry.Applications, gpm.A2AApplication{ID: a.ID, Name: a.Name,
			SecretRef: gpm.A2ASecretRef{Name: a2aEntryAppSecretName(a.ID), Key: a2aEntryExchangeSecretKey}})
	}
	in.KlausGateway.A2AServer = entry
	return in
}

// gpmJWKS is a key set the entry fetches over TLS under the lab CA.
func gpmJWKS(host string, port int, path string) map[string]any {
	return map[string]any{"host": host, "port": port, "path": path, "tls": map[string]any{valuesEnabled: true, "caSecretName": labCASecret}}
}

// gpmDocument is the record as gpm's Render reads it: the decoded document.
func gpmDocument(in gpmInput) (map[string]any, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	return doc, json.Unmarshal(raw, &doc)
}

// gpmOwnIssuer is the installation's own issuer as gpm knows it.
func gpmOwnIssuer(cfg *config.Config) string { return "https://dex." + cfg.Platform.Domain }

// a2aEntryAppSecretName is the Secret gpm references for an application's
// client secret; the lab writes the secret into its Dex config itself.
func a2aEntryAppSecretName(id string) string { return "agentlab-" + id }

// gpmRender renders the lab's entry with gpm: the dex-app patch and the
// agent-platform values, both rewritten for the lab.
func gpmRender(cfg *config.Config, staff []string, apps []a2aEntryApp) (*gpmDexPatch, map[string]any, error) {
	doc, err := gpmDocument(a2aEntryGPMInput(cfg, staff, apps))
	if err != nil {
		return nil, nil, err
	}
	result, err := gpm.Render(doc, map[string]string{}, gpmrender.ModeCommit)
	if err != nil {
		return nil, nil, fmt.Errorf("giantswarm-platform-manager refuses the lab's A2A entry: %w", err)
	}
	var dexRaw, valuesRaw []byte
	for path, content := range result.Tree() {
		switch {
		case strings.HasSuffix(path, "/apps/dex-app/configmap-values.yaml.patch"):
			dexRaw = content
		case strings.HasSuffix(path, "/apps/agent-platform/configmap-values.yaml.patch"):
			valuesRaw = content
		}
	}
	if dexRaw == nil || valuesRaw == nil {
		return nil, nil, fmt.Errorf("giantswarm-platform-manager rendered no dex-app or agent-platform patch for the lab")
	}
	rewrite := gpmRewriter(cfg)
	if dexRaw, err = rewrite(dexRaw); err != nil {
		return nil, nil, fmt.Errorf("rewriting giantswarm-platform-manager's dex-app patch: %w", err)
	}
	if valuesRaw, err = rewrite(valuesRaw); err != nil {
		return nil, nil, fmt.Errorf("rewriting giantswarm-platform-manager's agent-platform patch: %w", err)
	}
	var dex gpmDexPatch
	if err := yaml.Unmarshal(dexRaw, &dex); err != nil {
		return nil, nil, fmt.Errorf("decoding giantswarm-platform-manager's dex-app patch: %w", err)
	}
	var values map[string]any
	if err := yaml.Unmarshal(valuesRaw, &values); err != nil {
		return nil, nil, fmt.Errorf("decoding giantswarm-platform-manager's agent-platform patch: %w", err)
	}
	return &dex, values, nil
}

// gpmRewriter replaces the two values the lab cannot share with an
// installation in every scalar value of a rendered document, whatever its
// style: the own issuer (alone or as a URL's prefix) and the API server
// audience. Mapping keys stay.
func gpmRewriter(cfg *config.Config) func([]byte) ([]byte, error) {
	own := gpmOwnIssuer(cfg)
	rewrite := func(v string) string {
		switch {
		case v == own:
			return cfg.Issuer()
		case strings.HasPrefix(v, own+"/"):
			return cfg.Issuer() + strings.TrimPrefix(v, own)
		case v == gpmAPIServerAudience:
			return config.KubernetesClientID
		}
		return v
	}
	var walk func(*yaml.Node)
	walk = func(n *yaml.Node) {
		switch n.Kind {
		case yaml.ScalarNode:
			n.Value = rewrite(n.Value)
		case yaml.MappingNode:
			for i := 1; i < len(n.Content); i += 2 {
				walk(n.Content[i])
			}
		default:
			for _, c := range n.Content {
				walk(c)
			}
		}
	}
	return func(raw []byte) ([]byte, error) {
		var doc yaml.Node
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return nil, err
		}
		walk(&doc)
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(&doc); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
}

// a2aEntryDexFor is the Dex side of gpm's render as the lab Dex runs it.
func a2aEntryDexFor(dex *gpmDexPatch, secrets map[string]string, caFile string) (*a2aEntryDex, error) {
	out := &a2aEntryDex{GrantTypes: dex.OIDC.GrantTypes}
	var connectors []map[string]any
	nodes := dex.OIDC.GiantSwarm.Connectors.Content
	for i := 0; i+1 < len(nodes); i += 2 {
		var c gpmConnector
		if err := nodes[i+1].Decode(&c); err != nil {
			return nil, err
		}
		c.Config["rootCAs"] = []string{caFile}
		connectors = append(connectors, map[string]any{fieldTypeKey: c.ConnectorType, "id": nodes[i].Value, nameKey: c.ConnectorName, "grantTypes": c.GrantTypes, "config": c.Config})
	}
	var clients []map[string]any
	nodes = dex.OIDC.ExtraStaticClients.Content
	for i := 0; i+1 < len(nodes); i += 2 {
		var c gpmClient
		if err := nodes[i+1].Decode(&c); err != nil {
			return nil, err
		}
		id := nodes[i].Value
		client := map[string]any{"id": id, nameKey: c.Name}
		if c.Public {
			client["public"] = true
		} else {
			secret, ok := secrets[c.SecretRef.Name]
			if !ok {
				return nil, fmt.Errorf("giantswarm-platform-manager's Dex client %s references Secret %s, which the lab has no secret for", id, c.SecretRef.Name)
			}
			client["secret"] = secret
		}
		for key, list := range map[string][]string{"redirectURIs": c.RedirectURIs, "grantTypes": c.GrantTypes, "allowedConnectors": c.AllowedConnectors, "trustedPeers": c.TrustedPeers} {
			if len(list) > 0 {
				client[key] = list
			}
		}
		clients = append(clients, client)
	}
	var err error
	if out.Connectors, err = yamlList(connectors); err != nil {
		return nil, err
	}
	if out.Clients, err = yamlList(clients); err != nil {
		return nil, err
	}
	muster := dex.OIDC.StaticClients[gpmMusterClientKey]
	api := dex.OIDC.StaticClients[gpmAPIServerClientKey]
	out.Muster = gpmClientPatch{AllowedConnectors: muster.AllowedConnectors, TrustedPeers: muster.TrustedPeers}
	out.APIServer = gpmClientPatch{AllowedConnectors: api.AllowedConnectors, TrustedPeers: api.TrustedPeers}
	return out, nil
}

func yamlList(items []map[string]any) (string, error) {
	if len(items) == 0 {
		return "", nil
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(items); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

// a2aEntryValuePaths are the agent-platform values the lab takes from gpm's
// render: the entry, klaus-gateway's key-set allowance, and the audiences
// kagent and muster accept, which the entry's exchanged token carries.
var (
	a2aEntryRoutePath  = []string{"klausGateway", "agentgatewayRoute"}
	a2aEntryValuePaths = [][]string{
		a2aEntryRoutePath,
		{a2aEntryRoutePath[0], "a2aServer"},
		a2aEntryKagentAudiencesPath,
		a2aEntryMusterAudiencesPath,
	}
	a2aEntryKagentAudiencesPath = []string{kagentNamespace, "controller", "auth", "audiences"}
	a2aEntryMusterAudiencesPath = []string{componentMuster, componentMuster, "oauth", "server", "trustedAudiences"}
	// a2aEntryExchangeAudiencesPath is the entry's exchange audiences.
	a2aEntryExchangeAudiencesPath = append(slices.Clone(a2aEntryRoutePath), "a2aServer", "exchange", "audiences")
)

// mergeA2AEntryValues sets gpm's values at a2aEntryValuePaths in the lab's
// rendered values. A list the lab renders too (muster's trusted audiences)
// keeps the lab's entries first: the lab's own proofs need them.
func mergeA2AEntryValues(rendered []byte, values map[string]any) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(rendered, &doc); err != nil {
		return nil, fmt.Errorf("decoding the lab's platform values: %w", err)
	}
	if len(doc.Content) == 0 {
		return rendered, nil
	}
	for _, path := range a2aEntryValuePaths {
		value, ok := lookupPath(values, path)
		if !ok {
			continue
		}
		var node yaml.Node
		if err := node.Encode(value); err != nil {
			return nil, err
		}
		target := ensurePath(doc.Content[0], path)
		if target.Kind == yaml.SequenceNode && node.Kind == yaml.SequenceNode {
			for _, item := range node.Content {
				if !slices.ContainsFunc(target.Content, func(have *yaml.Node) bool { return have.Value == item.Value }) {
					target.Content = append(target.Content, item)
				}
			}
			continue
		}
		*target = node
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func lookupPath(values map[string]any, path []string) (any, bool) {
	var cur any = values
	for _, key := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[key]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// ensurePath returns the value node at path in a mapping, creating empty
// mappings on the way; an absent leaf is an empty node to be filled.
func ensurePath(node *yaml.Node, path []string) *yaml.Node {
	for _, key := range path {
		if node.Kind != yaml.MappingNode {
			*node = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		}
		found := false
		for i := 0; i+1 < len(node.Content); i += 2 {
			if node.Content[i].Value == key {
				node, found = node.Content[i+1], true
				break
			}
		}
		if !found {
			value := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
			node = value
		}
	}
	return node
}
