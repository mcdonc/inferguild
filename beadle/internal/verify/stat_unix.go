//go:build !windows

package verify

import (
	"os"
	"syscall"
)

// statStamp snapshots a file's kernel-managed identity into a
// stamp: inode and ctime (both move on write, neither can be set
// back by the writer), size, mtime, and the expected hash. The
// syscall shape is unix; windows carries its own file.
func statStamp(path, want string) (fileStamp, error) {
	st, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	raw, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		// No syscall identity on this platform: the stamp degrades to
		// size+mtime+want. The dev and production hosts (linux, mac)
		// all carry Stat_t; this branch is a portability floor, not a
		// supported weakening.
		return fileStamp{
			path:  path,
			size:  st.Size(),
			mtime: st.ModTime().UnixNano(),
			want:  want,
		}, nil
	}
	return fileStamp{
		path:  path,
		ino:   raw.Ino,
		ctime: raw.Ctim.Sec*1e9 + raw.Ctim.Nsec,
		size:  st.Size(),
		mtime: st.ModTime().UnixNano(),
		want:  want,
	}, nil
}
