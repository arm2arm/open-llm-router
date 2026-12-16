import { QueryClient } from '@tanstack/react-query'
import { parseExactJSON } from './exact-json'
import { sessionEnded, setSessionEnded } from './session-state'

export const queryClient = new QueryClient({
  defaultOptions: {
    queries: {
      staleTime: 15_000,
      retry: false,
      refetchOnWindowFocus: true,
    },
  },
})

let redirecting = false
export function redirect(url: string) {
  if (redirecting) return
  redirecting = true
  void queryClient.cancelQueries()
  queryClient.clear()
  window.location.assign(url)
}

export class ApiError extends Error {
  constructor(
    message: string,
    public status: number,
    public code: string,
  ) {
    super(message)
  }
}

// Authentication forms must display credential errors without starting a new
// login navigation. Keep passwords out of query/mutation caches and storage.
export async function request<T>(
  path: string,
  method = 'GET',
  body?: unknown,
  signal?: AbortSignal,
): Promise<T> {
  if (redirecting) throw new Error('Redirecting…')
  const response = await fetch(
    path.startsWith('/portal/') ? path : `/portal/api/${path}`,
    {
      method,
      credentials: 'same-origin',
      cache: 'no-store',
      signal,
      headers: method === 'GET' ? {} : { 'Content-Type': 'application/json' },
      body: method === 'GET' ? undefined : JSON.stringify(body ?? {}),
    },
  )
  if (!response.ok) {
    const error = await response.json().catch(() => null)
    const seconds = Number(response.headers.get('Retry-After'))
    const retry =
      response.status === 429 && seconds > 0 && seconds <= 3600
        ? ` Try again in ${Math.ceil(seconds)} seconds.`
        : ''
    throw new ApiError(
      (error?.error?.message ?? 'The request failed. Please try again.') +
        retry,
      response.status,
      error?.error?.type ?? 'request_error',
    )
  }
  if (response.status === 204) return undefined as T
  if (method === 'GET' && /^(?:\/portal\/api\/)?requests\/[^/]+$/.test(path))
    return parseExactJSON(await response.text()) as T
  return response.json() as Promise<T>
}

export async function api<T>(
  path: string,
  method = 'GET',
  body?: unknown,
  signal?: AbortSignal,
): Promise<T> {
  if (sessionEnded())
    throw new ApiError(
      'Your session ended. Sign in again to continue.',
      401,
      'session_expired',
    )
  try {
    return await request<T>(path, method, body, signal)
  } catch (error) {
    if (error instanceof ApiError) {
      if (
        error.status === 401 &&
        (path !== 'auth/session' || queryClient.getQueryData(['session']))
      )
        setSessionEnded(true)
      if (error.code === 'password_change_required')
        redirect('/portal/password')
    }
    throw error
  }
}

export type Session = {
  auth_method: 'local' | 'oidc'
  must_change_password: boolean
  /** Seconds left in the 15-minute recent sign-in window; 0 once closed. */
  recent_sign_in_seconds?: number
}
export type AuthMethods = {
  privacy_notice_url?: string
  default?: 'oidc' | 'local'
  local: { available: boolean; login_url: string; password_url: string }
  oidc: { configured: boolean; available: boolean; login_url: string }
}

export type Limits = {
  tokens_per_day: number | null
  tokens_per_month: number | null
  rpm: number | null
  tpm: number | null
  max_concurrent: number | null
  max_concurrent_batch: number | null
  strict_quota: boolean
}
export type IdentityProfile = {
  full_name?: string
  given_name?: string
  family_name?: string
  institution?: string
}
export type Me = {
  user: IdentityProfile & {
    id: string
    username: string
    email: string
    groups: string[]
    protected_admin: boolean
  }
  limits: Limits
  admin: boolean
}
export type Key = {
  copy_available: boolean
  id: string
  prefix: string
  label: string
  created: string
  last_used: string | null
  expires: string | null
  revoked: boolean
  expired: boolean
  class: 'interactive' | 'batch'
  trusted_forwarder: boolean
}
export type ModelUsage = {
  model: string
  requests: number
  input_tokens: number
  output_tokens: number
  average_ttfb_ms: number | null
  average_tokens_per_second: number | null
}
export type Usage = {
  retention: { usage_days: number; usage_daily_days: number }
  today: ModelUsage[]
  month: ModelUsage[]
  quota: {
    timezone: string
    limits: Limits
    used: {
      tokens_today: number
      tokens_this_month: number
      rpm: number | null
    }
    remaining: {
      tokens_today: number | null
      tokens_this_month: number | null
      rpm: number | null
      tpm: number | null
    }
    reset_at: { day: string; month: string; rpm: string | null }
    in_flight: number
    in_flight_batch: number
    reserved_tokens: number
  }
}
export type Models = {
  router_url: string
  base_url: string
  privacy_notice_url?: string
  models: {
    id: string
    canonical_model: string
    protocols: string[]
    /** Omitted while no configured or detected value is known. */
    context_length?: number
    type?: ModelType
    recipients?: string[]
    has_unlisted_recipients?: boolean
    recipient_details?: { organization: string; privacy_url: string }[]
    recipients_complete?: boolean
  }[]
}
export type RequestRecord = {
  request_id: string | null
  operation: string
  trace_available: boolean
  time: string
  model: string
  protocol: string
  status: string
  input_tokens: number
  output_tokens: number
  latency_ms: number
  ttfb_ms: number | null
  stream: boolean
  key_prefix: string | null
  forwarded: boolean
}
export type DailyTotal = {
  day: string
  requests: number
  input_tokens: number
  output_tokens: number
}
export type AdminUser = IdentityProfile & {
  id: string
  issuer: string
  username: string
  email: string
  groups: string[]
  enabled: boolean
  active_keys: number
  tokens_today: number
  tokens_this_month: number
  overrides: Record<string, number | null>
  protected_admin: boolean
  has_local_password: boolean
  must_change_password: boolean
}
export type Override = {
  field: string
  value: number | null
  reason: string
  set_by: string
  set_at: string
}
export type AdminUserDetail = {
  user: IdentityProfile & {
    id: string
    username: string
    email: string
    groups: string[]
    protected_admin: boolean
    issuer: string
    has_local_password: boolean
    must_change_password: boolean
  }
  enabled: boolean
  limits: Limits
  overrides: Override[]
  keys: Key[]
  models: string[]
  admin: boolean
}
export type GroupTotals = {
  group: string
  configured?: boolean
  members: number
  requests_today: number
  tokens_today: number
  tokens_this_month: number
  admin: boolean
}
export type Replica = {
  backend?: string
  url: string
  in_flight: number
  healthy: boolean
  weight: number
  max_inflight: number
}

export type EndpointReplica = {
  public_organization?: string
  privacy_url?: string
  backend?: string
  private_network?: boolean
  url: string
  health_path: string
  weight: number
  max_inflight: number
  bearer_token_env: string
}
export type ModelType = 'chat' | 'embedding'
export type EndpointModel = {
  upstream_model: string
  protocols: ('openai' | 'anthropic')[]
  /** Configured context length; omitted to use the backends' reported one. */
  context_length?: number
  /** Omitted means chat. */
  type?: ModelType
  timeout_s: number
  idle_timeout_s: number
  queue_timeout_s: number
  session_affinity: boolean
  priority: { interactive: number; batch: number } | null
  pool: EndpointReplica[]
}
export type EndpointEntry = {
  model: string
  revision: number
  source: 'file' | 'database'
  configuration: EndpointModel
  file_configuration: EndpointModel
  history: {
    id: number
    created_at: string
    file: boolean
    configuration: EndpointModel | null
  }[]
}
export type EndpointSettings = {
  managed: boolean
  models: EndpointEntry[]
  credential_references: string[]
  allowed_private_networks: string[]
}

export type SecretRef = { env?: string; stored?: string }
export type AuthenticationDocument = {
  enabled: boolean
  default_sign_in: 'keycloak' | 'local'
  issuer: string
  backchannel_url: string
  portal_client_id: string
  portal_client_secret: SecretRef
  audience: string
  groups_claim: string
  group_names: 'leaf' | 'path'
  username_claim: string
  institution_claim?: string
  required_claim: { name: string; value: string } | null
  sync_client_id: string
  sync_client_secret: SecretRef
  sync_interval_s: number
  sync_max_disable?: number
}
export type SecretState = {
  setting: string
  configured: boolean
  reference?: 'environment' | 'stored'
  env?: string
  id?: string
  created_at?: string
  available: boolean
}
export type CheckResult = {
  name: string
  status: 'passed' | 'failed' | 'skipped'
  message: string
}
export type SettingsRevision = {
  id: number
  status: 'active' | 'draft' | 'previously_active' | 'superseded'
  origin: 'import' | 'draft'
  based_on?: number
  created_by: string
  created_at: string
  document?: AuthenticationDocument
  secrets?: SecretState[]
  validation?: { valid: boolean; problems: string[]; checked_at: string }
  checks?: {
    connection?: { results: CheckResult[]; checked_at: string }
    test_sign_in?: CheckResult
    test_sign_in_at?: string
  }
}
export type EffectiveSetting = {
  name: string
  value?: unknown
  secret?: SecretState
  source: 'database' | 'file' | 'environment' | 'default'
}
export type AuthenticationView = {
  settings: {
    domain: string
    managed: boolean
    version: number
    active?: SettingsRevision
    draft?: SettingsRevision
    effective: EffectiveSetting[]
    conflicts: { setting: string; source: string; where: string }[]
    history: SettingsRevision[]
  }
  urls: {
    redirect_uri: string
    post_logout_redirect_uri: string
    web_origin: string
  }
  runtime: {
    revision: number
    problem?: string
    sso_configured: boolean
    sso_available: boolean
    group_sync_enabled?: boolean
  }
  other_issuers: {
    issuer: string
    enabled_users: number
    active_keys: number
    active_admin_keys: number
  }[]
  can_change: boolean
  change_requirement?: string
  encryption_key_configured: boolean
}

export type GroupPolicy = {
  models: string[]
  tokens_per_day?: number | null
  tokens_per_month?: number | null
  rpm?: number | null
  tpm?: number | null
  max_concurrent?: number | null
  max_concurrent_batch?: number | null
  strict_quota: boolean
  admin: boolean
  priority: number
}
export type PolicyPreview = {
  models: string[]
  aliases: Record<string, string>
  admin: boolean
  priority: number
  limits: Record<string, number | boolean | null>
  overrides: Record<string, number | null>
  protected_admin: boolean
  affected_users: { id: string; username: string }[]
}
export type RoutingDocument = {
  backend_presets?: Record<string, BackendPreset>
  backends?: Record<string, Backend>
  models: Record<string, EndpointModel>
  groups: Record<string, GroupPolicy>
  aliases: Record<string, string>
}
export type RoutingRevision = Omit<SettingsRevision, 'document'> & {
  document?: RoutingDocument
}
export type RoutingView = {
  encryption_key_configured: boolean
  settings: {
    domain: string
    managed: boolean
    version: number
    active?: RoutingRevision
    draft?: RoutingRevision
    effective: EffectiveSetting[]
    conflicts: { setting: string; source: string; where: string }[]
    history: RoutingRevision[]
  }
  runtime: { revision: number }
  credential_references: string[]
  allowed_private_networks: string[]
  group_grants: Record<string, string[]>
  affected_users: { id: string; username: string }[]
  impact_available: boolean
}

export type Backend = {
  public_organization?: string
  privacy_url?: string
  name?: string
  provider?: string
  groups?: string[] | null
  preset?: string
  url: string
  api_key: SecretRef
  private_network: boolean
  health_path: string
}

export type BackendPreset = {
  name: string
  rpm: number | null
  tpm: number | null
  max_concurrent: number | null
}
