package lab

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/types"
)

// The replicas step of the component half (step 9b): the meta chart's
// klaus-gateway at two replicas on the stores they share — the Valkey routing
// store and the Secret link store — rolled while a turn runs
// (giantswarm/klaus-gateway#651). What it proves:
//
//   - a turn started on one pod and cut off by the rolling update is taken
//     over by another pod and delivered without being replayed: the count it
//     streams repeats no run of replicasReplayRun lines;
//   - a message queued through the other pod while the turn runs is answered
//     once, after the turn, by whichever pod is left;
//   - after the rollout, an approval card one new pod posted is approved
//     through the other one, and the task resumes in place.
//
// The Deployment is scaled and given the RollingUpdate strategy the
// klaus-gateway chart renders on those stores (surge one, none unavailable)
// for the step, and put back on every exit path; the platform's
// HelmReleases are held for the whole proof, so nothing reconciles it
// meanwhile. A component on any other routing store skips the step: two
// Slack pods that do not share their state must not overlap.

const (
	// replicasCount is the replica count the step runs the component at.
	replicasCount = 2
	// replicasRolloutWait bounds the scale, the rolling update and the
	// restore: each pod's start and readiness, one at a time.
	replicasRolloutWait = 4 * time.Minute
	// replicasRestartAnnotation is the pod template annotation a rolling
	// restart changes, as `kubectl rollout restart` does.
	replicasRestartAnnotation = "kubectl.kubernetes.io/restartedAt"
	// replicasReplayRun is how many consecutive lines a replay repeats at the
	// least: a stream cut mid-line leaves fragments that equal single count
	// lines ("eight hundred thirty-seven" as "eight hundred" and
	// "thirty-seven"), never a run of whole lines in the same order.
	replicasReplayRun = 5
	// valkeyStoreArg is the argument the chart renders for routing.store:
	// valkey.
	valkeyStoreArg = "--store=valkey"
)

// replicasOutcome is what step 9b found, for the summary.
type replicasOutcome struct {
	pods, rolled    []string
	resumed         int
	queuedAnswer    string
	decision        *decisionOutcome
	countLines      int
	approvedThrough string
}

// componentSharesState says whether the component runs the routing store its
// replicas share: the Secret link store is assertStoreDeployment's.
func componentSharesState(d *appsv1.Deployment) bool {
	for _, c := range d.Spec.Template.Spec.Containers {
		if c.Name == klausGatewayComponent {
			return slices.Contains(c.Args, valkeyStoreArg)
		}
	}
	return false
}

// replayedRun is the first run of n consecutive lines of answer, compared
// trimmed and lowercased, that appears twice; nil when none does.
func replayedRun(answer string, n int) []string {
	var lines []string
	for _, line := range strings.Split(answer, "\n") {
		if line = strings.ToLower(strings.TrimSpace(line)); line != "" {
			lines = append(lines, line)
		}
	}
	seen := map[string]bool{}
	for i := 0; i+n <= len(lines); i++ {
		run := strings.Join(lines[i:i+n], "\n")
		if seen[run] {
			return lines[i : i+n]
		}
		seen[run] = true
	}
	return nil
}

// restorePatch is the merge patch that puts d's replicas and strategy back. A
// Recreate strategy names rollingUpdate null: the API server refuses one
// beside it.
func restorePatch(d *appsv1.Deployment) ([]byte, error) {
	strategy := map[string]any{fieldTypeKey: d.Spec.Strategy.Type, "rollingUpdate": d.Spec.Strategy.RollingUpdate}
	return json.Marshal(map[string]any{"spec": map[string]any{"replicas": d.Spec.Replicas, "strategy": strategy}})
}

// mergeByTime merges the log lines of several pods in the order of their
// records' time field, so the proof reads one gateway's history whichever
// pod wrote a record. A line without one keeps its place after the line
// before it.
func mergeByTime(logs []string) string {
	type line struct {
		at   string
		text string
	}
	var lines []line
	for _, l := range logs {
		last := ""
		for _, text := range strings.Split(strings.TrimRight(l, "\n"), "\n") {
			if at := recordTime(text); at != "" {
				last = at
			}
			lines = append(lines, line{at: last, text: text})
		}
	}
	slices.SortStableFunc(lines, func(a, b line) int { return strings.Compare(a.at, b.at) })
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = l.text
	}
	return strings.Join(out, "\n")
}

// recordTime is a JSON log record's time field, "" for any other line. The
// gateway writes it in UTC, so the strings order as the times do.
func recordTime(line string) string {
	_, rest, ok := strings.Cut(line, `{"time":"`)
	if !ok {
		return ""
	}
	at, _, ok := strings.Cut(rest, `"`)
	if !ok {
		return ""
	}
	return at
}

// podLogBook reads the logs of the Deployment's pods and keeps the last read
// of each, so a pod the rolling update removed still counts.
type podLogBook struct {
	ctx    context.Context
	k      *kubeClients
	deploy *appsv1.Deployment
	mu     sync.Mutex
	seen   map[string]string
}

func (b *podLogBook) read() (string, error) {
	pods, err := deploymentPods(b.ctx, b.k, b.deploy)
	if err != nil {
		return "", err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, pod := range pods {
		if logs, err := podLogs(b.ctx, platformNamespace, "pod/"+pod.Name, klausGatewayComponent, 0); err == nil {
			b.seen[pod.Name] = logs
		}
	}
	return mergeByTime(slices.Collect(maps.Values(b.seen))), nil
}

// klausGatewayReplicasProof is step 9b (see the file header) in the
// conversation step 9 opened, as its person.
func klausGatewayReplicasProof(ctx context.Context, k *kubeClients, deploy *appsv1.Deployment, p *slackProof, signing string, thread *slackThread, api *kagentAPI) (*replicasOutcome, error) {
	original, err := restorePatch(deploy)
	if err != nil {
		return nil, err
	}
	rolling := fmt.Appendf(nil, `{"spec":{"replicas":%d,"strategy":{"type":"RollingUpdate","rollingUpdate":{"maxSurge":1,"maxUnavailable":0}}}}`, replicasCount)
	if err := patchObject(ctx, gvrDeployments, platformNamespace, klausGatewayComponent, types.StrategicMergePatchType, rolling); err != nil {
		return nil, fmt.Errorf("scaling %s to %d replicas with RollingUpdate: %w", klausGatewayComponent, replicasCount, err)
	}
	defer func() {
		if err := patchObject(context.WithoutCancel(ctx), gvrDeployments, platformNamespace, klausGatewayComponent, types.MergePatchType, original); err != nil {
			note("cleanup: putting %s back: %v", klausGatewayComponent, err)
			return
		}
		if err := waitDeploymentRolledOut(context.WithoutCancel(ctx), platformNamespace, klausGatewayComponent, replicasRolloutWait); err != nil {
			note("cleanup: %v", err)
		}
	}()
	pods, err := waitReadyPods(ctx, k, deploy, replicasCount, replicasRolloutWait)
	if err != nil {
		return nil, err
	}
	pods = pods[:replicasCount]
	out := &replicasOutcome{pods: pods}
	book := &podLogBook{ctx: ctx, k: k, deploy: deploy, seen: map[string]string{}}
	p.logs = book.read

	first, err := podSlackDriver(ctx, pods[0], signing, p)
	if err != nil {
		return nil, err
	}
	defer first.stop()
	second, err := podSlackDriver(ctx, pods[1], signing, p)
	if err != nil {
		return nil, err
	}
	defer second.stop()

	note("pods %s Ready at RollingUpdate (surge 1, none unavailable); a count asked through pod %s, a question queued through pod %s, then the Deployment rolled",
		strings.Join(pods, " and "), pods[0], pods[1])
	p.driver = first.driver
	asked, err := p.longTurn(thread, klausGatewayStopPrompt, "turn to roll under")
	if err != nil {
		return nil, err
	}
	queuedAt := len(p.fake.thread(p.channel, thread.ts))
	if _, err := second.driver.mention(thread.user, thread.ts, klausGatewayRecallPrompt); err != nil {
		return nil, fmt.Errorf("the question queued through pod %s: %w", pods[1], err)
	}
	restart := fmt.Appendf(nil, `{"spec":{"template":{"metadata":{"annotations":{%q:%q}}}}}`, replicasRestartAnnotation, time.Now().UTC().Format(time.RFC3339))
	if err := patchObject(ctx, gvrDeployments, platformNamespace, klausGatewayComponent, types.StrategicMergePatchType, restart); err != nil {
		return nil, fmt.Errorf("rolling %s: %w", klausGatewayComponent, err)
	}
	rolled := waitFor(int(replicasRolloutWait/pollInterval), pollInterval, func() bool {
		_, _ = book.read()
		current, err := readyPods(ctx, k, deploy)
		return err == nil && len(current) == replicasCount && !slices.Contains(current, pods[0]) && !slices.Contains(current, pods[1])
	})
	if !rolled {
		return nil, fmt.Errorf("%s did not replace both pods within %s", describe(gvrDeployments, platformNamespace, klausGatewayComponent), replicasRolloutWait)
	}
	if out.rolled, err = readyPods(ctx, k, deploy); err != nil {
		return nil, err
	}

	msgs, answered := waitThread(p.fake, p.channel, thread.ts, 2*klausGatewayTurnTimeout, func(msgs []slackMessage) bool {
		_, _ = book.read()
		_, answer := streamedSince(msgs, queuedAt)
		return strings.Contains(strings.ToLower(answer), klausGatewayWord)
	})
	if !answered {
		logs, _ := book.read()
		return nil, fmt.Errorf("the question queued through pod %s before the rollout was not answered within %s: %s; the pods' logs end:\n%s",
			pods[1], 2*klausGatewayTurnTimeout, threadLine(msgs), tailLines(logs, 12))
	}
	out.resumed = len(p.records(recordTurnResume, thread.ts))
	if out.resumed == 0 {
		return nil, fmt.Errorf("no pod recorded %s for thread %s: the rollout did not cut the turn off, or no pod took it over", recordTurnResume, thread.ts)
	}
	_, count := streamedSince(msgs[:queuedAt], asked)
	_, after := streamedSince(msgs, queuedAt)
	counted := count + "\n" + after
	if run := replayedRun(counted, replicasReplayRun); run != nil {
		return nil, fmt.Errorf("the turn's answer repeats the lines %q in order: the pod that took it over replayed it instead of continuing", strings.Join(run, ", "))
	}
	out.countLines = len(strings.Split(strings.TrimSpace(counted), "\n"))
	if n := strings.Count(strings.ToLower(after), klausGatewayWord); n != 1 {
		return nil, fmt.Errorf("the queued question was answered with %q %d times, want once: %s", klausGatewayWord, n, threadLine(msgs[queuedAt:]))
	}
	out.queuedAnswer = klausGatewayWord

	posting, err := podSlackDriver(ctx, out.rolled[0], signing, p)
	if err != nil {
		return nil, err
	}
	defer posting.stop()
	approving, err := podSlackDriver(ctx, out.rolled[1], signing, p)
	if err != nil {
		return nil, err
	}
	defer approving.stop()
	thread.turns = len(p.records(recordTurnDone, thread.ts))
	p.driver = posting.driver
	turn, err := p.say(thread, klausGatewayToolPrompt)
	if err != nil {
		return nil, fmt.Errorf("the tool-using turn through pod %s: %w", out.rolled[0], err)
	}
	session, err := p.boundSession(api, thread)
	if err != nil {
		return nil, err
	}
	p.driver = approving.driver
	out.approvedThrough = out.rolled[1]
	if out.decision, err = p.decideUntilSettled(api, session, thread, turn, true); err != nil {
		return nil, fmt.Errorf("approving through pod %s the card pod %s posted: %w", out.rolled[1], out.rolled[0], err)
	}
	if out.decision.outcome != outcomeCompleted {
		return nil, fmt.Errorf("the approved task %s ended %s, not completed", out.decision.taskID, out.decision.outcome)
	}
	return out, nil
}

// podSlackDriver opens a port-forward to pod and a Slack driver on it.
func podSlackDriver(ctx context.Context, pod, signing string, p *slackProof) (*podDriver, error) {
	local, stop, err := portForwardPod(ctx, platformNamespace, pod, gatewayHTTPPort)
	if err != nil {
		return nil, err
	}
	return &podDriver{pod: pod, driver: newSlackDriver(fmt.Sprintf("http://127.0.0.1:%d", local), signing, p.fake, p.channel), stop: stop}, nil
}
