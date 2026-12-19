//go:build windows

package verify

import "os"

// statStamp snapshots a file's identity into a stamp. Windows has
// no syscall.Stat_t in this codebase's build; the stamp degrades to
// size+mtime+want. Phase-0 beadle hosts are linux and mac, which
// carry the full identity through stat_unix.go.
func statStamp(path, want string) (fileStamp, error) {
	st, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	return fileStamp{
		path:  path,
		size:  st.Size(),
		mtime: st.ModTime().UnixNano(),
		want:  want,
	}, nil
}
