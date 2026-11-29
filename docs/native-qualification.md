# Native FastAPI ownership qualification

FastAPI owns its uvicorn lifecycle; generic `service-python` supplies shared
Python tooling and retains its own no-op Runtime. Native FastAPI launches use
Core's `NewNativeEnvironment` and `NativeProc`, which owns authenticated process
group registration, birth checks and termination. The agent writes a
`workspace-authenticated-v1` registration. Core defines the recovery protocol
and the CLI consumes it.
No registry, process matcher or recovery implementation belongs in this agent.

Use `codefly agent build --native-only` to package and install the agent
and its adjacent SBOM. Keep the manifest version unchanged for local builds.
Use a disposable OS `HOME` and `CODEFLY_HOME` for those commands; do not use an
incident or shared agent home. The installed binary is local qualification,
not evidence that a version bearing the same label was published or adopted.

The opt-in gate consumes that installed binary and an existing CLI with
`recover process-group --preview/--expect`:

```sh
FASTAPI_NATIVE_AGENT_HOME=/absolute/disposable/codefly-home \
FASTAPI_QUALIFICATION_CLI=/absolute/qualified/codefly \
GOWORK=off go test -count=1 -v -run '^TestNativeAgentOwnershipLifecycle$' .
```

For sibling development, use the same source branch and collection for both
agent builds and the test. From the collection root, with a disposable
`HOME` and `CODEFLY_HOME` already configured:

```sh
./cli/codefly --source-branch "$branch" agent build --native-only --dir service-go
./cli/codefly --source-branch "$branch" agent build --native-only --dir service-python-fastapi
FASTAPI_NATIVE_AGENT_HOME="$CODEFLY_HOME" FASTAPI_QUALIFICATION_CLI="$PWD/cli/codefly" \
  ./cli/codefly --source-branch "$branch" local-sources exec --dir service-python-fastapi -- \
  go test -count=1 -v -run '^TestNativeAgentOwnershipLifecycle$' .
```

Set `branch` to the shared development branch. Local-source installations
live under a separate directory within the disposable Codefly home.

The test creates a separate temporary OS home for registry authentication and
two disposable services. Core's authenticated manager starts each actual agent;
gRPC Load/Init/Start run real uvicorn workloads. Core resolves temporary network
mappings. Each workload reports its own PID and process group; Core authenticates
that group and its exact process birth. Ordinary Stop must remove the first
group and registration while the independent sibling birth and live owner stay
intact. FastAPI Stop releases its environment, so restart uses Init then Start.
At manager load the test captures the authenticated agent-group leader identity.
After restart it requires the current full owner identity to equal that original
birth before Core's identity-bound signal kills only the disposable agent owner.
A stale-birth negative must be refused by that guard, with both original owners
and uvicorn workload births still alive, before the valid owner-death case.
The existing CLI previews the orphan identified by that workspace v1 registration, then consumes its
unchanged receipt to recover it. The sibling must still retain its exact birth
and live owner, and its ordinary Stop must also remove its registration.

Record source revision/dirty state, module origin and sum, binary and SBOM hashes,
CLI identity, actual test output, and any skipped checks. The test does not prove
Linux operation, sandbox/principal policy, Docker, Nix, full CLI composition,
Wiki `model/model` adoption, or publication. Default tests skip this opt-in gate;
a default green run alone does not qualify an installed agent. Run container and
image-scanning checks only with the fleet's allocated Docker slot.
