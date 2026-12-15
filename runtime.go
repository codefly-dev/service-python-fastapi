package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/codefly-dev/core/agents/helpers/code"
	"github.com/codefly-dev/core/agents/services"
	"github.com/codefly-dev/core/builders"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	runtimev1 "github.com/codefly-dev/core/generated/go/codefly/services/runtime/v1"
	"github.com/codefly-dev/core/resources"
	runners "github.com/codefly-dev/core/runners/base"
	dockerrun "github.com/codefly-dev/core/runners/dockerrun"
	pythonhelpers "github.com/codefly-dev/core/runners/python"
	"github.com/codefly-dev/core/shared"
	"github.com/codefly-dev/core/wool"

	"github.com/codefly-dev/service-python/pkg/hop"
	"github.com/codefly-dev/service-python/pkg/nixflake"
	pythonruntime "github.com/codefly-dev/service-python/pkg/runtime"
	"github.com/codefly-dev/service-python/pkg/uvproject"

	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials/insecure"
)

// Runtime is the FastAPI specialization of the generic Python Runtime.
//
// Embedding:
//
//	*pythonruntime.Runtime — inherits Test (uv run pytest), Lint (uv run ruff),
//	                         Build (no-op), Information, and the services.Base
//	                         chain via *pythonservice.Service promotion.
//	FastAPI               — fastapi-specific state (endpoint handles, HotReload
//	                         setting) accessed explicitly as s.FastAPI.X.
//
// Overridden methods: Load, Init, Start, Stop, Destroy — fastapi adds Docker
// runner env, port binding, uvicorn, OpenAPI regeneration, watchers.
// Inherited methods: Test, Lint, Build — the generic uv-based implementations
// are already what fastapi needs.
type Runtime struct {
	*pythonruntime.Runtime

	// FastAPI is the fastapi-layer service state. Access fastapi-specific
	// fields via s.FastAPI.*; generic fields flow through the embedded
	// Runtime (which itself embeds *pythonservice.Service).
	//
	// The persistent Python REPL machinery (exec / repl-reset commands,
	// state preservation across calls) is inherited from the generic
	// *pythonruntime.Runtime — no fastapi-specific REPL state here.
	// Specializations that need to override REPL behavior can define
	// their own cmdExec method to shadow the generic one.
	FastAPI *Service

	// internal
	runnerEnvironment runners.RunnerEnvironment
	runner            *runnerHandle

	// interpreter is the absolute path of the python `uv run` executes the app
	// with, as uv resolved it for the launch that produced s.runner (see
	// startedartifact.go). The launch that publishes the handle publishes it,
	// a Start that keeps that handle re-reports it unchanged, and the teardown
	// that drops the environment drops it too — a stale one would name a
	// program nothing is running. Guarded by runnerMu, like the handle it
	// describes.
	interpreter string

	// runnerMu serializes the runner lifecycle. Start, Stop and the supervisor
	// goroutines are concurrent and all replace s.runner; without it two
	// overlapping Starts can each stop the same process and leave one of their
	// replacements running, unreachable, on the bound port.
	//
	// It guards the rest of the runner state too — runnerEnvironment,
	// cacheLocation and the runtime context — which Init publishes while Stop
	// and Destroy are reading and releasing it.
	runnerMu sync.Mutex

	// runnerCreateMu single-flights the creation of the runner environment.
	// runnerMu cannot do that job: publishing is cheap but building is a
	// docker pull, and holding runnerMu across it would park every Stop.
	// Without it two callers each build an environment, one gets published and
	// the other is left initialized — holding a docker client and a log stream
	// — with nothing referencing it to shut it down.
	//
	// Init no longer reaches it concurrently: initMu below serializes Init
	// against itself, so runnerEnv's only production caller is single-threaded.
	// It stays because it guards runnerEnv rather than Init — the invariant
	// belongs to the function that publishes the field, not to the one caller
	// that happens to hold a bigger lock today.
	runnerCreateMu sync.Mutex

	// initMu serializes Init against Start. Init publishes what Start consumes
	// — the network mappings, port and grpcPort, and the entries it folds into
	// EnvironmentVariables — none of which runnerMu covers, so an overlapping
	// Start can otherwise launch uvicorn on a half-written port, or read the
	// environment manager while Init is appending to it. The manager is core's
	// resources.EnvironmentVariableManager and carries no synchronization of
	// its own, so nothing finer than serializing the two calls covers it.
	//
	// It is a lock of its own rather than runnerMu because Init's runner
	// section can pull an image or run `uv sync`: Stop and Destroy take only
	// runnerMu, so a teardown is never queued behind that, and Init carries the
	// environment it captured through it. Start has nothing to run against
	// until Init has published its ports, so Start is the side that waits.
	// Holding it for the whole of Init also serializes Init against itself.
	//
	// LOCK ORDER for all three mutexes on this struct:
	//
	//	initMu -> runnerCreateMu -> runnerMu
	//
	// Every acquisition follows it and nothing takes them the other way around.
	// The trap is that runnerMu is the innermost: a helper that already holds
	// it must not call anything reaching for the other two, and in particular
	// must not call CreateRunnerEnvironment, which takes runnerMu itself to
	// publish. Callers reach that through runnerEnv, holding none of the three.
	initMu sync.Mutex

	// startInputs renders the StartRequest fields the running process was
	// launched with, so a later Start can tell whether they still match.
	startInputs string
	// initFixture is the authoritative selection for the current invocation.
	initFixture string

	// launchInputs renders everything that shapes the launched process: the
	// StartRequest fields above plus the agent-owned argv state Init publishes.
	// It answers a different question from startInputs — "is the process that
	// is running still the one this request describes", rather than "did the
	// request change" — and the two diverge whenever an Init republishes the
	// ports without the StartRequest changing.
	launchInputs string

	// appliedOverrides counts, per key, how many override entries this agent
	// has handed to the environment manager. The manager appends overrides and
	// never removes them, so the counts are what lets a withdrawn key be
	// filtered back out of the process environment.
	appliedOverrides map[string]int

	// port is the mapped port of the HTTP endpoint, which uvicorn binds. Zero
	// when the service declares none: uvicorn then binds a loopback port the
	// system picks, which no endpoint publishes (uvicornArgs).
	port uint16

	// serveAddress is the address Init resolved for the HTTP endpoint, as the
	// host reaches it. Start answers STARTED only once an HTTP request to it gets
	// a response. Empty when the service declares no HTTP endpoint, and then
	// Start waits on the Connect face, else on the gRPC server (awaitServing).
	serveAddress string

	// serveTimeout bounds that wait; zero means defaultServeTimeout.
	serveTimeout time.Duration

	// answers performs one attempt to reach the endpoint; nil means an HTTP
	// GET (httpAnswers). Tests whose process is a stand-in replace it.
	answers func(ctx context.Context, target string) error

	// grpcPort is the mapped port for the service-owned gRPC listener, passed
	// to the Python process as CODEFLY_GRPC_PORT. Zero when gRPC is disabled.
	grpcPort uint16
	// grpcAddress is the address Init resolved for the gRPC server, which Start
	// waits on when the service declares neither an HTTP endpoint nor a Connect
	// face. Empty when gRPC is disabled.
	grpcAddress string

	// connectPort is the mapped port for the Connect face, passed to the
	// Python process as CODEFLY_CONNECT_PORT. Zero when Connect is disabled.
	connectPort uint16
	// connectAddress is the address Init resolved for the Connect face, which
	// Start requires to answer. Empty when Connect is disabled.
	connectAddress string

	cacheLocation string

	// hopStack is what of the hop's admission stack the project carries, read
	// by Init (hop.go). It selects what uvicorn is pointed at and whether
	// the agent-owned entry is written, so Start consumes it exactly as it
	// consumes the ports — published under initMu, which is what serializes
	// Init against Start.
	hopStack hop.Stack

	// destroyed marks the runtime as torn down, guarded by runnerMu. Destroy
	// cannot stop a Start that is already on its way — the watcher's debounce
	// can still fire one after StopWatcher — so Start consults this rather
	// than launching a process against resources Destroy is removing.
	destroyed bool
}

func NewRuntime(svc *Service) *Runtime {
	return &Runtime{
		Runtime: pythonruntime.New(svc.Service),
		FastAPI: svc,
	}
}

func (s *Runtime) Load(ctx context.Context, req *runtimev1.LoadRequest) (*runtimev1.LoadResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	if err := s.Base.Load(ctx, req.Identity, s.FastAPI.Settings); err != nil {
		return s.Base.Runtime.LoadError(err)
	}

	s.runnerMu.Lock()
	s.initFixture = ""
	s.runnerMu.Unlock()
	s.Base.Runtime.SetEnvironment(req.Environment)

	// FastAPI layout: Python source lives under <service>/code. Push onto
	// the generic Service.SourceLocation so the inherited Test / Lint see it.
	s.Service.SourceLocation = s.Local("code")
	s.Wool.Debug("code location", wool.DirField(s.Service.SourceLocation))

	endpoints, err := s.Base.Service.LoadEndpoints(ctx)
	if err != nil {
		return s.Base.Runtime.LoadError(err)
	}
	s.Endpoints = endpoints

	s.FastAPI.HTTPEndpoint, err = findHTTPEndpoint(ctx, s.Endpoints)
	if err != nil {
		return s.Base.Runtime.LoadError(err)
	}
	if err := s.FastAPI.unservedError(ctx, s.Endpoints); err != nil {
		return s.Base.Runtime.LoadError(err)
	}

	if s.FastAPI.Settings.GRPCServer.Enabled {
		s.FastAPI.GRPCEndpoint, err = resources.FindGRPCEndpoint(ctx, s.Endpoints)
		if err != nil {
			return s.Base.Runtime.LoadError(err)
		}
	}

	if err := s.FastAPI.Settings.connectSettingError(); err != nil {
		return s.Base.Runtime.LoadError(err)
	}
	if s.FastAPI.Settings.ConnectEndpoint {
		s.FastAPI.ConnectEndpoint, err = resources.FindConnectEndpoint(ctx, s.Endpoints)
		if err != nil {
			return s.Base.Runtime.LoadError(err)
		}
		if s.FastAPI.ConnectEndpoint == nil {
			return s.Base.Runtime.LoadError(fmt.Errorf("%s is on but the service declares no endpoint with api: connect", ConnectEndpointSetting))
		}
	}

	// Inherit the persistent Python REPL commands (exec, repl-reset)
	// from the generic python runtime. FastAPI adds no REPL-specific
	// behavior on top — same pattern go-grpc uses when inheriting from
	// generic go: call the generic setup, override only where needed.
	s.Runtime.RegisterReplCommands()

	return s.Base.Runtime.LoadResponse()
}

func (s *Runtime) DockerEnvPath() string {
	return path.Join(s.Location, ".cache/container/.venv")
}

// resolveRuntimeImage returns the image the service runs in: the settings
// override when one is set, else the codefly-built default. Strict pinning —
// :latest and untagged refs are rejected so builds stay reproducible.
func (s *Runtime) resolveRuntimeImage() (*resources.DockerImage, error) {
	override := s.FastAPI.Settings.RuntimeImage
	if override == "" {
		return runtimeImage, nil
	}
	parsed, err := resources.ParsePinnedImage(override)
	if err != nil {
		return nil, s.Wool.Wrapf(err, "invalid docker-image override in service.codefly.yaml")
	}
	s.Wool.Info("using docker-image override (not recommended)", wool.Field("image", parsed.FullName()))
	return parsed, nil
}

// CreateRunnerEnvironment builds the execution environment and the cache
// location that belongs to it, publishes both under runnerMu and returns them
// so the caller can keep working against locals.
//
// It must be called with runnerMu NOT held — it takes that lock to publish —
// and through runnerEnv, which single-flights it under runnerCreateMu. Calling
// it directly from a path already holding runnerMu deadlocks; calling it
// directly from two goroutines builds two environments and strands one.
func (s *Runtime) CreateRunnerEnvironment(ctx context.Context) (runners.RunnerEnvironment, string, error) {
	s.Wool.Debug("creating runner environment in", wool.DirField(s.Identity.WorkspacePath))
	image, err := s.resolveRuntimeImage()
	if err != nil {
		return nil, "", err
	}

	var env runners.RunnerEnvironment
	var cacheLocation string

	switch {
	case s.Base.Runtime.IsContainerRuntime():
		dockerEnv, err := dockerrun.NewDockerEnvironment(ctx, image, s.Identity.WorkspacePath, s.UniqueWithWorkspace())
		if err != nil {
			return nil, "", s.Wool.Wrapf(err, "cannot create docker runner")
		}
		// Every process this environment runs is given the project directory as
		// its working directory, so the project has to be inside a mount. The
		// workspace mount above carries it only for a service that lives in the
		// workspace tree. A composed service does not: it is resolved into the
		// module cache, or to wherever an overlay points, both outside the
		// workspace — and the container then starts with a working directory
		// that does not exist inside it ("chdir to cwd ... no such file or
		// directory", reported as `uv sync` exiting 127). Mount the project at
		// its own path when the workspace mount does not already cover it.
		if !uvproject.Within(s.Identity.WorkspacePath, s.Service.SourceLocation) {
			dockerEnv.WithMount(s.Service.SourceLocation, s.Service.SourceLocation)
		}
		dockerEnv.WithPause()
		// Run as the invoking host user. uv sync writes uv.lock into the
		// bind-mounted source and populates the venv; as root those files
		// become root-owned on the host, and a later Init that hashes uv.lock
		// for its dependency cache then fails with "permission denied" on any
		// host where the user isn't root (e.g. Linux CI).
		dockerEnv.WithUser(fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()))

		if s.FastAPI.HTTPEndpoint != nil {
			instance, err := resources.FindNetworkInstanceInNetworkMappings(ctx, s.NetworkMappings, s.FastAPI.HTTPEndpoint, resources.NewNativeNetworkAccess())
			if err != nil {
				return nil, "", s.Wool.Wrapf(err, "cannot find network instance")
			}
			dockerEnv.WithPort(ctx, uint16(instance.Port))
		}

		if s.FastAPI.GRPCEndpoint != nil {
			grpcInstance, grpcErr := resources.FindNetworkInstanceInNetworkMappings(ctx, s.NetworkMappings, s.FastAPI.GRPCEndpoint, resources.NewNativeNetworkAccess())
			if grpcErr != nil {
				return nil, "", s.Wool.Wrapf(grpcErr, "cannot find grpc network instance")
			}
			dockerEnv.WithPort(ctx, uint16(grpcInstance.Port))
		}

		if s.FastAPI.ConnectEndpoint != nil {
			connectInstance, connectErr := resources.FindNetworkInstanceInNetworkMappings(ctx, s.NetworkMappings, s.FastAPI.ConnectEndpoint, resources.NewNativeNetworkAccess())
			if connectErr != nil {
				return nil, "", s.Wool.Wrapf(connectErr, "cannot find connect network instance")
			}
			dockerEnv.WithPort(ctx, uint16(connectInstance.Port))
		}

		envPath := s.DockerEnvPath()
		if _, err = shared.CheckDirectoryOrCreate(ctx, envPath); err != nil {
			return nil, "", s.Wool.Wrapf(err, "cannot create docker venv environment")
		}

		s.Wool.Debug("docker environment", wool.DirField(envPath))
		// uv stores the venv under $UV_PROJECT_ENVIRONMENT or .venv by default.
		// Mount the persistent venv dir so it survives container restarts.
		dockerEnv.WithMount(s.DockerEnvPath(), "/venv")

		cacheLocation, err = s.LocalDirCreate(ctx, ".cache/container")
		if err != nil {
			return nil, "", s.Wool.Wrapf(err, "cannot create cache location")
		}
		// uv's download cache defaults to $HOME/.cache/uv; the host user has no
		// home inside the image, so give uv a writable, host-owned cache mount.
		uvCache, err := s.LocalDirCreate(ctx, ".cache/container/uv")
		if err != nil {
			return nil, "", s.Wool.Wrapf(err, "cannot create uv cache location")
		}
		dockerEnv.WithMount(uvCache, "/uv-cache")
		gitSources, err := s.LocalDirCreate(ctx, ".cache/container/git-sources/%s", s.UniqueWithWorkspace())
		if err != nil {
			return nil, "", s.Wool.Wrapf(err, "cannot create git source mount")
		}
		dockerEnv.WithReadOnlyMount(gitSources, uvproject.RuntimeGitMount)
		dockerEnv.WithEnvironmentVariables(ctx, resources.Env("UV_CACHE_DIR", "/uv-cache"))

		// The venv may link to a uv-managed interpreter. Give those interpreters
		// their own persistent home, separate from uv's disposable download cache.
		uvPython, err := s.LocalDirCreate(ctx, ".cache/container/uv-python")
		if err != nil {
			return nil, "", s.Wool.Wrapf(err, "cannot create uv interpreter location")
		}
		dockerEnv.WithMount(uvPython, "/uv-python")
		dockerEnv.WithEnvironmentVariables(ctx, resources.Env("UV_PYTHON_INSTALL_DIR", "/uv-python"))
		env = dockerEnv

	case s.Base.Runtime.IsNixRuntime():
		// Provision the devShell (python3 + uv) when the project doesn't ship a
		// flake.nix, so NewNixEnvironment has something to materialize.
		if err := nixflake.Ensure(s.Service.SourceLocation); err != nil {
			return nil, "", s.Wool.Wrapf(err, "cannot provision nix flake")
		}
		nixEnv, err := runners.NewNixEnvironment(ctx, s.Service.SourceLocation)
		if err != nil {
			return nil, "", s.Wool.Wrapf(err, "cannot create nix runner")
		}
		cacheLocation, err = s.LocalDirCreate(ctx, ".cache/nix")
		if err != nil {
			return nil, "", s.Wool.Wrapf(err, "cannot create cache location")
		}
		// Enable materialized-env caching — nix print-dev-env is run once
		// and the result is persisted under the plugin's cacheLocation.
		// Subsequent starts skip nix evaluation entirely (see nix_runner.go).
		nixEnv.WithCacheDir(cacheLocation)
		env = nixEnv

	default:
		localEnv, err := runners.NewNativeEnvironment(ctx, s.Service.SourceLocation)
		if err != nil {
			return nil, "", s.Wool.Wrapf(err, "cannot create local runner")
		}
		cacheLocation, err = s.LocalDirCreate(ctx, ".cache/local")
		if err != nil {
			return nil, "", s.Wool.Wrapf(err, "cannot create cache location")
		}
		env = localEnv
	}

	allEnvs, err := s.EnvironmentVariables.All()
	if err != nil {
		return nil, "", s.Wool.Wrapf(err, "cannot get environment variables")
	}
	env.WithEnvironmentVariables(ctx, allEnvs...)
	env.WithEnvironmentVariables(ctx, resources.Env("PYTHONUNBUFFERED", 1))

	s.runnerMu.Lock()
	defer s.runnerMu.Unlock()
	s.runnerEnvironment = env
	s.cacheLocation = cacheLocation
	// Share with Code / Tooling so AST analysis, grep, uv sync follow whatever
	// mode the plugin is in. The lock orders this against Stop, which clears
	// the same field — without it a publish can land after a teardown and
	// leave Code holding a shut-down environment. The setter is what orders it
	// against the readers: Code, Tooling and the REPL (service-python pkg/code,
	// pkg/runtime/commands) run on their own goroutines and cannot take runnerMu.
	s.FastAPI.Service.SetActiveEnvironment(env)
	return env, cacheLocation, nil
}

// runnerEnv returns the execution environment and cache location Init works
// against, creating them when the runtime holds none.
//
// The pair is read once under runnerMu and then carried as locals: Stop and
// Destroy own the same fields, and Init's runner section — a docker pull, a
// nix evaluation, `uv sync` — is far too long to hold the lock across, so a
// teardown can land anywhere inside it.
//
// runnerCreateMu spans the check and the creation so the two are atomic with
// respect to each other; runnerMu is taken only for the read and the publish.
func (s *Runtime) runnerEnv(ctx context.Context) (runners.RunnerEnvironment, string, error) {
	s.runnerCreateMu.Lock()
	defer s.runnerCreateMu.Unlock()

	s.runnerMu.Lock()
	env, cacheLocation := s.runnerEnvironment, s.cacheLocation
	s.runnerMu.Unlock()

	if env != nil {
		return env, cacheLocation, nil
	}
	return s.CreateRunnerEnvironment(ctx)
}

// SetRuntimeContext publishes the runtime context under runnerMu. Init calls
// it while Destroy reads the same field through IsContainerRuntime and Start
// reads it through applyStartInputs, both holding the lock.
func (s *Runtime) SetRuntimeContext(_ context.Context, runtimeContext *basev1.RuntimeContext) error {
	s.runnerMu.Lock()
	defer s.runnerMu.Unlock()
	s.Base.Runtime.RuntimeContext = pythonhelpers.SetPythonRuntimeContext(runtimeContext)
	return nil
}

func (s *Runtime) Init(ctx context.Context, req *runtimev1.InitRequest) (*runtimev1.InitResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	s.Base.Runtime.LogInitRequest(req)

	s.initMu.Lock()
	defer s.initMu.Unlock()

	// Init opens a new lifecycle, so a runtime torn down earlier accepts work
	// again — otherwise Init would succeed and every later Start refuse.
	s.runnerMu.Lock()
	s.destroyed = false
	s.initFixture = req.GetFixture()
	s.EnvironmentVariables.ResetFixture(s.initFixture)
	s.runnerMu.Unlock()

	if err := s.SetRuntimeContext(ctx, req.RuntimeContext); err != nil {
		return s.Base.Runtime.InitError(err)
	}

	s.Wool.Forwardf("starting execution environment in %s mode", s.Base.Runtime.RuntimeContext.Kind)

	s.EnvironmentVariables.SetRuntimeContext(s.Base.Runtime.RuntimeContext)
	s.NetworkMappings = req.ProposedNetworkMappings

	if err := s.EnvironmentVariables.AddEndpoints(ctx, s.NetworkMappings, resources.NetworkAccessFromRuntimeContext(s.Base.Runtime.RuntimeContext)); err != nil {
		return s.Base.Runtime.InitError(err)
	}
	// Workspace configuration is a separate InitRequest field, not part of
	// service/dependency configuration. Install it before creating the runner
	// so initialization and the eventual application receive the same bindings.
	// Workspace inputs have no RuntimeContext: the composition has already
	// selected its environment. Filtering them as dependency outputs drops them.
	if err := s.EnvironmentVariables.AddConfigurations(ctx, req.WorkspaceConfigurations...); err != nil {
		return s.Base.Runtime.InitError(err)
	}

	env, cacheLocation, err := s.runnerEnv(ctx)
	if err != nil {
		return s.Base.Runtime.InitErrorf(err, "cannot create runner environment")
	}

	s.Wool.Debug("init for runner environment")
	if err := env.Init(ctx); err != nil {
		return s.Base.Runtime.InitError(err)
	}

	if err := s.EnvironmentVariables.AddConfigurations(ctx, req.Configuration); err != nil {
		return s.Base.Runtime.InitError(err)
	}

	confs := resources.FilterConfigurations(req.DependenciesConfigurations, s.Base.Runtime.RuntimeContext)
	if err := s.EnvironmentVariables.AddConfigurations(ctx, confs...); err != nil {
		return s.Base.Runtime.InitError(err)
	}

	// Every listener Init publishes is reset first: a reload that dropped an
	// endpoint must not leave Start binding or waiting on the old one.
	s.port, s.serveAddress = 0, ""
	s.grpcPort, s.grpcAddress = 0, ""
	s.connectPort, s.connectAddress = 0, ""
	if s.FastAPI.HTTPEndpoint != nil {
		net, err := resources.FindNetworkInstanceInNetworkMappings(ctx, s.NetworkMappings, s.FastAPI.HTTPEndpoint, resources.NewNativeNetworkAccess())
		if err != nil {
			return s.Base.Runtime.InitError(err)
		}
		s.Infof("will run on %s", net.Address)
		s.port = uint16(net.Port)
		s.serveAddress = net.Address
	}

	if s.FastAPI.GRPCEndpoint != nil {
		grpcNet, grpcErr := resources.FindNetworkInstanceInNetworkMappings(ctx, s.NetworkMappings, s.FastAPI.GRPCEndpoint, resources.NewNativeNetworkAccess())
		if grpcErr != nil {
			return s.Base.Runtime.InitError(grpcErr)
		}
		s.grpcPort = uint16(grpcNet.Port)
		s.grpcAddress = grpcNet.Address
		s.Infof("grpc will run on %s", grpcNet.Address)
	}

	if s.FastAPI.ConnectEndpoint != nil {
		connectNet, connectErr := resources.FindNetworkInstanceInNetworkMappings(ctx, s.NetworkMappings, s.FastAPI.ConnectEndpoint, resources.NewNativeNetworkAccess())
		if connectErr != nil {
			return s.Base.Runtime.InitError(connectErr)
		}
		s.connectPort = uint16(connectNet.Port)
		s.connectAddress = connectNet.Address
		s.Infof("connect will run on %s", connectNet.Address)
	}

	hasPyProject, err := shared.FileExists(ctx, path.Join(s.Service.SourceLocation, "pyproject.toml"))
	if err != nil {
		return s.Base.Runtime.InitError(err)
	}
	if !hasPyProject {
		return s.Base.Runtime.InitErrorf(nil, "no pyproject.toml found")
	}

	// What the service can admit, before anything is started: a project with no
	// admission stack is what this agent starts unadmitted (hop.go), and
	// the one thing it must not do is start it silently.
	s.hopStack, err = hop.ReadStack(s.Service.SourceLocation)
	if err != nil {
		return s.Base.Runtime.InitError(err)
	}
	if refusal, warn := hopPolicy.Check(s.hopStack); refusal != nil {
		return s.Base.Runtime.InitError(refusal)
	} else if warn != "" {
		s.Wool.Warn(warn)
	}

	// uv sync: one command, reads pyproject.toml + uv.lock (creates lock if
	// missing). Cached on pyproject.toml + uv.lock so we only re-run when
	// dependencies actually change.
	s.Wool.Debug("computing uv dependency cache")
	deps := builders.NewDependencies("uv",
		builders.NewDependency(path.Join(s.Service.SourceLocation, "pyproject.toml")),
		builders.NewDependency(path.Join(s.Service.SourceLocation, "uv.lock")),
	).WithCache(cacheLocation)

	depUpdate, err := deps.Updated(ctx)
	if err != nil {
		return s.Base.Runtime.InitError(err)
	}

	if depUpdate {
		s.Infof("syncing uv environment")
		if err := s.syncUV(ctx, env, cacheLocation); err != nil {
			return s.Base.Runtime.InitErrorf(err, "cannot run uv sync")
		}
		if err := deps.UpdateCache(ctx); err != nil {
			return s.Base.Runtime.InitErrorf(err, "cannot update cache")
		}
	}
	s.Wool.Debug("successful init of runner")

	if err := s.initOpenAPI(ctx, env, cacheLocation); err != nil {
		return s.Base.Runtime.InitErrorf(err, "cannot generate Open API document")
	}
	return s.Base.Runtime.InitResponse()
}

// openAPIScript is the project's OpenAPI generator, relative to its source
// location: the scaffold ships it, and it dumps the schema of the app's REST
// routes to openapi/api.swagger.json.
const openAPIScript = "src/openapi.py"

// initOpenAPI regenerates the OpenAPI document when the project ships the
// generator and src/main.py changed since the last run. A project without the
// generator publishes no OpenAPI document: its HTTP endpoint serves the probes
// and its API is on another face (gRPC, Connect), so there is nothing to
// generate and nothing is run.
func (s *Runtime) initOpenAPI(ctx context.Context, env runners.RunnerEnvironment, cacheLocation string) error {
	script := path.Join(s.Service.SourceLocation, openAPIScript)
	hasScript, err := shared.FileExists(ctx, script)
	if err != nil {
		return err
	}
	if !hasScript {
		s.Wool.Debug("no OpenAPI generator: the HTTP endpoint publishes no OpenAPI document", wool.Field("path", script))
		return nil
	}
	openAPI := builders.NewDependencies("api",
		builders.NewDependency(path.Join(s.Service.SourceLocation, "src/main.py"))).WithCache(cacheLocation)
	openAPIUpdate, err := openAPI.Updated(ctx)
	if err != nil || !openAPIUpdate {
		return err
	}
	s.Infof("generating Open API document")
	if err := s.GenerateOpenAPI(ctx, env); err != nil {
		return err
	}
	if err := openAPI.UpdateCache(ctx); err != nil {
		s.Wool.Warn("cannot update openapi cache", wool.ErrField(err))
	}
	s.Wool.Debug("generate Open API done")
	return nil
}

func (s *Runtime) Start(ctx context.Context, req *runtimev1.StartRequest) (*runtimev1.StartResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	s.initMu.Lock()
	defer s.initMu.Unlock()

	// initMu is not cancellable, and Init can hold it across a docker pull and
	// a `uv sync`. The process launched below outlives this RPC on a context of
	// its own, so a Start that only reaches here after its caller gave up would
	// leave a service running for a request nobody is waiting on.
	if err := ctx.Err(); err != nil {
		return s.Base.Runtime.StartError(err)
	}

	s.runnerMu.Lock()
	defer s.runnerMu.Unlock()

	s.Base.Runtime.LogStartRequest(req)

	if s.destroyed {
		return s.Base.Runtime.StartError(s.Wool.NewError("service has been destroyed (Init must run before it can start again)"))
	}

	// Re-read here, rather than trusted from Init. InitError returns a response
	// field — InitStatus_ERROR with a nil Go error — so a caller that branches
	// on the error proceeds to Start, which is the one call that opens the
	// socket; and a long-lived agent whose Init passed with a warning can reach
	// a Start after the date has turned. The refusal belongs where the listener
	// starts.
	stack, stackErr := hop.ReadStack(s.Service.SourceLocation)
	if stackErr != nil {
		return s.Base.Runtime.StartError(stackErr)
	}
	if refusal, warn := hopPolicy.Check(stack); refusal != nil {
		return s.Base.Runtime.StartError(refusal)
	} else if warn != "" {
		s.Wool.Warn(warn)
	}
	s.hopStack = stack
	// Rewritten on every Start, including the one below that keeps the running
	// process: with hot reload, uvicorn re-imports whatever is on disk inside
	// that process, so an edit made during a developer run would otherwise be
	// what serves until the next launch.
	if stack.Complete() {
		if err := hopEntry.Write(s.Service.SourceLocation); err != nil {
			return s.Base.Runtime.StartError(err)
		}
	}

	inputs := startInputs(req)
	launch := launchInputs(inputs, s.port, s.grpcPort, s.connectPort, s.FastAPI.Settings.HotReload) +
		fmt.Sprintf("\ninit-fixture %q\nserved-app %q", s.initFixture, hop.ServedApp(s.hopStack))

	if s.runner != nil {
		switch {
		case !s.runnerAlive(ctx, s.runner):
			// The process died between two Starts — the orchestrator asking
			// again is the chance to bring the service back, not something to
			// answer from a stale handle.
			s.Infof("fastapi app is no longer running, starting it again")
		case launch == s.launchInputs:
			// A running process keeps the environment AND the command line it
			// was launched with, and uvicorn --reload already covers source
			// edits, so nothing to do. The request alone cannot answer this:
			// an Init between two identical Starts can republish the ports,
			// and the process bound to the old one is not what this request
			// describes however unchanged the request is.
			//
			// It still names what it runs: StartResponse consumes the report,
			// so keeping a process without describing it again would stamp no
			// artifact on this start and have a native run refuse a service
			// that is up and unchanged.
			return s.started()
		default:
			// Different inputs only reach the service through a new process:
			// --reload re-executes the app inside the process it was launched
			// in, which keeps that process's environment.
			s.Infof("start inputs changed, restarting fastapi app")
		}
		if err := s.stopRunner(ctx); err != nil {
			return s.Base.Runtime.StartError(err)
		}
		// The start below registers a new watcher, which would otherwise leave
		// this one running with no way to reach it.
		s.Base.StopWatcher()
	}

	if s.runnerEnvironment == nil {
		// Init must run before Start; without it NewProcess below nil-derefs
		// and panics the agent. Fail loudly with a clear error instead.
		return s.Base.Runtime.StartError(s.Wool.NewError("runner environment not initialized (Init must run before Start)"))
	}

	// The logging configuration uvicorn is started with (uvicorn_logging.go),
	// written beside the project so the filter module is importable from the
	// working directory uvicorn puts on sys.path.
	if err := writeUvicornLogging(ctx, s.Service.SourceLocation); err != nil {
		return s.Base.Runtime.StartError(err)
	}
	proc, err := s.runnerEnvironment.NewProcess("uv", uvicornArgs(hop.ServedApp(s.hopStack), s.port, s.FastAPI.Settings.HotReload)...)
	if err != nil {
		return s.Base.Runtime.StartError(err)
	}

	if inputs != s.startInputs {
		if err := s.applyStartInputs(ctx, req); err != nil {
			return s.Base.Runtime.StartErrorf(err, "applying start request")
		}
	}

	startEnvs, err := s.processEnvironment(req)
	if err != nil {
		return s.Base.Runtime.StartErrorf(err, "getting environment variables")
	}

	tail := &tailWriter{max: runnerTailLines}
	proc.WithOutput(io.MultiWriter(s.Logger, tail))
	proc.WithDir(s.Service.SourceLocation)

	proc.WithEnvironmentVariables(ctx, startEnvs...)
	if s.grpcPort != 0 {
		// The FastAPI lifespan boots the grpc.aio listener on this port
		// (src/rpc/server.py); in container/k8s the app falls back to the
		// standard gRPC port when the variable is unset. The agent owns the
		// mapped port, so it is applied after the overrides and wins over a
		// `--set` naming the same key.
		proc.WithEnvironmentVariables(ctx, resources.Env("CODEFLY_GRPC_PORT", s.grpcPort))
	}
	if s.connectPort != 0 {
		// The same for the Connect face (src/rpc/connect_gen.py), which the
		// app starts over the gRPC server on this variable alone: unset, it
		// serves no face.
		proc.WithEnvironmentVariables(ctx, resources.Env("CODEFLY_CONNECT_PORT", s.connectPort))
	}

	// What this launch runs, asked of uv in the environment this process is
	// being given — the overrides above included, since one of them can move
	// the project environment uv resolves (startedartifact.go). It is a
	// property of the launch, so it is resolved here rather than in Init and
	// re-reported unchanged by a later Start that keeps this process.
	s.interpreter = s.launchedInterpreter(ctx, startEnvs)

	// The process must outlive this RPC, so it runs under a background context
	// — cancellable, so Stop, Destroy and a replacement can tell the supervisor
	// below that the exit it is about to see was asked for.
	runningContext, cancel := context.WithCancel(s.Wool.Inject(context.Background()))
	handle := &runnerHandle{proc: proc, cancel: cancel, tail: tail}

	s.runner = handle
	s.startInputs = inputs
	s.launchInputs = launch

	if s.FastAPI.Settings.HotReload {
		conf := services.NewWatchConfiguration(requirements)
		if err := s.SetupWatcher(ctx, conf, s.EventHandler); err != nil {
			s.Wool.Warn("error in watcher", wool.ErrField(err))
		}
	}

	s.Infof("starting fastapi app via uv")
	if err := proc.Start(runningContext); err != nil {
		cancel()
		s.runner = nil // failed to start — don't leave a dead proc on the struct
		return s.Base.Runtime.StartError(err)
	}

	// STARTED is what the orchestrator starts dependents on, so it must mean
	// the endpoint answers, not that uv was launched: uvicorn binds only after
	// the app has imported and its lifespan startup has run, which for a real
	// service is seconds after the process exists.
	if err := s.awaitServing(ctx, handle); err != nil {
		s.runner = nil
		cancel()
		if stopErr := handle.proc.Stop(context.WithoutCancel(ctx)); stopErr != nil {
			s.Wool.Warn("cannot stop the fastapi app that never served", wool.ErrField(stopErr))
		}
		s.Base.StopWatcher()
		message := err.Error()
		if tail := handle.tail.Tail(); tail != "" {
			message = fmt.Sprintf("%s\n%s", message, tail)
		}
		return s.Base.Runtime.StartError(s.Wool.NewError("%s", message))
	}

	// STARTED is recorded before the supervisor is armed: revoking a status
	// that was never committed would leave the orchestrator reading STARTED for
	// a process that is already gone.
	resp, err := s.started()
	go s.superviseRunner(runningContext, handle)

	s.Wool.Debug("start done")
	return resp, err
}

// started names what this start ran and answers STARTED.
//
// Every successful Start returns through here, because core consumes the
// report at each StartResponse: an agent that names its build at the first
// start and not at the restart reports nothing for the restart, which a
// consumer refuses rather than carrying the previous process's answer over to
// the one now running. The failure paths deliberately do not go through it —
// StartError discards any report, so a build named for a process that never
// served is never stamped on the attempt that does.
func (s *Runtime) started() (*runtimev1.StartResponse, error) {
	s.Base.Runtime.ReportStartedArtifact(s.startedArtifact())
	return s.Base.Runtime.StartResponse()
}

// defaultServeTimeout bounds how long Start waits for the service to answer.
// It covers `uv run` resolving the environment, the app import and its
// lifespan startup; a service that has not answered by then is not coming up.
const defaultServeTimeout = 3 * time.Minute

// servePollInterval is the pause between two attempts to reach the endpoint.
const servePollInterval = 250 * time.Millisecond

// serveTarget is the listener Start waits on before it answers STARTED, and
// how one attempt reaches it: the HTTP endpoint when the service declares one,
// else the Connect face, else the gRPC server. Empty when there is none (no
// Init), which skips the wait.
func (s *Runtime) serveTarget() (name, target string, answers func(context.Context, string) error) {
	switch {
	case s.serveAddress != "":
		name, target, answers = "HTTP endpoint", httpTarget(s.serveAddress), httpAnswers
	case s.connectAddress != "":
		name, target, answers = "Connect face", httpTarget(s.connectAddress), httpAnswers
	case s.grpcAddress != "":
		name, target, answers = "gRPC server", s.grpcAddress, grpcAnswers
	default:
		return "", "", nil
	}
	if s.answers != nil {
		answers = s.answers
	}
	return name, target, answers
}

// awaitServing returns once the service's listener answers (serveTarget). An
// HTTP listener answers with any status: readiness here means the endpoint
// accepts and serves connections, and what the app answers on "/" is its own
// business. A bare TCP accept is not enough: in a container runtime the
// published port is accepted by the engine's proxy before anything listens
// behind it. It fails when the process exits first, when ctx ends, or after the
// serve timeout.
func (s *Runtime) awaitServing(ctx context.Context, handle *runnerHandle) error {
	name, target, answers := s.serveTarget()
	if target == "" {
		return nil
	}
	timeout := s.serveTimeout
	if timeout <= 0 {
		timeout = defaultServeTimeout
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	started := time.Now()
	var last error
	for {
		err := answers(ctx, target)
		if err == nil {
			s.Infof("fastapi app serving its %s at %s after %s", name, target, time.Since(started).Round(100*time.Millisecond))
			if s.serveAddress == "" {
				return nil
			}
			return s.awaitConnect(ctx, answers)
		}
		last = err
		if !s.runnerAlive(ctx, handle) {
			return fmt.Errorf("fastapi app exited before its %s at %s answered", name, target)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("start abandoned before the %s at %s answered: %w", name, target, ctx.Err())
		case <-deadline.C:
			return fmt.Errorf("the %s at %s did not answer within %s: %v", name, target, timeout, last)
		case <-time.After(servePollInterval):
		}
	}
}

// connectGrace is how long the Connect face may lag the HTTP endpoint. The
// scaffold's main starts it in the startup uvicorn finishes before it listens,
// so it normally answers at once; the grace covers an app that starts it from
// its own lifespan a moment later.
const connectGrace = 5 * time.Second

// awaitConnect requires the Connect face to answer once the HTTP endpoint
// does. connect-endpoint advertises the port to every consumer, so a process
// that never serves it (a main.py scaffolded before the generated main started
// the face) is refused by name rather than left STARTED with a port that
// refuses connections. The face answers any HTTP request, a GET with 405.
func (s *Runtime) awaitConnect(ctx context.Context, answers func(context.Context, string) error) error {
	if s.connectAddress == "" {
		return nil
	}
	target := httpTarget(s.connectAddress)
	deadline := time.Now().Add(connectGrace)
	for {
		err := answers(ctx, target)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("%s is on but nothing serves the Connect face at %s: the app must start it once its gRPC server listens, as the scaffold's src/main.py does (connect_gen.start(grpc_port) from src/rpc/connect_gen.py): %v", ConnectEndpointSetting, s.connectAddress, err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(servePollInterval):
		}
	}
}

// httpTarget is address as the URL of its root, whether or not it carries a
// scheme.
func httpTarget(address string) string {
	if !strings.Contains(address, "://") {
		address = "http://" + address
	}
	return strings.TrimRight(address, "/") + "/"
}

// serveClient is what httpAnswers probes with: one bounded attempt, and a
// redirect counts as an answer since the endpoint is serving.
var serveClient = &http.Client{
	Timeout:       time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// httpAnswers reports whether one GET to target got an HTTP response.
func httpAnswers(ctx context.Context, target string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	response, err := serveClient.Do(request)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4<<10))
	return response.Body.Close()
}

// grpcAnswers reports whether a gRPC server at address completes the HTTP/2
// handshake within one bounded attempt. The connection is ready only once the
// server's own SETTINGS frame arrives, which an engine's proxy accepting the
// port on the server's behalf cannot send.
func grpcAnswers(ctx context.Context, address string) error {
	if _, hostPort, found := strings.Cut(address, "://"); found {
		address = hostPort
	}
	conn, err := grpc.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	conn.Connect()
	for {
		state := conn.GetState()
		if state == connectivity.Ready {
			return nil
		}
		if !conn.WaitForStateChange(ctx, state) {
			return fmt.Errorf("no gRPC handshake at %s (%s)", address, state)
		}
	}
}

// uvicornArgs renders the `uv run` invocation. --reload is conditional: it
// makes uvicorn fork a supervisor that re-executes the app on source edits,
// which is not what a service configured without hot reload asked for.
//
// app is what uvicorn serves: the agent-owned entry that wraps the application
// in the hop's admission (hop.go), never the application itself for a
// project that carries the stack the entry imports.
//
// Port zero is a service with no HTTP endpoint. Its app still runs under
// uvicorn, because the app's lifespan is what starts its gRPC server and
// Connect face, but its HTTP listener is no endpoint: it binds a loopback port
// the system picks and no one is told.
func uvicornArgs(app string, port uint16, hotReload bool) []string {
	host := "0.0.0.0"
	if port == 0 {
		host = "127.0.0.1"
	}
	args := []string{"run", "uvicorn", app, "--host", host, "--port", fmt.Sprintf("%d", port), "--log-config", uvicornLogConfigFile}

	if hotReload {
		// The entry is excluded from the watch: it is the agent's file, so an
		// edit to it is not a source change to reload on. The reloader still
		// re-imports it from disk on a reload another edit triggers, so an edit
		// does survive inside a developer run until the next Start rewrites it
		// — service-python pkg/hop states what this boundary does and does not cover.
		args = append(args, "--reload", "--reload-exclude", hop.EntryModule)
	}
	return args
}

// runnerHandle is one launched process: the proc itself, the cancel function of
// the context it runs under, and the tail of its output. Handles are never
// reused — every Start that replaces a process installs a new one, and the
// supervisor compares identity to tell whether the exit it observed still
// describes the service.
type runnerHandle struct {
	proc   runners.Proc
	cancel context.CancelFunc
	tail   *tailWriter

	// exited is set by the supervisor as soon as the process is gone, so a
	// Start landing before the supervisor reaches the mutex still sees a dead
	// generation rather than a live-looking handle.
	exited atomic.Bool
}

// runnerAlive reports whether the process behind the handle is still up. The
// runner is asked directly because Start can land in the window between the
// process dying and its supervisor being scheduled. A probe that cannot answer
// counts as dead: the agent must not answer STARTED for a process whose
// liveness it could not confirm.
func (s *Runtime) runnerAlive(ctx context.Context, handle *runnerHandle) bool {
	if handle.exited.Load() {
		return false
	}
	running, err := handle.proc.IsRunning(ctx)
	if err != nil {
		s.Wool.Warn("cannot tell whether the fastapi app is running", wool.ErrField(err))
		return false
	}
	return running
}

// stopRunner ends the current generation. It must be called with runnerMu held.
// Cancelling before the kill is what tells the supervisor the exit was asked
// for; dropping the handle first means even a failed Stop cannot leave a
// generation that still owns the service's status.
func (s *Runtime) stopRunner(ctx context.Context) error {
	handle := s.runner
	if handle == nil {
		return nil
	}
	s.runner = nil
	handle.cancel()
	return handle.proc.Stop(ctx)
}

// superviseRunner turns the death of a uvicorn process into a revoked STARTED.
// Start commits the status and returns; without this the agent would keep
// reporting a service that exited on an import error, and `codefly run` has no
// other way to learn about it (it polls Information).
//
// This is process supervision, not application readiness: with --reload the
// uvicorn supervisor survives an application that fails to import, so a live
// process is a weaker claim than a serving one. Start established once that the
// endpoint answered (awaitServing); readiness after that stays with the
// orchestrator's probes against the endpoints the service declares.
func (s *Runtime) superviseRunner(ctx context.Context, handle *runnerHandle) {
	err := handle.proc.Wait(ctx)
	handle.exited.Store(true)
	if ctx.Err() != nil {
		// Stop, Destroy or a replacement cancelled this generation: the exit
		// was asked for.
		return
	}
	s.reportRunnerExit(handle, err)
}

// reportRunnerExit revokes STARTED for an unexpected exit — a non-zero one, and
// a clean one just the same, since nothing asked this process to stop.
func (s *Runtime) reportRunnerExit(handle *runnerHandle, err error) {
	s.runnerMu.Lock()
	defer s.runnerMu.Unlock()
	if s.runner != handle {
		// A replacement already owns the service; this generation's death says
		// nothing about the process that is running now.
		return
	}
	s.runner = nil

	message := "fastapi app exited unexpectedly"
	if err != nil {
		message = fmt.Sprintf("%s: %v", message, err)
	}
	if tail := handle.tail.Tail(); tail != "" {
		message = fmt.Sprintf("%s\n%s", message, tail)
	}
	s.Wool.Error(message)
	s.Base.Runtime.MarkRunnerExited(s.Wool.NewError("%s", message))
}

// runnerTailLines is how much process output the agent keeps to explain an
// unexpected exit. A Python traceback is the diagnostic that matters here and
// fits well inside it.
const runnerTailLines = 20

// tailWriter mirrors process output into a bounded ring of its most recent
// lines. An exit status alone says nothing about why uvicorn died; the
// traceback it printed on the way out does.
type tailWriter struct {
	mu      sync.Mutex
	lines   []string
	partial string
	max     int
}

func (w *tailWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	segments := strings.Split(w.partial+string(p), "\n")
	w.partial = segments[len(segments)-1]
	for _, line := range segments[:len(segments)-1] {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		w.lines = append(w.lines, line)
	}
	if len(w.lines) > w.max {
		w.lines = slices.Clone(w.lines[len(w.lines)-w.max:])
	}
	return len(p), nil
}

func (w *tailWriter) Tail() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	lines := w.lines
	if strings.TrimSpace(w.partial) != "" {
		lines = append(slices.Clone(lines), w.partial)
	}
	return strings.Join(lines, "\n")
}

// startInputs renders the StartRequest fields this agent turns into process
// environment: the per-service overrides of `codefly run --set`, the fixture
// selector, and the addresses of the endpoints this service depends on.
// req.Specs carries agent-specific runtime knobs and fastapi defines none, so
// it is deliberately absent — a request differing only there produces an
// identical process and must not cost a restart.
func startInputs(req *runtimev1.StartRequest) string {
	lines := []string{fmt.Sprintf("fixture %s", req.GetFixture())}
	for _, key := range slices.Sorted(maps.Keys(req.GetOverrides())) {
		lines = append(lines, fmt.Sprintf("override %s=%s", key, req.GetOverrides()[key]))
	}
	var dependencies []string
	for _, mapping := range req.GetDependenciesNetworkMappings() {
		endpoint := mapping.GetEndpoint()
		for _, instance := range mapping.GetInstances() {
			dependencies = append(dependencies, fmt.Sprintf("dependency %s/%s/%s/%s %s %s",
				endpoint.GetModule(), endpoint.GetService(), endpoint.GetName(), endpoint.GetApi(),
				instance.GetAccess().GetKind(), instance.GetAddress()))
		}
	}
	slices.Sort(dependencies)
	return strings.Join(append(lines, dependencies...), "\n")
}

// launchInputs extends the StartRequest fingerprint with the state this agent
// owns rather than receives: the ports Init resolves from the proposed network
// mappings, and the hot-reload setting. Both reach uvicorn's command line, so a
// process launched under different values is not serving what the caller asked
// for even when the StartRequest is byte-identical.
//
// It is deliberately separate from startInputs: that one gates applyStartInputs,
// which must fire only when the request itself changed, because the environment
// manager appends overrides and endpoints without ever removing any.
func launchInputs(requestInputs string, port uint16, grpcPort uint16, connectPort uint16, hotReload bool) string {
	return fmt.Sprintf("%s\nport %d\ngrpc-port %d\nconnect-port %d\nhot-reload %t", requestInputs, port, grpcPort, connectPort, hotReload)
}

// applyStartInputs folds the StartRequest into the environment manager. Callers
// must only invoke it when the inputs actually changed: the manager appends
// overrides and endpoints without ever removing any, so re-folding an unchanged
// request would grow those slices on every restart.
func (s *Runtime) applyStartInputs(ctx context.Context, req *runtimev1.StartRequest) error {
	overrides := req.GetOverrides()
	s.EnvironmentVariables.AddOverrides(overrides)
	if s.appliedOverrides == nil {
		s.appliedOverrides = make(map[string]int, len(overrides))
	}
	for key := range overrides {
		s.appliedOverrides[key]++
	}

	networkAccess := resources.NetworkAccessFromRuntimeContext(s.Base.Runtime.RuntimeContext)
	if unresolved := unresolvedDependencies(req.GetDependenciesNetworkMappings(), networkAccess); len(unresolved) > 0 {
		// AddEndpoints drops these silently, which surfaces much later as a
		// missing variable inside the service rather than as a start problem.
		s.Wool.Warn("dependency endpoints carry no address reachable from this runtime context and are not exported",
			wool.Field("access", networkAccess.GetKind()),
			wool.Field("endpoints", strings.Join(unresolved, ", ")))
	}
	if err := s.EnvironmentVariables.AddEndpoints(ctx, req.GetDependenciesNetworkMappings(), networkAccess); err != nil {
		return s.Wool.Wrapf(err, "cannot add dependency endpoints")
	}

	s.EnvironmentVariables.SetRunning()
	return nil
}

// unresolvedDependencies returns the dependency mappings that carry no instance
// reachable from networkAccess, named module/service/endpoint. It mirrors the
// filter AddEndpoints applies, which reports nothing when a mapping contributes
// no address.
func unresolvedDependencies(mappings []*basev1.NetworkMapping, networkAccess *basev1.NetworkAccess) []string {
	var unresolved []string
	for _, mapping := range mappings {
		if mapping == nil {
			continue
		}
		matched := false
		for _, instance := range mapping.GetInstances() {
			if instance.GetAccess().GetKind() == networkAccess.GetKind() {
				matched = true
				break
			}
		}
		if !matched {
			endpoint := mapping.GetEndpoint()
			unresolved = append(unresolved, fmt.Sprintf("%s/%s/%s",
				endpoint.GetModule(), endpoint.GetService(), endpoint.GetName()))
		}
	}
	return unresolved
}

// processEnvironment returns what the service process runs with. All() already
// carries the secret configuration values alongside the plain ones, so this is
// the complete set and the override resolution below covers secrets too.
func (s *Runtime) processEnvironment(req *runtimev1.StartRequest) ([]*resources.EnvironmentVariable, error) {
	// Init remains authoritative. Without an Init selection, the legacy
	// Start-owned selector can be withdrawn instead of latching into a new process.
	fixture := s.initFixture
	if fixture == "" {
		fixture = req.GetFixture()
	}
	s.EnvironmentVariables.ResetFixture(fixture)

	envs, err := s.EnvironmentVariables.All()
	if err != nil {
		return nil, err
	}
	withdrawn := make(map[string]int, len(s.appliedOverrides))
	for key, count := range s.appliedOverrides {
		if _, current := req.GetOverrides()[key]; !current {
			withdrawn[key] = count
		}
	}
	return withOverrides(envs, req.GetOverrides(), withdrawn), nil
}

// withOverrides resolves the keys this agent's overrides participate in, and
// leaves every other entry exactly as the environment manager emitted it.
//
// The manager emits overrides ahead of the configuration-derived variables
// (secrets included), so a configuration would otherwise shadow a `--set`
// naming the same key: every earlier entry a current override claims is
// dropped, and the override value is appended at the end.
//
// The manager also never forgets an override. withdrawn carries, per key, how
// many stale entries an earlier start left behind; those are the first entries
// the manager emits for that key, so dropping exactly that many reveals the
// configuration value underneath — the value the service would have seen had
// the override never been set.
func withOverrides(envs []*resources.EnvironmentVariable, overrides map[string]string, withdrawn map[string]int) []*resources.EnvironmentVariable {
	if len(overrides) == 0 && len(withdrawn) == 0 {
		return envs
	}
	remaining := maps.Clone(withdrawn)
	resolved := make([]*resources.EnvironmentVariable, 0, len(envs)+len(overrides))
	for _, env := range envs {
		if _, claimed := overrides[env.Key]; claimed {
			continue
		}
		if remaining[env.Key] > 0 {
			remaining[env.Key]--
			continue
		}
		resolved = append(resolved, env)
	}
	for _, key := range slices.Sorted(maps.Keys(overrides)) {
		resolved = append(resolved, resources.Env(key, overrides[key]))
	}
	return resolved
}

// Test is INHERITED from *pythonruntime.Runtime (uv run pytest).
// Lint is INHERITED from *pythonruntime.Runtime (uv run ruff check).
// Build is INHERITED (no-op for Python).

// endExecution releases the execution resources the runtime holds: the file
// watcher, the current process generation, and the runner environment. It must
// be called with runnerMu held.
//
// The watcher goes first because it is the only thing that can ask for a
// replacement process, and a teardown racing it can be handed back the very
// thing it is tearing down. The remaining steps then all run even when an
// earlier one fails, so one stubborn resource cannot strand the rest, and the
// environment is forgotten only once it is actually down — a caller retrying
// after a failure must still be able to reach it.
//
// It reports whether the owned environment was actually shut down, which in
// container mode is what tells Destroy the container is already gone.
func (s *Runtime) endExecution(ctx context.Context) (bool, error) {
	// Cancel the watcher and let its Start goroutine's deferred close of Events
	// run exactly once — never close Events here, or it races that goroutine
	// into a "close of closed channel" panic.
	s.Base.StopWatcher()

	var errs []error
	if err := s.stopRunner(ctx); err != nil {
		errs = append(errs, s.Wool.Wrapf(err, "cannot stop the fastapi app"))
	}
	released := false
	if s.runnerEnvironment != nil {
		if err := s.runnerEnvironment.Shutdown(ctx); err != nil {
			errs = append(errs, s.Wool.Wrapf(err, "cannot shut down the runner environment"))
		} else {
			// A shut-down environment cannot serve another process — a docker
			// one has closed its client — so drop it and let a later Init build
			// a fresh one rather than hand Code and the REPL a dead handle.
			released = true
			s.runnerEnvironment = nil
			s.interpreter = ""
			s.FastAPI.Service.SetActiveEnvironment(nil)
		}
	}
	return released, errors.Join(errs...)
}

// Stop releases the execution resources and keeps everything on disk, so a
// later Init and Start bring the same service back.
func (s *Runtime) Stop(ctx context.Context, req *runtimev1.StopRequest) (*runtimev1.StopResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	s.runnerMu.Lock()
	defer s.runnerMu.Unlock()

	s.Wool.Debug("stopping service")
	if _, err := s.endExecution(ctx); err != nil {
		return s.Base.Runtime.StopError(err)
	}
	return s.Base.Runtime.StopResponse()
}

// Destroy ends execution and then removes what this service owns on the host.
// It assumes nothing about what ran before it: `codefly` shutdown calls Destroy
// directly, with no Stop in between, so ending execution is Destroy's own job
// rather than a precondition on its callers. Safe before Init, after a failed
// Init, after Stop, and repeated.
func (s *Runtime) Destroy(ctx context.Context, req *runtimev1.DestroyRequest) (*runtimev1.DestroyResponse, error) {
	defer s.Wool.Catch()
	ctx = s.Wool.Inject(ctx)

	s.Wool.Debug("Destroying service")

	var errs []error

	s.runnerMu.Lock()
	s.destroyed = true
	released, err := s.endExecution(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	cacheLocation := s.cacheLocation
	isContainer := s.Base.Runtime.IsContainerRuntime()
	s.runnerMu.Unlock()

	// A container outlives the agent that started it, so a Destroy whose
	// runtime holds no environment — a fresh agent, or an Init that never ran —
	// still has to reach it by name. Shutting the owned environment down has
	// already removed it, and reaching for docker again there would only invent
	// a way for a finished teardown to fail.
	if isContainer && !released {
		if err := s.destroyContainerByIdentity(ctx); err != nil {
			errs = append(errs, err)
		}
	}

	// Last, and only once nothing is executing any more. In container mode the
	// venv and the uv cache are bind-mounted out of this directory, so wiping
	// it while the container is still up pulls the interpreter out from under
	// the running service. An empty location means Init never claimed one —
	// nothing owned to clear, and EmptyDir rejects the empty path as an error.
	if cacheLocation != "" {
		s.Wool.Debug("removing cache")
		if err := shared.EmptyDir(ctx, cacheLocation); err != nil {
			errs = append(errs, s.Wool.Wrapf(err, "cannot remove cache"))
		}
	}

	if err := errors.Join(errs...); err != nil {
		return s.Base.Runtime.DestroyError(err)
	}
	return s.Base.Runtime.DestroyResponse()
}

// destroyContainerByIdentity removes the service's container by the name it is
// registered under, for a Destroy holding no environment of its own.
func (s *Runtime) destroyContainerByIdentity(ctx context.Context) error {
	s.Wool.Debug("running in container")
	image, err := s.resolveRuntimeImage()
	if err != nil {
		// The container is found by name, never by image, so an override this
		// agent cannot parse must not be what leaves it running.
		s.Wool.Warn("cannot resolve the runtime image, falling back to the default", wool.ErrField(err))
		image = runtimeImage
	}
	dockerEnv, err := dockerrun.NewDockerEnvironment(ctx, image, s.Service.SourceLocation, s.Base.Runtime.UniqueWithWorkspace())
	if err != nil {
		return s.Wool.Wrapf(err, "cannot reach the container environment")
	}
	if err := dockerEnv.Shutdown(ctx); err != nil {
		return s.Wool.Wrapf(err, "cannot shut down the container environment")
	}
	return nil
}

func (s *Runtime) EventHandler(event code.Change) error {
	if strings.HasSuffix(event.Path, ".py") {
		// uvicorn --reload picks these up; no action needed here.
		return nil
	}
	s.Base.Runtime.DesiredStart()
	return nil
}

// GenerateOpenAPI runs the project's src/openapi.py under uv to regenerate
// the OpenAPI spec. Convention: the project ships a small openapi.py that
// imports src.main and dumps the schema. See templates/factory.
func (s *Runtime) GenerateOpenAPI(ctx context.Context, env runners.RunnerEnvironment) error {
	proc, err := env.NewProcess("uv", "run", "python", openAPIScript)
	if err != nil {
		return s.Wool.Wrapf(err, "cannot create openapi runner")
	}
	proc.WithDir(s.Service.SourceLocation)
	proc.WithEnvironmentVariables(ctx, resources.Env("PYTHONPATH", s.Service.SourceLocation))

	if err := proc.Run(ctx); err != nil {
		return s.Wool.Wrapf(err, "cannot run openapi")
	}
	return nil
}

// syncUV runs `uv sync` for the project. A container stages the exact locked
// git revisions with the host's git, into the directory CreateRunnerEnvironment
// mounts read-only at uvproject.RuntimeGitMount, and removes them once uv has
// read them (service-python pkg/uvproject).
func (s *Runtime) syncUV(ctx context.Context, env runners.RunnerEnvironment, cacheLocation string) error {
	options := uvproject.SyncOptions{ServiceDir: s.Location, SourceDir: s.Service.SourceLocation}
	if s.Base.Runtime.IsContainerRuntime() {
		// Only a container stages anything, and only a container run has the
		// workspace identity the stage directory is named by.
		options.Container = true
		options.StageDir = filepath.Join(cacheLocation, "git-sources", s.UniqueWithWorkspace())
	}
	return uvproject.Sync(ctx, env, options)
}
