package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/giantswarm/agentlab/internal/config"
	"github.com/giantswarm/agentlab/internal/lab"
	"github.com/giantswarm/agentlab/internal/labs"
)

// Every command a person can discover belongs to one of the help groups —
// otherwise cobra prints it under "Additional Commands", below the groups,
// which is where a new command would silently end up.
func TestEveryCommandHasAGroup(t *testing.T) {
	root := rootCmd()
	ids := []string{}
	for _, g := range root.Groups() {
		ids = append(ids, g.ID)
	}
	for _, cmd := range root.Commands() {
		if cmd.Hidden {
			continue
		}
		if !slices.Contains(ids, cmd.GroupID) {
			t.Errorf("command %q has group %q, want one of %v (see inGroup in main.go)", cmd.Name(), cmd.GroupID, ids)
		}
	}
}

// The groups a newcomer meets first, and where the everyday commands sit.
func TestGroupOrderAndPlacement(t *testing.T) {
	root := rootCmd()
	var titles []string
	for _, g := range root.Groups() {
		titles = append(titles, g.Title)
	}
	want := []string{"Setup", "Everyday", "Testing", "Cleanup", "Advanced"}
	if !slices.Equal(titles, want) {
		t.Errorf("group titles = %v, want %v (docs/cli.md carries the same order)", titles, want)
	}
	for name, group := range map[string]string{
		"up":    groupSetup,
		"open":  groupEveryday,
		"login": groupEveryday,
		"down":  groupCleanup,
		"test":  groupTesting,
	} {
		cmd := find(root, name)
		if cmd == nil {
			t.Errorf("no %q command", name)
			continue
		}
		if cmd.GroupID != group {
			t.Errorf("%q is in group %q, want %q", name, cmd.GroupID, group)
		}
	}
}

// `backstage` is gone (Backstage deploys with the platform), and `browser`
// stays only as the hidden name `login --browser` had.
func TestRetiredCommands(t *testing.T) {
	root := rootCmd()
	if cmd := find(root, "backstage"); cmd != nil {
		t.Errorf("the retired backstage command is still registered")
	}
	browser := find(root, "browser")
	if browser == nil {
		t.Fatalf("no browser command; it stays as the hidden name of `login --browser`")
	}
	if !browser.Hidden {
		t.Errorf("the browser command should be hidden")
	}
}

// `up` and `platform` carry the pre-answers for the questions they end with.
func TestBootCommandsTakeTheOfferFlags(t *testing.T) {
	root := rootCmd()
	for _, name := range []string{"up", "platform"} {
		cmd := find(root, name)
		if cmd == nil {
			t.Fatalf("no %q command", name)
		}
		for _, flag := range []string{"trust", "open"} {
			if cmd.Flags().Lookup(flag) == nil {
				t.Errorf("%q has no --%s flag", name, flag)
			}
		}
	}
}

func find(root *cobra.Command, name string) *cobra.Command {
	for _, cmd := range root.Commands() {
		if cmd.Name() == name {
			return cmd
		}
	}
	return nil
}

// A command run in a lab directory the registry does not know settles it:
// a lab from before the registry or the freedesktop folders, or one whose
// entry is gone, moves into its Home, is registered there and found from any
// directory again; its old directory keeps links to the moved files.
func TestEnterLabSettlesTheLabHere(t *testing.T) {
	regDir := t.TempDir()
	prev := labs.Dir
	labs.Dir = func() (string, error) { return regDir, nil }
	t.Cleanup(func() { labs.Dir = prev })
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, config.File), []byte("clusterName: unregistered\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "certs"), 0o750); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	if err := enterLab(labs.Enter); err != nil {
		t.Fatal(err)
	}
	home, err := labs.Home("unregistered")
	if err != nil {
		t.Fatal(err)
	}
	got, err := labs.List()
	if err != nil || len(got) != 1 || got[0].Name != "unregistered" || got[0].Dir != home {
		t.Fatalf("labs.List() = %+v, %v; want unregistered in %s", got, err, home)
	}
	if cwd, _ := os.Getwd(); cwd != home {
		t.Errorf("the command runs in %s, want the lab's Home %s", cwd, home)
	}
	for _, f := range []string{config.File, "certs"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("the old directory's %s does not resolve: %v", f, err)
		}
	}
}

// `render` from a copy of a registered lab's agentlab.yaml renders the copy
// into its own directory and leaves the registered lab's certs/ and state/
// untouched; a scratch lab of an unregistered name renders where it is too.
func TestRenderStaysInTheDirectoryOfItsConfig(t *testing.T) {
	regDir := t.TempDir()
	prev := labs.Dir
	labs.Dir = func() (string, error) { return regDir, nil }
	t.Cleanup(func() { labs.Dir = prev })
	for _, tc := range []struct{ name, clusterName string }{
		{"a copy of a registered lab's config", "registered"},
		{"a scratch lab of an unregistered name", "scratch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registered := t.TempDir()
			t.Chdir(registered)
			cfg := config.Default()
			cfg.ClusterName = "registered"
			if err := cfg.Save(); err != nil {
				t.Fatal(err)
			}
			if err := labs.Register(cfg.ClusterName, registered); err != nil {
				t.Fatal(err)
			}
			copyDir := t.TempDir()
			t.Chdir(copyDir)
			cfg.ClusterName = tc.clusterName
			if err := cfg.Save(); err != nil {
				t.Fatal(err)
			}

			cmd := renderCmd()
			cmd.SetArgs(nil)
			cmd.SilenceUsage = true
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			for _, d := range []string{lab.StateDir, "certs"} {
				if _, err := os.Stat(filepath.Join(registered, d)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the registered lab's %s/ was written (stat: %v)", d, err)
				}
				if _, err := os.Stat(filepath.Join(copyDir, d)); err != nil {
					t.Errorf("the render left no %s/ in its own directory: %v", d, err)
				}
			}
		})
	}
}

// backstage-test documents --agent in its help: the flag and what it skips.
func TestBackstageTestHelpDocumentsAgent(t *testing.T) {
	cmd := find(rootCmd(), "backstage-test")
	if cmd.Flags().Lookup("agent") == nil {
		t.Fatal("backstage-test has no --agent flag")
	}
	for _, want := range []string{"--agent <namespace>/<name>", "skipped", "left in place"} {
		if !strings.Contains(cmd.Long, want) {
			t.Errorf("backstage-test help does not say %q", want)
		}
	}
}

// Without a terminal `configure` refuses before its form starts, and the
// message names --defaults, the way without one.
func TestConfigureWithoutATerminalNamesDefaults(t *testing.T) {
	prev := formTerminal
	formTerminal = func() bool { return false }
	t.Cleanup(func() { formTerminal = prev })
	t.Setenv("ACCESSIBLE", "")
	dir := t.TempDir()
	t.Chdir(dir)

	cmd := configureCmd()
	cmd.SetArgs(nil)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	err := cmd.Execute()
	if !errors.Is(err, errHeadlessForm) {
		t.Fatalf("configure without a terminal = %v, want errHeadlessForm", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "--defaults") || strings.Contains(msg, "TTY") || strings.Contains(msg, "\n") {
		t.Fatalf("message %q: want one line naming --defaults", msg)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("configure wrote %d entries before refusing", len(entries))
	}
}

// A new lab beside a registered lab named agentlab takes the first free
// name instead of being refused; --cluster-name is validated before
// anything is discovered or written.
func TestConfigureClusterName(t *testing.T) {
	regDir := t.TempDir()
	prev := labs.Dir
	labs.Dir = func() (string, error) { return regDir, nil }
	t.Cleanup(func() { labs.Dir = prev })
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(other, config.File), []byte("clusterName: agentlab\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := labs.Register("agentlab", other); err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())

	t.Run("the default name moves past a registered lab", func(t *testing.T) {
		cfg := config.Default()
		if err := freeClusterName(cfg); err != nil {
			t.Fatal(err)
		}
		if cfg.ClusterName != "agentlab-2" {
			t.Fatalf("clusterName = %q, want agentlab-2", cfg.ClusterName)
		}
	})
	t.Run("an invalid --cluster-name is refused before anything is written", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		cmd := configureCmd()
		cmd.SetArgs([]string{"--defaults", "--cluster-name", "Not_A_Name"})
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), "--cluster-name") {
			t.Fatalf("configure --cluster-name Not_A_Name = %v, want a refusal naming the flag", err)
		}
		if entries, _ := os.ReadDir(dir); len(entries) != 0 {
			t.Fatalf("configure wrote %d entries before refusing", len(entries))
		}
	})
}

// A new lab beside a registered, stopped lab moves its ports off the ones
// that lab's agentlab.yaml records: nothing listens on them while it is down,
// yet both labs could never be up together.
func TestApplyPortsAvoidsAStoppedRegisteredLab(t *testing.T) {
	regDir := t.TempDir()
	prev := labs.Dir
	labs.Dir = func() (string, error) { return regDir, nil }
	t.Cleanup(func() { labs.Dir = prev })
	recorded := map[int]bool{}
	for _, l := range []struct {
		name               string
		dexPort, apiServer int
	}{{"agentlab", 32000, 6443}, {"agentlab-2", 32001, 6444}} {
		dir := t.TempDir()
		yaml := "clusterName: " + l.name + "\ndexPort: " + strconv.Itoa(l.dexPort) + "\napiServerPort: " + strconv.Itoa(l.apiServer) + "\n"
		if err := os.WriteFile(filepath.Join(dir, config.File), []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := labs.Register(l.name, dir); err != nil {
			t.Fatal(err)
		}
		recorded[l.dexPort], recorded[l.apiServer] = true, true
	}
	t.Chdir(t.TempDir())

	cfg := config.Default()
	cfg.ClusterName = "agentlab-3"
	applyPorts(cfg, &lab.Discovery{})
	if recorded[cfg.DexPort] || recorded[cfg.APIServerPort] {
		t.Fatalf("dexPort %d, apiServerPort %d: a stopped registered lab records them", cfg.DexPort, cfg.APIServerPort)
	}
}

// labCertsDir is the lab directory's certs/.
const labCertsDir = "certs"

// TestUndrivenLabIsLeftAlone: in a lab pinned to a kagent line another
// agentlab drives (agent-platform 4.120.1, agentlab v0.84.6's), every command
// that writes agentlab.yaml, renders into the lab or drives its kagent
// refuses before its first step, naming that agentlab, and the lab's
// directory stays as it was: no agentlab.yaml rewritten in this release's
// schema, no certs/ or state/.
func TestUndrivenLabIsLeftAlone(t *testing.T) {
	t.Setenv("AGENTLAB_TELEMETRY_OPTOUT", "1")
	t.Setenv("AGENTLAB_NO_UPDATE_CHECK", "1")
	dir := t.TempDir()
	t.Chdir(dir)
	cfg := config.Default()
	cfg.ClusterName = "line12"
	cfg.Platform.ChartVersion = "4.120.1"
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(dir, config.File)) // #nosec G304 -- the test's own lab
	if err != nil {
		t.Fatal(err)
	}
	// A checkout the portal commands accept, so only the guard stops them.
	checkout := t.TempDir()
	if err := os.MkdirAll(filepath.Join(checkout, "node_modules"), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"package.json", "app-config.yaml", "packages/backend/Dockerfile"} {
		path := filepath.Join(checkout, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	labDir := ""
	for _, tc := range []struct {
		name string
		cmd  func() *cobra.Command
		args []string
	}{
		{"configure", configureCmd, []string{"--defaults"}},
		{"up", upCmd, nil},
		{"platform", platformCmd, nil},
		{"portal dev", portalDevCmd, []string{"--checkout", checkout}},
		{"portal build", portalBuildCmd, []string{"--checkout", checkout}},
		{"reload", func() *cobra.Command { return labCmd("reload", "", lab.ApplyDex) }, nil},
		{"test", func() *cobra.Command { return labCmd("test", "", lab.Test) }, nil},
		{"platform-down", func() *cobra.Command { return labCmd("platform-down", "", lab.PlatformDown) }, nil},
		{"turn", turnCmd, []string{"--list"}},
		{"platform-test", platformTestCmd, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if labDir != "" {
				t.Chdir(labDir)
			}
			cmd := tc.cmd()
			cmd.SetArgs(tc.args)
			cmd.SilenceUsage = true
			cmd.SilenceErrors = true
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), "agentlab v0.84.6") {
				t.Errorf("%s = %v, want the refusal naming agentlab v0.84.6", tc.name, err)
			}
			wd, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			labDir = wd
			after, err := os.ReadFile(filepath.Join(wd, config.File)) // #nosec G304 -- the test's own lab
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Errorf("%s rewrote agentlab.yaml:\n%s", tc.name, after)
			}
			for _, d := range []string{lab.StateDir, labCertsDir} {
				if _, err := os.Stat(filepath.Join(wd, d)); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s wrote %s/ (stat: %v)", tc.name, d, err)
				}
			}
		})
	}
}

func TestCheckTurnTarget(t *testing.T) {
	for name, tc := range map[string]struct {
		list                                  bool
		namespace, template, harness, session string
		prompts                               int
		wantErr                               bool
	}{
		"roster":                        {list: true},
		"new session":                   {template: "a", prompts: 1},
		"new session in a namespace":    {template: "a", namespace: "ns", prompts: 1},
		"kept session":                  {session: "s", prompts: 1},
		"kept session without a prompt": {session: "s", wantErr: true},
		"kept session with a template":  {session: "s", template: "a", prompts: 1, wantErr: true},
		"kept session with a harness":   {session: "s", harness: "h", prompts: 1, wantErr: true},
		"kept session with a namespace": {session: "s", namespace: "ns", prompts: 1, wantErr: true},
		"roster with a session":         {list: true, session: "s", wantErr: true},
		"new session without a prompt":  {template: "a", wantErr: true},
		"no target":                     {prompts: 1, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			err := checkTurnTarget(tc.list, tc.namespace, tc.template, tc.harness, tc.session, tc.prompts)
			if (err != nil) != tc.wantErr {
				t.Fatalf("checkTurnTarget() error = %v, want error %v", err, tc.wantErr)
			}
		})
	}
}
