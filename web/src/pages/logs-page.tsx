/**
 * Logs: live progress (which file is uploading) plus the activity feed.
 */

import { useMemo, useState } from 'react'
import { api, type ActivityEvent, type Device } from '@/lib/api'
import { absolute, relative } from '@/lib/format'
import { useLoader } from '@/lib/use-loader'
import { Badge, Card, Empty, ErrorNote } from '@/components/ui'
import { ActivitySkeleton } from '@/components/skeleton'

type LogsData = { devices: Device[]; events: ActivityEvent[]; fetchedAt: number }

const LIVE_MAX_AGE_MS = 3 * 60 * 1000

function isLiveDevice(device: Device, now: number): boolean {
  if (!device.last_seen) return false
  const ageMs = now - new Date(device.last_seen).getTime()
  // Heartbeats are ~15–60s while working; ignore stale leftover state.
  if (Number.isNaN(ageMs) || ageMs > LIVE_MAX_AGE_MS) return false
  return Boolean(device.current_path) || device.state === 'uploading' || device.state === 'scanning'
}

export default function LogsPage() {
  const { data, error, loading } = useLoader<LogsData>(
    async () => {
      const [devices, events] = await Promise.all([api.devices(), api.events(250)])
      return { devices, events, fetchedAt: Date.now() }
    },
    { pollMs: 8000 },
  )
  const [filter, setFilter] = useState<'all' | 'problems' | 'files'>('all')
  const [query, setQuery] = useState('')

  const live = useMemo(
    () => (data ? data.devices.filter((d) => isLiveDevice(d, data.fetchedAt)) : []),
    [data],
  )

  // Keep the feed on a failed poll rather than blanking the page.
  if (error && !data) return <ErrorNote>{error}</ErrorNote>
  if (loading || !data) return <ActivitySkeleton />

  const shown = data.events.filter((e) => {
    if (filter === 'problems' && e.level !== 'warn' && e.level !== 'error') return false
    if (filter === 'files' && !(e.path || /back(ing|ed) up|restor|skipped|could not read/i.test(e.message))) return false
    const needle = query.trim().toLowerCase()
    if (!needle) return true
    return [e.message, e.path, e.reason, e.device_name].some((v) => (v || '').toLowerCase().includes(needle))
  })

  return (
    <div className="space-y-4">
      {error && <ErrorNote>{error}</ErrorNote>}
      {live.length > 0 && (
        <Card title="Happening now">
          <ul className="divide-y divide-gray-100 dark:divide-gray-800">
            {live.map((device) => {
              const progress =
                device.files_total && device.files_total > 0
                  ? Math.min(100, ((device.files_done || 0) / device.files_total) * 100)
                  : null
              return (
                <li key={device.id} className="py-3 first:pt-0 last:pb-0">
                  <div className="flex flex-wrap items-baseline gap-2">
                    <span className="text-sm font-semibold">{device.name}</span>
                    <Badge>{device.state}</Badge>
                  </div>
                  {device.current_path ? (
                    <p className="mt-1 truncate font-mono text-xs text-gray-500" title={device.current_path}>
                      {device.current_path}
                    </p>
                  ) : (
                    <p className="mt-1 text-xs text-gray-500">
                      {device.state_reason || 'Working…'}
                    </p>
                  )}
                  {progress !== null && (
                    <div
                      className="mt-2 h-1.5 overflow-hidden rounded-full bg-gray-100 dark:bg-gray-800"
                      role="progressbar"
                      aria-label={`${device.name} backup progress`}
                      aria-valuenow={Math.round(progress)}
                      aria-valuemin={0}
                      aria-valuemax={100}
                    >
                      <div
                        className="h-full rounded-full bg-brand-500 transition-all"
                        style={{ width: `${progress}%` }}
                      />
                    </div>
                  )}
                </li>
              )
            })}
          </ul>
        </Card>
      )}

      <Card
        title="Log"
        action={
          <div className="flex flex-wrap items-center gap-2">
            <input
              value={query}
              onChange={(e) => setQuery(e.target.value)}
              placeholder="Search logs"
              aria-label="Search logs"
              type="search"
              className="h-8 w-40 rounded-md border border-gray-200 bg-transparent px-2 text-xs outline-none focus:border-brand-400 focus:ring-2 focus:ring-brand-500/25 dark:border-gray-700 sm:w-52"
            />
            <div className="flex items-center gap-1 text-xs">
            {(['all', 'files', 'problems'] as const).map((option) => (
              <button
                key={option}
                type="button"
                aria-pressed={filter === option}
                onClick={() => setFilter(option)}
                className={`rounded-md px-2 py-1 font-medium ${
                  filter === option
                    ? 'bg-brand-50 text-brand-600 dark:bg-brand-500/15 dark:text-brand-300'
                    : 'text-gray-500'
                }`}
              >
                {option === 'all' ? 'Everything' : option === 'files' ? 'Files' : 'Problems'}
              </button>
            ))}
            </div>
          </div>
        }
      >
        {shown.length === 0 ? (
          <Empty
            title={
              query.trim()
                ? 'Nothing matches that search'
                : filter === 'problems'
                  ? 'No problems reported'
                  : filter === 'files'
                    ? 'No file activity yet'
                    : 'Nothing logged yet'
            }
            hint={
              query.trim()
                ? 'Try a different word.'
                : 'Activity shows up while devices back up.'
            }
          />
        ) : (
          <ul className="divide-y divide-gray-100 dark:divide-gray-800">
            {shown.map((event, index) => (
              <li key={event.id ?? `${event.at}-${index}`} className="flex gap-3 py-3 first:pt-0 last:pb-0">
                <LevelDot level={event.level} />
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-baseline gap-2">
                    <span className="text-sm">{event.message}</span>
                    {event.device_name && <Badge>{event.device_name}</Badge>}
                  </div>
                  {(event.reason || event.path) && (
                    <div className="mt-0.5 truncate font-mono text-xs text-gray-500" title={event.path}>
                      {event.reason ? `Reason: ${event.reason}` : null}
                      {event.reason && event.path ? ' — ' : null}
                      {event.path ?? null}
                    </div>
                  )}
                </div>
                <time dateTime={event.at} className="shrink-0 text-xs text-gray-500" title={absolute(event.at)}>
                  {relative(event.at)}
                </time>
              </li>
            ))}
          </ul>
        )}
        {data.events.length >= 250 && (
          <p className="mt-3 text-xs text-gray-500">Showing the latest 250 events.</p>
        )}
      </Card>
    </div>
  )
}

function LevelDot({ level }: { level: string }) {
  const color =
    level === 'error' ? 'bg-error-500' : level === 'warn' ? 'bg-warning-500' : 'bg-gray-400'
  return (
    <span className={`mt-1.5 size-2 shrink-0 rounded-full ${color}`} role="img" aria-label={level} />
  )
}
