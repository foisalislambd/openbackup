// Apply the saved theme before first paint so dark-mode users do not get a
// light flash. This is an external file because the server's
// Content-Security-Policy (script-src 'self') blocks inline scripts.
// Keep the storage key and fallback in sync with dashboard-layout.tsx.
(function () {
  try {
    var saved = window.localStorage.getItem('openbackup-theme')
    var dark =
      saved === 'dark' ||
      (saved !== 'light' &&
        window.matchMedia('(prefers-color-scheme: dark)').matches)
    if (dark) document.documentElement.classList.add('dark')
  } catch (e) {
    // Storage unavailable (private mode, blocked cookies): stay light here;
    // the app applies its own default once it loads.
  }
})()
