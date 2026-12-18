package lab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/google/uuid"

	"github.com/giantswarm/agentlab/internal/config"
	apiv1alpha1 "github.com/giantswarm/agentlab/internal/kagent/gen/kagent/api/v1alpha1"
)

const (
	// KlausGatewayPartTurns proves delivery through two gateway processes sharing Valkey.
	KlausGatewayPartTurns = "turns"
	turnsFixturePrefix    = "agentlab-turns-"
	turnsValkeyImage      = "gsoci.azurecr.io/giantswarm/valkey@sha256:169567d6288e5f08aa141847c0c3e0864a32e727682ca6f052a20567c7103ef8"
	turnsCancelRecord     = "turn_cancel_elsewhere"
	turnsTakeOverRecord   = "turn_take_over"
	turnsCrashPrompt      = "Without using any tools, write out every number from one to one hundred and fifty in English words, one number per line, and nothing else."
)

func klausGatewayTurnsTest(configuration *config.Config, user *config.User, options KlausGatewayTestOptions) error {
	if options.GatewayBinary == "" {
		return errors.New("--part turns requires --gateway-binary: the proof kills and restarts a native gateway process")
	}
	if options.RefusalOnly {
		return errors.New("--part turns and --refusal-only select different proofs")
	}
	port := options.Port
	options = options.withDefaults()
	options.Port = port
	if err := refuseUntrustedHostGateway(configuration, options.GatewayBinary); err != nil {
		return err
	}
	if options.Port == 0 {
		for range 20 {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				return err
			}
			options.Port = listener.Addr().(*net.TCPAddr).Port
			_ = listener.Close()
			if options.Port < 65530 && portsFree(options.Port, options.Port+1, options.Port+4, options.Port+5) == nil {
				break
			}
			options.Port = 0
		}
	}
	if options.Port == 0 {
		return errors.New("no free port block for two gateways")
	}
	if err := portsFree(options.Port, options.Port+1, options.Port+4, options.Port+5); err != nil {
		return err
	}
	runDir, cleanRunDir, err := klausGatewayRunDir(options.RunDir)
	if err != nil {
		return err
	}
	defer cleanRunDir()
	runID := strings.ReplaceAll(uuid.NewString(), "-", "")
	agentName := turnsFixturePrefix + runID
	slackUserID := slackUserPrefix + strings.ToUpper(runID)
	channelID := "CAGENTLAB" + strings.ToUpper(runID)
	token, err := passwordGrant(configuration, config.AgentPlatformClientID, config.AgentPlatformClientSecret, user.Email, user.Password, musterLoginScopes)
	if err != nil {
		return err
	}
	identity, err := tokenIdentity(token, time.Now())
	if err != nil {
		return err
	}
	controller, err := dialKagentAPI(configuration, token)
	if err != nil {
		return err
	}
	defer controller.close()
	defer cleanupTurnsFixture(controller, agentName)
	if options.ModelConfig == "" {
		options.ModelConfig, err = labDefaultModelConfig(configuration, token)
		if err != nil {
			return err
		}
	}
	step("Applying dedicated Agent %s and its template on Harness %s", agentName, options.Harness)
	if _, err := applyManifests(context.Background(), []byte(turnsFixture(agentName, options.ModelConfig, options.Harness))); err != nil {
		return err
	}
	boot, err := waitAgentReadyOn(agentName, options.Harness, options.ReadyTimeout)
	if err != nil {
		return err
	}
	if !boot.ready {
		return boot.failure(agentName, options.ReadyTimeout)
	}
	fake, err := startFakeSlack("127.0.0.1:0", map[string]string{slackUserID: user.Email}, nil)
	if err != nil {
		return err
	}
	defer fake.close()
	valkeyURL, removeValkey, err := startTurnsValkey(turnsFixturePrefix + runID)
	if err != nil {
		return err
	}
	defer removeValkey()
	ownerDir, survivorDir := filepath.Join(runDir, "owner"), filepath.Join(runDir, "survivor")
	for _, dir := range []string{ownerDir, survivorDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	keys, err := writeGatewayFiles(ownerDir)
	if err != nil {
		return err
	}
	ownerFiles, err := os.OpenRoot(ownerDir)
	if err != nil {
		return err
	}
	defer func() { _ = ownerFiles.Close() }()
	survivorFiles, err := os.OpenRoot(survivorDir)
	if err != nil {
		return err
	}
	defer func() { _ = survivorFiles.Close() }()
	for _, name := range []string{gatewaySecrets, gatewayStateKey, gatewayStoreKey} {
		data, err := ownerFiles.ReadFile(name)
		if err != nil {
			return err
		}
		if err := survivorFiles.WriteFile(name, data, 0o600); err != nil {
			return err
		}
	}
	for _, dir := range []string{ownerDir, survivorDir} {
		if err := seedBoltLink(filepath.Join(dir, gatewayLinksFile), keys.store, slackUserID, identity.link(user.Email, token)); err != nil {
			return err
		}
	}
	caFile, err := filepath.Abs(trustBundleFile(configuration))
	if err != nil {
		return err
	}
	edge, err := edgeHostPort(configuration.AgentgatewayBaseURL())
	if err != nil {
		return err
	}
	gate, err := startTCPGate(net.JoinHostPort(configuration.GatewayHostAddress(), "0"), edge)
	if err != nil {
		return err
	}
	defer gate.stop()
	survivorOptions := options
	survivorOptions.Port += 4
	survivorPort := gate.ln.Addr().(*net.TCPAddr).Port
	owner := newGatewayProcess(options, ownerDir, caFile, "grpcs://"+edge, fake.baseURL(), configuration.MusterBaseURL())
	survivor := newGatewayProcess(survivorOptions, survivorDir, caFile, gatedTarget(edge, survivorPort), fake.baseURL(), configuration.MusterBaseURL())
	for _, gateway := range []*gatewayProcess{owner, survivor} {
		gateway.defaultAgent = agentName
		gateway.trustLabCA = true
		gateway.extraArgs = []string{"--store=valkey", "--valkey-url=" + valkeyURL, "--valkey-key-prefix=" + turnsFixturePrefix + runID + ":route:"}
		defer func() { _ = gateway.stop() }()
		if err := gateway.start(); err != nil {
			return err
		}
	}
	proof := &slackProof{driver: newSlackDriver(owner.baseURL(), keys.signing, fake, channelID), fake: fake, channel: channelID, agent: agentName,
		logs: func() (string, error) { return orderedGatewayLogs(owner.logs(), survivor.logs()), nil }}
	other := newSlackDriver(survivor.baseURL(), keys.signing, fake, channelID)
	thread := &slackThread{user: slackUserID}
	turn, err := proof.firstTurn(thread, klausGatewayWordPrompt)
	if err != nil {
		return err
	}
	if err := assertSlackTurnSaid(turn, klausGatewayWord); err != nil {
		return err
	}
	routeKey := turnsFixturePrefix + runID + ":route:slack|" + channelID + "|" + thread.ts
	session, err := proof.boundSession(controller, thread)
	if err != nil {
		return err
	}
	step("Two real gateways share %s and Session %s; duplicate the same signed Slack event to both", valkeyURL, session.GetId())
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	beforeTaskIDs, err := controller.taskIDs(ctx, session)
	cancel()
	if err != nil {
		return err
	}
	before := len(fake.thread(channelID, thread.ts))
	messageTS := fake.nextTS()
	event := map[string]any{fieldTypeKey: "app_mention", slackKeyUser: slackUserID, slackKeyChannel: channelID, slackKeyChanType: slackKeyChannel, slackKeyTS: messageTS, slackKeyEventTS: messageTS, slackKeyThreadTS: thread.ts, slackKeyText: "<@" + slackFakeBotUser + "> " + klausGatewayWordPrompt}
	body, err := json.Marshal(map[string]any{fieldTypeKey: "event_callback", slackKeyTeamID: slackFakeTeam, "api_app_id": "AAGENTLAB", "event_id": "Ev" + runID, "event_time": time.Now().Unix(), "event": event})
	if err != nil {
		return err
	}
	results := make(chan error, 2)
	for _, driver := range []*slackDriver{proof.driver, other} {
		go func() { results <- driver.post(slackEventsPath, "application/json", body) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			return err
		}
	}
	turn, err = proof.awaitTurn(thread, before)
	if err != nil {
		return err
	}
	if err := assertSlackTurnSaid(turn, klausGatewayWord); err != nil {
		return err
	}
	ctx, cancel = context.WithTimeout(context.Background(), kubeReadTimeout)
	afterTaskIDs, err := controller.taskIDs(ctx, session)
	cancel()
	if err != nil {
		return err
	}
	if len(afterTaskIDs) != len(beforeTaskIDs)+1 {
		return fmt.Errorf("duplicate event created %d new controller tasks, wanted one", len(afterTaskIDs)-len(beforeTaskIDs))
	}
	note("one new A2A task for the duplicate event")
	step("Cancel a turn held by the owner process through the survivor process")
	ctx, cancel = context.WithTimeout(context.Background(), kubeReadTimeout)
	beforeTaskIDs, err = controller.taskIDs(ctx, session)
	cancel()
	if err != nil {
		return err
	}
	before, err = proof.longTurn(thread, klausGatewayStopPrompt, "cross-replica cancellation")
	if err != nil {
		return err
	}
	if _, err := other.reply(slackUserID, thread.ts, slackStopWord); err != nil {
		return err
	}
	canceled, err := controller.waitCanceledTask(session, beforeTaskIDs, klausGatewayCancelWait)
	if err != nil {
		return err
	}
	if len(threadRecords(gatewayRecords(survivor.logs(), turnsCancelRecord), thread.ts)) != 1 {
		return fmt.Errorf("survivor process did not record cross-replica cancellation of task %s", canceled)
	}
	if _, err := proof.awaitTurn(thread, before); err != nil {
		return err
	}
	note("real controller task %s is TASK_STATE_CANCELED", canceled)
	step("Stop the owner process during a turn; the live survivor process delivers it without a reply")
	before, err = proof.longTurn(thread, turnsCrashPrompt, "graceful handoff")
	if err != nil {
		return err
	}
	gracefulTask, err := recordedDeliveryTaskID(controller, session, turnsFixturePrefix+runID, routeKey)
	if err != nil {
		return err
	}
	gracefulTaskIDs, err := controllerTaskIDs(controller, session)
	if err != nil {
		return err
	}
	if !gracefulTaskIDs[a2a.TaskID(gracefulTask)] {
		return fmt.Errorf("recorded task %s is absent from the Session task listing", gracefulTask)
	}
	if err := owner.stop(); err != nil {
		return err
	}
	if _, err := awaitTakeover(proof, survivor, thread, before, gracefulTask); err != nil {
		return err
	}
	if err := awaitDeliveryAcknowledged(turnsFixturePrefix+runID, routeKey); err != nil {
		return err
	}
	if err := checkControllerTaskIDsUnchanged(controller, session, gracefulTaskIDs); err != nil {
		return err
	}
	if err := owner.start(); err != nil {
		return err
	}
	step("Kill the owner process during a turn; keep the survivor's controller path closed until the real task completes")
	if err := survivor.stop(); err != nil {
		return err
	}
	gate.setOpen(false)
	if err := survivor.start(); err != nil {
		return err
	}
	before, err = proof.longTurn(thread, turnsCrashPrompt, "crash handoff")
	if err != nil {
		return err
	}
	taskID, err := recordedDeliveryTaskID(controller, session, turnsFixturePrefix+runID, routeKey)
	if err != nil {
		return err
	}
	if !waitFor(20, 100*time.Millisecond, func() bool {
		state, err := readTurnsRoute(turnsFixturePrefix+runID, routeKey)
		return err == nil && state.TaskID == taskID && state.DeliveryProgress.TextLen > 0
	}) {
		return fmt.Errorf("task %s has no persisted partial-delivery checkpoint before crash", taskID)
	}
	crashTaskIDs, err := controllerTaskIDs(controller, session)
	if err != nil {
		return err
	}
	if !crashTaskIDs[a2a.TaskID(taskID)] {
		return fmt.Errorf("recorded task %s is absent from the Session task listing", taskID)
	}
	if err := owner.cmd.Process.Kill(); err != nil {
		return err
	}
	<-owner.exited
	if err := owner.stop(); err != nil {
		return err
	}
	var lastTaskState a2a.TaskState
	if !waitFor(int(klausGatewayTurnTimeout/slackPoll), slackPoll, func() bool {
		ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
		defer cancel()
		task, err := controller.getTask(ctx, session, a2a.TaskID(taskID))
		if err == nil {
			lastTaskState = task.Status.State
		}
		return lastTaskState == a2a.TaskStateCompleted
	}) {
		return fmt.Errorf("crashed process task %s did not complete at controller: %s", taskID, lastTaskState)
	}
	note("task %s is TASK_STATE_COMPLETED while Slack delivery is still pending", taskID)
	gate.setOpen(true)
	if _, err := awaitTakeover(proof, survivor, thread, before, taskID); err != nil {
		return err
	}
	if err := awaitDeliveryAcknowledged(turnsFixturePrefix+runID, routeKey); err != nil {
		return err
	}
	if err := checkControllerTaskIDsUnchanged(controller, session, crashTaskIDs); err != nil {
		return err
	}
	step("PASS: duplicate delivery, cross-replica cancellation, graceful handoff and completed-task delivery after SIGKILL")
	return nil
}

func turnsFixture(name, model, harness string) string {
	return fmt.Sprintf("apiVersion: %s\nkind: AgentTemplate\nmetadata:\n  name: %s\n  namespace: %s\n  labels:\n    %s: %s\nspec:\n  modelConfig:\n    name: %s\n  systemPrompt: %q\n---\n%s", agentTemplateAPIVersion, name, kagentNamespace, managedByLabel, managedByAgentlabValue, model, klausGatewayTestPrompt, agentManifest(name, name, harness, nil))
}

func cleanupTurnsFixture(controller *kagentAPI, agentName string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if sessions, err := sessionsOf(ctx, controller, agentName); err == nil {
		for _, session := range sessions {
			controller.removeSession(session.GetId())
		}
	}
	for _, resource := range []string{agentResource, agentTemplateResource} {
		gvr, err := gvrFor(resource)
		if err == nil {
			if err := deleteObject(ctx, gvr, kagentNamespace, agentName, substrateReleaseWait); err != nil {
				note("cleanup %s %s: %v", resource, agentName, err)
			}
		}
	}
}

func startTurnsValkey(name string) (string, func(), error) {
	remove := func() { _ = command(dockerBin, "rm", "-f", name).Run() }
	args := dockerRun(name, "bridge", "-d", "--rm", "--memory=96m", "--cpus=0.5", "-p", "127.0.0.1::6379", turnsValkeyImage,
		"valkey-server", "--save", "", "--appendonly", "no", "--maxmemory", "64mb", "--maxmemory-policy", "noeviction", "--protected-mode", "no")
	if _, err := outputQuiet(dockerBin, args...); err != nil {
		remove()
		return "", func() {}, err
	}
	port, err := outputQuiet(dockerBin, "port", name, "6379/tcp")
	if err != nil {
		remove()
		return "", func() {}, err
	}
	address := strings.TrimSpace(port)
	if !strings.HasPrefix(address, "127.0.0.1:") {
		remove()
		return "", func() {}, fmt.Errorf("valkey published outside loopback: %s", address)
	}
	if !waitFor(30, 200*time.Millisecond, func() bool {
		out, err := outputQuiet(dockerBin, "exec", name, "valkey-cli", "PING")
		return err == nil && strings.TrimSpace(out) == "PONG"
	}) {
		remove()
		return "", func() {}, errors.New("valkey fixture did not answer PING")
	}
	return address, remove, nil
}

func orderedGatewayLogs(logs ...string) string {
	var lines []string
	for _, log := range logs {
		lines = append(lines, strings.Split(strings.TrimSpace(log), "\n")...)
	}
	stamp := func(line string) time.Time {
		var entry struct {
			Time string `json:"time"`
		}
		_ = json.Unmarshal([]byte(line), &entry)
		stamp, _ := time.Parse(time.RFC3339Nano, entry.Time)
		return stamp
	}
	slices.SortStableFunc(lines, func(a, b string) int { return stamp(a).Compare(stamp(b)) })
	return strings.Join(lines, "\n")
}

func awaitTakeover(proof *slackProof, survivor *gatewayProcess, thread *slackThread, before int, expectedTask string) (string, error) {
	var taskID string
	if !waitFor(int(klausGatewayTurnTimeout/slackPoll), slackPoll, func() bool {
		records := threadRecords(gatewayRecords(survivor.logs(), recordTurnResume), thread.ts)
		_, answer := streamedSince(proof.fake.thread(proof.channel, thread.ts), before)
		if len(records) > 0 && records[len(records)-1].TaskID == expectedTask && strings.Contains(strings.ToLower(answer), "fifty") {
			taskID = records[len(records)-1].TaskID
			return true
		}
		return false
	}) {
		return "", fmt.Errorf("surviving process did not deliver task in thread %s; log: %s", thread.ts, tailLines(survivor.logs(), 12))
	}
	if len(threadRecords(gatewayRecords(survivor.logs(), turnsTakeOverRecord), thread.ts)) == 0 {
		return "", errors.New("surviving process recorded no lease takeover")
	}
	_, answer := streamedSince(proof.fake.thread(proof.channel, thread.ts), before)
	for _, word := range []string{"one", "two", "three", "four", "five"} {
		count := 0
		for _, line := range strings.Split(answer, "\n") {
			if strings.Trim(strings.ToLower(line), " \t*-.,:;0123456789") == word {
				count++
			}
		}
		if count != 1 {
			return "", fmt.Errorf("delivered prefix line %q appears %d times after takeover", word, count)
		}
	}
	thread.turns = len(proof.records(recordTurnDone, thread.ts))
	note("survivor delivered task %s with its existing prefix exactly once", taskID)
	return taskID, nil
}

func controllerTaskIDs(controller *kagentAPI, session *apiv1alpha1.Session) (map[a2a.TaskID]bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	return controller.taskIDs(ctx, session)
}

func recordedDeliveryTaskID(controller *kagentAPI, session *apiv1alpha1.Session, container, routeKey string) (string, error) {
	state, err := readTurnsRoute(container, routeKey)
	if err != nil {
		return "", err
	}
	if state.TaskID == "" {
		return "", errors.New("thread has no pending task delivery")
	}
	ctx, cancel := context.WithTimeout(context.Background(), kubeReadTimeout)
	defer cancel()
	task, err := controller.getTask(ctx, session, a2a.TaskID(state.TaskID))
	if err != nil {
		return "", err
	}
	if task == nil || string(task.ID) != state.TaskID {
		return "", fmt.Errorf("controller did not return the recorded task %s", state.TaskID)
	}
	return state.TaskID, nil
}

func checkControllerTaskIDsUnchanged(controller *kagentAPI, session *apiv1alpha1.Session, before map[a2a.TaskID]bool) error {
	after, err := controllerTaskIDs(controller, session)
	if err != nil {
		return err
	}
	if !maps.Equal(before, after) {
		return fmt.Errorf("handoff changed controller task IDs: before %v, after %v", before, after)
	}
	return nil
}

func awaitDeliveryAcknowledged(container, key string) error {
	var lastError error
	if waitFor(int(klausGatewayTurnTimeout/slackPoll), slackPoll, func() bool {
		entry, err := readTurnsRoute(container, key)
		if err != nil {
			lastError = err
			return false
		}
		lastError = fmt.Errorf("delivery for task %s remains unacknowledged", entry.TaskID)
		return entry.TaskID == ""
	}) {
		return nil
	}
	return fmt.Errorf("routing row still awaits task delivery: %v", lastError)
}

type turnsRoutingState struct {
	TaskID           string `json:"task_id"`
	DeliveryProgress struct {
		TextLen int `json:"text_len"`
	} `json:"delivered"`
}

func readTurnsRoute(container, key string) (turnsRoutingState, error) {
	var state turnsRoutingState
	raw, err := outputQuiet(dockerBin, "exec", container, "valkey-cli", "--raw", "GET", key)
	if err != nil {
		return state, err
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return state, fmt.Errorf("decoding dedicated routing row: %w", err)
	}
	return state, nil
}
