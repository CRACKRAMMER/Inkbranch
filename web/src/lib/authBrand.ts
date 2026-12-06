export interface AuthBrandInfo {
  name: string
  mark?: string
  logoUrl?: string
  iconUrl?: string
  iconMonoUrl?: string
  faviconUrl?: string
  subtitle?: string
  allowRegistration?: boolean
  defaultBackground?: string
  backgroundImageUrl?: string
}

export const DEFAULT_AUTH_BRAND: AuthBrandInfo = {
  name: 'Citadel',
  subtitle: 'Single Sign-On Gate',
  allowRegistration: false,
}

export function sanitizeBrandUrl(raw: unknown): string {
  if (typeof raw !== 'string') return ''
  const trimmed = raw.trim()
  if (!trimmed || trimmed.length > 512) return ''
  if (trimmed.startsWith('/')) {
    return trimmed.startsWith('//') || trimmed.startsWith('/\\') ? '' : trimmed
  }
  try {
    const parsed = new URL(trimmed)
    if (parsed.protocol === 'https:' || parsed.protocol === 'http:') {
      return parsed.toString()
    }
  } catch {
    return ''
  }
  return ''
}

export function normalizeAuthBrand(input?: Partial<AuthBrandInfo> | null): AuthBrandInfo {
  const name = typeof input?.name === 'string' && input.name.trim() ? input.name.trim() : DEFAULT_AUTH_BRAND.name
  const mark = typeof input?.mark === 'string' ? input.mark.trim() : ''
  const logoUrl = sanitizeBrandUrl(input?.logoUrl)
  const iconUrl = sanitizeBrandUrl(input?.iconUrl)
  const iconMonoUrl = sanitizeBrandUrl(input?.iconMonoUrl)
  const faviconUrl = sanitizeBrandUrl(input?.faviconUrl)
  const subtitle =
    typeof input?.subtitle === 'string' && input.subtitle.trim()
      ? input.subtitle.trim()
      : DEFAULT_AUTH_BRAND.subtitle
  const defaultBackground = typeof input?.defaultBackground === 'string' ? input.defaultBackground.trim() : ''
  const backgroundImageUrl = sanitizeBrandUrl(input?.backgroundImageUrl)

  return {
    name,
    mark: mark || undefined,
    logoUrl: logoUrl || undefined,
    iconUrl: iconUrl || undefined,
    iconMonoUrl: iconMonoUrl || undefined,
    faviconUrl: faviconUrl || undefined,
    subtitle,
    allowRegistration: typeof input?.allowRegistration === 'boolean' ? input.allowRegistration : false,
    defaultBackground: defaultBackground || undefined,
    backgroundImageUrl: backgroundImageUrl || undefined,
  }
}

export function readInitialAuthBrand(): AuthBrandInfo {
  if (typeof document !== 'undefined') {
    const el = document.getElementById('inkbranch-auth-branding')
    if (el?.textContent) {
      try {
        return normalizeAuthBrand(JSON.parse(el.textContent) as Partial<AuthBrandInfo>)
      } catch {
        // Fall through to preload or default
      }
    }
    const preloadEl = document.getElementById('inkbranch-preload')
    if (preloadEl?.textContent) {
      try {
        const parsed = JSON.parse(preloadEl.textContent) as { authBrand?: Partial<AuthBrandInfo> }
        if (parsed?.authBrand) {
          return normalizeAuthBrand(parsed.authBrand)
        }
      } catch {
        // Fall through to legacy global or default
      }
    }
  }
  if (typeof window !== 'undefined' && window.__INKBRANCH_DATA__?.authBrand) {
    return normalizeAuthBrand(window.__INKBRANCH_DATA__.authBrand)
  }
  return DEFAULT_AUTH_BRAND
}
