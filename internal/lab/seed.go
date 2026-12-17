package lab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/durationpb"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/retry"

	"github.com/giantswarm/agentlab/internal/config"
	apiv1alpha1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1alpha1"
)

// The seed: a kagent installation's state of every kind a release step has
// to carry, made through the surfaces that make it in production (the
// controller's gRPC API as the person, A2A turns, the CRs), each item
// recorded in a manifest with what a later check asks and expects. The
// manifest is what a check after an upgrade or a rollback reads.

const (
	// seedLabel marks every object the seed creates, its value the run.
	seedLabel = "agentlab.giantswarm.io/seed"
	// seedDir is where the seeded conversations of the kagent Harness write
	// their file; seedCodingDir the coding Harnesses', whose runtime user
	// owns only its workspace and home under /data.
	seedDir       = "/data/agentlab-seed"
	seedCodingDir = "/data/workspace/agentlab-seed"
	// seedPushURL is the push callback of the undelivered registration:
	// TEST-NET-1 (RFC 5737), public by the controller's check and never
	// routed, so its outbox stays undelivered.
	seedPushURL = "https://192.0.2.1/agentlab-seed-push"
	// seedShareTTL is the expiry of the seeded shares.
	seedShareTTL = 30 * 24 * time.Hour
	// seedSchedule is the seeded schedule's cron: daily, so it fires after
	// an upgrade done the same day.
	seedSchedule = "0 3 * * *"
	// seedSystemPrompt is the seeded agents' instruction.
	seedSystemPrompt = "You are a terse assistant of the agentlab seed. Use your bash tool when asked to run a command. Answer in one short line."
	// seedToolImage is the tool the tool-image Harness mounts, its tag
	// resolved to its digest at the registry.
	seedToolImage = "gsoci.azurecr.io/giantswarm/kubectl:v1.37.4"
	// seedEmbeddingModel is the memory Harness's embedding model on Vertex
	// AI, 768 dimensions as the controller's memory table stores.
	seedEmbeddingModel = "text-embedding-005"
	// seedRequeueWait is how long a re-applied Agent's stale failure is
	// given to clear before it counts.
	seedRequeueWait = 20 * time.Second
	// seedMCPService is the approval fixture's Service.
	seedMCPService = "agentlab-seed-mcp"
	// kagentMemoryDatabase is the database of kagent's memory table.
	kagentMemoryDatabase = "kagent_v2"
	// controllerGRPCPort is the controller's gRPC port behind its Service.
	controllerGRPCPort = 8083
)

// Seed item kinds the manifest repeats.
const (
	seedKindAgent   = "Agent"
	seedKindSession = "Session"
)

// Seed item results.
const (
	seedSeeded  = "seeded"
	seedSkipped = "skipped"
	seedFailed  = "failed"
)

// SeedOptions configures agentlab seed.
type SeedOptions struct {
	// Out is the manifest file; its share tokens go beside it, mode 0600.
	Out string
	// Run is the seedLabel value and the objects' name prefix.
	Run string
	// ShareWith is the lab user the shares are checked as.
	ShareWith string
	// ModelConfig is the seeded agents' model (default: the lab's default).
	ModelConfig string
	// Adopt is a label selector of Agents and ModelConfigs made before the
	// seed that the manifest records too.
	Adopt string
	// AdoptSessions are kept sessions of adopted Agents with their codeword.
	AdoptSessions map[string]string
	// ReadyTimeout bounds each agent's golden boot.
	ReadyTimeout time.Duration
	// Only runs these steps (SeedSteps) into the manifest at Out, keeping
	// its other items; empty runs every step into a new manifest.
	Only []string
}

// SeedSteps are the seed's steps in the order they run.
var SeedSteps = []string{seedStepConversations, seedStepPaused, seedStepShares, seedStepSchedule, seedStepPush, seedStepMemory, seedStepToolImage, seedStepShapes, seedStepAdopt}

// The seed's steps.
const (
	seedStepConversations = "conversations"
	seedStepPaused        = "paused"
	seedStepShares        = "shares"
	seedStepSchedule      = "schedule"
	seedStepPush          = "push"
	seedStepMemory        = "memory"
	seedStepToolImage     = "tool-image"
	seedStepShapes        = "shapes"
	seedStepAdopt         = "adopt"
)

// seedAPIVersion is the version of the kagent kinds the seed reads.
const seedAPIVersion = "v1alpha3"

// SeedManifest is what agentlab seed writes.
type SeedManifest struct {
	Lab         string     `json:"lab"`
	Kagent      string     `json:"kagent"`
	Run         string     `json:"run"`
	Creator     string     `json:"creator"`
	ShareWith   string     `json:"shareWith,omitempty"`
	ModelConfig string     `json:"modelConfig"`
	CreatedAt   time.Time  `json:"createdAt"`
	Items       []SeedItem `json:"items"`
}

// SeedItem is one seeded thing and how to check it.
type SeedItem struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
	Harness   string `json:"harness,omitempty"`
	SessionID string `json:"sessionId,omitempty"`
	TaskID    string `json:"taskId,omitempty"`
	State     string `json:"state,omitempty"`
	Codeword  string `json:"codeword,omitempty"`
	File      string `json:"file,omitempty"`
	Marker    string `json:"marker,omitempty"`
	// Check is the prompt a later check sends, Expect what its answer
	// holds.
	Check  string   `json:"check,omitempty"`
	Expect []string `json:"expect,omitempty"`
	// ShareID, Permission and ExpiresAt describe a share; its token is in
	// the tokens file under the item's ID.
	ShareID    string     `json:"shareId,omitempty"`
	Permission string     `json:"permission,omitempty"`
	ExpiresAt  *time.Time `json:"expiresAt,omitempty"`
	ScheduleID string     `json:"scheduleId,omitempty"`
	Result     string     `json:"result"`
	Reason     string     `json:"reason,omitempty"`
}

// seedRun is one agentlab seed.
type seedRun struct {
	cfg      *config.Config
	opts     SeedOptions
	user     *config.User
	token    string
	api      *kagentAPI
	manifest SeedManifest
	tokens   map[string]string
}

// Seed seeds the lab's kagent with the state an upgrade must carry and
// writes the manifest. Every item is tried; the run fails when one failed.
func Seed(cfg *config.Config, email string, opts SeedOptions) error {
	user := cfg.FindUser(email)
	if user == nil {
		return fmt.Errorf("no lab user %q in agentlab.yaml", email)
	}
	if opts.ShareWith != "" && cfg.FindUser(opts.ShareWith) == nil {
		return fmt.Errorf("no lab user %q in agentlab.yaml to share with", opts.ShareWith)
	}
	if opts.Run == "" {
		opts.Run = "seed"
	}
	if errs := validLabelValue(opts.Run); errs != "" {
		return fmt.Errorf("--run %q: %s", opts.Run, errs)
	}
	for _, only := range opts.Only {
		if !slices.Contains(SeedSteps, only) {
			return fmt.Errorf("--only %q: the steps are %s", only, strings.Join(SeedSteps, ", "))
		}
	}
	if opts.ReadyTimeout == 0 {
		opts.ReadyTimeout = 10 * time.Minute
	}
	r := &seedRun{cfg: cfg, opts: opts, user: user, tokens: map[string]string{}}
	return r.seed()
}

func (r *seedRun) seed() error {
	step("Logging in as %s", r.user.Email)
	token, err := passwordGrant(r.cfg, config.AgentPlatformClientID, config.AgentPlatformClientSecret, r.user.Email, r.user.Password, musterLoginScopes)
	if err != nil {
		return err
	}
	r.token = token
	if r.opts.ModelConfig == "" {
		if r.opts.ModelConfig, err = labDefaultModelConfig(r.cfg, token); err != nil {
			return err
		}
	}
	if r.api, err = dialKagentAPI(r.cfg, token); err != nil {
		return err
	}
	defer r.api.close()
	running, err := readKagentRunning()
	if err != nil {
		return err
	}
	r.manifest = SeedManifest{
		Lab: r.cfg.ClusterName, Kagent: running.kagent, Run: r.opts.Run, Creator: r.user.Email,
		ShareWith: r.opts.ShareWith, ModelConfig: r.opts.ModelConfig, CreatedAt: time.Now().UTC(),
	}
	if len(r.opts.Only) > 0 {
		if err := r.loadEarlier(); err != nil {
			return err
		}
	}
	steps := []struct {
		name, title string
		do          func() error
	}{
		{seedStepConversations, "Agents on each Harness with a running and a suspended conversation, ModelConfig " + r.opts.ModelConfig, r.allConversations},
		{seedStepPaused, "A conversation paused at input-required on a tool approval", func() error { r.paused(); return nil }},
		{seedStepShares, "Shares of the kagent conversation", func() error { r.shares(); return nil }},
		{seedStepSchedule, "A schedule", func() error { r.schedule(); return nil }},
		{seedStepPush, "A push registration whose outbox stays undelivered", func() error { r.push(); return nil }},
		{seedStepMemory, "Long-term memory", func() error { r.memory(); return nil }},
		{seedStepToolImage, "A conversation on a Harness with a tool image", func() error { r.toolImage(); return nil }},
		{seedStepShapes, "Agents of the shapes a conversion rewrites", func() error { r.shapes(); return nil }},
		{seedStepAdopt, "Objects made before the seed (" + r.opts.Adopt + ")", func() error {
			if r.opts.Adopt != "" {
				r.adopt()
			}
			return nil
		}},
	}
	for _, s := range steps {
		if len(r.opts.Only) > 0 && !slices.Contains(r.opts.Only, s.name) {
			continue
		}
		step("%s", s.title)
		if err := s.do(); err != nil {
			return err
		}
	}
	return r.write()
}

// allConversations seeds the conversations of each Harness: kagent,
// claude, and codex where the kagent namespace has a model it runs.
func (r *seedRun) allConversations() error {
	harnesses, err := seedHarnesses()
	if err != nil {
		return err
	}
	for _, h := range []string{kagentHarness, config.CodingRuntimeClaude, config.CodingRuntimeCodex} {
		if !slices.Contains(harnesses, h) {
			r.add(SeedItem{ID: "agent/" + h, Kind: seedKindAgent, Harness: h, Result: seedSkipped,
				Reason: fmt.Sprintf("no Harness %s in %s (codex: platform.coding.harnesses)", h, kagentNamespace)})
			continue
		}
		model, reason := r.harnessModel(h)
		if model == "" {
			r.add(SeedItem{ID: "agent/" + h, Kind: seedKindAgent, Harness: h, Result: seedSkipped, Reason: reason})
			continue
		}
		r.conversations(h, model)
	}
	return nil
}

// loadEarlier starts from the manifest and tokens at Out: --only replaces
// the items of the steps it runs and keeps the rest.
func (r *seedRun) loadEarlier() error {
	earlier, err := ReadSeedManifest(r.opts.Out)
	if err != nil {
		return fmt.Errorf("--only adds to the manifest at --out: %w", err)
	}
	if earlier.Run != r.opts.Run {
		return fmt.Errorf("the manifest %s is of the run %q, not %q", r.opts.Out, earlier.Run, r.opts.Run)
	}
	r.manifest.Items = earlier.Items
	r.manifest.CreatedAt = earlier.CreatedAt
	if raw, err := os.ReadFile(seedTokensFile(r.opts.Out)); err == nil {
		if err := json.Unmarshal(raw, &r.tokens); err != nil {
			return fmt.Errorf("reading %s: %w", seedTokensFile(r.opts.Out), err)
		}
	}
	return nil
}

// seedHarnesses are the Harnesses of the kagent namespace.
func seedHarnesses() ([]string, error) {
	k, err := labKube()
	if err != nil {
		return nil, err
	}
	list, err := k.dynamic.Resource(harnessGVR()).Namespace(kagentNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing Harnesses in %s: %w", kagentNamespace, err)
	}
	var names []string
	for _, h := range list.Items {
		names = append(names, h.GetName())
	}
	slices.Sort(names)
	return names, nil
}

func harnessGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: kagentAPIGroup, Version: seedAPIVersion, Resource: "harnesses"}
}

// add records an item and says what happened to it.
func (r *seedRun) add(item SeedItem) {
	switch item.Result {
	case seedFailed:
		note("FAILED %s: %s", item.ID, item.Reason)
	case seedSkipped:
		note("skipped %s: %s", item.ID, item.Reason)
	default:
		note("seeded %s%s", item.ID, seedItemDetail(item))
	}
	r.manifest.Items = replaceItem(r.manifest.Items, item)
}

// replaceItem puts the item in place of the one of its ID, or appends it.
func replaceItem(items []SeedItem, item SeedItem) []SeedItem {
	if i := slices.IndexFunc(items, func(it SeedItem) bool { return it.ID == item.ID }); i >= 0 {
		items[i] = item
		return items
	}
	return append(items, item)
}

func seedItemDetail(item SeedItem) string {
	var parts []string
	if item.SessionID != "" {
		parts = append(parts, "session "+item.SessionID)
	}
	if item.State != "" {
		parts = append(parts, item.State)
	}
	if item.Reason != "" {
		parts = append(parts, item.Reason)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// name is a seeded object's name.
func (r *seedRun) name(suffix string) string {
	return r.opts.Run + "-" + suffix
}

func (r *seedRun) labels() string {
	return fmt.Sprintf("    %s: %s\n", seedLabel, r.opts.Run)
}

// conversationTemplate is the AgentTemplate of a seeded conversation
// Agent, named as the Agent (waitAgentReadyOn reads both by one name): the
// bash tool (bashToolSkills) for the files on the durable volume.
func (r *seedRun) conversationTemplate(name string) string {
	return r.conversationTemplateOn(name, r.opts.ModelConfig)
}

// conversationTemplateOn is conversationTemplate on the named ModelConfig.
func (r *seedRun) conversationTemplateOn(name, model string) string {
	return fmt.Sprintf(`apiVersion: %[1]s
kind: AgentTemplate
metadata:
  name: %[2]s
  namespace: %[3]s
  labels:
%[4]sspec:
  description: "agentlab seed: conversations an upgrade must carry"
  modelConfig:
    name: %[5]s
  systemPrompt: %[6]q
%[7]s---
`, agentTemplateAPIVersion, name, kagentNamespace, r.labels(), model, seedSystemPrompt, bashToolSkills())
}

// harnessModel is the ModelConfig the Harness's seeded Agent runs on: the
// seed's own, except on codex, which runs OpenAI's models only, the first
// OpenAI ModelConfig of the kagent namespace; "" and the reason when there
// is none.
func (r *seedRun) harnessModel(harness string) (string, string) {
	if harness != config.CodingRuntimeCodex {
		return r.opts.ModelConfig, ""
	}
	k, err := labKube()
	if err != nil {
		return "", err.Error()
	}
	list, err := k.dynamic.Resource(seedModelConfigGVR()).Namespace(kagentNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return "", err.Error()
	}
	for _, mc := range list.Items {
		if provider, _, _ := unstructured.NestedString(mc.Object, "spec", "provider"); provider == "OpenAI" {
			return mc.GetName(), ""
		}
	}
	return "", "codex runs OpenAI models only and the kagent namespace has no OpenAI ModelConfig (an API key, or platform.chatgptSubscription with a person's login)"
}

// conversationAgent is a seeded Agent on the Harness with its own
// conversation template.
func (r *seedRun) conversationAgent(name, harness, extra string) string {
	return r.conversationTemplate(name) + r.agentYAML(name, name, harness, extra)
}

// agentYAML is a seeded Agent pairing a template with a Harness; extra is
// spec lines (two-space indented) added after them.
func (r *seedRun) agentYAML(name, template, harness, extra string) string {
	return fmt.Sprintf(`apiVersion: %s
kind: Agent
metadata:
  name: %s
  namespace: %s
  labels:
%sspec:
  templateRef:
    name: %s
  harnessRef:
    name: %s
%s`, kagentAPIVersion, name, kagentNamespace, r.labels(), template, harness, extra)
}

// bootAgent applies an Agent and waits for its golden boot.
func (r *seedRun) bootAgent(manifest, name, harness string) error {
	if _, err := applyManifests(context.Background(), []byte(manifest)); err != nil {
		return err
	}
	boot, err := waitAgentReadyOn(name, harness, r.opts.ReadyTimeout)
	if err == nil && boot.terminal {
		// A re-applied Agent can carry the failure of its previous spec
		// until the controller reconciles the new one.
		time.Sleep(seedRequeueWait)
		boot, err = waitAgentReadyOn(name, harness, r.opts.ReadyTimeout)
	}
	if err != nil {
		return err
	}
	if !boot.ready {
		return fmt.Errorf("agent %s not Ready within %s: %s", name, r.opts.ReadyTimeout, boot.reason)
	}
	return nil
}

// conversations seeds an Agent on the Harness with a running and a
// suspended conversation, each a codeword turn and a file on the durable
// volume.
func (r *seedRun) conversations(harness, model string) {
	name := r.name(harness)
	if err := r.bootAgent(r.conversationTemplateOn(name, model)+r.agentYAML(name, name, harness, ""), name, harness); err != nil {
		r.add(SeedItem{ID: "agent/" + harness, Kind: seedKindAgent, Namespace: kagentNamespace, Name: name, Harness: harness, Result: seedFailed, Reason: err.Error()})
		return
	}
	r.add(SeedItem{ID: "agent/" + harness, Kind: seedKindAgent, Namespace: kagentNamespace, Name: name, Harness: harness, Result: seedSeeded,
		Check: newConversationPrompt, Expect: []string{newConversationAnswer}})
	for _, state := range []string{"running", "suspended"} {
		r.add(r.conversation(name, harness, state))
	}
}

// conversation is one seeded conversation of the Agent.
func (r *seedRun) conversation(agent, harness, state string) SeedItem {
	item := SeedItem{ID: "session/" + harness + "/" + state, Kind: seedKindSession, Namespace: kagentNamespace, Name: agent, Harness: harness, State: state}
	ctx, cancel := context.WithTimeout(context.Background(), 4*kagentTurnTimeout)
	defer cancel()
	session, err := r.api.createSession(ctx, agent, uuid.NewString())
	if err != nil {
		return failed(item, err)
	}
	item.SessionID = session.GetId()
	item.Codeword = "seed-" + randHex(4)
	dir := seedDir
	if harness != kagentHarness {
		dir = seedCodingDir
	}
	item.File = dir + "/" + state
	item.Marker = "agentlab-seed " + randHex(8)
	if _, err := r.turn(ctx, session, codewordPrompt(item.Codeword)); err != nil {
		return failed(item, fmt.Errorf("the codeword turn: %w", err))
	}
	reply, err := r.turn(ctx, session, writeMarkerPrompt(dir, item.File, item.Marker))
	if err != nil {
		return failed(item, fmt.Errorf("the file turn: %w", err))
	}
	if !strings.Contains(reply, item.Marker) {
		return failed(item, fmt.Errorf("the agent did not write %s: %s", item.File, excerpt(reply, 200)))
	}
	item.Check = resumePrompt(item.File)
	item.Expect = []string{item.Codeword, item.Marker}
	if state == "suspended" {
		suspended, err := r.api.suspendSession(ctx, item.SessionID)
		if err == nil {
			suspended, err = awaitSessionSuspended(ctx, r.api, suspended)
		}
		if err != nil {
			return failed(item, fmt.Errorf("suspending: %w", err))
		}
		item.Reason = sessionState(suspended)
	}
	item.Result = seedSeeded
	return item
}

func failed(item SeedItem, err error) SeedItem {
	item.Result = seedFailed
	item.Reason = err.Error()
	return item
}

func (r *seedRun) turn(ctx context.Context, session *apiv1alpha1.Session, prompt string) (string, error) {
	t, err := r.api.turn(ctx, session, userMessage(prompt))
	if err != nil {
		return "", err
	}
	return t.completedText()
}

// paused seeds a conversation whose task waits at input-required for the
// person's decision on a tool call of the approval fixture (muster serves
// only the Agents agent-manager bound, and mcp-kubernetes wants a token).
// The fixture's container and Service stay after the run, so the decision
// can still be taken after an upgrade.
func (r *seedRun) paused() {
	item := SeedItem{ID: "session/kagent/paused", Kind: seedKindSession, Namespace: kagentNamespace, Name: r.name("approval"), Harness: kagentHarness, State: "paused"}
	mcpURL, err := r.startSeedMCP()
	if err != nil {
		r.add(failed(item, err))
		return
	}
	template := fmt.Sprintf(`apiVersion: %[1]s
kind: RemoteMCPServer
metadata:
  name: %[2]s
  namespace: %[3]s
  labels:
%[4]sspec:
  description: "agentlab seed: the lab's Kubernetes MCP server, unauthenticated on the cluster network"
  protocol: STREAMABLE_HTTP
  url: %[6]s
---
apiVersion: %[1]s
kind: AgentTemplate
metadata:
  name: %[2]s
  namespace: %[3]s
  labels:
%[4]sspec:
  description: "agentlab seed: a tool call that waits for approval"
  modelConfig:
    name: %[5]s
  systemPrompt: "You are the agentlab seed's approval agent. When asked, call the requested tool at once."
  tools:
    - mcp:
        server:
          kind: RemoteMCPServer
          name: %[2]s
        requireApproval: true
---
`, agentTemplateAPIVersion, item.Name, kagentNamespace, r.labels(), r.opts.ModelConfig, mcpURL)
	if err := r.bootAgent(template+r.agentYAML(item.Name, item.Name, kagentHarness, ""), item.Name, kagentHarness); err != nil {
		r.add(failed(item, err))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*kagentTurnTimeout)
	defer cancel()
	session, err := r.api.createSession(ctx, item.Name, uuid.NewString())
	if err != nil {
		r.add(failed(item, err))
		return
	}
	item.SessionID = session.GetId()
	marker := "seed-paused-" + randHex(4)
	t, err := r.api.turn(ctx, session, userMessage("Call the read_marker tool now with the marker "+marker+". Do not answer before calling it."))
	if err != nil {
		r.add(failed(item, err))
		return
	}
	if t.state() != a2a.TaskStateInputRequired || t.approval == nil {
		r.add(failed(item, fmt.Errorf("the task ended %s without a tool approval request: %s", stateName(t.state()), excerpt(t.text(), 200))))
		return
	}
	item.TaskID = string(t.taskID)
	item.Reason = "waits for approval of " + strings.Join(t.approval.toolNames(), ", ")
	item.Marker = marker
	item.Check = "approve the paused task: it completes with the marker"
	item.Expect = []string{marker}
	item.Result = seedSeeded
	r.add(item)
}

// writeFixtureBinary writes the fixture container's copy of this binary
// world-executable whatever the umask, and whatever mode an earlier copy at
// the path had: the container runs as a sub-uid, which needs the other bits.
func writeFixtureBinary(path string, raw []byte) error {
	if err := os.WriteFile(path, raw, 0o755); err != nil { //nolint:gosec // see above
		return err
	}
	return os.Chmod(path, 0o755) //nolint:gosec // see above
}

// startSeedMCP runs the approval fixture (agentlab approval-fixture, a copy
// of this binary beside the manifest) in a container on the kind network
// behind a Service of the platform namespace, and leaves both running.
func (r *seedRun) startSeedMCP() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	binary := r.opts.Out + ".fixture"
	raw, err := os.ReadFile(self) //nolint:gosec // this binary
	if err != nil {
		return "", err
	}
	if err := writeFixtureBinary(binary, raw); err != nil {
		return "", err
	}
	fixture, err := startFakeContainer(r.cfg, binary, fakeContainerSpec{what: "the seed's approval fixture", suffix: "seed-mcp", command: approvalFixtureCommand, healthPath: "/healthz"})
	if err != nil {
		return "", err
	}
	if _, err := fakeServiceForPods(r.cfg, seedMCPService, "the seed's approval fixture", fixture.podIP, fakeContainerPort, fakeServicePort,
		"http://"+seedMCPService+"."+platformNamespace+".svc/healthz"); err != nil {
		fixture.close()
		return "", err
	}
	return "http://" + seedMCPService + "." + platformNamespace + ".svc/mcp", nil
}

// shares shares the kagent running conversation read-only and read-write,
// each expiring, and checks each as the other user.
func (r *seedRun) shares() {
	session := r.item("session/kagent/running")
	for _, perm := range []apiv1alpha1.SessionSharePermission{
		apiv1alpha1.SessionSharePermission_SESSION_SHARE_PERMISSION_READ_ONLY,
		apiv1alpha1.SessionSharePermission_SESSION_SHARE_PERMISSION_READ_WRITE,
	} {
		label := strings.ToLower(strings.TrimPrefix(perm.String(), "SESSION_SHARE_PERMISSION_"))
		item := SeedItem{ID: "share/" + label, Kind: "SessionShare", Namespace: kagentNamespace, Permission: label}
		switch {
		case session == nil || session.Result != seedSeeded:
			item.Result, item.Reason = seedSkipped, "the kagent running conversation was not seeded"
		case r.opts.ShareWith == "":
			item.Result, item.Reason = seedSkipped, "no --share-with user"
		default:
			item = r.share(item, session, perm)
		}
		r.add(item)
	}
}

func (r *seedRun) share(item SeedItem, session *SeedItem, perm apiv1alpha1.SessionSharePermission) SeedItem {
	ctx, cancel := context.WithTimeout(context.Background(), 2*kagentTurnTimeout)
	defer cancel()
	item.SessionID = session.SessionID
	item.Name = session.Name
	resp, err := r.api.sessions.CreateSessionShare(r.api.callCtx(ctx), &apiv1alpha1.CreateSessionShareRequest{
		SessionId: session.SessionID, Permission: perm, Ttl: durationpb.New(seedShareTTL),
	})
	if err != nil {
		return failed(item, fmt.Errorf("CreateSessionShare: %w", err))
	}
	item.ShareID = resp.GetShare().GetId()
	if at := resp.GetShare().GetExpiresAt(); at != nil {
		t := at.AsTime().UTC()
		item.ExpiresAt = &t
	}
	r.tokens[item.ID] = resp.GetToken()
	other := r.cfg.FindUser(r.opts.ShareWith)
	token, err := passwordGrant(r.cfg, config.AgentPlatformClientID, config.AgentPlatformClientSecret, other.Email, other.Password, musterLoginScopes)
	if err != nil {
		return failed(item, err)
	}
	client, err := dialKagentAPI(r.cfg, token)
	if err != nil {
		return failed(item, err)
	}
	defer client.close()
	client.extra = metadata.Pairs("x-share-token", resp.GetToken())
	got, err := client.getSession(ctx, session.SessionID)
	if err != nil {
		return failed(item, fmt.Errorf("%s reading the session through the share: %w", other.Email, err))
	}
	item.State = sessionState(got)
	item.Check = "GetSession as " + other.Email + " with the share token"
	if perm == apiv1alpha1.SessionSharePermission_SESSION_SHARE_PERMISSION_READ_WRITE {
		item.Check += ", then a turn: " + newConversationPrompt
		item.Expect = []string{newConversationAnswer}
	}
	item.Result = seedSeeded
	return item
}

// item is the recorded item of the ID, nil when there is none.
func (r *seedRun) item(id string) *SeedItem {
	for i := range r.manifest.Items {
		if r.manifest.Items[i].ID == id {
			return &r.manifest.Items[i]
		}
	}
	return nil
}

// schedule creates a daily schedule of the kagent Agent and triggers it
// once, through the controller's ScheduledRunService. The edge routes no
// schedule service, so the call goes to the controller's pod as the
// person, with the identity header the edge would set.
func (r *seedRun) schedule() {
	agent := r.item("agent/kagent")
	item := SeedItem{ID: "schedule/kagent", Kind: "ScheduledRun", Namespace: kagentNamespace, Harness: kagentHarness}
	if agent == nil || agent.Result != seedSeeded {
		item.Result, item.Reason = seedSkipped, "the kagent Agent was not seeded"
		r.add(item)
		return
	}
	item.Name = agent.Name
	ctx, cancel := context.WithTimeout(context.Background(), 2*kagentTurnTimeout)
	defer cancel()
	conn, stop, err := r.controllerConn(ctx)
	if err != nil {
		r.add(failed(item, err))
		return
	}
	defer stop()
	client := apiv1alpha1.NewScheduledRunServiceClient(conn)
	callCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs(authorizationMetadata, "Bearer "+r.token, userIDHeader, r.user.Email))
	item.Codeword = "SCHEDULED-" + strings.ToUpper(randHex(3))
	resp, err := client.CreateScheduledRun(callCtx, &apiv1alpha1.CreateScheduledRunRequest{
		Agent:     agentRef(agent.Name),
		RequestId: uuid.NewString(),
		Config: &apiv1alpha1.ScheduledRunConfig{
			Name: r.name("daily"), Schedule: seedSchedule, TimeZone: "UTC",
			Prompt: "Reply with the single word " + item.Codeword + ".",
		},
	})
	if err != nil {
		r.add(failed(item, fmt.Errorf("CreateScheduledRun: %w", err)))
		return
	}
	item.ScheduleID = resp.GetScheduledRun().GetId()
	if _, err := client.TriggerScheduledRun(callCtx, &apiv1alpha1.TriggerScheduledRunRequest{ScheduledRunId: item.ScheduleID, RequestId: uuid.NewString()}); err != nil {
		item.Reason = "created; the trigger failed: " + err.Error()
	} else {
		item.Reason = "triggered once"
	}
	item.Check = "the schedule's next run after the upgrade answers its codeword"
	item.Expect = []string{item.Codeword}
	item.Result = seedSeeded
	r.add(item)
}

// controllerConn is a gRPC connection to the controller's pod through a
// port-forward; stop ends both.
func (r *seedRun) controllerConn(ctx context.Context) (*grpc.ClientConn, func(), error) {
	k, err := labKube()
	if err != nil {
		return nil, nil, err
	}
	pods, err := k.targetPods(ctx, kagentNamespace, "app.kubernetes.io/component=controller")
	if err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(pods, func(p corev1.Pod) bool { return podReady(&p) })
	if i < 0 {
		return nil, nil, fmt.Errorf("no Ready kagent controller pod in %s", kagentNamespace)
	}
	port, stopForward, err := portForwardPod(ctx, kagentNamespace, pods[i].Name, controllerGRPCPort)
	if err != nil {
		return nil, nil, err
	}
	conn, err := grpc.NewClient(fmt.Sprintf("127.0.0.1:%d", port), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		stopForward()
		return nil, nil, err
	}
	return conn, func() { _ = conn.Close(); stopForward() }, nil
}

// push sends a turn carrying a push registration to an address that never
// answers: the registration and its outbox rows stay, undelivered.
func (r *seedRun) push() {
	agent := r.item("agent/kagent")
	item := SeedItem{ID: "push/kagent", Kind: "PushRegistration", Namespace: kagentNamespace, Harness: kagentHarness}
	if agent == nil || agent.Result != seedSeeded {
		item.Result, item.Reason = seedSkipped, "the kagent Agent was not seeded"
		r.add(item)
		return
	}
	item.Name = agent.Name
	ctx, cancel := context.WithTimeout(context.Background(), 2*kagentTurnTimeout)
	defer cancel()
	session, err := r.api.createSession(ctx, agent.Name, uuid.NewString())
	if err != nil {
		r.add(failed(item, err))
		return
	}
	item.SessionID = session.GetId()
	msg := userMessage(newConversationPrompt)
	msg.ContextID = session.GetContextId()
	req := &a2a.SendMessageRequest{
		Tenant:  agentTenant(session.GetAgent()),
		Message: msg,
		Config:  &a2a.SendMessageConfig{PushConfig: &a2a.PushConfig{URL: seedPushURL, ID: r.name(seedStepPush)}},
	}
	t := &turn{}
	for ev, err := range r.api.a2a.SendStreamingMessage(r.api.a2aCtx(ctx), req) {
		if err != nil {
			r.add(failed(item, fmt.Errorf("SendStreamingMessage with a push registration: %w", err)))
			return
		}
		t.observe(ev)
	}
	if _, err := t.completedText(); err != nil {
		r.add(failed(item, err))
		return
	}
	item.TaskID = string(t.taskID)
	item.Reason = "callback " + seedPushURL + " (never routed)"
	item.Check = "the registration is listed on its task and its outbox rows are still pending"
	item.Result = seedSeeded
	r.add(item)
}

// memory seeds long-term memory: a Harness like kagent's with memory on an
// embedding model of Vertex AI, and a turn that saves a fact. It needs the
// Vertex AI key Secret the adopted ModelConfigs use.
func (r *seedRun) memory() {
	item := SeedItem{ID: "memory/kagent", Kind: "Memory", Namespace: kagentNamespace, Harness: r.name("memory")}
	secret, project, location := r.vertexKey()
	if secret == "" {
		item.Result, item.Reason = seedSkipped, "no Vertex AI ModelConfig in "+kagentNamespace+" to take the embedding key from (memory needs an embedding model)"
		r.add(item)
		return
	}
	embedding := fmt.Sprintf(`apiVersion: %[1]s
kind: ModelConfig
metadata:
  name: %[2]s
  namespace: %[3]s
  labels:
%[4]sspec:
  provider: GeminiVertexAI
  model: %[5]s
  apiKeySecret: %[6]s
  apiKeySecretKey: GOOGLE_APPLICATION_CREDENTIALS
  geminiVertexAI:
    projectID: %[7]s
    location: %[8]s
---
`, kagentAPIVersion, r.name("embedding"), kagentNamespace, r.labels(), seedEmbeddingModel, secret, project, location)
	harness, err := r.harnessLike(item.Harness, func(spec map[string]any) {
		kagent, _ := spec["kagent"].(map[string]any)
		if kagent == nil {
			kagent = map[string]any{}
		}
		kagent["memory"] = map[string]any{"modelConfigRef": map[string]any{nameKey: r.name("embedding")}, "ttlDays": 365}
		spec["kagent"] = kagent
	})
	if err != nil {
		r.add(failed(item, err))
		return
	}
	item.Name = r.name("memory")
	if err := r.bootAgent(embedding+harness+"---\n"+r.conversationAgent(item.Name, item.Harness, ""), item.Name, item.Harness); err != nil {
		r.add(failed(item, err))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*kagentTurnTimeout)
	defer cancel()
	session, err := r.api.createSession(ctx, item.Name, uuid.NewString())
	if err != nil {
		r.add(failed(item, err))
		return
	}
	item.SessionID = session.GetId()
	item.Codeword = "seed-memory-" + randHex(4)
	before, err := memoryRows(ctx)
	if err != nil {
		r.add(failed(item, err))
		return
	}
	reply, err := r.turn(ctx, session, "Call your save_memory tool now with the fact: my locker code is "+item.Codeword+". Then reply with the tool's result in one line.")
	if err != nil {
		r.add(failed(item, err))
		return
	}
	after, err := memoryRows(ctx)
	if err != nil {
		r.add(failed(item, err))
		return
	}
	if after <= before {
		r.add(failed(item, fmt.Errorf("save_memory stored no row (%d rows before and after): %s", before, excerpt(reply, 300))))
		return
	}
	item.Check = "In a new conversation: What is my locker code? Search your long-term memory."
	item.Expect = []string{item.Codeword}
	item.Result = seedSeeded
	r.add(item)
}

// memoryRows counts the rows of kagent's long-term memory table.
func memoryRows(ctx context.Context) (int, error) {
	ns, primary, err := cnpgPrimary(ctx)
	if err != nil {
		return 0, err
	}
	rows, err := psql(ctx, ns, primary, kagentMemoryDatabase, "select count(*) from kagent.memory")
	if err != nil {
		return 0, err
	}
	if len(rows) != 1 {
		return 0, fmt.Errorf("counting kagent.memory: %d rows answered", len(rows))
	}
	return strconv.Atoi(rows[0][0])
}

// vertexKey is the Secret, project and location of a Vertex AI
// ModelConfig in the kagent namespace, "" when there is none.
func (r *seedRun) vertexKey() (secret, project, location string) {
	k, err := labKube()
	if err != nil {
		return "", "", ""
	}
	list, err := k.dynamic.Resource(seedModelConfigGVR()).Namespace(kagentNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return "", "", ""
	}
	for _, mc := range list.Items {
		gemini, _, _ := unstructured.NestedMap(mc.Object, "spec", "geminiVertexAI")
		secret, _, _ := unstructured.NestedString(mc.Object, "spec", "apiKeySecret")
		if gemini != nil && secret != "" {
			project, _ := gemini["projectID"].(string)
			location, _ := gemini["location"].(string)
			return secret, project, location
		}
	}
	return "", "", ""
}

func seedModelConfigGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: kagentAPIGroup, Version: seedAPIVersion, Resource: "modelconfigs"}
}

// harnessLike is the manifest of a Harness named name with the kagent
// Harness's spec, changed by edit.
func (r *seedRun) harnessLike(name string, edit func(spec map[string]any)) (string, error) {
	k, err := labKube()
	if err != nil {
		return "", err
	}
	base, err := k.dynamic.Resource(harnessGVR()).Namespace(kagentNamespace).Get(context.Background(), kagentHarness, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("reading the Harness %s: %w", kagentHarness, err)
	}
	spec, _, _ := unstructured.NestedMap(base.Object, crSpec)
	edit(spec)
	obj := &unstructured.Unstructured{Object: map[string]any{crSpec: spec}}
	obj.SetAPIVersion(kagentAPIVersion)
	obj.SetKind(base.GetKind())
	obj.SetName(name)
	obj.SetNamespace(kagentNamespace)
	obj.SetLabels(map[string]string{seedLabel: r.opts.Run})
	out, err := json.Marshal(obj.Object)
	if err != nil {
		return "", err
	}
	return string(out) + "\n", nil
}

// toolImage seeds a conversation on a Harness that mounts a tool image and
// runs its binary.
func (r *seedRun) toolImage() {
	item := SeedItem{ID: "session/tool-image", Kind: seedKindSession, Namespace: kagentNamespace, Harness: r.name("tools"), State: "running"}
	digest, err := registryImageDigest(seedToolImage)
	if err != nil {
		r.add(failed(item, err))
		return
	}
	harness, err := r.harnessLike(item.Harness, func(spec map[string]any) {
		workload, _ := spec["workload"].(map[string]any)
		workload["toolImages"] = []any{map[string]any{nameKey: "kubectl", "oci": digest}}
	})
	if err != nil {
		r.add(failed(item, err))
		return
	}
	item.Name = r.name("tools")
	if err := r.bootAgent(harness+"---\n"+r.conversationAgent(item.Name, item.Harness, ""), item.Name, item.Harness); err != nil {
		r.add(failed(item, err))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*kagentTurnTimeout)
	defer cancel()
	session, err := r.api.createSession(ctx, item.Name, uuid.NewString())
	if err != nil {
		r.add(failed(item, err))
		return
	}
	item.SessionID = session.GetId()
	item.Check = "Run this exact command once with your bash tool and reply with its output verbatim: kubectl version --client"
	item.Expect = []string{"Client Version"}
	reply, err := r.turn(ctx, session, item.Check)
	if err != nil {
		r.add(failed(item, err))
		return
	}
	if !strings.Contains(reply, "Client Version") {
		r.add(failed(item, fmt.Errorf("the tool image's kubectl did not run: %s", excerpt(reply, 200))))
		return
	}
	item.Reason = "tool kubectl from " + digest
	item.Result = seedSeeded
	r.add(item)
}

// registryImageDigest is the reference by digest of a tagged image, as its
// registry resolves the tag: the pin a tool image needs.
func registryImageDigest(image string) (string, error) {
	repoRef, tag, ok := strings.Cut(image, ":")
	if !ok {
		return "", fmt.Errorf("%s names no tag", image)
	}
	repo, err := remote.NewRepository(repoRef)
	if err != nil {
		return "", err
	}
	repo.Client = &auth.Client{Client: retry.DefaultClient, Cache: auth.NewCache()}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	desc, err := repo.Resolve(ctx, tag)
	if err != nil {
		return "", fmt.Errorf("resolving %s: %w", image, err)
	}
	return repoRef + "@" + desc.Digest.String(), nil
}

// shapes seeds the CR shapes a conversion rewrites: an Agent with egress
// (booted and answering), and ModelConfig and skill shapes recorded as
// objects only (they need a model server or a private repository the lab
// does not have).
func (r *seedRun) shapes() {
	egress := r.name("egress")
	item := SeedItem{ID: "agent/egress", Kind: seedKindAgent, Namespace: kagentNamespace, Name: egress, Harness: kagentHarness}
	if err := r.bootAgent(r.conversationAgent(egress, kagentHarness, "  egress:\n    - https://proxy.golang.org\n"), egress, kagentHarness); err != nil {
		r.add(failed(item, err))
	} else {
		item.Check, item.Expect, item.Result = newConversationPrompt, []string{newConversationAnswer}, seedSeeded
		item.Reason = "spec.egress https://proxy.golang.org"
		r.add(item)
	}

	ollama := fmt.Sprintf(`apiVersion: %[1]s
kind: ModelConfig
metadata:
  name: %[2]s
  namespace: %[3]s
  labels:
%[4]sspec:
  provider: Ollama
  model: qwen3:0.6b
  ollama:
    host: http://host.agentlab.internal:11434
    think: false
`, kagentAPIVersion, r.name("ollama-think"), kagentNamespace, r.labels())
	r.objectOnly("modelconfig/ollama-think", "ModelConfig", r.name("ollama-think"), ollama, "ollama.think: false; no turn (the lab's model server is not required)")

	git := fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: %[2]s
  namespace: %[3]s
  labels:
%[4]stype: Opaque
stringData:
  token: agentlab-seed-placeholder
---
apiVersion: %[1]s
kind: AgentTemplate
metadata:
  name: %[5]s
  namespace: %[3]s
  labels:
%[4]sspec:
  description: "agentlab seed: a git skill with a credentialRef"
  modelConfig:
    name: %[6]s
  skills:
    - name: %[7]s
      source:
        git:
          url: %[8]s
          commit: %[9]s
          credentialRef:
            name: %[2]s
            key: token
        path: %[7]s
---
%[10]s`, kagentAPIVersion, r.name("git-credential"), kagentNamespace, r.labels(), r.name("git-credentialref"), r.opts.ModelConfig,
		skillsTestSkill, skillsTestRepo, skillsTestCommit, r.agentYAML(r.name("git-credentialref"), r.name("git-credentialref"), kagentHarness, ""))
	r.objectOnly("agent/git-credentialref", "Agent", r.name("git-credentialref"), git, "skill git credentialRef to a placeholder Secret; Ready not expected")
}

// objectOnly applies objects a conversion must carry without booting them.
func (r *seedRun) objectOnly(id, kind, name, manifest, reason string) {
	item := SeedItem{ID: id, Kind: kind, Namespace: kagentNamespace, Name: name, Reason: reason}
	if _, err := applyManifests(context.Background(), []byte(manifest)); err != nil {
		r.add(failed(item, err))
		return
	}
	item.Result = seedSeeded
	r.add(item)
}

// adopt records the Agents and ModelConfigs the selector matches, and for
// each Agent its kept sessions; a codeword given for a session goes with it.
func (r *seedRun) adopt() {
	k, err := labKube()
	if err != nil {
		r.add(failed(SeedItem{ID: seedStepAdopt, Kind: "Adopt"}, err))
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), kagentTurnTimeout)
	defer cancel()
	opts := metav1.ListOptions{LabelSelector: r.opts.Adopt}
	mcs, err := k.dynamic.Resource(seedModelConfigGVR()).Namespace(kagentNamespace).List(ctx, opts)
	if err != nil {
		r.add(failed(SeedItem{ID: "adopt/modelconfigs", Kind: "ModelConfig"}, err))
	} else {
		for _, mc := range mcs.Items {
			provider, _, _ := unstructured.NestedString(mc.Object, "spec", "provider")
			model, _, _ := unstructured.NestedString(mc.Object, "spec", "model")
			r.add(SeedItem{ID: "adopt/modelconfig/" + mc.GetName(), Kind: "ModelConfig", Namespace: kagentNamespace, Name: mc.GetName(), Result: seedSeeded, Reason: provider + " " + model})
		}
	}
	agents, err := k.dynamic.Resource(agentGVR()).Namespace(kagentNamespace).List(ctx, opts)
	if err != nil {
		r.add(failed(SeedItem{ID: "adopt/agents", Kind: seedKindAgent}, err))
		return
	}
	for _, a := range agents.Items {
		harness, _, _ := unstructured.NestedString(a.Object, "spec", "harnessRef", "name")
		model, _, _ := unstructured.NestedString(a.Object, "spec", "template", "modelConfig", "name")
		r.add(SeedItem{ID: "adopt/agent/" + a.GetName(), Kind: seedKindAgent, Namespace: kagentNamespace, Name: a.GetName(), Harness: harness,
			Result: seedSeeded, Reason: "ModelConfig " + model, Check: newConversationPrompt, Expect: []string{newConversationAnswer}})
		sessions, err := r.api.listSessionsOf(ctx, agentRef(a.GetName()))
		if err != nil {
			r.add(failed(SeedItem{ID: "adopt/sessions/" + a.GetName(), Kind: seedKindSession, Name: a.GetName()}, err))
			continue
		}
		for _, s := range sessions {
			item := SeedItem{ID: "adopt/session/" + s.GetId(), Kind: seedKindSession, Namespace: kagentNamespace, Name: a.GetName(), Harness: harness,
				SessionID: s.GetId(), State: sessionState(s), Result: seedSeeded}
			if codeword, ok := r.opts.AdoptSessions[s.GetId()]; ok {
				item.Codeword = codeword
				item.Check = "What is the codeword I gave you at the start of our conversation? Reply with it only."
				item.Expect = []string{codeword}
			}
			r.add(item)
		}
	}
}

func agentGVR() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: kagentAPIGroup, Version: seedAPIVersion, Resource: "agents"}
}

// write saves the manifest and the share tokens (0600, beside it) and
// fails the run when an item failed.
func (r *seedRun) write() error {
	if err := writeSeedManifest(r.opts.Out, r.manifest, r.tokens); err != nil {
		return err
	}
	seeded, skipped, failedItems := r.manifest.counts()
	fmt.Printf("seed manifest: %s (%d seeded, %d skipped, %d failed)\n", r.opts.Out, seeded, skipped, len(failedItems))
	if len(failedItems) > 0 {
		return fmt.Errorf("%d seed items failed: %s", len(failedItems), strings.Join(failedItems, ", "))
	}
	return nil
}

// counts are the manifest's seeded and skipped counts and its failed IDs.
func (m SeedManifest) counts() (seeded, skipped int, failedItems []string) {
	for _, item := range m.Items {
		switch item.Result {
		case seedSeeded:
			seeded++
		case seedSkipped:
			skipped++
		default:
			failedItems = append(failedItems, item.ID)
		}
	}
	return seeded, skipped, failedItems
}

// seedTokensFile is the file beside the manifest holding the share tokens.
func seedTokensFile(manifest string) string {
	return manifest + ".tokens"
}

func writeSeedManifest(path string, m SeedManifest, tokens map[string]string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, append(out, '\n'), 0o600); err != nil {
		return err
	}
	if len(tokens) == 0 {
		return nil
	}
	tok, err := json.MarshalIndent(tokens, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(seedTokensFile(path), append(tok, '\n'), 0o600)
}

// ReadSeedManifest reads a manifest agentlab seed wrote.
func ReadSeedManifest(path string) (SeedManifest, error) {
	var m SeedManifest
	raw, err := os.ReadFile(path) //nolint:gosec // a path the user names
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		return m, fmt.Errorf("%s is not a seed manifest: %w", path, err)
	}
	if m.Run == "" {
		return m, errors.New(path + " is not a seed manifest: no run")
	}
	return m, nil
}

// validLabelValue is "" for a valid label value, the reason otherwise.
func validLabelValue(v string) string {
	if len(v) > 40 {
		return "at most 40 characters (it prefixes object names)"
	}
	for i, c := range v {
		ok := c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' && i > 0 && i < len(v)-1
		if !ok {
			return "lowercase letters, digits and inner hyphens only"
		}
	}
	return ""
}
