//go:build darwin

package verify

import (
	"os"
	"syscall"
)

func statStamp(path, want string) (fileStamp, error) {
	st, err := os.Stat(path)
	if err != nil {
		return fileStamp{}, err
	}
	raw, ok := st.Sys().(*syscall.Stat_t)
	if !ok {
		// No syscall identity on this platform: the stamp degrades to
		// size+mtime+want. A portability floor, not a supported
		// weakening.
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
		ctime: raw.Ctimespec.Sec*1e9 + raw.Ctimespec.Nsec,
		size:  st.Size(),
		mtime: st.ModTime().UnixNano(),
		want:  want,
	}, nil
}
