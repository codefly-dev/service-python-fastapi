package main

import (
	"testing"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/codefly-dev/service-python/pkg/probes"

	"github.com/stretchr/testify/require"

	"github.com/codefly-dev/core/resources"
)

func deploymentTestParameters(t *testing.T, parameters Parameters) Parameters {
	t.Helper()
	health := &resources.Health{
		Readiness: &resources.Probe{Kind: "http", Path: "/version", Statuses: []string{"200"}},
		Startup:   &resources.Probe{Kind: "transport", FailureThreshold: 30, Period: "2s"},
		Liveness:  &resources.Probe{Kind: "transport"},
	}
	var err error
	parameters.Probes, err = probes.Render(healthEndpoint(t, false, health), httpContainerPort(), false)
	require.NoError(t, err)
	return parameters
}

func TestBuilderLoadsAuthoredTLSAndHealthBeforeProjection(t *testing.T) {
	original, _ := createdBuilder(t)
	service := *original.Base.Service
	service.Endpoints = []*resources.Endpoint{{
		Name: "http", API: "rest", Secured: true, Visibility: "private",
		Health: &resources.Health{
			Readiness: &resources.Probe{Kind: "http", Path: "/readyz", Statuses: []string{"200"}},
			Startup:   &resources.Probe{Kind: "transport"},
			Liveness:  &resources.Probe{Kind: "transport"},
		},
	}}
	require.NoError(t, service.SaveAtDir(t.Context(), original.Location))
	identity, err := original.Identity.Proto()
	require.NoError(t, err)
	loaded := NewBuilder(NewService())
	_, err = loaded.Load(t.Context(), &builderv1.LoadRequest{Identity: identity})
	require.NoError(t, err)
	endpoint := loaded.FastAPI.HTTPEndpoint
	require.True(t, resources.EndpointSecured(endpoint))
	require.Equal(t, "/readyz", endpoint.GetHealth().GetReadiness().GetHttp().GetPath())
	rendered, err := probes.Render(endpoint, httpContainerPort(), false)
	require.NoError(t, err)
	require.Contains(t, rendered, "/readyz")
	require.NotContains(t, rendered, "/version")
}

func healthEndpoint(t *testing.T, secured bool, health *resources.Health) *basev1.Endpoint {
	t.Helper()
	endpoint, err := (&resources.Endpoint{Name: "http", Service: "worker", Module: "example", Visibility: "private", API: "rest", Secured: secured, Health: health}).Proto()
	require.NoError(t, err)
	return endpoint
}
