import { useQuery } from '@tanstack/react-query'
import type { AuthBrandInfo } from './authBrand'

export interface PublicAuthUser {
  id: string
  email: string
  name: string
  avatarUrl?: string
  globalRole?: string
  appRole?: string
  allowAdmin?: boolean
}

export interface PublicAuthMeResponse {
  authMode: 'local' | 'hybrid' | 'citadel_only' | string
  usesCitadel: boolean
  citadelPublicUrl?: string
  studioUrl?: string
  authBrand?: AuthBrandInfo
  loginPolicy?: 'open' | 'grant_required' | 'disabled' | string
  allowRegistration?: boolean
  registrationEnabled?: boolean
  authenticated: boolean
  user?: PublicAuthUser
}

export async function getPublicAuthMe(): Promise<PublicAuthMeResponse> {
  const res = await fetch('/api/v1/public/auth/me', {
    credentials: 'same-origin',
    headers: { Accept: 'application/json' },
  })
  if (!res.ok) {
    return {
      authMode: 'local',
      usesCitadel: false,
      studioUrl: '/admin',
      authenticated: false,
    }
  }
  return (await res.json()) as PublicAuthMeResponse
}

export async function logoutPublicReader(): Promise<{ ok?: boolean }> {
  const res = await fetch('/api/v1/public/auth/logout', {
    method: 'POST',
    credentials: 'same-origin',
    headers: { Accept: 'application/json' },
  })
  if (!res.ok) {
    throw new Error(`HTTP ${res.status}`)
  }
  return (await res.json()) as { ok?: boolean }
}

export function buildPublicLoginUrl(rd?: string, options?: { screenHint?: 'signup' }): string {
  const target =
    rd ||
    (typeof window !== 'undefined'
      ? `${window.location.pathname}${window.location.search}${window.location.hash}`
      : '/')
  const params = new URLSearchParams({ rd: target })
  if (options?.screenHint === 'signup') {
    params.set('screen_hint', 'signup')
  }
  return `/api/v1/public/auth/login?${params.toString()}`
}

export function buildPublicRegisterUrl(rd?: string): string {
  return buildPublicLoginUrl(rd, { screenHint: 'signup' })
}

export function usePublicAuth() {
  return useQuery({
    queryKey: ['public-auth-me'],
    queryFn: getPublicAuthMe,
    staleTime: 60_000,
  })
}
