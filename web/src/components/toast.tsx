import { useCallback, useMemo, useRef, useState, type ReactNode } from 'react'
import { X } from 'lucide-react'
import { ToastContext } from '@/lib/toast-context'

type Tone = 'ok' | 'bad'
type Toast = { id: number; text: string; tone: Tone }

export function ToastProvider({ children }: { children: ReactNode }) {
  const [toasts, setToasts] = useState<Toast[]>([])
  const timers = useRef(new Map<number, number>())

  const dismiss = useCallback((id: number) => {
    window.clearTimeout(timers.current.get(id))
    timers.current.delete(id)
    setToasts((current) => current.filter((toast) => toast.id !== id))
  }, [])

  const push = useCallback(
    (text: string, tone: Tone = 'ok') => {
      const id = Date.now() + Math.random()
      setToasts((current) => [...current.slice(-3), { id, text, tone }])
      // Errors need longer to read than confirmations.
      timers.current.set(
        id,
        window.setTimeout(() => dismiss(id), tone === 'bad' ? 7000 : 3200),
      )
    },
    [dismiss],
  )

  const api = useMemo(() => ({ push }), [push])

  return (
    <ToastContext.Provider value={api}>
      {children}
      <div className="toast-stack" aria-live="polite">
        {toasts.map((toast) => (
          <div
            key={toast.id}
            className={toast.tone === 'bad' ? 'toast toast-bad' : 'toast'}
            role={toast.tone === 'bad' ? 'alert' : 'status'}
          >
            <span className="min-w-0 flex-1">{toast.text}</span>
            <button
              type="button"
              className="shrink-0 rounded-md p-0.5 text-gray-400 hover:text-gray-700 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-brand-500/40 dark:hover:text-gray-200"
              aria-label="Dismiss"
              onClick={() => dismiss(toast.id)}
            >
              <X size={14} aria-hidden />
            </button>
          </div>
        ))}
      </div>
    </ToastContext.Provider>
  )
}
