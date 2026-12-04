//go:build darwin

package main

import (
	"os"
	"syscall"
)

const (
	recallNoFollow       = syscall.O_NOFOLLOW
	recallReadFlags      = syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	recallCacheSupported = true
)

func recallSysSig(fi os.FileInfo) (recallSig, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return recallSig{}, false
	}
	return recallSig{Dev: uint64(st.Dev), Ino: uint64(st.Ino), Mode: uint32(st.Mode), Uid: st.Uid, Gid: st.Gid,
		Size: st.Size, Mtime: st.Mtimespec.Nano(), Ctime: st.Ctimespec.Nano()}, true
}
