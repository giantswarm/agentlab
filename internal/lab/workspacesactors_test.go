package lab

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	ateapi "github.com/giantswarm/agentlab/internal/kagent/gen/api/ateapi/v1"
)

// TestWorkspacesActorTemplateFrom: the proof's template runs on the
// Harness's worker pool, selected by kagent's pool name and namespace labels,
// with the limits Substrate requires and no storage location of its own (a
// preview field), and declares the two existing volumes, the mirrors mounted
// read-only.
func TestWorkspacesActorTemplateFrom(t *testing.T) {
	got := workspacesActorTemplateFrom(workspacesActorRuntime{harness: "kagent/kagent", workerPool: "kagent-default"})
	if got.GetMetadata().GetName() != workspacesActorTemplate || got.GetMetadata().GetAtespace() != kagentNamespace {
		t.Errorf("metadata = %v", got.GetMetadata())
	}
	wantSelector := map[string]string{"kagent.dev/worker-pool-name": "kagent-default", "kagent.dev/worker-pool-namespace": kagentNamespace}
	if !maps.Equal(got.GetWorkerSelector().GetMatchLabels(), wantSelector) {
		t.Errorf("worker selector = %v, want %v", got.GetWorkerSelector().GetMatchLabels(), wantSelector)
	}
	if got.GetSnapshotConfig().GetStorageLocation() != "" || got.GetSnapshotConfig().GetPreferredFidelity() != ateapi.SnapshotFidelity_SNAPSHOT_FIDELITY_MEMORY {
		t.Errorf("snapshot config = %v", got.GetSnapshotConfig())
	}
	if limits := got.GetResources().GetLimits(); limits.GetCpuMillicores() <= 0 || limits.GetMemoryBytes() <= 0 {
		t.Errorf("limits = %v, want CPU and memory", limits)
	}
	if len(got.GetContainers()) != 1 || got.GetContainers()[0].GetImage() != workspacesActorImage {
		t.Fatalf("containers = %v, want one on %s", got.GetContainers(), workspacesActorImage)
	}
	mounts := map[string]*ateapi.VolumeMount{}
	for _, m := range got.GetContainers()[0].GetVolumeMounts() {
		mounts[m.GetName()] = m
	}
	if m := mounts[workspacesActorSessionVolume]; m == nil || m.GetMountPath() != workspacesTestMountPath || m.GetReadOnly() {
		t.Errorf("session mount = %v, want read-write at %s", m, workspacesTestMountPath)
	}
	if m := mounts[workspacesActorMirrorsVolume]; m == nil || m.GetMountPath() != workspacesActorMirrorsPath || !m.GetReadOnly() {
		t.Errorf("mirrors mount = %v, want read-only at %s", m, workspacesActorMirrorsPath)
	}
	if len(got.GetVolumes()) != 2 {
		t.Fatalf("volumes = %v, want the two existing volumes", got.GetVolumes())
	}
	for _, v := range got.GetVolumes() {
		if v.GetExistingVolume() == nil {
			t.Errorf("volume %s is not an existing volume", v.GetName())
		}
	}
}

// TestWorkspacesActorVolumes: both volumes from the one handle, the session
// read-write-many at its directory, the mirrors read-only-many.
func TestWorkspacesActorVolumes(t *testing.T) {
	evs := workspacesActorVolumes(workspaceVolume{Driver: companionCSIDriver, Handle: "server#share#pvc-1##"}, "b")
	want := map[string]struct {
		mode ateapi.VolumeAccessMode
		sub  string
	}{
		workspacesActorSessionVolume: {ateapi.VolumeAccessMode_VOLUME_ACCESS_MODE_READ_WRITE_MANY, "sessions/b"},
		workspacesActorMirrorsVolume: {ateapi.VolumeAccessMode_VOLUME_ACCESS_MODE_READ_ONLY_MANY, "mirrors"},
	}
	if len(evs) != len(want) {
		t.Fatalf("existing volumes = %v", evs)
	}
	for _, ev := range evs {
		w, ok := want[ev.GetName()]
		if !ok || ev.GetAccessMode() != w.mode || ev.GetSubPath() != w.sub || ev.GetDriver() != companionCSIDriver || ev.GetVolumeHandle() != "server#share#pvc-1##" {
			t.Errorf("existing volume %v", ev)
		}
	}
}

// TestExistingVolumesUnsupported: only an InvalidArgument refusing the
// template volumes' unknown field is the skip; any other refusal fails the proof.
func TestExistingVolumesUnsupported(t *testing.T) {
	for _, c := range []struct {
		err  error
		skip bool
	}{
		// Substrate 1.6.3's words.
		{status.Error(codes.InvalidArgument, "[actor_template.containers[0].volume_mounts[1]: Invalid value: unknown field with protobuf tag 10002, actor_template.volumes[0]: Invalid value: unknown field with protobuf tag 10001, actor_template.volumes[1]: Invalid value: unknown field with protobuf tag 10001]"), true},
		{status.Error(codes.InvalidArgument, "actor_template.snapshot_config.on_resume: Required value"), false},
		{status.Error(codes.PermissionDenied, "actor_template.volumes[0]: unknown field with protobuf tag 10001"), false},
		{errors.New("actor_template.volumes[0]: unknown field with protobuf tag 10001"), false},
	} {
		if _, got := existingVolumesUnsupported(c.err); got != c.skip {
			t.Errorf("existingVolumesUnsupported(%v) = %t, want %t", c.err, got, c.skip)
		}
	}
}

// TestWorkspacesActorScriptsParse: the scripts the actors and the reader
// pods run are valid sh.
func TestWorkspacesActorScriptsParse(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for name, script := range map[string]string{
		"actor":        workspacesActorScript,
		"reports":      workspacesActorReportsScript(time.Minute),
		"after-actors": workspacesAfterActorsScript,
	} {
		if out, err := exec.Command(sh, "-n", "-c", script).CombinedOutput(); err != nil { //nolint:gosec // the proof's own scripts, parsed only
			t.Errorf("%s script: %v\n%s", name, err, out)
		}
	}
}

// TestWorkspacesActorScriptGoldenIdles: the template's golden actor runs the
// script without /workspace; it keeps running instead of exiting, which would
// crash the golden.
func TestWorkspacesActorScriptGoldenIdles(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	if _, err := os.Stat("/workspace"); err == nil {
		t.Skip("this host has a /workspace")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sh, "-c", workspacesActorScript) //nolint:gosec // the proof's own script
	// The killed shell's last sleep holds the output open for a second at most.
	cmd.WaitDelay = 2 * time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() == nil {
		t.Fatalf("the script exited without /workspace (%v):\n%s", err, out)
	}
	if !strings.Contains(string(out), "the golden actor, idling") {
		t.Errorf("output %q does not say it idles", out)
	}
}
