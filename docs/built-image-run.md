# Running a service from its built image

`codefly run` can start a python-fastapi service from the image its own recipe
builds — the artifact a deployment runs — instead of running uvicorn on the
checkout.

## Selecting it

Run the service in the `container` runtime context. For one run:

```sh
codefly run service --runtime-context-for api=container
codefly run service --runtime-context-for agent:python-fastapi=container
```

As a named profile the workspace shares (`workspace.codefly.yaml`), selected
with `--profile built`:

```yaml
run-profiles:
  built:
    runtime:
      by-service:
        api: container
```

A developer's standing default goes in `preferences.codefly.yaml` (the same
`runtime:` block, not committed); the run's selection outranks it.
`--runtime-context container` selects it for the whole run. Every other service
keeps the context it had, so one run mixes native services with built images.

## What happens

1. The CLI asks this agent's Builder for the recipe, builds it with the buildx
   path a deployment uses, and loads the image into the local engine. The image
   is named by a hash of its inputs, so an unchanged service is not rebuilt.
2. The CLI hands the image to `Runtime.Init` as `InitRequest.runtime_image`, a
   digest reference (`runtime-init-image/v1`, which this agent advertises).
3. `Init` syncs nothing: the image carries its own environment and its own
   OpenAPI document.
4. `Start` runs that image (`builtImageContainer`) with the environment a native
   start hands uvicorn. The image's uvicorn binds the standard HTTP port, which
   is published on the port Codefly allocated; the gRPC server and the Connect
   face bind the ports `CODEFLY_GRPC_PORT` and `CODEFLY_CONNECT_PORT` name, as
   they do natively. No source is mounted.
5. `STARTED` still means the endpoint answered. The container is the service:
   its exit revokes `STARTED`, and `Stop` removes it.

## What differs from a native run

- There is no hot reload, and nothing is written into the checkout (no hop
  entry, no uvicorn logging configuration): the image was built with its own.
  A source change reaches the service on the next run, which rebuilds the image.
- No started artifact is reported. The run identifies the image by its digest.
- Code, Tooling and the tests do not run in the image. They use the backend a
  host-based run would: `uv` on the host, else the companion container, which
  then publishes no port and runs beside the image's container
  (`codefly-image.<name>`).

## Which image

The service's manifest can name the image itself, and then the CLI builds none:

```yaml
spec:
  runtime-image: registry.example.com/team/service:1.4.2   # or name@sha256:…
```

That choice wins over the image the run built, and it is validated on every
run: a malformed reference, a name with neither tag nor digest, `latest` in any
form and a digest that is not sha256 are refused at `Init`, even when the run
supplied a valid image. It is pulled when the engine does not have it.

The image the run built is never pulled. It is named by digest and must already
be in the engine; if it was pruned in between, the start fails and says to run
again.

A service created a moment ago has no `uv.lock`, and the recipe installs from
one. The builder's `Init`, which the CLI calls before it asks for the recipe,
resolves it with the host's `uv lock` (commit the file); a member of a uv
workspace is left to its workspace root's lock.

## The container

It is named `codefly-image.<service's codefly name>` and labelled with its
`module/service`. A container already under that name that belongs to another
service, or to another run's recovery scope, is refused, and neither the failed
start nor `Stop` nor `Destroy` removes it.

It runs as a deployment runs the image: a read-only root filesystem with a
writable `/tmp`, every capability dropped and no privilege escalation. A service
that writes beside its binary fails here, as it would once delivered. CPU and
memory limits are not applied locally.

No toolchain is prepared when the run starts: a host with no usable one still
runs the image. It is prepared the first time Code, Tooling and the tests need it.

## What it replaces

Before this, the `container` context mounted the checkout into the pinned
Python companion and ran `uv sync` and uvicorn there. A run that is handed no
image still does, which is the case with a CLI that predates the handoff. The
`docker-image` setting is not involved either way: it names the companion,
never the service's image.

The engine has to expose a repository digest for an image it built (Docker's
containerd image store does). Where it cannot, the CLI refuses the handoff
before `Init` and names the reason.
