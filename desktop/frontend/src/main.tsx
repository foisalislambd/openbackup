import { StrictMode } from 'react'
import { createRoot } from 'react-dom/client'
import '@fontsource-variable/outfit'
import '@fontsource/ibm-plex-mono/400.css'
import '@fontsource/ibm-plex-mono/500.css'

import App from './App'
import './styles.css'

// Apply the saved theme before the first paint. This used to be an inline
// script in index.html, but the app's Content-Security-Policy is
// script-src 'self', which silently blocked it — dark mode never survived a
// restart. A module script still runs before React renders.
try {
  const theme = localStorage.getItem('openbackup-desktop-theme')
  const dark =
    theme === 'dark' ||
    (theme !== 'light' && window.matchMedia('(prefers-color-scheme: dark)').matches)
  document.documentElement.classList.add(dark ? 'dark' : 'light')
} catch {
  // Storage unavailable: the light default in styles.css applies.
}

const root = document.getElementById('root')
if (!root) {
  throw new Error('the window has no root element')
}

createRoot(root).render(
  <StrictMode>
    <App />
  </StrictMode>,
)
