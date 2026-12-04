//go:build !darwin && !linux

package main

import "os"

// Without inode and ctime the cache cannot prove a file is unchanged, so it stays disabled and
// plain scans use the portable signature from recallPortableSig.
const (
	recallNoFollow       = 0
	recallReadFlags      = 0
	recallCacheSupported = false
)

func recallSysSig(os.FileInfo) (recallSig, bool) { return recallSig{}, false }
