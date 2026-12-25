/**
 * Settings covers the handful of choices that genuinely need making: how long to
 * keep backups, how much space to allow, and how fast agents may upload. It also
 * publishes the exclusion rules, because "what exactly are you not backing up?"
 * deserves an answer inside the product rather than in a wiki.
 */

import { useEffect, useRef, useState } from 'react'
import {
  api,
  type DashboardSession,
  type IgnoreRules,
  type IntegrityReport,
  type Me,
  type Settings,
} from '@/lib/api'
import { bytes } from '@/lib/format'
import { message, useLoader } from '@/lib/use-loader'
import { Button, Card, ErrorNote, Field, inputClass } from '@/components/ui'
import { useToast } from '@/lib/toast-context'
import { absolute } from '@/lib/format'
import { SettingsSkeleton } from '@/components/skeleton'

type Data = {
  settings: Settings
  me: Me
  rules: IgnoreRules
  integrity: IntegrityReport
  sessions: DashboardSession[]
}

export default function SettingsPage() {
  const { data, error, loading, reload } = useLoader<Data>(async () => {
    // Only settings + account are essential; a failing sessions/integrity
    // endpoint must not lock the user out of password and policy changes.
    const [settings, me, rules, integrity, sessions] = await Promise.all([
      api.settings(),
      api.me(),
      api.ignoreRules().catch((): IgnoreRules => ({ categories: {}, project_markers: [] })),
      api.integrity().catch((): IntegrityReport => ({ checked: 0, failed: 0 })),
      api.sessions().catch((): DashboardSession[] => []),
    ])
    return { settings, me, rules, integrity, sessions }
  })

  if (error && !data) {
    return (
      <div className="space-y-3">
        <ErrorNote>{error}</ErrorNote>
        <Button variant="primary" onClick={reload}>
          Try again
        </Button>
      </div>
    )
  }
  if (loading || !data) return <SettingsSkeleton />

  return (
    <div className="space-y-6">
      {error && <ErrorNote>{error}</ErrorNote>}
      <Card title="Account">
        <div className="text-sm">
          <span className="text-gray-500">Signed in as </span>
          {data.me.email}
        </div>
        <div className="mt-4">
          <PasswordChange />
        </div>
      </Card>

      <PolicyCard key={JSON.stringify(data.settings)} initial={data.settings} />

      <IntegrityCard key={data.integrity.finished_at ?? 'none'} initial={data.integrity} onChanged={reload} />

      <SessionsCard sessions={data.sessions} onChanged={reload} />

      <IgnoreRulesCard rules={data.rules} />
    </div>
  )
}

function PolicyCard({ initial }: { initial: Settings }) {
  const [settings, setSettings] = useState(initial)
  const [state, setState] = useState<{ busy?: boolean; saved?: boolean; error?: string }>({})
  // Track the saved-notice timer so a second save cannot be clobbered by the
  // first one's cleanup: an unmanaged setTimeout would re-enable the controls
  // mid-request and let two PUTs race.
  const savedTimer = useRef<number | undefined>(undefined)
  const toast = useToast()
  useEffect(() => () => window.clearTimeout(savedTimer.current), [])

  const save = (changes: Partial<Settings>) => {
    window.clearTimeout(savedTimer.current)
    setState({ busy: true })
    api.updateSettings(changes).then(
      (updated) => {
        setSettings(updated)
        setState({ saved: true })
        toast.push('Settings saved')
        savedTimer.current = window.setTimeout(() => setState((s) => ({ ...s, saved: false })), 2500)
      },
      (err: unknown) => setState({ error: message(err, 'Could not save') }),
    )
  }


  return (
    <Card
      title="Backup policy"
      action={state.saved ? <span className="text-xs text-success-600">Saved</span> : null}
    >
      {state.error && (
        <div className="mb-4">
          <ErrorNote>{state.error}</ErrorNote>
        </div>
      )}
      <div className="grid gap-5 sm:grid-cols-2">
        <Field
          label="Keep backups for"
          hint="Oldest copies are removed. Latest per device is always kept."
        >
          <select
            className={inputClass}
            value={settings.retention_days}
            disabled={state.busy}
            onChange={(e) => {
              const next = Number(e.target.value)
              const current = settings.retention_days
              const shortening = next !== 0 && (current === 0 || next < current)
              if (
                shortening &&
                !confirm(
                  'Keep backups for a shorter time?\n\nOlder backups may be removed. The latest backup per device is always kept.',
                )
              ) {
                e.target.value = String(current)
                return
              }
              save({ retention_days: next })
            }}
          >
            {![7, 30, 90, 365, 0].includes(settings.retention_days) && (
              <option value={settings.retention_days}>{settings.retention_days} days</option>
            )}
            <option value={7}>7 days</option>
            <option value={30}>30 days</option>
            <option value={90}>90 days</option>
            <option value={365}>1 year</option>
            <option value={0}>Forever</option>
          </select>
        </Field>

        <Field
          label="Which backups to keep"
          hint="Inside that window. “Every backup” is the original behaviour. Thinning keeps the newest copy of each day, week, and month."
        >
          <select
            className={inputClass}
            disabled={state.busy}
            value={historyPreset(settings)}
            onChange={(e) => {
              const preset = e.target.value
              if (
                preset !== 'all' &&
                historyPreset(settings) === 'all' &&
                !confirm(
                  'Thin out backup history?\n\nSome older backups may be removed, keeping the newest copy of each day, week, and month.',
                )
              ) {
                e.target.value = historyPreset(settings)
                return
              }
              if (preset === 'all') save({ keep_daily: 0, keep_weekly: 0, keep_monthly: 0 })
              if (preset === 'balanced') save({ keep_daily: 14, keep_weekly: 8, keep_monthly: 12 })
              if (preset === 'custom') {
                save({
                  keep_daily: settings.keep_daily || 7,
                  keep_weekly: settings.keep_weekly || 4,
                  keep_monthly: settings.keep_monthly || 6,
                })
              }
            }}
          >
            <option value="all">Every backup in the window</option>
            <option value="balanced">14 daily, 8 weekly, 12 monthly</option>
            <option value="custom">Custom counts</option>
          </select>
        </Field>

        {historyPreset(settings) === 'custom' && (
          <>
            <CountField
              label="Daily copies"
              value={settings.keep_daily}
              disabled={!!state.busy}
              onCommit={(keep_daily) => save({ keep_daily })}
            />
            <CountField
              label="Weekly copies"
              value={settings.keep_weekly}
              disabled={!!state.busy}
              onCommit={(keep_weekly) => save({ keep_weekly })}
            />
            <CountField
              label="Monthly copies"
              value={settings.keep_monthly}
              disabled={!!state.busy}
              onCommit={(keep_monthly) => save({ keep_monthly })}
            />
          </>
        )}

        <Field
          label="Warn when a device is quiet"
          hint="Overview shows an alert if a computer has not finished a backup in this time. Off keeps the status green until an error."
        >
          <select
            className={inputClass}
            value={settings.alert_after_hours}
            disabled={state.busy}
            onChange={(e) => save({ alert_after_hours: Number(e.target.value) })}
          >
            {![24, 48, 72, 168, 0].includes(settings.alert_after_hours) && (
              <option value={settings.alert_after_hours}>{settings.alert_after_hours} hours</option>
            )}
            <option value={24}>24 hours</option>
            <option value={48}>2 days</option>
            <option value={72}>3 days</option>
            <option value={168}>7 days</option>
            <option value={0}>Off</option>
          </select>
        </Field>

        <DecimalField
          label="Storage limit"
          hint="Uploads stop at this limit. Empty = unlimited."
          unit="GB"
          valueBytes={settings.quota_bytes}
          bytesPerUnit={1024 ** 3}
          nowLabel={settings.quota_bytes > 0 ? bytes(settings.quota_bytes) : 'unlimited'}
          disabled={!!state.busy}
          onCommit={(quota_bytes) => save({ quota_bytes })}
        />

        <DecimalField
          label="Maximum upload speed"
          hint="Cap for all devices. Empty = unlimited."
          unit="MB/s"
          valueBytes={settings.max_upload_bytes_per_sec}
          bytesPerUnit={1024 * 1024}
          nowLabel={
            settings.max_upload_bytes_per_sec > 0
              ? `${bytes(settings.max_upload_bytes_per_sec)}/s`
              : 'unlimited'
          }
          disabled={!!state.busy}
          onCommit={(max_upload_bytes_per_sec) => save({ max_upload_bytes_per_sec })}
        />

        <Field
          label="Require end-to-end encryption"
          hint="New devices must encrypt files on the computer before upload. The website can still list folders, but locked files cannot be opened in the browser."
        >
          <label className="mt-2 flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={settings.require_encryption}
              disabled={state.busy}
              onChange={(e) => save({ require_encryption: e.target.checked })}
            />
            Only accept encrypted backups
          </label>
        </Field>
      </div>
    </Card>
  )
}

function historyPreset(settings: Settings): 'all' | 'balanced' | 'custom' {
  if (settings.keep_daily === 0 && settings.keep_weekly === 0 && settings.keep_monthly === 0) return 'all'
  if (settings.keep_daily === 14 && settings.keep_weekly === 8 && settings.keep_monthly === 12) return 'balanced'
  return 'custom'
}

/**
 * DecimalField edits a byte quantity in GB or MB/s. The old version rounded
 * to whole units for display, so a 500 MB quota showed as empty (unlimited)
 * and a plain focus+blur silently removed it. It now shows decimals, only
 * saves real changes, and says so when the value is not a number.
 */
function DecimalField({
  label,
  hint,
  unit,
  valueBytes,
  bytesPerUnit,
  nowLabel,
  disabled,
  onCommit,
}: {
  label: string
  hint: string
  unit: string
  valueBytes: number
  bytesPerUnit: number
  nowLabel: string
  disabled: boolean
  onCommit: (bytesValue: number) => void
}) {
  const shown = valueBytes > 0 ? String(Math.round((valueBytes / bytesPerUnit) * 100) / 100) : ''
  const [error, setError] = useState('')
  return (
    <Field label={label} hint={hint}>
      <input
        className={inputClass}
        type="text"
        inputMode="decimal"
        defaultValue={shown}
        key={shown}
        placeholder="unlimited"
        disabled={disabled}
        aria-invalid={error ? true : undefined}
        onBlur={(e) => {
          const raw = e.target.value.trim()
          if (raw === shown) {
            setError('')
            return
          }
          const amount = raw === '' ? 0 : Number(raw)
          if (!Number.isFinite(amount) || amount < 0) {
            setError(`Enter a number of ${unit}, or leave empty for unlimited.`)
            e.target.value = shown
            return
          }
          setError('')
          onCommit(Math.round(amount * bytesPerUnit))
        }}
        onKeyDown={(e) => {
          if (e.key === 'Enter') e.currentTarget.blur()
          if (e.key === 'Escape') {
            e.currentTarget.value = shown
            setError('')
            e.currentTarget.blur()
          }
        }}
      />
      <span className="mt-1 block text-xs text-gray-500">
        {unit}. Now {nowLabel}.
      </span>
      {error && (
        <span role="alert" className="mt-1 block text-xs text-error-600 dark:text-error-500">
          {error}
        </span>
      )}
    </Field>
  )
}

function CountField({
  label,
  value,
  disabled,
  onCommit,
}: {
  label: string
  value: number
  disabled: boolean
  onCommit: (value: number) => void
}) {
  const [error, setError] = useState('')
  return (
    <Field label={label} hint="0 turns this bucket off.">
      <input
        className={inputClass}
        type="text"
        inputMode="numeric"
        defaultValue={String(value)}
        key={value}
        disabled={disabled}
        aria-invalid={error ? true : undefined}
        onBlur={(e) => {
          const raw = e.target.value.trim()
          if (raw === String(value)) {
            setError('')
            return
          }
          const n = Number(raw)
          if (raw === '' || !Number.isInteger(n) || n < 0 || n > 10000) {
            setError('Enter a whole number from 0 to 10000.')
            e.target.value = String(value)
            return
          }
          setError('')
          onCommit(n)
        }}
        onKeyDown={(e) => {
          if (e.key === 'Enter') e.currentTarget.blur()
          if (e.key === 'Escape') {
            e.currentTarget.value = String(value)
            setError('')
            e.currentTarget.blur()
          }
        }}
      />
      {error && (
        <span role="alert" className="mt-1 block text-xs text-error-600 dark:text-error-500">
          {error}
        </span>
      )}
    </Field>
  )
}

function IntegrityCard({ initial, onChanged }: { initial: IntegrityReport; onChanged: () => void }) {
  const [report, setReport] = useState(initial)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const toast = useToast()

  return (
    <Card
      title="Stored data check"
      action={
        <Button
          disabled={busy}
          onClick={() => {
            setBusy(true)
            setError('')
            api.runIntegrity().then(
              (next) => {
                setReport(next)
                setBusy(false)
                toast.push(next.failed ? 'Integrity check found a problem' : 'Sampled blocks look intact', next.failed ? 'bad' : 'ok')
                onChanged()
              },
              (err: unknown) => {
                setBusy(false)
                setError(message(err, 'Could not check stored data'))
              },
            )
          }}
        >
          {busy ? 'Checking…' : 'Check a sample'}
        </Button>
      }
    >
      {error && (
        <div className="mb-3">
          <ErrorNote>{error}</ErrorNote>
        </div>
      )}
      {report.finished_at ? (
        <p className="text-sm text-gray-600 dark:text-gray-300">
          Last sample {absolute(report.finished_at)} checked {report.checked} block{report.checked === 1 ? '' : 's'}
          {report.failed ? ` and ${report.failed} failed.` : ' and they matched.'}
        </p>
      ) : (
        <p className="text-sm text-gray-500">
          No check has run yet. The server also samples stored blocks about once an hour. Encrypted blocks are
          checked for presence; the computer that holds the recovery code still verifies their contents on restore.
        </p>
      )}
      {report.detail && <p className="mt-2 text-xs text-error-500">{report.detail}</p>}
    </Card>
  )
}

function SessionsCard({ sessions, onChanged }: { sessions: DashboardSession[]; onChanged: () => void }) {
  const [error, setError] = useState('')
  const [busy, setBusy] = useState('')
  const toast = useToast()

  return (
    <Card title="Signed-in browsers">
      {error && (
        <div className="mb-3">
          <ErrorNote>{error}</ErrorNote>
        </div>
      )}
      {sessions.length === 0 && <p className="text-sm text-gray-500">No sessions to show.</p>}
      <ul className="divide-y divide-gray-100 dark:divide-gray-800">
        {sessions.map((session) => (
          <li key={session.id} className="flex flex-col gap-2 py-3 first:pt-0 last:pb-0 sm:flex-row sm:items-center sm:justify-between">
            <div className="min-w-0">
              <div className="truncate text-sm font-medium" title={session.user_agent || undefined}>
                {session.user_agent || 'Unknown browser'}
              </div>
              <div className="text-xs text-gray-500">
                Signed in {absolute(session.created_at)}
                {session.current ? ' · this browser' : ''}
              </div>
            </div>
            {session.current ? (
              <span className="text-xs font-semibold text-gray-500">Current</span>
            ) : (
              <Button
                variant="danger"
                disabled={!!busy}
                onClick={() => {
                  if (!confirm('Sign that browser out? It will need the password to sign in again.')) {
                    return
                  }
                  setBusy(session.id)
                  setError('')
                  api.revokeSession(session.id).then(
                    () => {
                      setBusy('')
                      toast.push('That browser was signed out')
                      onChanged()
                    },
                    (err: unknown) => {
                      setBusy('')
                      setError(message(err, 'Could not sign that browser out'))
                    },
                  )
                }}
              >
                Sign out
              </Button>
            )}
          </li>
        ))}
      </ul>
    </Card>
  )
}

function PasswordChange() {
  const [current, setCurrent] = useState('')
  const [next, setNext] = useState('')
  const [confirmNext, setConfirmNext] = useState('')
  const [state, setState] = useState<{ busy?: boolean; ok?: boolean; message?: string }>({})

  return (
    <form
      className="grid gap-3 sm:grid-cols-2 sm:items-end"
      onSubmit={(event) => {
        event.preventDefault()
        if (state.busy) return
        if (next !== confirmNext) {
          setState({ ok: false, message: 'The new passwords do not match' })
          return
        }
        if (next === current) {
          setState({ ok: false, message: 'The new password is the same as the current one' })
          return
        }
        setState({ busy: true })
        api.changePassword(current, next).then(
          () => {
            setState({ ok: true, message: 'Password changed' })
            setCurrent('')
            setNext('')
            setConfirmNext('')
          },
          (err: unknown) => setState({ ok: false, message: message(err, 'Could not change the password') }),
        )
      }}
    >
      <Field label="Current password">
        <input
          className={inputClass}
          type="password"
          autoComplete="current-password"
          value={current}
          onChange={(e) => setCurrent(e.target.value)}
          required
        />
      </Field>
      <Field label="New password">
        <input
          className={inputClass}
          type="password"
          autoComplete="new-password"
          minLength={10}
          value={next}
          onChange={(e) => setNext(e.target.value)}
          required
        />
      </Field>
      <Field label="Repeat new password">
        <input
          className={inputClass}
          type="password"
          autoComplete="new-password"
          minLength={10}
          value={confirmNext}
          onChange={(e) => setConfirmNext(e.target.value)}
          required
        />
      </Field>
      <div>
        <Button type="submit" disabled={state.busy} className="h-11">
          {state.busy ? 'Saving…' : 'Change password'}
        </Button>
      </div>
      {state.message && (
        <p
          role={state.ok ? 'status' : 'alert'}
          className={`text-xs sm:col-span-2 ${state.ok ? 'text-success-600 dark:text-success-500' : 'text-error-600 dark:text-error-500'}`}
        >
          {state.message}
        </p>
      )}
    </form>
  )
}

function IgnoreRulesCard({ rules }: { rules: IgnoreRules }) {
  const [open, setOpen] = useState(false)
  const categoryTitles: Record<string, string> = {
    system: 'Operating system files',
    junk: 'Junk files',
    cache: 'Caches',
    developer: 'Developer dependencies and build output',
    virtualisation: 'Virtual machine disks',
    ephemeral: 'Temporary files',
  }

  return (
    <Card
      title="What is not backed up"
      action={
        <Button variant="ghost" aria-pressed={open} onClick={() => setOpen((v) => !v)}>
          {open ? 'Hide details' : 'Show details'}
        </Button>
      }
    >
      <p className="text-sm text-gray-500">
        Only your files are kept. OS, apps, and regenerable folders are skipped.
      </p>
      {open && (
        <div className="mt-4 space-y-5">
          {Object.entries(rules.categories).map(([category, list]) => (
            <div key={category}>
              <h3 className="text-xs font-semibold uppercase tracking-wide text-gray-500">
                {categoryTitles[category] ?? category}
              </h3>
              <ul className="mt-2 space-y-1">
                {list.map((rule, index) => (
                  <li key={`${rule.pattern}-${index}`} className="flex flex-wrap items-baseline gap-x-2 text-sm">
                    <code className="rounded bg-gray-100 px-1.5 py-0.5 font-mono text-xs dark:bg-gray-800">
                      {rule.pattern}
                    </code>
                    <span className="text-xs text-gray-500">{rule.reason}</span>
                  </li>
                ))}
              </ul>
            </div>
          ))}
          <div>
            <h3 className="text-xs font-semibold uppercase tracking-wide text-gray-500">
              Project detection
            </h3>
            <p className="mt-2 text-sm text-gray-500">
              Build folders are skipped only inside real projects (markers below). Source code is kept.
            </p>
            <div className="mt-2 flex flex-wrap gap-1.5">
              {rules.project_markers.map((marker) => (
                <code key={marker} className="rounded bg-gray-100 px-1.5 py-0.5 font-mono text-xs dark:bg-gray-800">
                  {marker}
                </code>
              ))}
            </div>
          </div>
          {rules.max_file_size != null && rules.max_file_size > 0 && (
            <div>
              <h3 className="text-xs font-semibold uppercase tracking-wide text-gray-500">
                Large files
              </h3>
              <p className="mt-2 text-sm text-gray-500">
                Files over {bytes(rules.max_file_size)} are skipped.
              </p>
            </div>
          )}
        </div>
      )}
    </Card>
  )
}
