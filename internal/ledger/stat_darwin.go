//go:build darwin

package ledger

import "syscall"

func sameJournalStat(a, b *syscall.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Size == b.Size &&
		a.Mode == b.Mode && a.Nlink == b.Nlink && a.Uid == b.Uid && a.Gid == b.Gid &&
		a.Mtimespec == b.Mtimespec && a.Ctimespec == b.Ctimespec
}
