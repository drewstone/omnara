package tangle

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/machinepool/providers"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/executionstore"
)

const (
	provisioningTimeout = 2 * time.Minute
	pollDelay           = time.Second
	installationLabel   = "omnara-installation"
	machineLabel        = "omnara-machine"
	daemonCommandMarker = "OMNARA_BOOTSTRAP_SCRIPT"
)

var runtimeEnvNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type provider struct {
	api             apiClient
	omnaraAPIURL    string
	createAttempted bool
	pollDelay       time.Duration
}

func (*provider) ProvisioningTimeout() time.Duration { return provisioningTimeout }

func (*provider) PrepareProvisioning(
	_ context.Context,
	config executionstore.MachineProvisioningConfig,
) (executionstore.MachineResourceFacts, error) {
	if _, err := providerOptionsFromProvisioning(config); err != nil {
		return executionstore.MachineResourceFacts{}, err
	}
	return executionstore.MachineResourceFacts{CPU: config.CPU, MemoryMB: config.MemoryMB}, nil
}

func (p *provider) ProvisionMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	config executionstore.MachineProvisioningConfig,
	token string,
	machineEnv map[string]string,
	firstAttempt bool,
) (providers.ProvisionMachineResult, error) {
	var result providers.ProvisionMachineResult
	options, err := providerOptionsFromProvisioning(config)
	if err != nil {
		return result, err
	}
	name, err := providers.MachineAllocationName(installationID, machineID)
	if err != nil {
		return result, err
	}
	metadata, err := ownershipMetadata(installationID, machineID)
	if err != nil {
		return result, err
	}
	env, err := p.runtimeEnv(options.StartupScript, token, machineEnv)
	if err != nil {
		return result, err
	}
	var current sandbox
	if firstAttempt && !p.createAttempted {
		p.createAttempted = true
		current, err = p.api.Create(ctx, createRequest{
			Name:           name,
			Agent:          false,
			OwnerContext:   "isolated",
			Environment:    options.Image,
			Env:            env,
			Metadata:       metadata,
			IdempotencyKey: name,
			Resources: sandboxResources{
				CPUCores: *config.CPU,
				MemoryMB: *config.MemoryMB,
				DiskGB:   options.diskGB(),
			},
		})
		if err != nil {
			p.createAttempted = !isTooManyRequests(err)
			if p.createAttempted && rejectedBeforeCreate(err) {
				return result, fmt.Errorf("create tangle sandbox: %w: %w", err, providers.ErrPermanent)
			}
			return result, fmt.Errorf("create tangle sandbox: %w", err)
		}
	} else {
		var found bool
		current, found, err = p.findOwned(ctx, installationID, machineID)
		if err != nil {
			return result, err
		}
		if !found {
			return result, errors.New(
				"tangle create outcome is unknown; waiting to discover the existing sandbox instead of creating a duplicate",
			)
		}
	}
	if err := validateOwnedSandbox(current, "", installationID, machineID); err != nil {
		return result, err
	}
	result.ProviderResourceID = current.ID
	current, err = p.waitUntilRunning(ctx, current)
	if err != nil {
		return result, err
	}
	if err := p.ensureDaemon(ctx, current.ID, env); err != nil {
		return result, err
	}
	return result, nil
}

func (p *provider) waitUntilRunning(ctx context.Context, current sandbox) (sandbox, error) {
	delay := p.pollDelay
	if delay == 0 {
		delay = pollDelay
	}
	for {
		switch current.Status {
		case statusRunning:
			return current, nil
		case statusFailed, statusExpired, statusDeleted:
			return current, fmt.Errorf("tangle sandbox %q is %s: %w", current.ID, current.Status, providers.ErrPermanent)
		case statusPending, statusProvisioning:
		case statusStopped:
			return current, fmt.Errorf("tangle sandbox %q stopped before it became ready", current.ID)
		default:
			return current, fmt.Errorf("tangle sandbox %q has unexpected status %q", current.ID, current.Status)
		}
		select {
		case <-ctx.Done():
			return current, fmt.Errorf("wait for tangle sandbox %q to start: %w", current.ID, ctx.Err())
		case <-time.After(delay):
		}
		next, found, err := p.api.Get(ctx, current.ID)
		if err != nil {
			return current, err
		}
		if !found {
			return current, fmt.Errorf("tangle sandbox %q disappeared while starting", current.ID)
		}
		current = next
	}
}

func (p *provider) ensureDaemon(ctx context.Context, sandboxID string, env map[string]string) error {
	processes, err := p.api.ListProcesses(ctx, sandboxID)
	if err != nil {
		return fmt.Errorf("list tangle processes: %w", err)
	}
	for _, current := range processes {
		if current.Running && strings.Contains(current.Command, daemonCommandMarker) {
			return nil
		}
	}
	args := providers.ManagedDaemonLauncherArgs()
	return p.api.SpawnProcess(ctx, sandboxID, spawnRequest{
		Executable: args[0],
		Args:       args[1:],
		Env:        env,
		Blocking:   false,
	})
}

func (p *provider) ValidateMachineConfig(
	config executionstore.MachineProvisioningConfig,
	machineEnv map[string]string,
) error {
	options, err := providerOptionsFromProvisioning(config)
	if err != nil {
		return err
	}
	_, err = p.runtimeEnv(options.StartupScript, "", machineEnv)
	return err
}

func (p *provider) runtimeEnv(startupScript, token string, machineEnv map[string]string) (map[string]string, error) {
	env, err := providers.BuildManagedMachineEnv(p.omnaraAPIURL, token, startupScript, machineEnv)
	if err != nil {
		return nil, err
	}
	maps.DeleteFunc(env, func(name, _ string) bool { return !runtimeEnvNamePattern.MatchString(name) })
	env[providers.ManagedBootstrapScriptEnvVar] = providers.ManagedBootScriptPayload()
	return env, nil
}

func ownershipMetadata(installationID, machineID uuid.UUID) (map[string]string, error) {
	installationOwner, err := publicid.Encode(publicid.KindInstallation, installationID)
	if err != nil {
		return nil, err
	}
	machineOwner, err := publicid.Encode(publicid.KindMachine, machineID)
	if err != nil {
		return nil, err
	}
	return map[string]string{installationLabel: installationOwner, machineLabel: machineOwner}, nil
}

func validateOwnedSandbox(current sandbox, resourceID string, installationID, machineID uuid.UUID) error {
	switch {
	case current.ID == "":
		return errors.New("tangle sandbox is missing its id")
	case resourceID != "" && current.ID != resourceID:
		return fmt.Errorf("tangle sandbox %q was returned for resource id %q", current.ID, resourceID)
	case !ownedBy(current, installationID, machineID):
		return fmt.Errorf("tangle sandbox %q does not have the expected ownership metadata", current.ID)
	}
	return nil
}

func ownedBy(current sandbox, installationID, machineID uuid.UUID) bool {
	metadata, err := ownershipMetadata(installationID, machineID)
	return err == nil &&
		current.Metadata[installationLabel] == metadata[installationLabel] &&
		current.Metadata[machineLabel] == metadata[machineLabel]
}

func (p *provider) findOwned(
	ctx context.Context,
	installationID, machineID uuid.UUID,
) (sandbox, bool, error) {
	if installationID == uuid.Nil || machineID == uuid.Nil {
		return sandbox{}, false, errors.New("installation and machine ids are required")
	}
	sandboxes, err := p.api.List(ctx)
	if err != nil {
		return sandbox{}, false, err
	}
	var found sandbox
	for _, current := range sandboxes {
		if !ownedBy(current, installationID, machineID) || current.Status == statusDeleted {
			continue
		}
		if current.ID == "" {
			return sandbox{}, false, errors.New("owned tangle sandbox is missing its id")
		}
		if found.ID != "" {
			return sandbox{}, false, errors.New("multiple tangle sandboxes have the same Omnara ownership")
		}
		found = current
	}
	return found, found.ID != "", nil
}

func (p *provider) InspectMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	_ executionstore.MachineProvisioningConfig,
	resourceID string,
) (string, bool, error) {
	var current sandbox
	var found bool
	var err error
	if resourceID == "" {
		current, found, err = p.findOwned(ctx, installationID, machineID)
	} else {
		current, found, err = p.api.Get(ctx, resourceID)
	}
	if err != nil || !found {
		return "", false, err
	}
	if err := validateOwnedSandbox(current, resourceID, installationID, machineID); err != nil {
		return "", false, err
	}
	return current.ID, true, nil
}

func (p *provider) CheckConnection(ctx context.Context, _ executionstore.MachineProvisioningConfig) error {
	return p.api.CheckConnection(ctx)
}

func (p *provider) DeleteMachine(
	ctx context.Context,
	installationID, machineID uuid.UUID,
	_ executionstore.MachineProvisioningConfig,
	resourceID string,
) error {
	if resourceID == "" {
		return errors.New("provider resource id is required")
	}
	current, found, err := p.api.Get(ctx, resourceID)
	if err != nil {
		return err
	}
	if !found || current.Status == statusDeleted {
		return nil
	}
	if err := validateOwnedSandbox(current, resourceID, installationID, machineID); err != nil {
		return err
	}
	return p.api.Delete(ctx, resourceID)
}
