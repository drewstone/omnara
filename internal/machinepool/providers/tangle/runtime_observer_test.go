package tangle

import (
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/stretchr/testify/require"
)

func TestNormalizeRuntimeState(t *testing.T) {
	for _, test := range []struct {
		current sandbox
		want    providers.RuntimeState
	}{
		{current: sandbox{Status: statusRunning}, want: providers.RuntimeStateRunning},
		{current: sandbox{Status: statusStopped}, want: providers.RuntimeStateInactive},
		{current: sandbox{Status: statusPending}, want: providers.RuntimeStateTransitional},
		{current: sandbox{Status: statusProvisioning}, want: providers.RuntimeStateTransitional},
		{current: sandbox{Status: statusFailed}, want: providers.RuntimeStateTerminated},
		{current: sandbox{Status: statusExpired}, want: providers.RuntimeStateTerminated},
		{current: sandbox{Status: statusDeleted}, want: providers.RuntimeStateTerminated},
		{current: sandbox{Status: statusRunning, LifecycleState: lifecycleSuspended}, want: providers.RuntimeStateInactive},
		{current: sandbox{Status: "future"}, want: providers.RuntimeStateUnknown},
	} {
		require.Equal(t, test.want, normalizeRuntimeState(test.current), "%+v", test.current)
	}
}

func TestRuntimeObservationTreatsUncertainResultsConservatively(t *testing.T) {
	installationID, machineID := uuid.New(), uuid.New()
	target := providers.RuntimeTarget{
		InstallationID:     installationID,
		MachineID:          machineID,
		ProviderResourceID: "sbx",
	}
	a := &fakeAPI{}
	p := testProvider(a)
	bulk, err := p.ObserveRuntimeStates(t.Context(), []providers.RuntimeTarget{target})
	require.NoError(t, err)
	require.Equal(t, providers.RuntimeStateTerminated, bulk[0].State)
	exact, err := p.ObserveRuntimeState(t.Context(), target)
	require.NoError(t, err)
	require.Equal(t, providers.RuntimeStateTerminated, exact.State)
	a.sandboxes = []sandbox{ownedSandbox(t, "sbx", statusRunning, installationID, machineID)}
	bulk, err = p.ObserveRuntimeStates(t.Context(), []providers.RuntimeTarget{target, target})
	require.NoError(t, err)
	for _, observation := range bulk {
		require.Equal(t, providers.RuntimeStateUnknown, observation.State)
	}
	bulk, err = p.ObserveRuntimeStates(t.Context(), []providers.RuntimeTarget{target})
	require.NoError(t, err)
	require.Equal(t, providers.RuntimeStateRunning, bulk[0].State)
}
