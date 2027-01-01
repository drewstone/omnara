package tangle

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

func TestProvisionCreatesIsolatedSandboxAndStartsDaemon(t *testing.T) {
	a := &fakeAPI{}
	p := testProvider(a)
	installationID, machineID := uuid.New(), uuid.New()
	result, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(), "machine-token",
		map[string]string{"USER_KEY": "value", "my-var": "value"}, true)
	require.NoError(t, err)
	require.Equal(t, a.sandboxes[0].ID, result.ProviderResourceID)
	request := a.requests[0]
	metadata, err := ownershipMetadata(installationID, machineID)
	require.NoError(t, err)
	require.Equal(t, metadata, request.Metadata)
	require.False(t, request.Agent)
	require.Equal(t, "isolated", request.OwnerContext)
	require.Equal(t, 2, request.Resources.CPUCores)
	require.Equal(t, 4096, request.Resources.MemoryMB)
	require.Equal(t, defaultDiskGB, request.Resources.DiskGB)
	require.Empty(t, request.Environment)
	require.Equal(t, request.Name, request.IdempotencyKey)
	require.Equal(t, "machine-token", request.Env["OMNARA_MACHINE_TOKEN"])
	require.Equal(t, "value", request.Env["USER_KEY"])
	require.NotContains(t, request.Env, "my-var")
	require.Equal(t, providers.ManagedBootScriptPayload(), request.Env[providers.ManagedBootstrapScriptEnvVar])
	require.Len(t, a.spawns, 1)
	require.Equal(t, providers.ManagedDaemonLauncherArgs()[0], a.spawns[0].Executable)
	require.Equal(t, providers.ManagedDaemonLauncherArgs()[1:], a.spawns[0].Args)
	require.False(t, a.spawns[0].Blocking)
}

func TestProvisionReusesRunningDaemon(t *testing.T) {
	a := &fakeAPI{}
	p := testProvider(a)
	installationID, machineID := uuid.New(), uuid.New()
	result, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(), "token", nil, true)
	require.NoError(t, err)
	_, err = p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(), "token", nil, false)
	require.NoError(t, err)
	require.Equal(t, result.ProviderResourceID, a.sandboxes[0].ID)
	require.Len(t, a.requests, 1)
	require.Len(t, a.spawns, 1)
}

func TestProvisionUsesCustomImageAndDisk(t *testing.T) {
	a := &fakeAPI{}
	p := testProvider(a)
	config := testProvisioning()
	config.ProviderOptions = map[string]json.RawMessage{
		"image":        json.RawMessage(`"universal"`),
		"disk_size_gb": json.RawMessage(`40`),
	}
	_, err := p.ProvisionMachine(t.Context(), uuid.New(), uuid.New(), config, "token", nil, true)
	require.NoError(t, err)
	require.Equal(t, "universal", a.requests[0].Environment)
	require.Equal(t, 40, a.requests[0].Resources.DiskGB)
}

func TestLostCreateResponseNeverCreatesDuplicate(t *testing.T) {
	ctx := t.Context()
	a := &fakeAPI{createErr: errors.New("lost response")}
	installationID, machineID := uuid.New(), uuid.New()
	p := testProvider(a)
	_, err := p.ProvisionMachine(ctx, installationID, machineID, testProvisioning(), "token", nil, true)
	require.ErrorContains(t, err, "lost response")
	a.hide = true
	for range 3 {
		_, err = p.ProvisionMachine(ctx, installationID, machineID, testProvisioning(), "token", nil, true)
		require.ErrorContains(t, err, "outcome is unknown")
	}
	p = testProvider(a)
	for range 3 {
		_, err = p.ProvisionMachine(ctx, installationID, machineID, testProvisioning(), "token", nil, false)
		require.ErrorContains(t, err, "outcome is unknown")
	}
	require.Equal(t, 1, len(a.requests))
	a.hide = false
	result, err := p.ProvisionMachine(ctx, installationID, machineID, testProvisioning(), "token", nil, false)
	require.NoError(t, err)
	require.Equal(t, a.sandboxes[0].ID, result.ProviderResourceID)
	require.Equal(t, 1, len(a.requests))
}

func TestCreateRejectionsArePermanentExceptTooManyRequests(t *testing.T) {
	for _, test := range []struct {
		err       error
		permanent bool
		recreates bool
	}{
		{err: apiError{StatusCode: http.StatusTooManyRequests, Code: "RATE_LIMIT_EXCEEDED"}, recreates: true},
		{err: apiError{StatusCode: http.StatusBadRequest, Code: "INVALID_REQUEST"}, permanent: true},
		{err: apiError{StatusCode: http.StatusServiceUnavailable, Code: "CAPACITY_EXHAUSTED"}},
		{err: apiError{StatusCode: http.StatusRequestTimeout}},
		{err: errors.New("connection reset")},
	} {
		a := &fakeAPI{rejectErr: test.err}
		p := testProvider(a)
		installationID, machineID := uuid.New(), uuid.New()
		_, err := p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(), "token", nil, true)
		require.ErrorIs(t, err, test.err)
		require.Equal(t, test.permanent, errors.Is(err, providers.ErrPermanent), "%v", test.err)
		a.rejectErr = nil
		_, err = p.ProvisionMachine(t.Context(), installationID, machineID, testProvisioning(), "token", nil, true)
		if test.recreates {
			require.NoError(t, err, "%v", test.err)
			require.Equal(t, 2, len(a.requests))
		} else {
			require.ErrorContains(t, err, "outcome is unknown", "%v", test.err)
			require.Equal(t, 1, len(a.requests))
		}
	}
}

func TestDeleteVerifiesOwnershipAndSkipsMissingSandboxes(t *testing.T) {
	installationID, machineID := uuid.New(), uuid.New()
	a := &fakeAPI{sandboxes: []sandbox{
		{ID: "foreign", Status: statusRunning, Metadata: map[string]string{}},
		ownedSandbox(t, "deleted", statusDeleted, installationID, machineID),
		ownedSandbox(t, "running", statusRunning, installationID, machineID),
	}}
	p := testProvider(a)
	require.Error(t, p.DeleteMachine(t.Context(), installationID, machineID, testProvisioning(), "foreign"))
	require.NoError(t, p.DeleteMachine(t.Context(), installationID, machineID, testProvisioning(), "deleted"))
	require.Zero(t, a.deletes)
	require.NoError(t, p.DeleteMachine(t.Context(), installationID, machineID, testProvisioning(), "missing"))
	require.Zero(t, a.deletes)
	require.NoError(t, p.DeleteMachine(t.Context(), installationID, machineID, testProvisioning(), "running"))
	require.Equal(t, 1, a.deletes)
}

func TestProviderCheckConnectionListsSandboxes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/sandboxes" || r.URL.Query().Get("limit") != "1" {
			t.Errorf("request = %s %s", r.Method, r.URL.String())
		}
		if r.Header.Get("Authorization") != "Bearer sk-tan-test" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"code":"UNAUTHORIZED"}`))
	}))
	defer server.Close()

	err := testProvider(newRESTClient(server.URL, "sk-tan-test", server.Client())).
		CheckConnection(context.Background(), executionstore.MachineProvisioningConfig{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "401")
}
