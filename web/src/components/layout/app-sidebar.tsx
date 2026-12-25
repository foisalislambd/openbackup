import { Link, useLocation } from 'react-router-dom'
import { useEffect } from 'react'
import { ChevronLeft, ChevronRight, LogOut, X } from 'lucide-react'
import { useSidebar } from '@/context/sidebar-context'
import { SIDEBAR_WIDTH_COLLAPSED, SIDEBAR_WIDTH_EXPANDED } from '@/lib/sidebar'
import { isNavActive, navItems } from '@/lib/nav'
import { cn } from '@/lib/cn'
import { shownVersion } from '@/lib/format'

export function AppSidebar({
  version,
  onSignOut,
  signingOut = false,
}: {
  version: string
  onSignOut: () => void
  signingOut?: boolean
}) {
  const { pathname } = useLocation()
  const { isExpanded, isMobileOpen, isDesktop, toggleSidebar, closeMobileSidebar } = useSidebar()

  useEffect(() => {
    closeMobileSidebar()
  }, [pathname, closeMobileSidebar])

  const showLabels = !isDesktop || isExpanded || isMobileOpen
  const desktopWidth = isExpanded ? SIDEBAR_WIDTH_EXPANDED : SIDEBAR_WIDTH_COLLAPSED
  const mobileClosed = !isDesktop && !isMobileOpen

  return (
    <aside
      style={isDesktop ? { width: desktopWidth } : { width: Math.min(320, SIDEBAR_WIDTH_EXPANDED) }}
      className={cn(
        'fixed top-0 left-0 z-50 flex h-dvh flex-col border-r border-gray-200 bg-white transition-[width,transform] duration-300 ease-in-out dark:border-gray-800 dark:bg-gray-900',
        isMobileOpen ? 'translate-x-0' : '-translate-x-full',
        'lg:translate-x-0',
      )}
      aria-label="Main navigation"
      aria-hidden={mobileClosed || undefined}
      // Off-screen but still tab-focusable is a keyboard trap; inert takes the
      // hidden sidebar out of the focus order entirely.
      inert={mobileClosed || undefined}
    >
      <div className="admin-topbar flex items-center gap-3 px-4">
        <Link
          to="/"
          onClick={closeMobileSidebar}
          className={cn('flex min-w-0 flex-1 items-center gap-3 no-underline', !showLabels && 'justify-center')}
          aria-label="OpenBackup home"
        >
          <span className="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg bg-brand-500 text-sm font-bold text-white shadow-theme-xs">
            O
          </span>
          {showLabels && (
            <span className="flex min-w-0 items-baseline gap-1.5">
              <span className="truncate text-sm font-semibold text-gray-900 dark:text-white">OpenBackup</span>
              <span className="shrink-0 text-[11px] font-medium text-gray-500">
                {shownVersion(version)}
              </span>
            </span>
          )}
        </Link>
        {!isDesktop && (
          <button
            type="button"
            onClick={closeMobileSidebar}
            className="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg text-gray-500 hover:bg-gray-100 dark:hover:bg-white/10"
            aria-label="Close menu"
          >
            <X className="h-5 w-5" />
          </button>
        )}
      </div>

      <nav className="no-scrollbar flex flex-1 flex-col gap-1 overflow-y-auto px-3 py-5">
        {navItems.map((item) => {
          const active = isNavActive(pathname, item.href)
          const Icon = item.icon
          return (
            <Link
              key={item.href}
              to={item.href}
              onClick={closeMobileSidebar}
              title={!showLabels ? item.label : undefined}
              aria-label={!showLabels ? item.label : undefined}
              aria-current={active ? 'page' : undefined}
              className={cn(
                'group relative flex items-center gap-3 rounded-lg px-3 py-2.5 text-sm font-medium transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-brand-500/30',
                active
                  ? 'bg-brand-50 text-brand-500 dark:bg-brand-500/12 dark:text-brand-400'
                  : 'text-gray-700 hover:bg-gray-100 dark:text-gray-300 dark:hover:bg-white/5',
                !showLabels && 'justify-center px-0',
              )}
            >
              <Icon
                className={cn(
                  'h-5 w-5 shrink-0',
                  active
                    ? 'text-brand-500 dark:text-brand-400'
                    : 'text-gray-500 group-hover:text-gray-700 dark:text-gray-400 dark:group-hover:text-gray-300',
                )}
              />
              {showLabels && <span className="truncate">{item.label}</span>}
            </Link>
          )
        })}
      </nav>

      <div className="shrink-0 space-y-1 border-t border-gray-200 p-3 dark:border-gray-800">
        <button
          type="button"
          disabled={signingOut}
          onClick={onSignOut}
          className={cn(
            'flex w-full items-center gap-3 rounded-xl px-3 py-2.5 text-sm font-medium text-gray-600 hover:bg-gray-100 dark:text-gray-400 dark:hover:bg-white/8',
            !showLabels && 'justify-center',
          )}
          title={!showLabels ? 'Sign out' : undefined}
          aria-label={!showLabels ? 'Sign out' : undefined}
        >
          <LogOut className="h-5 w-5 shrink-0" />
          {showLabels && <span>{signingOut ? 'Signing out…' : 'Sign out'}</span>}
        </button>

        {isDesktop && (
          <button
            type="button"
            onClick={toggleSidebar}
            className={cn(
              'mt-1 flex w-full items-center gap-3 rounded-xl border border-gray-200 px-3 py-2.5 text-sm font-medium text-gray-600 hover:bg-gray-50 dark:border-gray-700 dark:text-gray-400 dark:hover:bg-white/5',
              !showLabels && 'justify-center',
            )}
            aria-label={isExpanded ? 'Collapse sidebar' : 'Expand sidebar'}
          >
            {isExpanded ? (
              <>
                <ChevronLeft className="h-5 w-5 shrink-0" />
                <span>Collapse</span>
              </>
            ) : (
              <ChevronRight className="h-5 w-5" />
            )}
          </button>
        )}
      </div>
    </aside>
  )
}
