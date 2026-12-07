package cli

import (
	"errors"
	"io/fs"
	"os"
)

type noticeDir struct{ root *os.Root }

func openNoticeDir(path string) (noticeDir, error) {
	root, err := os.OpenRoot(path)
	return noticeDir{root: root}, err
}

func (dir noticeDir) openState() (*os.File, error) {
	info, err := dir.root.Lstat("state")
	if err != nil {
		return nil, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, errors.New("notice state is a link")
	}
	return dir.root.Open("state")
}

func (dir noticeDir) Close() error { return dir.root.Close() }
