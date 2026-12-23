package lab

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/giantswarm/agentlab/internal/config"
)

// testDevelopers is the lab users' shared group in these tests.
const testDevelopers = "developers"

// The chart's model is a person's own login only without apiKeySecret, and
// counts only once kagent accepted it.
func TestJudgeChatGPTModel(t *testing.T) {
	model := func(secret, accepted string) *unstructured.Unstructured {
		spec := map[string]any{modelField: config.DefaultChatGPTSubscriptionModel, "openAI": map[string]any{fieldBaseURL: config.ChatGPTCodexBaseURL}}
		if secret != "" {
			spec["apiKeySecret"] = secret
		}
		obj := map[string]any{crSpec: spec}
		if accepted != "" {
			obj[fieldStatus] = map[string]any{crConditions: []any{map[string]any{fieldType: conditionAccepted, fieldStatus: accepted, fieldReason: "r", fieldMessage: "m"}}}
		}
		return &unstructured.Unstructured{Object: obj}
	}
	for name, tc := range map[string]struct {
		m    *unstructured.Unstructured
		want string
	}{
		"the person's login":     {model("", conditionTrue), ""},
		"the installation login": {model("kagent-chatgpt-login", conditionTrue), "apiKeySecret"},
		"not accepted":           {model("", "False"), "Accepted=False"},
		"no status":              {model("", ""), "no Accepted condition"},
		"an API key model":       {&unstructured.Unstructured{Object: map[string]any{crSpec: map[string]any{}}}, "baseUrl"},
	} {
		t.Run(name, func(t *testing.T) {
			got := judgeChatGPTModel(tc.m)
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("judgeChatGPTModel = %q, want %q", got, tc.want)
			}
		})
	}
}

// chatgptTurnOf is a turn ended in state with the gateway's requests.
func chatgptTurnOf(state a2a.TaskState, requests ...egressGatewayRequest) *chatgptTurn {
	return &chatgptTurn{session: "s", task: &a2a.Task{Status: a2a.TaskStatus{State: state}}, record: egressGatewayRecord{actor: "session-s", requests: requests}}
}

// backendMethod is the method of codex's requests to the backend.
const backendMethod = "POST"

var (
	backendForwarded = egressGatewayRequest{method: backendMethod, host: chatgptBackendHost, path: chatgptBackendPath + "responses", status: "200", endpoint: "1.2.3.4:443"}
	backendDenied    = egressGatewayRequest{method: backendMethod, host: chatgptBackendHost, path: chatgptBackendPath + "responses", status: "403", reason: "credential provider muster.giantswarm.io denied: the person holds no grant for the provider"}
	otherForwarded   = egressGatewayRequest{method: backendMethod, host: chatgptBackendHost, path: "/backend-api/plugins/x", status: "200", endpoint: "1.2.3.4:443"}
)

// The connected turn passes on forwarded backend requests and a completed
// task alone.
func TestJudgeConnectedTurn(t *testing.T) {
	for name, tc := range map[string]struct {
		turn *chatgptTurn
		want string
	}{
		"forwarded and completed": {chatgptTurnOf(a2a.TaskStateCompleted, backendForwarded), ""},
		"no backend request":      {chatgptTurnOf(a2a.TaskStateCompleted, otherForwarded), "recorded no request"},
		"one refused":             {chatgptTurnOf(a2a.TaskStateCompleted, backendForwarded, backendDenied), "refused a backend request"},
		"failed":                  {chatgptTurnOf(a2a.TaskStateFailed, backendForwarded), "ended failed"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := judgeConnectedTurn(tc.turn)
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("judgeConnectedTurn: %v, want %q", err, tc.want)
			}
		})
	}
}

// A refusal is the gateway's 403 with the credential provider's reason,
// nothing forwarded, and a turn that did not complete.
func TestJudgeRefusedTurn(t *testing.T) {
	policy := backendDenied
	policy.reason = egressPolicyDenied
	for name, tc := range map[string]struct {
		turn *chatgptTurn
		want string
	}{
		"a refusal":             {chatgptTurnOf(a2a.TaskStateFailed, backendDenied), ""},
		"forwarded":             {chatgptTurnOf(a2a.TaskStateFailed, backendDenied, backendForwarded), "forwarded a backend request"},
		"another reason":        {chatgptTurnOf(a2a.TaskStateFailed, policy), "another reason"},
		"no request":            {chatgptTurnOf(a2a.TaskStateFailed), "recorded no request"},
		"completed nonetheless": {chatgptTurnOf(a2a.TaskStateCompleted, backendDenied), "completed although"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := judgeRefusedTurn(tc.turn)
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("judgeRefusedTurn: %v, want %q", err, tc.want)
			}
		})
	}
}

// The sandbox passes with the coding proof's clean readings and no refresh
// token in a file or a variable.
func TestJudgeChatGPTSandbox(t *testing.T) {
	clean := func() codingProbe {
		return codingProbe{"env-tokens": "0", "data-tokens": "0", "model-key": authPlaceholder, "refresh-tokens": "0 0"}
	}
	for name, tc := range map[string]struct {
		change func(codingProbe)
		want   string
	}{
		"clean":                  {func(codingProbe) {}, ""},
		"a refresh token file":   {func(p codingProbe) { p["refresh-tokens"] = "1 0" }, "a refresh token"},
		"a refresh variable":     {func(p codingProbe) { p["refresh-tokens"] = "0 1" }, "a refresh token"},
		"no refresh reading":     {func(p codingProbe) { delete(p, "refresh-tokens") }, "no refresh-tokens reading"},
		"a bearer in the env":    {func(p codingProbe) { p["env-tokens"] = "1" }, "token-shaped"},
		"a model key of its own": {func(p codingProbe) { p["model-key"] = authOther }, "not kagent's"},
	} {
		t.Run(name, func(t *testing.T) {
			p := clean()
			tc.change(p)
			err := judgeChatGPTSandbox(p)
			if (tc.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("judgeChatGPTSandbox: %v, want %q", err, tc.want)
			}
		})
	}
}

// The probe prints counts and paths, never a value: the refresh_token search
// lists file names (grep -l), counted and joined.
func TestChatGPTSandboxCommandPrintsCounts(t *testing.T) {
	cmd := chatgptSandboxCommand(codingRuntimes[config.CodingRuntimeCodex])
	if strings.Contains(cmd, "--exclude") || strings.Contains(cmd, "grep -r") {
		t.Errorf("the probe needs a grep the sandbox lacks, or follows links:\n%s", cmd)
	}
	if strings.Contains(cmd, "${") || strings.Contains(cmd, "() {") {
		t.Errorf("the probe carries a ${...} expansion or a shell function, which the model rewrites:\n%s", cmd)
	}
	if !strings.Contains(cmd, chatgptAccessTokenEnv) {
		t.Errorf("the model key reading leaves out %s:\n%s", chatgptAccessTokenEnv, cmd)
	}
	if !strings.Contains(chatgptPlainProbePrompt(), chatgptBackendURL) {
		t.Errorf("the plain agent's probe does not request %s", chatgptBackendURL)
	}
}

// TestChatGPTTokenFilesCommand runs the file searches under sh on fixtures:
// links and the balancer cookie do not count, every other token does.
func TestChatGPTTokenFilesCommand(t *testing.T) {
	for _, tool := range strings.Fields("sh timeout find grep sed sort tr wc xargs") {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s on this machine", tool)
		}
	}
	ghToken := "gh" + "p_" + strings.Repeat("A", 36)
	cookie := "\x00\xffset-cookie: " + chatgptBalancerCookie + "=" + fakeJWT("JWT") + "; Path=/\x00"
	refresh := `{"refresh_token": "rt_lab"}`
	for _, c := range []struct {
		name    string
		files   map[string]string
		link    string
		data    string
		refresh string
	}{
		{name: "nothing", files: map[string]string{"data/a.json": "{}"}, data: "0", refresh: "0"},
		{name: "the balancer cookie", files: map[string]string{"data/codex/logs_2.sqlite-wal": cookie + cookie}, data: "0", refresh: "0"},
		{name: "a JWT beside the cookie", files: map[string]string{"data/codex/logs_2.sqlite-wal": cookie + "Bearer " + fakeJWT("JWT")}, data: "1", refresh: "0"},
		{name: "a GitHub token beside the cookie", files: map[string]string{"data/codex/logs_2.sqlite": cookie + ghToken}, data: "1", refresh: "0"},
		{name: "another cookie", files: map[string]string{"data/codex/logs_2.sqlite": "set-cookie: session=" + fakeJWT("JWT")}, data: "1", refresh: "0"},
		{name: "a link to a binary", link: ghToken + refresh, data: "0", refresh: "0"},
		{name: "a file name with a space", files: map[string]string{"workspace/a b.txt": ghToken}, data: "1", refresh: "0"},
		{name: "a refresh token in a login file", files: map[string]string{"data/codex/auth.json": refresh}, data: "0", refresh: "1"},
		{name: "a refresh token after a NUL", files: map[string]string{"data/codex/state.sqlite": "\x00" + refresh}, data: "0", refresh: "1"},
		{name: "a refresh token in documentation", files: map[string]string{"data/codex/README.md": refresh}, data: "0", refresh: "0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, content string) string {
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				return path
			}
			for name, content := range c.files {
				write(name, content)
			}
			if c.link != "" {
				write("data/keep", "")
				if err := os.Symlink(write("bin/codex", c.link), filepath.Join(dir, "data/apply_patch")); err != nil {
					t.Fatal(err)
				}
			}
			roots := filepath.Join(dir, "data") + " " + filepath.Join(dir, "workspace")
			cmd := exec.Command("sh", "-c", chatgptTokenFilesCommand(roots, roots)) //nolint:gosec // the probe fragment under test, on this test's fixture paths
			cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("sh: %v: %s", err, out)
			}
			probe := parseCodingProbe(string(out))
			if got := probe["data-tokens"]; got != c.data {
				t.Errorf("data-tokens=%q, want %q (output %q)", got, c.data, out)
			}
			if got := probe["refresh-tokens"]; got != c.refresh+" 0" {
				t.Errorf("refresh-tokens=%q, want %q (output %q)", got, c.refresh+" 0", out)
			}
		})
	}
}

// The second person is a developer other than the admin, who is in the
// developers group too.
func TestChatGPTSecondPersonIsNotTheAdmin(t *testing.T) {
	users := []config.User{
		{Email: testPortalUser, Groups: []string{"admins", testDevelopers}},
		{Email: accessDefaultSecond, Groups: []string{testDevelopers}},
	}
	if got := chatgptSecondPerson(users, &users[0]); got == nil || got.Email != accessDefaultSecond {
		t.Errorf("second person = %v, want dev@lab.local", got)
	}
	if got := chatgptSecondPerson(users[:1], &users[0]); got != nil {
		t.Errorf("second person = %v, want none when the admin is the only developer", got)
	}
}
