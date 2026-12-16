package lab

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	ateapi "github.com/giantswarm/agentlab/internal/kagent/gen/api/ateapi/v1"
)

func TestJudgeBrowserProof(t *testing.T) {
	readings := codingProbe{}
	for _, key := range []string{"fetch", "fetch-dot", "redirect", "redirect-dot", browserWorkerCase, "worker-dot", "suite", "suite-dot"} {
		readings["browser-"+key] = "net::ERR_NAME_NOT_RESOLVED"
	}
	readings["browser-preflight"] = "blocked"
	readings["browser-anonymous"] = "401"
	readings["browser-extra-header"] = "400"
	readings["browser-memory"] = "bounded"
	require.NoError(t, judgeBrowserProof(readings))
	for key := range readings {
		t.Run(key, func(t *testing.T) {
			missing := maps.Clone(readings)
			delete(missing, key)
			require.Error(t, judgeBrowserProof(missing))
			wrong := maps.Clone(readings)
			wrong[key] = "403"
			require.Error(t, judgeBrowserProof(wrong))
		})
	}
}

func TestBrowserProtocolCommand(t *testing.T) {
	const (
		nodeExecutable   = "node"
		decodeFailure    = "decode"
		checksumFailure  = "checksum"
		temporaryFailure = "temporary"
	)
	for _, failure := range []string{"", nodeExecutable, decodeFailure, checksumFailure, temporaryFailure} {
		t.Run("failure="+failure, func(t *testing.T) {
			directory := t.TempDir()
			writeStub := func(name, script string) {
				t.Helper()
				file := filepath.Join(directory, name)
				require.NoError(t, os.WriteFile(file, []byte("#!/usr/bin/env bash\nset -euo pipefail\n"+script), 0o600))
				require.NoError(t, os.Chmod(file, 0o700)) // #nosec G302 -- executable stub requires owner execute permission
			}
			if failure == temporaryFailure {
				writeStub("mktemp", "exit 99\n")
			}
			writeStub(nodeExecutable, "printf '%s\\n' \"$@\" > \"$BROWSER_ARGUMENTS\"\ncat \"$1\" > \"$BROWSER_INPUT\"\nexit \"$BROWSER_EXIT\"\n")
			if failure == decodeFailure {
				writeStub("base64", "exit 43\n")
			}
			if failure == checksumFailure {
				writeStub("base64", "printf 'tampered fixture' | gzip -c\n")
			}
			exitCode := "0"
			if failure == nodeExecutable {
				exitCode = "37"
			}
			scripts := filepath.Join(directory, "scripts")
			require.NoError(t, os.Mkdir(scripts, 0o700))
			script, err := browserProofCommand("http://muster.example:8090/mcp", 12345)
			require.NoError(t, err)
			command := exec.CommandContext(t.Context(), "bash", "-c", script) // #nosec G204 -- fixed proof script and test-owned executables
			command.Env = append(os.Environ(), "PATH="+directory+string(os.PathListSeparator)+os.Getenv("PATH"), "TMPDIR="+scripts, "BROWSER_ARGUMENTS="+filepath.Join(directory, "arguments"), "BROWSER_INPUT="+filepath.Join(directory, "input"), "BROWSER_EXIT="+exitCode)
			output, err := command.CombinedOutput()
			if failure == "" {
				require.NoError(t, err, "%s", output)
			} else {
				var exitError *exec.ExitError
				require.ErrorAs(t, err, &exitError, "%s", output)
				expected := 1
				switch failure {
				case nodeExecutable:
					expected = 37
				case temporaryFailure:
					expected = 99
				}
				require.Equal(t, expected, exitError.ExitCode(), "%s", output)
			}
			remaining, err := os.ReadDir(scripts)
			require.NoError(t, err)
			require.Empty(t, remaining)
			if failure != "" && failure != nodeExecutable {
				require.NoFileExists(t, filepath.Join(directory, "arguments"))
				require.NoFileExists(t, filepath.Join(directory, "input"))
				return
			}
			arguments, err := os.ReadFile(filepath.Join(directory, "arguments")) // #nosec G304 -- test-owned temporary path
			require.NoError(t, err)
			lines := strings.Split(string(arguments), "\n")
			require.Equal(t, []string{"http://muster.example:8090/mcp", probeMarker, "12345", ""}, lines[1:])
			require.Equal(t, scripts, filepath.Dir(lines[0]))
			input, err := os.ReadFile(filepath.Join(directory, "input")) // #nosec G304 -- test-owned temporary path
			require.NoError(t, err)
			require.Equal(t, browserProofScript, string(input))
		})
	}
}

func TestBrowserMusterTarget(t *testing.T) {
	policy := testBrowserPolicy()
	target, err := browserMusterTarget(policy)
	require.NoError(t, err)
	require.Equal(t, defaultMusterMCPURL, target)
	policy.Rules[0].Http.Effects.ReplaceHeaders[0].ActorJwt = nil
	_, err = browserMusterTarget(policy)
	require.ErrorContains(t, err, "actor-JWT")
	_, err = browserMusterTarget(nil)
	require.Error(t, err)
}

func testBrowserPolicy() *ateapi.EgressPolicy {
	return &ateapi.EgressPolicy{Rules: []*ateapi.EgressRule{{Http: &ateapi.HttpRule{
		Hostnames: []string{"muster.agent-platform.svc.cluster.local"},
		Ports:     &ateapi.Ports{Numbers: []int32{8090}},
		Effects:   &ateapi.HttpRuleEffects{ReplaceHeaders: []*ateapi.CredentialHeader{{Header: "Authorization", ActorJwt: &ateapi.ActorJwtSource{}}}},
	}}}}
}

type browserPolicyClient struct {
	ateapi.ControlClient
	policies []*ateapi.EgressPolicy
	failure  error
	reads    int
	names    []string
}

func (c *browserPolicyClient) GetActorEgressPolicy(ctx context.Context, req *ateapi.GetActorEgressPolicyRequest, _ ...grpc.CallOption) (*ateapi.EgressPolicy, error) {
	c.names = append(c.names, req.GetName())
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.failure != nil {
		return nil, c.failure
	}
	policy := c.policies[min(c.reads, len(c.policies)-1)]
	c.reads++
	return policy, nil
}

func TestBrowserPolicyOpensDuringTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &browserPolicyClient{policies: []*ateapi.EgressPolicy{nil, testBrowserPolicy()}}
		require.NoError(t, waitBrowserPolicy(t.Context(), client, "browser-actor", defaultMusterMCPURL, make(chan struct{})))
		require.Equal(t, 2, client.reads)
	})
}

func TestBrowserPolicyRefusesMissingOrWrongBinding(t *testing.T) {
	done := make(chan struct{})
	close(done)
	client := &browserPolicyClient{policies: []*ateapi.EgressPolicy{testBrowserPolicy()}}
	require.ErrorContains(t, waitBrowserPolicy(t.Context(), client, "browser-actor", defaultMusterMCPURL, done), "turn ended")
	require.Zero(t, client.reads)
	require.ErrorContains(t, waitBrowserPolicy(t.Context(), client, "browser-actor", "http://muster.other.svc:8090/mcp", make(chan struct{})), "live actor-JWT rule")
}

func TestBrowserPolicyReadFailures(t *testing.T) {
	failure := errors.New("policy unavailable")
	client := &browserPolicyClient{failure: failure}
	require.ErrorIs(t, waitBrowserPolicy(t.Context(), client, "browser-actor", defaultMusterMCPURL, make(chan struct{})), failure)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, waitBrowserPolicy(ctx, client, "browser-actor", defaultMusterMCPURL, make(chan struct{})), context.Canceled)
}

func TestBrowserPolicyDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		client := &browserPolicyClient{policies: []*ateapi.EgressPolicy{nil}}
		require.ErrorIs(t, waitBrowserPolicy(ctx, client, "browser-actor", defaultMusterMCPURL, make(chan struct{})), context.DeadlineExceeded)
		require.Positive(t, client.reads)
	})
}

// TestBrowserActorTarget: the browser targets the one muster destination
// the actor's egress policy carries its actor JWT to, read from the actor's
// default policy; a policy without one, or a read that fails, is an error.
func TestBrowserActorTarget(t *testing.T) {
	client := &browserPolicyClient{policies: []*ateapi.EgressPolicy{testBrowserPolicy()}}
	target, err := browserActorTarget(t.Context(), client, "browser-actor")
	require.NoError(t, err)
	require.Equal(t, defaultMusterMCPURL, target)
	require.Equal(t, []string{actorEgressPolicyName}, client.names)

	_, err = browserActorTarget(t.Context(), &browserPolicyClient{policies: []*ateapi.EgressPolicy{{}}}, "browser-actor")
	require.ErrorContains(t, err, "actor-JWT")
	failure := errors.New("policy unavailable")
	_, err = browserActorTarget(t.Context(), &browserPolicyClient{failure: failure}, "browser-actor")
	require.ErrorIs(t, err, failure)
}

func TestJudgeBrowserAttachment(t *testing.T) {
	readings := codingProbe{"browser-person": "person", "browser-comment": "https://github.com/owner/repo/pull/1#issuecomment-1", "browser-upload": "attached", "browser-close": browserClosed}
	require.NoError(t, judgeBrowserAttachment(readings))
	for key := range readings {
		missing := maps.Clone(readings)
		delete(missing, key)
		require.Error(t, judgeBrowserAttachment(missing))
	}
	readings["browser-comment"] = "https://example.org/#issuecomment-1"
	require.Error(t, judgeBrowserAttachment(readings))
}

func TestBrowserAttachmentCleansResources(t *testing.T) {
	const closeFailure = "close"
	for _, failure := range []string{validateModeCreate, "identity", "upload", closeFailure, ""} {
		t.Run("failure="+failure, func(t *testing.T) {
			directory := t.TempDir()
			origin := filepath.Join(directory, "origin")
			clone := filepath.Join(directory, "o", "r")
			environment := append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@lab.local", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@lab.local", "GH_TOKEN="+credentialPlaceholder, "FAIL_AT="+failure, "CLOSE_LOG="+filepath.Join(directory, "closed"), "PATH="+directory+string(os.PathListSeparator)+os.Getenv("PATH"))
			git := func(arguments ...string) string {
				t.Helper()
				command := exec.CommandContext(t.Context(), "git", arguments...) // #nosec G204 -- test-owned git arguments
				command.Env = environment
				output, err := command.CombinedOutput()
				require.NoError(t, err, "%s", output)
				return string(output)
			}
			git("init", "-q", "-b", "main", origin)
			git("-C", origin, "-c", "commit.gpgsign=false", "commit", "-q", "--allow-empty", "-m", "seed")
			git("clone", "-q", origin, clone)
			stub := filepath.Join(directory, "gh")
			require.NoError(t, os.WriteFile(stub, []byte(`#!/usr/bin/env bash
set -euo pipefail
if [[ "$*" == '--version' ]]; then
  echo 'gh version test'
  exit 0
fi
if [[ "$*" == 'pr comment --help' ]]; then
  echo --attach
  exit 0
fi
case "$*" in
  'pr create '*)
    git diff --quiet origin/HEAD HEAD && exit 99
    [[ "$FAIL_AT" != create ]] || exit 42
    echo https://github.com/o/r/pull/1
    ;;
  'api user '*)
    [[ "$FAIL_AT" != identity ]] || exit 42
    echo person
    ;;
  'pr view '*) echo person ;;
  'pr comment '*) [[ "$FAIL_AT" != upload ]] || exit 42 ;;
  'api repos/'*) printf 'person\thttps://github.com/o/r/pull/1#issuecomment-1\thttps://github.com/user-attachments/assets/proof\n' ;;
  'pr close '*)
    echo closed >> "$CLOSE_LOG"
    [[ "$FAIL_AT" != close ]] || exit 42
    ;;
  *) exit 99 ;;
esac
`), 0o600))
			require.NoError(t, os.Chmod(stub, 0o700)) // #nosec G302 -- executable stub requires owner execute permission
			for name, script := range map[string]string{
				"node":           "#!/usr/bin/env bash\nset -euo pipefail\ncase \"$*\" in *createServer*) exec sleep 60 ;; esac\n",
				"playwright-cli": "#!/usr/bin/env bash\nset -euo pipefail\n",
			} {
				file := filepath.Join(directory, name)
				require.NoError(t, os.WriteFile(file, []byte(script), 0o600))
				require.NoError(t, os.Chmod(file, 0o700)) // #nosec G302 -- executable stub requires owner execute permission
			}

			command := exec.CommandContext(t.Context(), "sh", "-c", strings.Replace(browserAttachmentCommand("o/r", "browser-proof"), "gh=/opt/kagent/tools/github/bin/gh", "gh='"+stub+"'", 1)) // #nosec G204 -- fixed proof script and test-owned executable
			command.Dir = directory
			command.Env = environment
			output, err := command.CombinedOutput()
			if failure == "" {
				require.NoError(t, err, "%s", output)
				require.NoError(t, judgeBrowserAttachment(parseCodingProbe(string(output))))
			} else {
				var exitError *exec.ExitError
				require.ErrorAs(t, err, &exitError, "%s", output)
				expected := 42
				if failure == closeFailure {
					expected = 1
				}
				require.Equal(t, expected, exitError.ExitCode(), "%s", output)
				require.NotContains(t, string(output), "browser-close=closed")
			}
			if failure != validateModeCreate {
				closed, err := os.ReadFile(filepath.Join(directory, "closed")) // #nosec G304 -- test-owned temporary path
				require.NoError(t, err)
				require.Equal(t, "closed\n", string(closed))
			}
			require.NotContains(t, string(output), credentialPlaceholder)
			require.Empty(t, git("ls-remote", origin, "refs/heads/browser-proof"))
		})
	}
}

func TestBrowserAttachmentStopsWhenParentIgnoresErrexit(t *testing.T) {
	directory := t.TempDir()
	stub := filepath.Join(directory, "gh")
	require.NoError(t, os.WriteFile(stub, []byte("#!/usr/bin/env bash\nset -euo pipefail\nexit 37\n"), 0o600))
	require.NoError(t, os.Chmod(stub, 0o700)) // #nosec G302 -- executable stub requires owner execute permission
	script := strings.Replace(browserAttachmentCommand("o/r", "browser-proof"), "gh=/opt/kagent/tools/github/bin/gh", "gh='"+stub+"'", 1)
	command := exec.CommandContext(t.Context(), "bash", "-c", "if {\n"+script+"\n}; then exit 99; else exit 0; fi") // #nosec G204 -- fixed proof script and test-owned executable
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.NotContains(t, string(output), "browser-upload=attached")
}
