import { createContext, useCallback, useContext, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import { createPortal } from 'react-dom'
import { Icon, type IconName } from './Icon'

export interface SnackbarAction {
  label: string
  onClick: () => void
}

export interface SnackbarOptions {
  title: string
  detail?: string
  icon?: IconName
  role?: 'status' | 'alert'
  durationMs?: number
  action?: SnackbarAction
}

interface SnackbarState {
  id: number
  title: string
  detail?: string
  icon: IconName
  role: 'status' | 'alert'
  durationMs: number
  action?: SnackbarAction
}

interface SnackbarContextValue {
  showSnackbar: (options: SnackbarOptions) => void
  dismissSnackbar: () => void
}

const noop = () => {}

const SnackbarContext = createContext<SnackbarContextValue>({
  showSnackbar: noop,
  dismissSnackbar: noop,
})

export function SnackbarProvider({ children }: { children: ReactNode }) {
  const [snackbar, setSnackbar] = useState<SnackbarState | null>(null)
  const seq = useRef(0)

  const showSnackbar = useCallback((options: SnackbarOptions) => {
    seq.current += 1
    const role = options.role ?? 'status'
    const durationMs = options.durationMs ?? (options.action ? 5000 : role === 'alert' ? 6000 : 3500)
    setSnackbar({
      id: seq.current,
      title: options.title,
      detail: options.detail,
      icon: options.icon ?? (role === 'alert' ? 'alert' : 'check'),
      role,
      durationMs,
      action: options.action,
    })
  }, [])

  const dismissSnackbar = useCallback(() => {
    setSnackbar(null)
  }, [])

  useEffect(() => {
    if (!snackbar) return
    const timer = window.setTimeout(() => {
      setSnackbar(current => current?.id === snackbar.id ? null : current)
    }, snackbar.durationMs)
    return () => window.clearTimeout(timer)
  }, [snackbar])

  const value = useMemo(() => ({ showSnackbar, dismissSnackbar }), [showSnackbar, dismissSnackbar])

  return (
    <SnackbarContext.Provider value={value}>
      {children}
      {snackbar && createPortal(
        <div
          key={snackbar.id}
          className="app-snackbar"
          role={snackbar.role}
          aria-live={snackbar.role === 'alert' ? 'assertive' : 'polite'}
        >
          <span className="app-snackbar-icon" aria-hidden="true">
            <Icon name={snackbar.icon} size={17} />
          </span>
          <div className="app-snackbar-content">
            <span className="app-snackbar-title">{snackbar.title}</span>
            {snackbar.detail && <span className="app-snackbar-detail">{snackbar.detail}</span>}
          </div>
          <div className="app-snackbar-right">
            {snackbar.action && (
              <button
                type="button"
                className="app-snackbar-action"
                onClick={() => {
                  const action = snackbar.action
                  setSnackbar(null)
                  action?.onClick()
                }}
              >
                {snackbar.action.label}
              </button>
            )}
            <button
              type="button"
              className="icon-button app-snackbar-close"
              aria-label="关闭提示"
              onClick={dismissSnackbar}
            >
              <Icon name="close" size={15} />
            </button>
          </div>
          <div className="app-snackbar-progress" aria-hidden="true">
            <div
              className="app-snackbar-progress-fill"
              style={{ animationDuration: `${snackbar.durationMs}ms` }}
            />
          </div>
        </div>,
        document.body,
      )}
    </SnackbarContext.Provider>
  )
}

export function useSnackbar() {
  return useContext(SnackbarContext)
}
