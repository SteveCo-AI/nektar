import { cubicOut } from 'svelte/easing'
import type { FlyParams, SlideParams, FadeParams } from 'svelte/transition'

/**
 * Established UI motion primitives (Linear / Vercel / Emil Kowalski style):
 * - Brisk ease-out curves (140-220ms) for spatial clarity without sluggishness
 * - Honors OS `prefers-reduced-motion: reduce` for JS-driven Svelte transitions too
 */
export function prefersReducedMotion(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return false
  }
  return window.matchMedia('(prefers-reduced-motion: reduce)').matches
}

export function motionDuration(ms: number): number {
  return prefersReducedMotion() ? 0 : ms
}

export function panelFly(opts?: { y?: number; duration?: number; delay?: number }): FlyParams {
  const reduced = prefersReducedMotion()
  return {
    y: reduced ? 0 : (opts?.y ?? 6),
    duration: reduced ? 0 : (opts?.duration ?? 180),
    delay: reduced ? 0 : (opts?.delay ?? 0),
    easing: cubicOut
  }
}

export function accordionSlide(duration = 190): SlideParams {
  return {
    duration: motionDuration(duration),
    easing: cubicOut
  }
}

export function crispFade(duration = 150): FadeParams {
  return {
    duration: motionDuration(duration),
    easing: cubicOut
  }
}
