/** localStorage can throw (private mode, disabled storage); preferences must
 * never take the whole dashboard down with them. */
export function storageGet(key: string): string | null {
  try {
    return localStorage.getItem(key)
  } catch {
    return null
  }
}

export function storageSet(key: string, value: string): void {
  try {
    localStorage.setItem(key, value)
  } catch {
    /* preference simply will not persist */
  }
}
