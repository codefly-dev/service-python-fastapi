package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	runtimev1 "github.com/codefly-dev/core/generated/go/codefly/services/runtime/v1"
	"github.com/codefly-dev/core/network"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/runners/dockerrun"
	"github.com/codefly-dev/core/shared"
	"github.com/stretchr/testify/require"
)

// buildServiceImage builds the recipe the Builder emits for the scaffolded
// service, as the CLI does for a local run, and returns the reference the CLI
// would hand to Init: the repository and the digest of what the engine loaded.
func buildServiceImage(t *testing.T, builder *Builder) string {
	t.Helper()
	// As the CLI does: Init, then the recipe. No lock is prepared here. The
	// scaffold ships none, and Init is what resolves it for a service that was
	// just created and is run from its image before it ever ran natively.
	require.NoFileExists(t, filepath.Join(builder.Location, "code", "uv.lock"), "the scaffold is expected to ship without a lock")
	init, err := builder.Init(t.Context(), &builderv1.InitRequest{})
	require.NoError(t, err)
	require.Equal(t, builderv1.InitStatus_SUCCESS, init.GetState().GetState(), init.GetState().GetMessage())
	require.FileExists(t, filepath.Join(builder.Location, "code", "uv.lock"))
	plan, outputDir := emitRecipePlan(t, builder)
	require.Len(t, plan.GetRecipes(), 1)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	tag := fmt.Sprintf("codefly-fastapi-built-image-test:%d", time.Now().UnixNano())
	out, err := exec.CommandContext(ctx, "docker", "build",
		"-f", filepath.Join(outputDir, plan.GetRecipes()[0].GetDockerfile()),
		"-t", tag, builder.Location).CombinedOutput()
	require.NoError(t, err, "%s", out)
	t.Cleanup(func() {
		out, err := exec.Command("docker", "image", "rm", tag).CombinedOutput()
		require.NoError(t, err, "%s", out)
	})

	// The handoff names the image by content. An engine that keeps no
	// repository digest for an image it built itself cannot express it, and
	// the CLI refuses the handoff there too.
	out, err = exec.CommandContext(ctx, "docker", "image", "inspect", "--format", `{{join .RepoDigests "\n"}}`, tag).CombinedOutput()
	require.NoError(t, err, "%s", out)
	built := strings.TrimSpace(string(out))
	if built == "" {
		t.Skip("this container engine exposes no repository digest for a locally built image (it needs the containerd image store)")
	}
	return strings.Split(built, "\n")[0]
}

// TestStartRunsTheBuiltImage holds the run that starts a service from its own
// image. The run builds the recipe and hands the image to Init; the agent must
// then serve from that image and nothing else. Without this, a container run
// that was handed an image could keep running uvicorn on the mounted checkout
// in the toolchain container and still answer every probe, so the difference
// would only show once the image and the checkout disagreed.
func TestStartRunsTheBuiltImage(t *testing.T) {
	for _, tool := range []string{"docker", "uv"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed: the real image cannot be built", tool)
		}
	}
	ownTestContainers(t)
	ctx := context.Background()

	builder, _ := createdBuilder(t)
	identity := shared.Must(builder.Identity.Proto())
	// The runtime resolves the service through the composition that carries it.
	require.NoError(t, os.WriteFile(filepath.Join(identity.WorkspacePath, "workspace.codefly.yaml"),
		[]byte("name: test\nlayout: modules\nmodules:\n    - name: mod\n      path: mod\n"), 0o644))
	image := buildServiceImage(t, builder)

	runtime := NewRuntime(NewService())
	t.Cleanup(func() {
		destroy, err := runtime.Destroy(context.Background(), &runtimev1.DestroyRequest{})
		require.NoError(t, err)
		require.Equal(t, runtimev1.DestroyStatus_SUCCESS, destroy.GetStatus().GetState(), destroy.GetStatus().GetMessage())
	})
	env := resources.LocalEnvironment()
	_, err := runtime.Load(ctx, &runtimev1.LoadRequest{Identity: identity, Environment: shared.Must(env.Proto()), DisableCatch: true})
	require.NoError(t, err)

	runtimeContext := resources.NewRuntimeContextContainer()
	networkManager, err := network.NewRuntimeManager(ctx, nil)
	require.NoError(t, err)
	networkManager.WithTemporaryPorts()
	networkMappings, err := networkManager.GenerateNetworkMappings(ctx, env, &resources.Workspace{Name: "test"}, runtime.Identity, runtime.Endpoints, runtimeContext)
	require.NoError(t, err)

	init, err := runtime.Init(ctx, &runtimev1.InitRequest{
		RuntimeImage:            image,
		RuntimeContext:          runtimeContext,
		ProposedNetworkMappings: networkMappings,
		WorkspaceConfigurations: serveHopAuthority(t).configurations()})
	require.NoError(t, err)
	require.Equal(t, runtimev1.InitStatus_READY, init.GetStatus().GetState(), init.GetStatus().GetMessage())

	// STARTED means the endpoint answered (awaitServing), so the image booted
	// from the environment it was handed and is reachable on the allocated port.
	started, err := runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_STARTED, started.GetStatus().GetState(), started.GetStatus().GetMessage())

	instance, err := resources.FindNetworkInstanceInNetworkMappings(ctx, networkMappings, runtime.FastAPI.HTTPEndpoint, resources.NewNativeNetworkAccess())
	require.NoError(t, err)
	response, err := (&http.Client{Timeout: 2 * time.Second}).Get(instance.Address + "/health")
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	require.Equal(t, http.StatusOK, response.StatusCode)

	// What answered is the container of the handed image, with no source in it.
	name := "/" + dockerrun.ServiceImageContainerName(runtime.UniqueWithWorkspace())
	inspect := func(format string) string {
		out, err := exec.CommandContext(ctx, "docker", "container", "inspect", "--format", format, name).CombinedOutput()
		require.NoError(t, err, "%s", out)
		return strings.TrimSpace(string(out))
	}
	want, err := dockerrun.ParseRuntimeImage(image)
	require.NoError(t, err)
	require.Equal(t, want.FullName(), inspect("{{.Config.Image}}"))
	require.Equal(t, "[]", inspect("{{.Mounts}}"), "a built image serves from its own files; no source is mounted")
	require.NoDirExists(t, runtime.DockerEnvPath(), "the checkout's environment was synced although the image carries its own")
	require.Nil(t, runtime.runnerEnvironment, "a run that starts the image prepared a toolchain environment it never uses")

	// The service is that container. Killing it behind the agent's back must
	// revoke STARTED, as an unexpected exit of uvicorn does.
	out, err := exec.CommandContext(ctx, "docker", "kill", name).CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Eventually(t, func() bool {
		info, err := runtime.Information(ctx, &runtimev1.InformationRequest{})
		return err == nil && info.GetStartStatus().GetState() == runtimev1.StartStatus_ERROR
	}, 30*time.Second, 100*time.Millisecond, "the agent kept reporting a killed container as started")
}

// scaffoldContainerRuntime loads the runtime of a freshly scaffolded service
// and proposes its network mappings for a container run, as the CLI does.
func scaffoldContainerRuntime(t *testing.T) (*Runtime, *runtimev1.InitRequest) {
	t.Helper()
	ownTestContainers(t)
	ctx := context.Background()
	builder, _ := createdBuilder(t)
	identity := shared.Must(builder.Identity.Proto())
	require.NoError(t, os.WriteFile(filepath.Join(identity.WorkspacePath, "workspace.codefly.yaml"),
		[]byte("name: test\nlayout: modules\nmodules:\n    - name: mod\n      path: mod\n"), 0o644))

	runtime := NewRuntime(NewService())
	env := resources.LocalEnvironment()
	_, err := runtime.Load(ctx, &runtimev1.LoadRequest{Identity: identity, Environment: shared.Must(env.Proto()), DisableCatch: true})
	require.NoError(t, err)
	runtimeContext := resources.NewRuntimeContextContainer()
	networkManager, err := network.NewRuntimeManager(ctx, nil)
	require.NoError(t, err)
	networkManager.WithTemporaryPorts()
	mappings, err := networkManager.GenerateNetworkMappings(ctx, env, &resources.Workspace{Name: "test"}, runtime.Identity, runtime.Endpoints, runtimeContext)
	require.NoError(t, err)
	return runtime, &runtimev1.InitRequest{
		RuntimeContext:          runtimeContext,
		ProposedNetworkMappings: mappings,
		WorkspaceConfigurations: serveHopAuthority(t).configurations(),
	}
}

const suppliedImage = "codefly-local/runtime@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

// The CLI builds no image for a service whose manifest names one, and leaves
// that value's validation to the agent (runtime-init-image/v1). So the agent is
// the only place a manifest image is read: ignoring it made a container run
// fall back to uvicorn on the checkout, even for a manifest pinned to `latest`.
// The manifest wins over the run's image, and an invalid one is refused even
// beside a valid supplied image.
func TestInitSelectsTheImageTheManifestNamesOverTheOneTheRunBuilt(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv is not installed: Init cannot prepare the tooling environment")
	}
	for _, tc := range []struct {
		name     string
		manifest string
		supplied string
		refusal  string
		want     string
		local    bool
	}{
		{name: "the run's image, when the manifest names none", supplied: suppliedImage, want: suppliedImage, local: true},
		{name: "a valid manifest image", manifest: "registry.example.com/team/api:1.2.3", want: "registry.example.com/team/api:1.2.3"},
		{name: "the manifest over the run's image", manifest: "registry.example.com/team/api:1.2.3", supplied: suppliedImage, want: "registry.example.com/team/api:1.2.3"},
		{name: "a manifest on latest, beside a valid run image", manifest: "team/api:latest", supplied: suppliedImage, refusal: "latest"},
		{name: "a malformed manifest", manifest: "Not A Reference", refusal: "invalid runtime image"},
		{name: "an invalid image from the run", supplied: "team/api", refusal: "this run supplied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime, request := scaffoldContainerRuntime(t)
			t.Cleanup(func() { _, _ = runtime.Destroy(context.Background(), &runtimev1.DestroyRequest{}) })
			runtime.FastAPI.Settings.ServiceImage = tc.manifest
			request.RuntimeImage = tc.supplied

			init, err := runtime.Init(context.Background(), request)
			require.NoError(t, err)
			if tc.refusal != "" {
				require.Equal(t, runtimev1.InitStatus_ERROR, init.GetStatus().GetState())
				require.Contains(t, init.GetStatus().GetMessage(), tc.refusal)
				require.Nil(t, runtime.builtImage)
				return
			}
			require.Equal(t, runtimev1.InitStatus_READY, init.GetStatus().GetState(), init.GetStatus().GetMessage())
			require.Equal(t, tc.want, runtime.builtImage.FullName())
			require.Equal(t, tc.local, runtime.builtImageLocal, "only the run's own build is promised to be in the engine")
		})
	}
}

// The image the run built is named by digest, which says what it is and not
// that this engine still has it. Missing, it must fail the start: resolving it
// would send the reference to a registry and start whatever came back.
func TestStartNeverPullsTheImageTheRunBuilt(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv is not installed: Init cannot prepare the tooling environment")
	}
	runtime, request := scaffoldContainerRuntime(t)
	t.Cleanup(func() { _, _ = runtime.Destroy(context.Background(), &runtimev1.DestroyRequest{}) })
	request.RuntimeImage = suppliedImage
	init, err := runtime.Init(context.Background(), request)
	require.NoError(t, err)
	require.Equal(t, runtimev1.InitStatus_READY, init.GetStatus().GetState(), init.GetStatus().GetMessage())

	start, err := runtime.Start(context.Background(), &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_ERROR, start.GetStatus().GetState())
	require.Contains(t, start.GetStatus().GetMessage(), "never pulled")
}

// A container already under this service's image name may be someone else's.
// Start refuses to adopt it, and then nothing this runtime does to clean up
// after itself — the failed Start, Stop, Destroy — may remove it: it held the
// name, never the container.
func TestAFailedImageStartLeavesAnotherOwnersContainerAlone(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv is not installed: Init cannot prepare the tooling environment")
	}
	ctx := context.Background()
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		require.NoError(t, err, "%s", out)
		return strings.TrimSpace(string(out))
	}
	docker("pull", "--quiet", "alpine:3.19.1")
	local := docker("image", "inspect", "--format", "{{index .RepoDigests 0}}", "alpine:3.19.1")

	runtime, request := scaffoldContainerRuntime(t)
	request.RuntimeImage = local
	init, err := runtime.Init(ctx, request)
	require.NoError(t, err)
	require.Equal(t, runtimev1.InitStatus_READY, init.GetStatus().GetState(), init.GetStatus().GetMessage())

	name := dockerrun.ServiceImageContainerName(runtime.UniqueWithWorkspace())
	foreign := docker("create", "--name", name,
		"--label", dockerrun.LabelCodeflyOwner+"=true",
		"--label", dockerrun.LabelCodeflyName+"="+name,
		"--label", dockerrun.LabelCodeflyService+"=other/service",
		local, "sleep", "300")
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "--force", foreign).Run() })

	start, err := runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_ERROR, start.GetStatus().GetState())
	require.Contains(t, start.GetStatus().GetMessage(), "another or unbound parent service")

	stop, err := runtime.Stop(ctx, &runtimev1.StopRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StopStatus_SUCCESS, stop.GetStatus().GetState(), stop.GetStatus().GetMessage())
	destroy, err := runtime.Destroy(ctx, &runtimev1.DestroyRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.DestroyStatus_SUCCESS, destroy.GetStatus().GetState(), destroy.GetStatus().GetMessage())

	require.Equal(t, foreign, docker("container", "inspect", "--format", "{{.Id}}", name),
		"cleanup after a refused start removed another owner's container")
}
