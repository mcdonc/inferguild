//go:build windows

package verify

import "os"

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
