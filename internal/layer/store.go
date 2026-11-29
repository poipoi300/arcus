package layer

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/grunclepug/arcus/internal/atomicfile"
)

// Files arcus displaces live in the half's state directory instead of next
// to the host file, so $HOME and /etc stay free of sidecar files:
//
//	<StateDir>/backups/<tag>/<path below Target>   what a layer replaced
//	<StateDir>/foreign/<path below Target>         edited files -f moved aside

func (s *Stacker) backupsDir() string { return filepath.Join(s.StateDir, "backups") }

func (s *Stacker) foreignDir() string { return filepath.Join(s.StateDir, "foreign") }

// storePath mirrors host below dir. A host outside Target (a ledger moved
// from another root) keeps its absolute path below dir rather than escaping it.
func (s *Stacker) storePath(dir, host string) string {
	return filepath.Join(dir, strings.TrimLeft(s.relTarget(host), string(filepath.Separator)))
}

// picker picks the path of every file arcus keeps: a backup, in the store
// or beside its host, its new name in a rename, and an edit set aside. It
// avoids every Host and Backup a ledger on disk records, there or not, and
// every path it picked before, as files, and their directories as
// directories: a missing recorded file would otherwise come back as an
// unrelated file, or a directory holding one, that its ledger's teardown
// removes or refuses. preview is set for a non-root preview of the system
// half, which can't look names up in the root-only store; root picks them.
type picker struct {
	s            *Stacker
	paths, files map[string]bool
	preview      bool
}

func (s *Stacker) newPicker(preview bool) (*picker, error) {
	pk := &picker{s: s, paths: map[string]bool{}, files: map[string]bool{}, preview: preview}
	names, err := s.ListLedgers()
	for _, name := range names {
		var l *Ledger
		if l, err = s.LoadLedger(name); err != nil {
			break
		} else if l == nil {
			continue
		}
		for _, e := range l.Entries {
			pk.reserve(e.Host)
			if e.Backup != "" {
				pk.reserve(e.Backup)
			}
		}
	}
	return pk, err
}

// reserve takes path as a file and its directories as directories.
func (pk *picker) reserve(path string) {
	pk.files[path] = true
	pk.paths[path] = true
	for dir := filepath.Dir(path); !pk.paths[dir] && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		pk.paths[dir] = true
	}
}

// inStore returns store, a path in the state directory, or "" when a file
// stays beside its host instead, as older versions kept it: a directory on
// its way is a path taken as a file, or something else that exists, a file
// arcus kept there earlier or a symlink, which creating it would fail on or
// follow out of the store.
func (pk *picker) inStore(store string) string {
	for dir := filepath.Dir(store); dir != pk.s.StateDir && isWithin(dir, pk.s.StateDir); dir = filepath.Dir(dir) {
		if info, err := os.Lstat(dir); pk.files[dir] || err == nil && !info.IsDir() {
			return ""
		}
	}
	return store
}

// take picks and reserves the first free path at base: base itself or
// base.N. A base below a path taken as a file is refused, since no suffix
// avoids it.
func (pk *picker) take(base string) (string, error) {
	if dirIsFile(base, pk.files) {
		return "", fmt.Errorf("cannot keep a file at %s: a directory on its way is a file a ledger records", base)
	}
	path, err := uniquePath(base, pk.paths)
	if pk.preview && errors.Is(err, fs.ErrPermission) {
		path, err = base, nil
	}
	if err != nil {
		return "", err
	}
	pk.reserve(path)
	return path, nil
}

// backupPath is where the file displaced from host is kept for tag: "orig"
// for the host's own file, or the module whose deployment it was.
func (s *Stacker) backupPath(host, tag string) string {
	return s.storePath(filepath.Join(s.backupsDir(), tag), host)
}

// BackupTag returns the tag of a backup in the store, or "" for any other
// path, such as the sidecar files older arcus versions left next to the host.
func (s *Stacker) BackupTag(backup string) string {
	if backup == s.backupsDir() || !isWithin(backup, s.backupsDir()) {
		return ""
	}
	rel, err := filepath.Rel(s.backupsDir(), backup)
	if err != nil {
		return ""
	}
	tag, _, _ := strings.Cut(rel, string(filepath.Separator))
	return tag
}

// moveIn moves from to a path in the store, or beside a host where the
// store can't take it, creating its parent directories. They are arcus's
// own data, so no ledger records them. journal is as for moveDurable.
func (s *Stacker) moveIn(from, to string, journal func(copying bool) error) error {
	if err := s.mkdirAllDurable(filepath.Dir(to)); err != nil {
		return err
	}
	return moveDurable(from, to, journal)
}

// linkIn gives the backup from a second name, to, in the store or beside a
// host where the store can't take it, creating to's directories, and leaves
// from in place for the caller to remove once a ledger records to. A hard
// link keeps the file itself. Across filesystems, or where the kernel
// refuses to link a file this process doesn't own (fs.protected_hardlinks),
// it is copied, which CheckRename has made sure is possible; then it returns
// the state of from that was copied, which from must still be in when the
// caller removes it (unchanged).
func (s *Stacker) linkIn(from, to string) (os.FileInfo, error) {
	if err := s.mkdirAllDurable(filepath.Dir(to)); err != nil {
		return nil, err
	}
	err := error(syscall.EXDEV)
	if !forceExdev || filepath.Dir(from) == filepath.Dir(to) {
		err = os.Link(from, to)
	}
	if errors.Is(err, syscall.EXDEV) || errors.Is(err, syscall.EPERM) {
		return copyDurable(from, to)
	}
	if err != nil {
		return nil, err
	}
	return nil, atomicfile.SyncDir(filepath.Dir(to))
}

// restoredDirMode is the mode of a directory beside a host that a restore,
// or a file kept beside the host, recreates because the user removed it
// along with the deployment. Its old mode is unknown. On
// the home half it may have been private, like ~/.ssh, so it comes back
// readable only by the user; a mode too strict is safer than one that
// exposes the restored file. The system half's directories in /etc and
// /usr/local are read by other users and services, as when activation
// creates them.
func (s *Stacker) restoredDirMode() fs.FileMode {
	if s.Copy {
		return 0o755
	}
	return 0o700
}

// mkdirAllDurable creates dir and its missing parents, private in the state
// directory and restoredDirMode beside a host, then makes the entry of dir
// and of every ancestor arcus could have created durable (syncChain). For a
// host path that is anything below Target. For a path in the state
// directory it may be any ancestor: the state directory and its parents
// (~/.local/state on a new system) may be new.
func (s *Stacker) mkdirAllDurable(dir string) error {
	mode, root := s.restoredDirMode(), s.Target
	if isWithin(dir, s.StateDir) {
		mode, root = 0o700, "/"
	}
	if err := os.MkdirAll(dir, mode); err != nil {
		return fmt.Errorf("creating %q: %w", dir, err)
	}
	return syncChain(dir, root)
}

// syncChain fsyncs the parent of dir and of each of its ancestors below
// root: a file moved into dir is lost with a directory whose own entry never
// reached the disk. A retry can't tell the directories an earlier attempt
// created and failed to sync from those that were always there, so it syncs
// every one this process could have created, and stops at a directory it
// can't write to, such as a 0711 /home or a read-only "/". Nothing in that
// directory is arcus's, and its entries are as durable as they will get.
func syncChain(dir, root string) error {
	for d := dir; d != root && isWithin(d, root) && d != filepath.Dir(d); d = filepath.Dir(d) {
		err := unix.Faccessat(unix.AT_FDCWD, filepath.Dir(d), unix.W_OK, unix.AT_EACCESS)
		if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EROFS) {
			return nil
		}
		if err == nil {
			err = syncParent(d)
		}
		if err != nil {
			return fmt.Errorf("syncing the directory that holds %q: %w", d, err)
		}
	}
	return nil
}

// pruneStore removes the directories that taking path out of the store left
// empty, up to its tag directory (backups) or foreign/ itself. It is
// housekeeping: a directory that can't go is simply left. Paths outside the
// store, such as legacy sidecar backups, are left alone.
func (s *Stacker) pruneStore(path string) {
	var stop string
	switch {
	case s.BackupTag(path) != "":
		stop = filepath.Join(s.backupsDir(), s.BackupTag(path))
	case path != s.foreignDir() && isWithin(path, s.foreignDir()):
		stop = s.foreignDir()
	default:
		return
	}
	for dir := filepath.Dir(path); dir != stop && isWithin(dir, stop); dir = filepath.Dir(dir) {
		if syscall.Rmdir(dir) != nil {
			return
		}
		_ = atomicfile.SyncDir(filepath.Dir(dir))
	}
}

// relTarget is host below Target, or host itself if it lies outside.
func (s *Stacker) relTarget(host string) string {
	rel, err := filepath.Rel(s.Target, host)
	if err != nil || !filepath.IsLocal(rel) {
		return host
	}
	return rel
}
