package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	runtimev1 "github.com/codefly-dev/core/generated/go/codefly/services/runtime/v1"
	"github.com/codefly-dev/core/resources"
	runners "github.com/codefly-dev/core/runners/base"
	"github.com/codefly-dev/core/standards"
	"github.com/codefly-dev/service-python/pkg/hop"
)

// fakeProc records what Start hands to the service process, standing in for
// the uvicorn process so these tests need no python, docker or network. It
// models a process that stays up until a test kills it: Wait blocks, which is
// what the runner supervisor expects of a healthy service.
type fakeProc struct {
	bin  string
	args []string
	envs []*resources.EnvironmentVariable

	// exit releases Wait, standing in for the process dying on its own.
	exit    chan struct{}
	exitErr error

	// output is the writer Start wires the process to, so a test can play back
	// what a dying process would have printed.
	output io.Writer

	// mu guards the lifecycle flags: the supervisor probes liveness from its
	// own goroutine while the test reads them.
	mu      sync.Mutex
	started bool
	stopped bool
}

func newFakeProc(bin string, args []string) *fakeProc {
	return &fakeProc{bin: bin, args: args, exit: make(chan struct{})}
}

func (p *fakeProc) Start(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.started = true
	return nil
}

func (p *fakeProc) Run(context.Context) error { return nil }

func (p *fakeProc) Stop(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.stopped {
		p.stopped = true
		close(p.exit)
	}
	return nil
}

// die stands in for the process going away on its own — an import error, a
// crash, or a clean exit nobody asked for.
func (p *fakeProc) die(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return
	}
	p.stopped = true
	p.exitErr = err
	close(p.exit)
}

func (p *fakeProc) Wait(ctx context.Context) error {
	select {
	case <-p.exit:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.exitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *fakeProc) IsRunning(context.Context) (bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.started && !p.stopped, nil
}

func (p *fakeProc) isStarted() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.started
}

func (p *fakeProc) isStopped() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopped
}

func (p *fakeProc) WaitOn(string)                      {}
func (p *fakeProc) WithDir(string)                     {}
func (p *fakeProc) WithOutput(w io.Writer)             { p.output = w }
func (p *fakeProc) StdinPipe() (io.WriteCloser, error) { return nil, errors.New("no stdin") }
func (p *fakeProc) StdoutPipe() (io.ReadCloser, error) { return nil, errors.New("no stdout") }

func (p *fakeProc) WithEnvironmentVariables(_ context.Context, envs ...*resources.EnvironmentVariable) {
	p.envs = append(p.envs, envs...)
}

func (p *fakeProc) WithEnvironmentVariablesAppend(context.Context, *resources.EnvironmentVariable, string) {
}

type fakeRunnerEnvironment struct {
	mu    sync.Mutex
	procs []*fakeProc
}

func (e *fakeRunnerEnvironment) Init(context.Context) error     { return nil }
func (e *fakeRunnerEnvironment) Stop(context.Context) error     { return nil }
func (e *fakeRunnerEnvironment) Shutdown(context.Context) error { return nil }
func (e *fakeRunnerEnvironment) WithBinary(string) error        { return nil }

func (e *fakeRunnerEnvironment) WithEnvironmentVariables(context.Context, ...*resources.EnvironmentVariable) {
}

func (e *fakeRunnerEnvironment) NewProcess(bin string, args ...string) (runners.Proc, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	proc := newFakeProc(bin, args)
	e.procs = append(e.procs, proc)
	return proc, nil
}

func (e *fakeRunnerEnvironment) started() []*fakeProc {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*fakeProc(nil), e.procs...)
}

// startTestRuntime builds a Runtime already past Init: a runner environment is
// in place, so Start goes straight to assembling the process.
func startTestRuntime(t *testing.T) (*Runtime, *fakeRunnerEnvironment) {
	t.Helper()
	runtime := NewRuntime(NewService())
	runtime.Location = t.TempDir()
	// Load is what wires the service logger the process output is forwarded to;
	// these tests skip straight to Start, so stand it up here.
	runtime.Logger = runtime.Wool
	env := &fakeRunnerEnvironment{}
	runtime.runnerEnvironment = env
	t.Cleanup(runtime.Base.StopWatcher)
	return runtime, env
}

// processEnv returns every value the process received for key, in the order
// they were applied.
func processEnv(proc *fakeProc, key string) []string {
	var values []string
	for _, env := range proc.envs {
		if env.Key == key {
			values = append(values, env.ValueAsString())
		}
	}
	return values
}

func dependencyMapping() *basev1.NetworkMapping {
	return &basev1.NetworkMapping{
		Endpoint: &basev1.Endpoint{Module: "mod", Service: "store", Name: "rest", Api: standards.REST},
		Instances: []*basev1.NetworkInstance{{
			Access:   resources.NewNativeNetworkAccess(),
			Hostname: "localhost",
			Port:     9876,
			Address:  "http://localhost:9876",
		}},
	}
}

// TestStartHonorsStartRequest pins the three StartRequest inputs that shape the
// process environment: `codefly run --set` overrides, the fixture selector, and
// the resolved addresses of the endpoints this service depends on.
func TestStartHonorsStartRequest(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	dependency := dependencyMapping()
	resp, err := runtime.Start(ctx, &runtimev1.StartRequest{
		Overrides:                   map[string]string{"LOG_LEVEL": "debug"},
		Fixture:                     "seed",
		DependenciesNetworkMappings: []*basev1.NetworkMapping{dependency},
	})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_STARTED, resp.GetStatus().GetState(), resp.GetStatus().GetMessage())
	require.Len(t, uvicornProcs(env), 1)
	proc := uvicornProcs(env)[0]
	require.True(t, proc.isStarted())

	require.Equal(t, []string{"debug"}, processEnv(proc, "LOG_LEVEL"))
	require.Equal(t, []string{"seed"}, processEnv(proc, resources.FixturePrefix))

	dependencyKey := resources.EndpointAsEnvironmentVariableKey(resources.EndpointInformationFromProto(dependency.Endpoint))
	require.Equal(t, []string{"http://localhost:9876"}, processEnv(proc, dependencyKey))
}

// TestStartOverrideBeatsConfiguration pins the precedence between the two
// sources that can name the same variable. The environment manager emits
// overrides ahead of configuration-derived values, so a `--set` aimed at a
// configuration key only takes effect because Start reorders them.
func TestStartOverrideBeatsConfiguration(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	require.NoError(t, runtime.EnvironmentVariables.AddConfigurations(ctx, &basev1.Configuration{
		Origin: "mod/store",
		Infos: []*basev1.ConfigurationInformation{{
			Name:                "postgres",
			ConfigurationValues: []*basev1.ConfigurationValue{{Key: "url", Value: "from-configuration"}},
		}},
	}))

	key := resources.ServiceConfigurationKeyFromUnique("mod/store", "postgres", "url")
	resp, err := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{key: "from-override"}})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_STARTED, resp.GetStatus().GetState(), resp.GetStatus().GetMessage())
	require.Len(t, uvicornProcs(env), 1)

	require.Equal(t, []string{"from-override"}, processEnv(uvicornProcs(env)[0], key))
}

// TestStartHotReloadKeepsProcessOnIdenticalRequest proves the hot-reload
// fast path still avoids pointless restarts when nothing about the request
// changed — uvicorn --reload already covers source edits.
func TestStartHotReloadKeepsProcessOnIdenticalRequest(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)
	runtime.FastAPI.Settings.HotReload = true

	req := &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "debug"}}
	_, err := runtime.Start(ctx, req)
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 1)
	launched := len(env.started())

	_, err = runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "debug"}})
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 1, "an unchanged request must reuse the running process")
	require.False(t, uvicornProcs(env)[0].isStopped())
	require.Len(t, env.started(), launched, keepPathSpawnsNothing)
}

// TestStartHotReloadReplacesProcessOnChangedRequest is the counterpart: a
// running process keeps the environment it was launched with, so new inputs
// only reach the service through a fresh process.
func TestStartHotReloadReplacesProcessOnChangedRequest(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)
	runtime.FastAPI.Settings.HotReload = true

	_, err := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "debug"}})
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 1)

	resp, err := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "trace"}})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_STARTED, resp.GetStatus().GetState(), resp.GetStatus().GetMessage())
	require.Len(t, uvicornProcs(env), 2)
	require.True(t, uvicornProcs(env)[0].isStopped(), "the process carrying the old environment must be torn down")
	require.Equal(t, []string{"trace"}, processEnv(uvicornProcs(env)[1], "LOG_LEVEL"))
}

// TestStartOverrideBeatsSecret pins the other half of the configuration:
// secret values reach the process through the same All() list as plain ones, so
// a `--set` aimed at a secret key must win rather than be silently shadowed.
func TestStartOverrideBeatsSecret(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	require.NoError(t, runtime.EnvironmentVariables.AddConfigurations(ctx, &basev1.Configuration{
		Origin: "mod/store",
		Infos: []*basev1.ConfigurationInformation{{
			Name: "postgres",
			ConfigurationValues: []*basev1.ConfigurationValue{
				{Key: "password", Value: "real-secret", Secret: true},
				{Key: "token", Value: "untouched-secret", Secret: true},
			},
		}},
	}))

	key := resources.ServiceSecretConfigurationKeyFromUnique("mod/store", "postgres", "password")
	_, err := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{key: "stub"}})
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 1)

	require.Equal(t, []string{"stub"}, processEnv(uvicornProcs(env)[0], key))
	// Secrets travel inside All(); an untouched one must still reach the process.
	untouched := resources.ServiceSecretConfigurationKeyFromUnique("mod/store", "postgres", "token")
	require.Equal(t, []string{"untouched-secret"}, processEnv(uvicornProcs(env)[0], untouched))
}

// TestStartWithoutOverridesLeavesEnvironmentUnchanged guards the blast radius of
// the override resolution: a service that sets nothing must receive exactly what
// the environment manager produced, entry for entry.
func TestStartWithoutOverridesLeavesEnvironmentUnchanged(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	_, err := runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 1)

	expected, err := runtime.EnvironmentVariables.All()
	require.NoError(t, err)
	require.Equal(t, resources.EnvironmentVariableAsStrings(expected), resources.EnvironmentVariableAsStrings(uvicornProcs(env)[0].envs))
}

// With secondary listeners only the agent-owned host and ports are added.
func TestStartWithoutOverridesAddsOnlyListenerEnvironment(t *testing.T) {
	rt, env := startTestRuntime(t)
	rt.Base.Runtime.RuntimeContext = resources.NewRuntimeContextNative()
	rt.grpcPort, rt.connectPort = 9090, 8081
	_, err := rt.Start(t.Context(), &runtimev1.StartRequest{})
	require.NoError(t, err)
	expected, err := rt.EnvironmentVariables.All()
	require.NoError(t, err)
	want := append(resources.EnvironmentVariableAsStrings(expected),
		"CODEFLY_LISTEN_HOST=127.0.0.1", "CODEFLY_GRPC_PORT=9090", "CODEFLY_CONNECT_PORT=8081")
	require.Equal(t, want, resources.EnvironmentVariableAsStrings(uvicornProc(t, env).envs))
}

// TestStartWithdrawnFixtureReverts proves the fixture is not a latch: dropping
// it from a later request must stop exporting it, not leave the previous
// selector in place for fixture-aware app code to branch on.
func TestStartWithdrawnFixtureReverts(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	_, err := runtime.Start(ctx, &runtimev1.StartRequest{Fixture: "seed"})
	require.NoError(t, err)
	require.Equal(t, []string{"seed"}, processEnv(uvicornProcs(env)[0], resources.FixturePrefix))

	_, err = runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 2)
	require.Empty(t, processEnv(uvicornProcs(env)[1], resources.FixturePrefix), "a withdrawn fixture must not survive into the next process")
}

// TestStartWithdrawnOverrideRevertsToConfiguration is the same guarantee for
// overrides. The environment manager appends them and never forgets, so without
// the withdrawal accounting the process would keep an override the request no
// longer carries instead of falling back to the configuration value.
func TestStartWithdrawnOverrideRevertsToConfiguration(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	require.NoError(t, runtime.EnvironmentVariables.AddConfigurations(ctx, &basev1.Configuration{
		Origin: "mod/store",
		Infos: []*basev1.ConfigurationInformation{{
			Name:                "postgres",
			ConfigurationValues: []*basev1.ConfigurationValue{{Key: "url", Value: "from-configuration"}},
		}},
	}))
	key := resources.ServiceConfigurationKeyFromUnique("mod/store", "postgres", "url")

	_, err := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{key: "from-override"}})
	require.NoError(t, err)
	require.Equal(t, []string{"from-override"}, processEnv(uvicornProcs(env)[0], key))

	_, err = runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 2)
	require.Equal(t, []string{"from-configuration"}, processEnv(uvicornProcs(env)[1], key))
}

// TestStartWithdrawnOverrideDisappearsWithoutConfiguration covers the same
// withdrawal when nothing sits underneath: the key must be gone, not retained.
func TestStartWithdrawnOverrideDisappearsWithoutConfiguration(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	_, err := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "debug"}})
	require.NoError(t, err)
	require.Equal(t, []string{"debug"}, processEnv(uvicornProcs(env)[0], "LOG_LEVEL"))

	_, err = runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 2)
	require.Empty(t, processEnv(uvicornProcs(env)[1], "LOG_LEVEL"))
}

// TestStartIgnoresSpecsOnlyChange pins that the restart decision reads only the
// fields this agent honors. Specs is not one of them, so a request differing
// only there describes an identical process and must not bounce a healthy one.
func TestStartIgnoresSpecsOnlyChange(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)
	runtime.FastAPI.Settings.HotReload = true

	_, err := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "debug"}})
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 1)

	_, err = runtime.Start(ctx, &runtimev1.StartRequest{
		Overrides: map[string]string{"LOG_LEVEL": "debug"},
		Specs:     &basev1.Specs{Fields: map[string]*basev1.SpecValue{"unread": {}}},
	})
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 1, "a Specs-only difference must not restart the process")
	require.False(t, uvicornProcs(env)[0].isStopped())
}

// TestStartSerializesConcurrentStarts guards the runner lifecycle: Start and
// Stop are concurrent gRPC handlers, and two overlapping restarts must not each
// stop the same process and leave one replacement orphaned on the bound port.
func TestStartSerializesConcurrentStarts(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)
	runtime.FastAPI.Settings.HotReload = true

	_, err := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "debug"}})
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 1)

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, startErr := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "trace"}})
			require.NoError(t, startErr)
		}()
	}
	wg.Wait()

	serviceProcs := uvicornProcs(env)
	require.Len(t, serviceProcs, 2, "the changed request must produce exactly one replacement process")
	require.True(t, serviceProcs[0].isStopped())
	require.False(t, serviceProcs[1].isStopped())
	require.Equal(t, []string{"trace"}, processEnv(serviceProcs[1], "LOG_LEVEL"))
}

// currentRunner reads the live generation the way the runtime's own code does.
// The supervisor goroutine replaces it under the same mutex.
// keepPathSpawnsNothing is why the keep-the-process path counts EVERY process
// and not just the service's.
//
// Counting all of them is what pins that the path spawns nothing at all — the
// interpreter probe included. That matters because the artifact it reports is
// the one the launch resolved, re-reported unchanged (startedartifact.go): a
// keep path that probed again would answer the same thing today and would have
// stopped describing the launch, which is the property, so it has to fail here.
const keepPathSpawnsNothing = "a Start that keeps its process must spawn nothing — not even the interpreter probe, whose answer belongs to the launch"

// uvicornProcs is the SERVICE processes a Start launched, in order.
//
// A launch also runs the interpreter probe on the same environment
// (startedartifact.go), so "the process this Start owns" is no longer
// "uvicornProcs(env)[0]". These tests are about the service process, so they say so
// rather than counting every process the environment has seen.
func uvicornProcs(env *fakeRunnerEnvironment) []*fakeProc {
	var procs []*fakeProc
	for _, proc := range env.started() {
		if slices.Contains(proc.args, "uvicorn") {
			procs = append(procs, proc)
		}
	}
	return procs
}

// probeProc is the interpreter probe the last launch ran.
func probeProc(t *testing.T, env *fakeRunnerEnvironment) *fakeProc {
	t.Helper()
	for i := len(env.started()) - 1; i >= 0; i-- {
		if proc := env.started()[i]; slices.Contains(proc.args, "--no-sync") {
			return proc
		}
	}
	t.Fatal("the launch never ran the interpreter probe")
	return nil
}

func currentRunner(runtime *Runtime) *runnerHandle {
	runtime.runnerMu.Lock()
	defer runtime.runnerMu.Unlock()
	return runtime.runner
}

// startStatus reads the status the orchestrator polls for, which is the only
// channel a dead runner has to reach `codefly run`.
func startStatus(t *testing.T, runtime *Runtime) *runtimev1.StartStatus {
	t.Helper()
	info, err := runtime.Base.Runtime.InformationResponse(context.Background(), &runtimev1.InformationRequest{})
	require.NoError(t, err)
	return info.GetStartStatus()
}

// Exercise Start without opening sockets. An override must never widen a
// native bind. Docker must still serve its published port from the container.
func TestStartSelectsPrivateListenerHost(t *testing.T) {
	for _, tc := range []struct {
		context *basev1.RuntimeContext
		host    string
	}{
		{resources.NewRuntimeContextNative(), "127.0.0.1"},
		{resources.NewRuntimeContextNix(), "127.0.0.1"},
		{resources.NewRuntimeContextContainer(), "0.0.0.0"},
	} {
		t.Run(tc.context.Kind, func(t *testing.T) {
			rt, env := startTestRuntime(t)
			rt.Base.Runtime.RuntimeContext = tc.context
			rt.port, rt.grpcPort, rt.connectPort = 8080, 9090, 8081
			req := &runtimev1.StartRequest{}
			if tc.host == "127.0.0.1" {
				req.Overrides = map[string]string{"CODEFLY_LISTEN_HOST": "0.0.0.0"}
			}
			_, err := rt.Start(t.Context(), req)
			require.NoError(t, err)
			proc := uvicornProc(t, env)
			require.Equal(t, tc.host, proc.args[slices.Index(proc.args, "--host")+1])
			hosts := processEnv(proc, "CODEFLY_LISTEN_HOST")
			if tc.host == "127.0.0.1" {
				require.Equal(t, []string{tc.host}, hosts)
			} else {
				require.Empty(t, hosts)
			}
		})
	}
}

// Reinitializing does not replace the cached execution environment. It must
// not reinterpret a host runner as a container (or the reverse).
func TestInitRejectsRunnerNetworkChangeUntilStop(t *testing.T) {
	for _, tc := range []struct {
		from, to *basev1.RuntimeContext
		host     string
	}{
		{resources.NewRuntimeContextNative(), resources.NewRuntimeContextContainer(), "127.0.0.1"},
		{resources.NewRuntimeContextNix(), resources.NewRuntimeContextContainer(), "127.0.0.1"},
		{resources.NewRuntimeContextContainer(), resources.NewRuntimeContextNative(), "0.0.0.0"},
		{resources.NewRuntimeContextContainer(), resources.NewRuntimeContextNix(), "0.0.0.0"},
	} {
		t.Run(tc.from.Kind+"-to-"+tc.to.Kind, func(t *testing.T) {
			isolateWorkingDir(t)
			rt, env, req := initStartTestRuntime(t)
			environment, err := resources.LocalEnvironment().Proto()
			require.NoError(t, err)
			rt.Environment = environment
			rt.Base.Runtime.RuntimeContext = tc.from
			req.RuntimeContext, req.Fixture = tc.from, "first"
			mapping := req.ProposedNetworkMappings[0]
			mapping.Instances = append(mapping.Instances, &basev1.NetworkInstance{
				Access: resources.NewContainerNetworkAccess(), Hostname: "probe", Port: 9999, Address: "http://probe:9999",
			})
			first, err := rt.Init(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, runtimev1.InitStatus_READY, first.GetStatus().GetState(), first.GetStatus().GetMessage())
			before := len(env.started())
			req.RuntimeContext, req.Fixture = tc.to, "refused"
			second, err := rt.Init(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, runtimev1.InitStatus_ERROR, second.GetStatus().GetState())
			require.Contains(t, second.GetStatus().GetMessage(), "Stop")
			require.Len(t, env.started(), before)
			require.Equal(t, tc.from.Kind, rt.Base.Runtime.RuntimeContext.Kind)
			dep := dependencyMapping()
			dep.Instances = append(dep.Instances, &basev1.NetworkInstance{
				Access: resources.NewContainerNetworkAccess(), Hostname: "store", Port: 9876, Address: "http://store:9876",
			})
			key := resources.EndpointAsEnvironmentVariableKey(resources.EndpointInformationFromProto(dep.Endpoint))
			beforeAddr, afterAddr := dep.Instances[0].Address, dep.Instances[1].Address
			if tc.from.Kind == resources.NewRuntimeContextContainer().Kind {
				beforeAddr, afterAddr = afterAddr, beforeAddr
			}
			start := &runtimev1.StartRequest{
				DependenciesNetworkMappings: []*basev1.NetworkMapping{dep},
				Overrides:                   map[string]string{"LOG_LEVEL": "debug"},
			}
			started, err := rt.Start(t.Context(), start)
			require.NoError(t, err)
			require.Equal(t, runtimev1.StartStatus_STARTED, started.GetStatus().GetState(), started.GetStatus().GetMessage())
			proc := uvicornProc(t, env)
			require.Equal(t, tc.host, proc.args[slices.Index(proc.args, "--host")+1])
			require.Equal(t, []string{"first"}, processEnv(proc, resources.FixturePrefix))
			require.Equal(t, []string{beforeAddr}, processEnv(proc, key))
			_, err = rt.Stop(t.Context(), &runtimev1.StopRequest{})
			require.NoError(t, err)
			require.Nil(t, rt.runnerEnvironment)
			require.NoError(t, rt.SetRuntimeContext(t.Context(), tc.to))
			require.Equal(t, tc.to.Kind, rt.Base.Runtime.RuntimeContext.Kind)

			// The same mappings now select the other network instance.
			replacement := &fakeRunnerEnvironment{}
			rt.runnerEnvironment, rt.cacheLocation = replacement, t.TempDir()
			req.Fixture = "replacement"
			again, err := rt.Init(t.Context(), req)
			require.NoError(t, err)
			require.Equal(t, runtimev1.InitStatus_READY, again.GetStatus().GetState(), again.GetStatus().GetMessage())
			restarted, err := rt.Start(t.Context(), start)
			require.NoError(t, err)
			require.Equal(t, runtimev1.StartStatus_STARTED, restarted.GetStatus().GetState(), restarted.GetStatus().GetMessage())
			next := uvicornProc(t, replacement)
			require.Equal(t, []string{afterAddr}, processEnv(next, key))
			require.Equal(t, []string{"replacement"}, processEnv(next, resources.FixturePrefix))
			require.Equal(t, 1, rt.appliedOverrides["LOG_LEVEL"])
		})
	}
}

// A built-image run can cache a host toolchain even though its service
// context says container. A source launch may never inherit that toolchain.
func TestInitRejectsReusingImageToolchainForSource(t *testing.T) {
	isolateWorkingDir(t)
	rt, req := initTestRuntime(t)
	req.RuntimeContext = resources.NewRuntimeContextContainer()
	req.RuntimeImage, req.Fixture = suppliedImage, "image"
	m := req.ProposedNetworkMappings[0]
	m.Instances = append(m.Instances, &basev1.NetworkInstance{
		Access: resources.NewContainerNetworkAccess(), Hostname: "probe", Port: 9999, Address: "http://probe:9999",
	})
	environment, err := resources.LocalEnvironment().Proto()
	require.NoError(t, err)
	rt.Environment = environment
	first, err := rt.Init(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, runtimev1.InitStatus_READY, first.GetStatus().GetState(), first.GetStatus().GetMessage())
	tooling := &fakeRunnerEnvironment{}
	rt.runnerEnvironment, rt.cacheLocation = tooling, t.TempDir()
	req.RuntimeImage, req.Fixture = "", "source"
	second, err := rt.Init(t.Context(), req)
	require.NoError(t, err)
	require.Equal(t, runtimev1.InitStatus_ERROR, second.GetStatus().GetState())
	require.Contains(t, second.GetStatus().GetMessage(), "Stop")
	require.Empty(t, tooling.started())
	require.Equal(t, "image", rt.initFixture)
	require.Equal(t, suppliedImage, rt.builtImage.FullName())
}

// TestUvicornArgsReloadIsConditional pins the command line: --reload makes
// uvicorn fork a supervisor that re-executes the app on source edits, which a
// service configured without hot reload never asked for.
func TestUvicornArgsReloadIsConditional(t *testing.T) {
	require.Equal(t,
		[]string{"run", "uvicorn", hop.EntryApp, "--host", "0.0.0.0", "--port", "8080", "--log-config", "uvicorn-log-config.json"},
		uvicornArgs(hop.EntryApp, 8080, false, true))
	require.Equal(t,
		[]string{"run", "uvicorn", hop.EntryApp, "--host", "0.0.0.0", "--port", "8080", "--log-config", "uvicorn-log-config.json",
			"--reload", "--reload-exclude", hop.EntryModule},
		uvicornArgs(hop.EntryApp, 8080, true, true))
}

// TestStartWithoutHotReloadOmitsReloadFlag is the same guarantee seen from
// Start, where the setting is actually read.
func TestStartWithoutHotReloadOmitsReloadFlag(t *testing.T) {
	runtime, env := startTestRuntime(t)

	_, err := runtime.Start(context.Background(), &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 1)
	require.Equal(t, "uv", uvicornProcs(env)[0].bin)
	require.NotContains(t, uvicornProcs(env)[0].args, "--reload")
}

// TestStartWithoutHotReloadIsIdempotent covers the setting that used to skip
// the reuse check entirely: a second identical Start built a second process and
// overwrote the handle to the first, leaving it running and unreachable.
func TestStartWithoutHotReloadIsIdempotent(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	_, err := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "debug"}})
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 1)
	launched := len(env.started())

	resp, err := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "debug"}})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_STARTED, resp.GetStatus().GetState(), resp.GetStatus().GetMessage())
	require.Len(t, uvicornProcs(env), 1, "an unchanged request must reuse the running process")
	require.False(t, uvicornProcs(env)[0].isStopped())
	require.Len(t, env.started(), launched, keepPathSpawnsNothing)
}

// TestStartWithoutHotReloadReplacesProcessOnChangedRequest is the counterpart:
// new inputs still get a new process, and the one carrying the old environment
// is reaped rather than left behind on the bound port.
func TestStartWithoutHotReloadReplacesProcessOnChangedRequest(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	_, err := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "debug"}})
	require.NoError(t, err)

	_, err = runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "trace"}})
	require.NoError(t, err)

	serviceProcs := uvicornProcs(env)
	require.Len(t, serviceProcs, 2)
	require.True(t, serviceProcs[0].isStopped(), "the process carrying the old environment must be torn down")
	require.False(t, serviceProcs[1].isStopped())
	require.Equal(t, []string{"trace"}, processEnv(serviceProcs[1], "LOG_LEVEL"))
}

// TestStartRestartsDeadProcess covers the shortcut that used to answer STARTED
// from a non-nil handle: a process that died has to be replaced, not reported.
func TestStartRestartsDeadProcess(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)
	runtime.FastAPI.Settings.HotReload = true

	req := &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "debug"}}
	_, err := runtime.Start(ctx, req)
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 1)

	uvicornProcs(env)[0].die(errors.New("exit status 1"))

	resp, err := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "debug"}})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_STARTED, resp.GetStatus().GetState(), resp.GetStatus().GetMessage())

	serviceProcs := uvicornProcs(env)
	require.Len(t, serviceProcs, 2, "an unchanged request against a dead process must start a new one")
	require.False(t, serviceProcs[1].isStopped())
	require.Equal(t, []string{"debug"}, processEnv(serviceProcs[1], "LOG_LEVEL"))
}

// TestRunnerExitRevokesStarted is the reason the supervisor exists: a process
// that dies after Start committed STARTED has to move the status back, since
// polling Information is all the orchestrator has to learn about it. The
// diagnostic must carry what the process printed on its way out — the exit
// status alone does not say which import failed.
func TestRunnerExitRevokesStarted(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	_, err := runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_STARTED, startStatus(t, runtime).GetState())

	proc := uvicornProcs(env)[0]
	_, err = proc.output.Write([]byte("ImportError: no module named 'missing'\n"))
	require.NoError(t, err)
	proc.die(errors.New("exit status 1"))

	require.Eventually(t, func() bool {
		return startStatus(t, runtime).GetState() == runtimev1.StartStatus_ERROR
	}, time.Second, 5*time.Millisecond)

	message := startStatus(t, runtime).GetMessage()
	require.Contains(t, message, "exit status 1")
	require.Contains(t, message, "ImportError: no module named 'missing'")
}

// TestCleanRunnerExitRevokesStarted covers the other half: uvicorn returning
// zero without anybody asking it to stop is still a service that is gone.
func TestCleanRunnerExitRevokesStarted(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	_, err := runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)

	uvicornProcs(env)[0].die(nil)

	require.Eventually(t, func() bool {
		return startStatus(t, runtime).GetState() == runtimev1.StartStatus_ERROR
	}, time.Second, 5*time.Millisecond)
	require.Contains(t, startStatus(t, runtime).GetMessage(), "exited unexpectedly")
}

// TestStopDoesNotRevokeStarted pins the other side of the same signal: a stop
// we asked for is not a crash, and must not be reported as one.
func TestStopDoesNotRevokeStarted(t *testing.T) {
	ctx := context.Background()
	runtime, _ := startTestRuntime(t)

	_, err := runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)

	_, err = runtime.Stop(ctx, &runtimev1.StopRequest{})
	require.NoError(t, err)

	require.Never(t, func() bool {
		return startStatus(t, runtime).GetState() == runtimev1.StartStatus_ERROR
	}, 200*time.Millisecond, 10*time.Millisecond)
}

// TestStaleRunnerExitLeavesReplacementStarted pins the generation guard. A
// supervisor can reach the mutex after the Start that replaced its process has
// already committed STARTED; the dead generation must not revoke a status that
// now describes a different, running process.
func TestStaleRunnerExitLeavesReplacementStarted(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	_, err := runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "debug"}})
	require.NoError(t, err)
	stale := currentRunner(runtime)

	_, err = runtime.Start(ctx, &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "trace"}})
	require.NoError(t, err)
	require.Len(t, uvicornProcs(env), 2)

	runtime.reportRunnerExit(stale, errors.New("exit status 1"))

	require.Equal(t, runtimev1.StartStatus_STARTED, startStatus(t, runtime).GetState())
	require.NotNil(t, currentRunner(runtime), "the replacement must still own the service")
}

// TestConcurrentStartStopAndExits runs the whole lifecycle against itself: the
// value here is the race detector, not the assertions.
func TestConcurrentStartStopAndExits(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)
	runtime.FastAPI.Settings.HotReload = true

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, startErr := runtime.Start(ctx, &runtimev1.StartRequest{
				Overrides: map[string]string{"LOG_LEVEL": fmt.Sprintf("level-%d", i%3)},
			})
			require.NoError(t, startErr)
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, proc := range env.started() {
			proc.die(errors.New("exit status 1"))
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, stopErr := runtime.Stop(ctx, &runtimev1.StopRequest{})
		require.NoError(t, stopErr)
	}()
	wg.Wait()

	_, err := runtime.Stop(ctx, &runtimev1.StopRequest{})
	require.NoError(t, err)
	require.Nil(t, currentRunner(runtime))
}

// TestStartRelaunchesWhenInitRepublishesThePort pins that the restart decision
// covers the ports Init owns, not just the StartRequest. An Init between two
// identical Starts can move the service's port; the process bound to the old
// one is not what the caller is being told is running.
func TestStartRelaunchesWhenInitRepublishesThePort(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	runtime.port = 9000
	resp, err := runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_STARTED, resp.GetStatus().GetState(), resp.GetStatus().GetMessage())
	require.Len(t, uvicornProcs(env), 1)
	require.Contains(t, uvicornProcs(env)[0].args, "9000")

	// What a re-Init resolving a different network mapping publishes.
	runtime.port = 9100
	resp, err = runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_STARTED, resp.GetStatus().GetState(), resp.GetStatus().GetMessage())

	serviceProcs := uvicornProcs(env)
	require.Len(t, serviceProcs, 2, "the process on the superseded port must be replaced")
	require.True(t, serviceProcs[0].isStopped(), "the process on the old port must be stopped")
	require.Contains(t, serviceProcs[1].args, "9100")
}

// TestStartDoesNotRefoldAnUnchangedRequest pins the other half: the port change
// above must not be mistaken for a request change. The environment manager
// appends overrides and never removes them, so re-folding an identical request
// would duplicate every entry it carries.
func TestStartDoesNotRefoldAnUnchangedRequest(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)

	req := &runtimev1.StartRequest{Overrides: map[string]string{"LOG_LEVEL": "debug"}}
	runtime.port = 9000
	_, err := runtime.Start(ctx, req)
	require.NoError(t, err)

	runtime.port = 9100
	_, err = runtime.Start(ctx, req)
	require.NoError(t, err)

	serviceProcs := uvicornProcs(env)
	require.Len(t, serviceProcs, 2)
	require.Equal(t, []string{"debug"}, processEnv(serviceProcs[1], "LOG_LEVEL"),
		"an unchanged request must be folded into the environment manager exactly once")
	require.Equal(t, 1, runtime.appliedOverrides["LOG_LEVEL"])
}

// TestStartRefusesAnAbandonedRequest pins that Start does not launch a process
// for a caller that has already given up. Start can wait on initMu for as long
// as an Init takes — a docker pull, a `uv sync` — and the process it launches
// runs on a context of its own, so it would outlive the request entirely.
func TestStartRefusesAnAbandonedRequest(t *testing.T) {
	runtime, env := startTestRuntime(t)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	resp, err := runtime.Start(ctx, &runtimev1.StartRequest{})
	require.NoError(t, err)
	require.Equal(t, runtimev1.StartStatus_ERROR, resp.GetStatus().GetState())
	require.Empty(t, env.started(), "no process may be launched for an abandoned request")
	require.Nil(t, currentRunner(runtime))
}

// A dependency a later Start withdraws, or delivers only for another backend,
// is not exported to the process that Start launches. The environment manager
// used to append each Start's dependency endpoints and never forget one, so
// the restarted service kept calling an address it no longer had.
func TestStartDropsAWithdrawnDependency(t *testing.T) {
	ctx := context.Background()
	runtime, env := startTestRuntime(t)
	dependency := dependencyMapping()
	dependencyKey := resources.EndpointAsEnvironmentVariableKey(resources.EndpointInformationFromProto(dependency.Endpoint))
	start := func(mappings ...*basev1.NetworkMapping) *fakeProc {
		t.Helper()
		resp, err := runtime.Start(ctx, &runtimev1.StartRequest{DependenciesNetworkMappings: mappings})
		require.NoError(t, err)
		require.Equal(t, runtimev1.StartStatus_STARTED, resp.GetStatus().GetState(), resp.GetStatus().GetMessage())
		procs := uvicornProcs(env)
		return procs[len(procs)-1]
	}

	require.NotEmpty(t, processEnv(start(dependency), dependencyKey))
	require.Empty(t, processEnv(start(), dependencyKey), "a withdrawn dependency is still exported")

	require.NotEmpty(t, processEnv(start(dependency), dependencyKey))
	elsewhere := dependencyMapping()
	elsewhere.Instances[0].Access = resources.NewContainerNetworkAccess()
	require.Empty(t, processEnv(start(elsewhere), dependencyKey), "a dependency this runtime cannot reach is still exported")
}
