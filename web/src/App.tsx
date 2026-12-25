import { lazy, Suspense } from 'react'
import { Navigate, Route, Routes, useLocation } from 'react-router-dom'

import { DashboardLayout } from '@/components/layout/dashboard-layout'
import { OverviewSkeleton } from '@/components/skeleton'

// Route-level splitting: the file browser and settings are the heavy pages,
// and a phone opening Overview should not download them first.
const DevicesPage = lazy(() => import('@/pages/devices-page'))
const FilesPage = lazy(() => import('@/pages/files-page'))
const HomePage = lazy(() => import('@/pages/home-page'))
const LogsPage = lazy(() => import('@/pages/logs-page'))
const NotFoundPage = lazy(() => import('@/pages/not-found-page'))
const SettingsPage = lazy(() => import('@/pages/settings-page'))

/** Keep old /backups and /activity URLs working with query strings intact. */
function LegacyRedirect({ to }: { to: string }) {
  const { search } = useLocation()
  return <Navigate to={`${to}${search}`} replace />
}

export default function App() {
  return (
    <DashboardLayout>
      <Suspense fallback={<OverviewSkeleton />}>
        <Routes>
          <Route path="/" element={<HomePage />} />
          <Route path="/files" element={<FilesPage />} />
          <Route path="/devices" element={<DevicesPage />} />
          <Route path="/logs" element={<LogsPage />} />
          <Route path="/settings" element={<SettingsPage />} />
          <Route path="/backups" element={<LegacyRedirect to="/files" />} />
          <Route path="/activity" element={<LegacyRedirect to="/logs" />} />
          <Route path="*" element={<NotFoundPage />} />
        </Routes>
      </Suspense>
    </DashboardLayout>
  )
}
