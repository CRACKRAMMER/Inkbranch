import { useEffect, useState } from 'react'
import { sanitizeBrandUrl, type AuthBrandInfo } from '../lib/authBrand'

interface AuthBrandIconProps {
  brand?: AuthBrandInfo | null
  variant?: 'color' | 'mono'
  size?: number
  className?: string
}

export function AuthBrandIcon({
  brand,
  variant = 'color',
  size = 16,
  className = '',
}: AuthBrandIconProps) {
  const remoteSrc =
    variant === 'color'
      ? sanitizeBrandUrl(brand?.logoUrl) || sanitizeBrandUrl(brand?.iconUrl)
      : ''
  const [imgFailed, setImgFailed] = useState(false)

  useEffect(() => {
    setImgFailed(false)
  }, [remoteSrc])

  if (variant === 'color' && remoteSrc && !imgFailed) {
    return (
      <img
        src={remoteSrc}
        alt=""
        aria-hidden="true"
        width={size}
        height={size}
        decoding="async"
        onError={() => setImgFailed(true)}
        className={`shrink-0 rounded-[4px] object-contain ${className}`.trim()}
      />
    )
  }

  if (variant === 'color') {
    return (
      <svg
        xmlns="http://www.w3.org/2000/svg"
        viewBox="0 0 64 64"
        width={size}
        height={size}
        fill="none"
        aria-hidden="true"
        className={`shrink-0 rounded-[4px] ${className}`.trim()}
      >
        <rect width="64" height="64" rx="16" fill="#2563EB" />
        <path
          d="M44.38 20.85 A16.67 16.67 0 1 0 44.38 43.15"
          stroke="#FFFFFF"
          strokeWidth="5.8"
          strokeLinecap="round"
        />
        <circle cx="32" cy="32" r="6.25" fill="#FFFFFF" />
        <circle cx="47.8" cy="32" r="3.35" fill="#FFFFFF" />
      </svg>
    )
  }

  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      viewBox="0 0 64 64"
      width={size}
      height={size}
      fill="none"
      aria-hidden="true"
      className={`shrink-0 ${className}`.trim()}
    >
      <path
        d="M46.86 18.62 A20 20 0 1 0 46.86 45.38"
        stroke="currentColor"
        strokeWidth="7"
        strokeLinecap="round"
      />
      <circle cx="32" cy="32" r="7.5" fill="currentColor" />
      <circle cx="51" cy="32" r="4" fill="currentColor" />
    </svg>
  )
}
