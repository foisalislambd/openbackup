0.6.0

Deep audit release: silent data-loss bugs fixed across agent and server
(missing/paused/unreadable folders no longer vanish from the newest
snapshot, pack tombstones no longer delete re-uploaded live chunks,
`check` really verifies stored blobs, GC/retention cannot delete what a
running backup or pinned snapshot references), encryption nonce reuse
fixed (existing backups still restore), server hardening (signup switch
enforced, CSRF guard, session rotation, quota/encryption checks on
already-stored chunks), dashboard fixes (quota display, file previews,
dark mode before first paint), verified install scripts and release
checksums, and Windows agent fixes. See CHANGELOG.md for the full list.

# The first non-empty, non-comment line is the OpenBackup release version
# (SemVer, no leading v). Lines after it are release notes for humans and
# are copied into the GitHub Release. Comment lines start with #.
#
# Bump this file when a merge to main should publish a release. CI tags
# vX.Y.Z and creates a GitHub Release only when this version is strictly
# greater than the latest git tag and GitHub Release. See
# docs/development.md.
