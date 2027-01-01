import type { WebConfig } from '@omnara/sdk/browser'
import { describe, expect, it } from 'vitest'

import { machinePool } from '@/test/fixtures'

import {
  machinePoolConnectionCheckRequest,
  machinePoolCreatableProviders,
  machinePoolCreateRequest,
  machinePoolFormDefaults,
  machinePoolFormFromPool,
  machinePoolUpdateRequest,
} from './MachinePoolDialogState'
import { machinePoolFormValid } from './machinePoolValidation'

describe.each([
  {
    provider: 'docker' as const,
    turnedOn: { dockerPoolsEnabled: true },
    apiOnly: { runtime: 'runsc', allowed_images: ['buildpack-deps:24.04-curl'] },
  },
  {
    provider: 'kubernetes' as const,
    turnedOn: { kubernetesPoolsEnabled: true },
    apiOnly: { namespace: 'team-a', runtime_class_name: 'gvisor' },
  },
])('$provider machine pools', ({ provider, turnedOn, apiOnly }) => {
  const providerConfig = { api_base_url: 'https://10.0.5.21:2376', ...apiOnly }
  const pool = machinePool({
    provider,
    provider_auth_secret_id: 'sec_machines',
    provider_config: providerConfig,
    default_machine_cpu: 2,
    default_machine_memory_mb: 4096,
    default_machine_provider_options: { image: 'buildpack-deps:24.04-curl' },
    max_total_cpu: 8,
    max_total_memory_mb: 16384,
    max_machine_cpu: 2,
    max_machine_memory_mb: 4096,
  })

  it('can be created only when the deployment turns them on', () => {
    const values = (config: WebConfig) => machinePoolCreatableProviders(config).map((o) => o.value)
    expect(values({})).not.toContain(provider)
    expect(values(turnedOn)).toContain(provider)
  })

  it('sends the API URL and keeps the other saved settings', () => {
    const values = machinePoolFormFromPool(pool)
    if (!values) throw new Error('Expected pool form')
    expect(values).toMatchObject({ providerScope: 'https://10.0.5.21:2376', cpu: '2' })
    const created = machinePoolCreateRequest(values)
    expect(created).toMatchObject({
      provider,
      default_machine_provider_options: { image: 'buildpack-deps:24.04-curl' },
    })
    expect(created.provider_config).toEqual({ api_base_url: 'https://10.0.5.21:2376' })
    expect(machinePoolConnectionCheckRequest(values, pool.provider_config)).toMatchObject({
      provider,
      provider_auth_secret_id: 'sec_machines',
      provider_config: providerConfig,
    })
    const moved = { ...values, providerScope: 'https://10.0.5.22:2376', cpu: '1' }
    expect(machinePoolUpdateRequest(pool, moved)).toMatchObject({
      provider_config: { ...providerConfig, api_base_url: 'https://10.0.5.22:2376' },
      default_machine_cpu: 1,
      default_machine_provider_options: { image: 'buildpack-deps:24.04-curl' },
    })
  })
})

describe('Tangle machine pools', () => {
  it('creates a default-environment pool without provider options', () => {
    const values = {
      ...machinePoolFormDefaults,
      provider: 'tangle' as const,
      name: 'tangle-pool',
      image: '',
      secretId: 'sec_tangle',
    }
    expect(machinePoolFormValid(values)).toBe(true)
    const request = machinePoolCreateRequest(values)
    expect(request).toMatchObject({
      provider: 'tangle',
      default_machine_cpu: 1,
      default_machine_memory_mb: 1024,
    })
    expect(request.default_machine_provider_options).toEqual({})
  })
})
