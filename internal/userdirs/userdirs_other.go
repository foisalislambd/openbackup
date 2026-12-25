//go:build !darwin && !linux && !freebsd && !openbsd && !netbsd && !windows

package userdirs

import "path/filepath"

// detect is the fallback for platforms without a well-known-folder API wired
// up yet (Android, iOS, other Unix): the conventional home layout. Without
// this file the package does not compile at all on those GOOS values.
func detect() map[Kind]string {
	home := Home()
	if home == "" {
		return map[Kind]string{}
	}
	return map[Kind]string{
		KindDesktop:   filepath.Join(home, "Desktop"),
		KindDocuments: filepath.Join(home, "Documents"),
		KindPictures:  filepath.Join(home, "Pictures"),
		KindVideos:    filepath.Join(home, "Videos"),
		KindMusic:     filepath.Join(home, "Music"),
		KindDownloads: filepath.Join(home, "Downloads"),
	}
}
