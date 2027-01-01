package tangle

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
	"github.com/stretchr/testify/require"
)

type fakeAPI struct {
	sandboxes []sandbox
	processes map[string][]process
	requests  []createRequest
	spawns    []spawnRequest
	createErr error
	rejectErr error
	hide      bool
	listErr   error
	getErr    error
	deletes   int
}

func (a *fakeAPI) Create(_ context.Context, request createRequest) (sandbox, error) {
	a.requests = append(a.requests, request)
	if a.rejectErr != nil {
		return sandbox{}, a.rejectErr
	}
	current := sandbox{
		ID:       uuid.NewString(),
		Name:     request.Name,
		Status:   statusRunning,
		Metadata: request.Metadata,
	}
	a.sandboxes = append(a.sandboxes, current)
	if a.createErr != nil {
		return sandbox{}, a.createErr
	}
	return current, nil
}

func (a *fakeAPI) List(context.Context) ([]sandbox, error) {
	if a.listErr != nil {
		return nil, a.listErr
	}
	if a.hide {
		return nil, nil
	}
	var sandboxes []sandbox
	for _, current := range a.sandboxes {
		if current.Status != statusDeleted {
			sandboxes = append(sandboxes, current)
		}
	}
	return sandboxes, nil
}

func (a *fakeAPI) Get(_ context.Context, id string) (sandbox, bool, error) {
	if a.getErr != nil {
		return sandbox{}, false, a.getErr
	}
	for _, current := range a.sandboxes {
		if current.ID == id {
			return current, true, nil
		}
	}
	return sandbox{}, false, nil
}

func (*fakeAPI) CheckConnection(context.Context) error { return nil }

func (a *fakeAPI) Delete(_ context.Context, id string) error {
	a.deletes++
	for i := range a.sandboxes {
		if a.sandboxes[i].ID == id {
			a.sandboxes[i].Status = statusDeleted
		}
	}
	return nil
}

func (a *fakeAPI) ListProcesses(_ context.Context, id string) ([]process, error) {
	return a.processes[id], nil
}

func (a *fakeAPI) SpawnProcess(_ context.Context, id string, request spawnRequest) error {
	a.spawns = append(a.spawns, request)
	if a.processes == nil {
		a.processes = map[string][]process{}
	}
	a.processes[id] = append(a.processes[id], process{
		PID:     len(a.spawns),
		Command: strings.Join(append([]string{request.Executable}, request.Args...), " "),
		Running: true,
	})
	return nil
}

func testProvisioning() executionstore.MachineProvisioningConfig {
	return executionstore.MachineProvisioningConfig{CPU: new(2), MemoryMB: new(4096)}
}

func testProvider(api apiClient) *provider {
	return &provider{api: api, omnaraAPIURL: "https://omnara.example/api/v1", pollDelay: 1}
}

func ownedSandbox(t *testing.T, id, status string, installationID, machineID uuid.UUID) sandbox {
	t.Helper()
	metadata, err := ownershipMetadata(installationID, machineID)
	require.NoError(t, err)
	return sandbox{ID: id, Status: status, Metadata: metadata}
}
