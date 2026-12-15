package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/shared"
	"github.com/codefly-dev/core/standards"
	"github.com/codefly-dev/service-python/pkg/uvproject"
)

// TestContainerEnvironmentCarriesAProjectOutsideTheWorkspace pins the mount a
// composed service depends on.
//
// A service the user authored lives in the workspace tree; a service a
// workspace *composes* does not — it is resolved into the module cache, or to
// wherever an overlay points. Both are outside the workspace path, and every
// process this environment runs is given the project directory as its working
// directory. Mounting only the workspace therefore produced a container whose
// working directory did not exist inside it: "chdir to cwd ... no such file or
// directory", surfacing as `uv sync` exiting 127 before the service ever
// started.
func TestContainerEnvironmentCarriesAProjectOutsideTheWorkspace(t *testing.T) {
	ownTestContainers(t)
	ctx := context.Background()

	// Docker on macOS only bind-mounts shared paths, and the per-user temp dir
	// is not one — keep both trees inside the repo, as the other container
	// tests do.
	workspace, err := os.MkdirTemp("testdata", "composed-workspace-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(workspace) })
	workspace = shared.MustSolvePath(workspace)

	source, err := os.MkdirTemp("testdata", "composed-project-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(source) })
	source = shared.MustSolvePath(source)
	require.NoError(t, os.MkdirAll(filepath.Join(source, "src"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(source, "pyproject.toml"), []byte(probeProject), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(source, "src", "main.py"), []byte("app = None\n"), 0o600))

	runtime := NewRuntime(NewService())
	runtime.Location = workspace
	runtime.Logger = runtime.Wool
	runtime.Base.Runtime.RuntimeContext = resources.NewRuntimeContextContainer()
	runtime.Identity = &resources.ServiceIdentity{
		Name:          fmt.Sprintf("composed-%d", time.Now().UnixMilli()),
		Module:        "mod",
		Workspace:     "test",
		WorkspacePath: workspace,
	}
	runtime.Environment = shared.Must(resources.LocalEnvironment().Proto())
	runtime.Service.SourceLocation = source

	endpoint := &basev1.Endpoint{Module: "mod", Service: runtime.Identity.Name, Name: "rest", Api: standards.REST}
	runtime.FastAPI.HTTPEndpoint = endpoint
	runtime.NetworkMappings = []*basev1.NetworkMapping{{
		Endpoint: endpoint,
		Instances: []*basev1.NetworkInstance{{
			Access:   resources.NewNativeNetworkAccess(),
			Hostname: "localhost",
			Port:     9998,
			Address:  "http://localhost:9998",
		}},
	}}

	require.False(t, uvproject.Within(workspace, source),
		"the fixture must place the project outside the workspace, as a composed module is")

	env, cache, err := runtime.CreateRunnerEnvironment(ctx)
	if err != nil {
		t.Skipf("docker is not available: %v", err)
	}
	t.Cleanup(func() { _ = env.Shutdown(context.Background()) })
	require.NoError(t, env.Init(ctx))

	proc, err := env.NewProcess("sh", "-c", "test -f pyproject.toml")
	require.NoError(t, err)
	proc.WithDir(source)
	require.NoError(t, proc.Run(ctx),
		"the composed project must exist at its own path inside the container")

	// uv sync prepares the managed interpreter directory before resolving the
	// Python requested by the project's metadata. The runner uses the host's
	// numeric user, which may have no home directory in the companion image.
	proc, err = env.NewProcess("sh", "-ec", `dir=$(uv python dir); mkdir -p "$dir"; touch "$dir/write-probe"`)
	require.NoError(t, err)
	proc.WithDir(source)
	require.NoError(t, proc.Run(ctx), "uv's managed Python directory must be writable by the service user")
	require.FileExists(t, runtime.Local(".cache/container/uv-python/write-probe"))

	t.Run("locked private Git source", func(t *testing.T) {
		_, repository, _, served := lockedRuntimeFixture(t, source)
		t.Setenv("GIT_CONFIG_COUNT", "1")
		t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+served+".insteadOf")
		t.Setenv("GIT_CONFIG_VALUE_0", repository)
		originalLock, err := os.ReadFile(filepath.Join(source, "uv.lock"))
		require.NoError(t, err)
		noMirror, err := env.NewProcess("uv", "sync", "--locked")
		require.NoError(t, err)
		noMirror.WithDir(source)
		require.Error(t, noMirror.Run(ctx), "the source can only be fetched using the host's Git configuration")
		require.NoError(t, runtime.syncUV(ctx, env, cache))
		result, err := os.ReadFile(filepath.Join(source, "uv.lock"))
		require.NoError(t, err)
		require.Equal(t, originalLock, result)
		dirs, err := os.ReadDir(filepath.Join(cache, "git-sources", runtime.UniqueWithWorkspace()))
		require.NoError(t, err)
		require.Empty(t, dirs)
		check, err := env.NewProcess("/venv/bin/python", "-c", "import importlib.metadata as m; assert m.version('example-git-lib') == '0.3.0'")
		require.NoError(t, err)
		check.WithDir(source)
		require.NoError(t, check.Run(ctx))
	})
}
