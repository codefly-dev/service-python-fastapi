package main

import (
	"context"
	"errors"
	"path"
	"path/filepath"

	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	runners "github.com/codefly-dev/core/runners/base"
	"github.com/codefly-dev/core/runners/gitsource"
)

const runtimeGitMount = "/run/codefly/uvsources"

// syncUV leaves dependency resolution native for native and Nix runners. For
// a container it stages the service's exact locked Git revisions with the
// host's git and removes those mirrors as soon as uv finishes reading them.
func (s *Runtime) syncUV(ctx context.Context, env runners.RunnerEnvironment, cacheLocation string) (err error) {
	var staged *gitsource.Prefetch
	defer func() { err = errors.Join(err, staged.Close()) }()
	source := s.Service.SourceLocation
	command := []string{"uv", "sync"}
	if s.Base.Runtime.IsContainerRuntime() {
		root, err := uvWorkspaceRoot(s.Location, source)
		if err != nil {
			return err
		}
		if root == "" {
			root = source
		}
		downloads, _, err := lockedGitSources(filepath.Join(root, "uv.lock"))
		if err != nil {
			return err
		}
		if len(downloads) > 0 {
			staged = gitsource.New(filepath.Join(cacheLocation, "git-sources", s.UniqueWithWorkspace()))
			mirrors, err := staged.MirrorsFor(ctx, &builderv1.DockerBuildRecipe{Name: "uv sync", GitSourceDownloads: downloads})
			if err != nil {
				return err
			}
			dir := path.Join(runtimeGitMount, filepath.Base(mirrors[uvSourcesContext]))
			command = []string{"sh", "-ec", gitMirrorSync, "uv-sync"}
			for _, mirror := range uvGitMirrors(downloads) {
				command = append(command, "file://"+path.Join(dir, mirror.Path), mirror.Repository)
			}
		}
	}
	proc, err := env.NewProcess(command[0], command[1:]...)
	if err != nil {
		return err
	}
	proc.WithDir(source)
	return proc.Run(ctx)
}

// Append to the container's own Git configuration for this dependency-sync
// process. Repository URLs are positional arguments, never shell source.
const gitMirrorSync = `
n=${GIT_CONFIG_COUNT:-0}
case "$n" in ""|*[!0-9]*) echo "invalid inherited GIT_CONFIG_COUNT" >&2; exit 1;; esac
while [ "${n#0}" != "$n" ] && [ -n "${n#0}" ]; do n=${n#0}; done
[ "${#n}" -le 4 ] || { echo "GIT_CONFIG_COUNT too large" >&2; exit 1; }
while [ "$#" -gt 0 ]; do
    export "GIT_CONFIG_KEY_$n=url.$1.insteadOf" "GIT_CONFIG_VALUE_$n=$2"
    n=$((n+1))
    shift 2
done
export GIT_CONFIG_COUNT=$n GIT_TERMINAL_PROMPT=0
exec uv sync --locked
`
