//go:build unix && !linux && !darwin

package verify

import "os"

// statStamp snapshots a file's identity into a stamp. This unix has
// no handled Stat_t layout in this codebase's build; the stamp
// degrades to size+mtime+want — a portability floor, not a
// supported weakening.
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
