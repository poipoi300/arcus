package layer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// stored reads a file in the sandbox's state directory, or "<missing>".
func (sb *sandbox) stored(rel string) string {
	data, err := os.ReadFile(filepath.Join(sb.s.StateDir, rel))
	if err != nil {
		return "<missing>"
	}
	return string(data)
}

// legacy turns the store backups of module's ledger into the sidecar files
// older versions left next to the host, so the ledger looks like theirs.
func (sb *sandbox) legacy(module, tag string) {
	sb.t.Helper()
	l, err := sb.s.LoadLedger(module)
	must(sb.t, err)
	for i := range l.Entries {
		e := &l.Entries[i]
		if e.Backup == "" {
			continue
		}
		sidecar, err := uniquePath(e.Host+"."+tag, nil)
		must(sb.t, err)
		must(sb.t, os.Rename(e.Backup, sidecar))
		e.Backup = sidecar
	}
	must(sb.t, sb.s.saveLedger(l))
}

func TestBackupsLiveInTheStateDir(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("deep/dir/f", "ORIGINAL")
		sb.moduleFile("a", "deep/dir/f", "a")
		before := sb.snapshot()

		must(t, sb.activate("a"))
		want := filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "deep", "dir", "f")
		l, err := sb.s.LoadLedger("a")
		must(t, err)
		if l.Entries[0].Backup != want || sb.stored("backups/orig/etc/deep/dir/f") != "ORIGINAL" {
			t.Fatalf("backup = %q, want %q", l.Entries[0].Backup, want)
		}
		if matches, _ := filepath.Glob(filepath.Join(sb.host, "deep/dir/*")); len(matches) != 1 {
			t.Errorf("sidecar files next to the host: %v", matches)
		}

		must(t, sb.deactivate("a", false))
		assertSame(t, before, sb.snapshot())
		// The emptied directories are gone; the tag directory stays.
		if exists(filepath.Join(sb.s.StateDir, "backups", "orig", "etc")) || !exists(filepath.Join(sb.s.StateDir, "backups", "orig")) {
			t.Error("store directories were not pruned up to the tag directory")
		}
	})
}

// With B over A, B's backup holds A's deployment in backups/a. Taking A off
// splices B onto A's own backup.
func TestSpliceWithBackupsInTheStore(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("f", "ORIGINAL")
		sb.moduleFile("a", "f", "a")
		sb.moduleFile("b", "f", "b")
		before := sb.snapshot()
		must(t, sb.activate("a"))
		must(t, sb.activate("b"))
		if sb.stored("backups/orig/etc/f") != "ORIGINAL" || !exists(filepath.Join(sb.s.StateDir, "backups", "a", "etc", "f")) {
			t.Fatalf("store: orig=%q", sb.stored("backups/orig/etc/f"))
		}

		must(t, sb.deactivate("a", false))
		if sb.s.Copy && sb.read("f") != "b" {
			t.Fatalf("top layer disturbed: %q", sb.read("f"))
		}
		if exists(filepath.Join(sb.s.StateDir, "backups", "a", "etc")) {
			t.Error("A's backup directory was not pruned")
		}
		lb, _ := sb.s.LoadLedger("b")
		if lb.Entries[0].Backup != filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "f") {
			t.Errorf("B was not spliced onto the original: %q", lb.Entries[0].Backup)
		}

		must(t, sb.deactivate("b", false))
		assertSame(t, before, sb.snapshot())
		if dangling, err := sb.s.DanglingBackups(); err != nil || len(dangling) != 0 {
			t.Errorf("dangling = %v, %v", dangling, err)
		}
	})
}

func TestForeignFilesAreMovedIntoTheStateDir(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("d/g.cfg", "ORIGINAL")
		sb.moduleFile("g", "d/g.cfg", "AAAA")
		for i, edit := range []string{"BBBB", "CCCC"} {
			must(t, sb.activate("g"))
			p := filepath.Join(sb.host, "d/g.cfg")
			must(t, os.Remove(p))
			must(t, os.WriteFile(p, []byte(edit), 0o644))
			sb.warns = nil
			must(t, sb.deactivate("g", true))

			want := filepath.Join(sb.s.StateDir, "foreign", "etc", "d", "g.cfg")
			if i == 1 {
				want += ".1"
			}
			if got, _ := os.ReadFile(want); string(got) != edit {
				t.Errorf("%s = %q, want %q", want, got, edit)
			}
			if len(sb.warns) != 1 || !strings.Contains(sb.warns[0], want) {
				t.Errorf("warning must name %s: %v", want, sb.warns)
			}
			if matches, _ := filepath.Glob(filepath.Join(sb.host, "d", "*")); len(matches) != 1 {
				t.Errorf("sidecar files next to the host: %v", matches)
			}
		}
	})
}

// A ledger written before backups moved names a sidecar file next to the
// host; it is spliced and restored from there.
func TestLegacySidecarBackupStillRestores(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("f", "ORIGINAL")
		sb.moduleFile("a", "f", "a")
		sb.moduleFile("b", "f", "b")
		before := sb.snapshot()
		must(t, sb.activate("a"))
		must(t, sb.activate("b"))
		sb.legacy("a", "orig")
		sb.legacy("b", "a")
		if sb.read("f.orig") != "ORIGINAL" {
			t.Fatalf("setup: %q", sb.read("f.orig"))
		}

		must(t, sb.deactivate("a", false))
		must(t, sb.deactivate("b", false))
		assertSame(t, before, sb.snapshot())
		sb.assertNoLedgers()
	})
}

func TestRenameMovesStoreAndLegacyBackups(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.hostFile("f", "ORIGINAL")
			sb.moduleFile("old", "f", "old")
			sb.moduleFile("top", "f", "top")
			must(t, sb.activate("old"))
			must(t, sb.activate("top"))
			if legacy {
				sb.legacy("top", "old")
			}

			oldDir, newDir := sb.s.Dirs["old"], filepath.Join(sb.profDir, "new")
			must(t, os.Rename(oldDir, newDir))
			delete(sb.s.Dirs, "old")
			sb.s.Dirs["new"] = newDir
			must(t, sb.s.Rename("old", "new", oldDir, newDir, sb.stack))
			sb.stack = []string{"new", "top"}

			l, _ := sb.s.LoadLedger("top")
			want := filepath.Join(sb.s.StateDir, "backups", "new", "etc", "f")
			if legacy {
				want = filepath.Join(sb.host, "f.new")
			}
			if l.Entries[0].Backup != want || !exists(want) {
				t.Errorf("legacy=%v: backup = %q, want %q", legacy, l.Entries[0].Backup, want)
			}
			if !legacy && exists(filepath.Join(sb.s.StateDir, "backups", "old")) {
				t.Error("the old backup directory was not pruned")
			}
			must(t, sb.deactivate("new", false))
			must(t, sb.deactivate("top", false))
			if sb.read("f") != "ORIGINAL" {
				t.Errorf("legacy=%v: f = %q", legacy, sb.read("f"))
			}
		})
	}
}

func TestDanglingBackupsInTheStore(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("f", "x")
		sb.moduleFile("p", "f", "p")
		must(t, sb.activate("p"))
		stray := filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "stray")
		must(t, os.MkdirAll(filepath.Dir(stray), 0o755))
		must(t, os.WriteFile(stray, []byte("left by a crash"), 0o644))

		got, err := sb.s.DanglingBackups()
		must(t, err)
		if len(got) != 1 || got[0] != stray {
			t.Fatalf("dangling = %v, want only %s", got, stray)
		}
	})
}

// The cross-filesystem path of moveDurable, called directly: a test can't
// force EXDEV.
func TestCopyDurable(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	must(t, os.WriteFile(src, []byte("content"), 0o640))
	mtime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	must(t, os.Chtimes(src, mtime, mtime))
	must(t, os.Symlink("target", filepath.Join(dir, "link")))
	must(t, syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o644))

	out := filepath.Join(dir, "out")
	must(t, os.Mkdir(out, 0o755))
	_, err := copyDurable(src, filepath.Join(out, "dst"))
	must(t, err)
	info, err := os.Lstat(filepath.Join(out, "dst"))
	must(t, err)
	if data, _ := os.ReadFile(filepath.Join(out, "dst")); string(data) != "content" || info.Mode().Perm() != 0o640 || !info.ModTime().Equal(mtime) {
		t.Errorf("copy = %q %v %v", data, info.Mode(), info.ModTime())
	}
	if st := info.Sys().(*syscall.Stat_t); int(st.Uid) != os.Getuid() {
		t.Errorf("owner = %d, want %d", st.Uid, os.Getuid())
	}

	_, err = copyDurable(filepath.Join(dir, "link"), filepath.Join(out, "link"))
	must(t, err)
	if got, err := os.Readlink(filepath.Join(out, "link")); err != nil || got != "target" {
		t.Errorf("link = %q, %v", got, err)
	}

	if _, err := copyDurable(filepath.Join(dir, "fifo"), filepath.Join(out, "fifo")); err == nil {
		t.Error("a fifo must be refused")
	}
	if entries, _ := os.ReadDir(out); len(entries) != 2 {
		t.Errorf("files in out/ = %v, want only dst and link", entries)
	}
}

func TestMoveDurable(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "a"), []byte("x"), 0o644))
	must(t, moveDurable(filepath.Join(dir, "a"), filepath.Join(dir, "b"), nil))
	if exists(filepath.Join(dir, "a")) || !exists(filepath.Join(dir, "b")) {
		t.Error("file was not moved")
	}
	if err := moveDurable(filepath.Join(dir, "missing"), filepath.Join(dir, "c"), nil); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("moving a missing file: %v", err)
	}
}

// A crash between the copy into place and the removal of the source leaves
// both; turning the module off converges.
func TestInterruptedCopyMoveConverges(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		copyMoves(t, true)
		sb.hostFile("f", "ORIGINAL")
		sb.moduleFile("p", "f", "p")
		before := sb.snapshot()
		must(t, sb.activate("p"))

		// Teardown crashed after the backup was copied back to the host.
		func() {
			afterCopy = func() { panic(crash{}) }
			defer func() { afterCopy = nil; _ = recover() }()
			_ = sb.deactivate("p", false)
		}()
		l, err := sb.s.LoadLedger("p")
		must(t, err)
		if !l.Entries[0].Copying || !exists(l.Entries[0].Backup) || sb.read("f") != "ORIGINAL" {
			t.Fatalf("setup: entry %+v, f = %q", l.Entries[0], sb.read("f"))
		}
		findings, err := sb.s.Audit("p", sb.stack)
		must(t, err)
		if len(findings) == 0 || !strings.Contains(findings[0], "duplicate") {
			t.Errorf("audit of the duplicate: %v", findings)
		}

		must(t, sb.deactivate("p", false))
		assertSame(t, before, sb.snapshot())
		sb.assertNoLedgers()
		if dangling, _ := sb.s.DanglingBackups(); len(dangling) != 0 {
			t.Errorf("dangling after convergence: %v", dangling)
		}
	})
}

// A ledger by an earlier version (f2098cd, 0.10) has no backing_up mark. One
// that an activation left mid-copy still rolls back by its copying mark: a
// host file identical to the copy is the original, and any other is kept,
// even with the deployment's content, rather than taken for the deployment.
func TestInterruptedCopyInALedgerWithoutTheMark(t *testing.T) {
	for _, edit := range []string{"", "DEPLOYED"} {
		sb := newSandbox(t, halves[1])
		copyMoves(t, true)
		host := sb.hostFile("f", "ORIGINAL")
		sb.moduleFile("p", "f", "DEPLOYED")
		func() {
			afterCopy = func() { panic(crash{}) }
			defer func() { afterCopy = nil; _ = recover() }()
			_ = sb.activate("p")
		}()
		l, err := sb.s.LoadLedger("p")
		must(t, err)
		l.Entries[0].BackingUp = false
		must(t, sb.s.saveLedger(l))
		if edit != "" {
			must(t, os.WriteFile(host, []byte(edit), 0o644))
		}
		before, err := os.Lstat(host)
		must(t, err)

		err = sb.s.Rollback("p")
		if after, lerr := os.Lstat(host); lerr != nil || !os.SameFile(before, after) || sb.read("f") != cmp.Or(edit, "ORIGINAL") {
			t.Fatalf("edit %q: rollback = %v; the host file was replaced or changed (%v)", edit, err, lerr)
		}
		if l, _ := sb.s.LoadLedger("p"); (edit == "") != (err == nil && l == nil) {
			t.Errorf("edit %q: rollback = %v, ledger %v", edit, err, l)
		}
	}
}

// After a crash while teardown copies the backup back, the deployment is
// already gone: a host file written since is the user's, even one with the
// deployment's content, and a turn-off without -f refuses.
func TestHostWrittenAfterAnInterruptedRestoreIsForeign(t *testing.T) {
	sb := newSandbox(t, halves[1])
	copyMoves(t, true)
	host := sb.hostFile("f", "ORIGINAL")
	sb.moduleFile("p", "f", "DEPLOYED")
	must(t, sb.activate("p"))
	func() {
		afterCopy = func() { panic(crash{}) }
		defer func() { afterCopy = nil; _ = recover() }()
		_ = sb.deactivate("p", false)
	}()
	must(t, os.WriteFile(host, []byte("DEPLOYED"), 0o644))

	if err := sb.deactivate("p", false); !errors.Is(err, ErrForeign) || sb.read("f") != "DEPLOYED" {
		t.Fatalf("deactivate = %v, f = %q; want ErrForeign and the file kept", err, sb.read("f"))
	}
}

// An activation that stops before the host's file reaches the backup path
// deployed nothing, so its rollback leaves the host file as it is, even one
// that looks like the deployment, and never moves a stranger at the backup
// path onto the host.
func TestRollbackBeforeTheBackupLeavesTheHost(t *testing.T) {
	strangerAtBackup := func(sb *sandbox) {
		backup := filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "f")
		sb.s.crashHook = func() {
			sb.s.crashHook = nil
			must(sb.t, os.MkdirAll(filepath.Dir(backup), 0o700))
			must(sb.t, os.WriteFile(backup, []byte("STRANGER"), 0o644))
		}
	}
	failSync := func(sb *sandbox) {
		syncParent = func(string) error { return errors.New("injected fsync failure") }
		sb.t.Cleanup(func() { syncParent = syncDir })
	}
	for _, tc := range []struct {
		name  string
		half  int
		exdev bool
		stop  func(*sandbox)
	}{
		{"system: backup path taken", 1, false, strangerAtBackup},
		{"system: backup path taken across filesystems", 1, true, strangerAtBackup},
		{"home: backup path taken", 0, false, strangerAtBackup},
		{"home: failure before the move", 0, false, failSync},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := newSandbox(t, halves[tc.half])
			copyMoves(t, tc.exdev)
			src := sb.moduleFile("p", "f", "DEPLOYED")
			host := filepath.Join(sb.host, "f")
			if sb.s.Copy {
				sb.hostFile("f", "DEPLOYED")
			} else {
				must(t, os.Symlink(src, host)) // the user's own link
			}
			before, err := os.Lstat(host)
			must(t, err)
			tc.stop(sb)

			if err := sb.activate("p"); err == nil || strings.Contains(err.Error(), "rollback") {
				t.Fatalf("activate = %v, want a failure and a complete rollback", err)
			}
			after, err := os.Lstat(host)
			if err != nil || !os.SameFile(before, after) {
				t.Fatalf("the host file was replaced or removed (%v)", err)
			}
		})
	}
}

// A host file identical to the backup is the user's edit unless the ledger
// records a copy in progress, even across filesystems: with matching bytes
// and mode it may still differ in what a copy can't compare, such as an ACL.
// The backup must not be dropped.
func TestIdenticalEditIsNotADuplicate(t *testing.T) {
	for _, exdev := range []bool{false, true} {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			copyMoves(t, exdev)
			sb.hostFile("f", "ORIGINAL")
			sb.moduleFile("p", "f", "p")
			must(t, sb.activate("p"))
			p := filepath.Join(sb.host, "f")
			must(t, os.Remove(p))
			must(t, os.WriteFile(p, []byte("ORIGINAL"), 0o644))

			if err := sb.deactivate("p", false); !errors.Is(err, ErrForeign) {
				t.Fatalf("exdev=%v: deactivate = %v, want ErrForeign", exdev, err)
			}
			if sb.stored("backups/orig/etc/f") != "ORIGINAL" {
				t.Errorf("exdev=%v: the backup was dropped", exdev)
			}
		})
	}
}

// A directory where a file was deployed can't be copied to another
// filesystem; -f leaves it next to the host and says so.
func TestForeignDirectoryStaysInPlaceAcrossFilesystems(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		copyMoves(t, true)
		sb.hostFile("g", "ORIGINAL")
		sb.moduleFile("p", "g", "p")
		must(t, sb.activate("p"))
		p := filepath.Join(sb.host, "g")
		must(t, os.Remove(p))
		must(t, os.MkdirAll(filepath.Join(p, "sub"), 0o755))
		must(t, os.WriteFile(filepath.Join(p, "sub", "mine"), []byte("mine"), 0o644))

		must(t, sb.deactivate("p", true))
		if sb.read("g") != "ORIGINAL" || sb.read("g.arcus-foreign/sub/mine") != "mine" {
			t.Errorf("g = %q, aside = %q", sb.read("g"), sb.read("g.arcus-foreign/sub/mine"))
		}
		if len(sb.warns) != 1 || !strings.Contains(sb.warns[0], "stays here") {
			t.Errorf("warning = %v", sb.warns)
		}
	})
}

// setXattr gives path an extended attribute, or skips the test where the
// filesystem has none.
func setXattr(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Setxattr(path, "user.arcus-test", []byte("1"), 0); err != nil {
		t.Skipf("no extended attributes here: %v", err)
	}
}

// A copy would drop an ACL or label, which could widen access to the file
// once it is restored; such a file stays next to the host under -f.
func TestFileWithXattrsIsNotCopiedAcrossFilesystems(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	must(t, os.WriteFile(src, []byte("x"), 0o600))
	setXattr(t, src)
	if _, err := copyDurable(src, filepath.Join(dir, "dst")); !errors.Is(err, errCannotCopy) {
		t.Errorf("copyDurable = %v, want errCannotCopy", err)
	}
	if exists(filepath.Join(dir, "dst")) {
		t.Error("the copy was made")
	}

	eachHalf(t, func(t *testing.T, sb *sandbox) {
		copyMoves(t, true)
		sb.moduleFile("p", "g", "p")
		must(t, sb.activate("p"))
		p := filepath.Join(sb.host, "g")
		must(t, os.Remove(p))
		must(t, os.WriteFile(p, []byte("edited"), 0o600))
		setXattr(t, p)

		must(t, sb.deactivate("p", true))
		if got := sb.read("g.arcus-foreign"); got != "edited" {
			t.Errorf("aside = %q", got)
		}
		if len(sb.warns) != 1 || !strings.Contains(sb.warns[0], "stays here") {
			t.Errorf("warning = %v", sb.warns)
		}
	})
}

func TestStoreDirectoriesArePrivate(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("d/f", "ORIGINAL")
		sb.moduleFile("p", "d/f", "p")
		must(t, sb.activate("p"))
		for _, rel := range []string{"backups", "backups/orig", "backups/orig/etc/d"} {
			info, err := os.Stat(filepath.Join(sb.s.StateDir, rel))
			must(t, err)
			if info.Mode().Perm() != 0o700 {
				t.Errorf("%s is %v, want 0700", rel, info.Mode().Perm())
			}
		}
	})
}

// A file -f moved into foreign/ sits where a later edit's directory would
// go. The edit stays next to the host instead of failing every later -f.
func TestForeignFileWhereTheStoreNeedsADirectory(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		edit := func(rel, content string) {
			p := filepath.Join(sb.host, rel)
			must(t, os.Remove(p))
			must(t, os.WriteFile(p, []byte(content), 0o644))
		}
		sb.moduleFile("f", "d/x", "f")
		must(t, sb.activate("f"))
		edit("d/x", "edited x")
		must(t, sb.deactivate("f", true))
		if sb.stored("foreign/etc/d/x") != "edited x" {
			t.Fatalf("setup: foreign/etc/d/x = %q", sb.stored("foreign/etc/d/x"))
		}

		sb.moduleFile("g", "d/x/y", "g")
		must(t, sb.activate("g"))
		edit("d/x/y", "edited y")
		sb.warns = nil
		must(t, sb.deactivate("g", true))
		if got := sb.read("d/x/y.arcus-foreign"); got != "edited y" {
			t.Errorf("aside = %q", got)
		}
		if len(sb.warns) != 1 || !strings.Contains(sb.warns[0], "stays here") {
			t.Errorf("warning = %v", sb.warns)
		}
		sb.assertNoLedgers()
	})
}

// A symlink in the store is never followed: the edit would land wherever it
// points.
func TestSymlinkInTheStoreIsNotFollowed(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		elsewhere := filepath.Join(sb.root, "elsewhere")
		must(t, os.Mkdir(elsewhere, 0o755))
		must(t, os.MkdirAll(filepath.Join(sb.s.StateDir, "foreign", "etc"), 0o700))
		must(t, os.Symlink(elsewhere, filepath.Join(sb.s.StateDir, "foreign", "etc", "d")))

		sb.moduleFile("g", "d/y", "g")
		must(t, sb.activate("g"))
		p := filepath.Join(sb.host, "d/y")
		must(t, os.Remove(p))
		must(t, os.WriteFile(p, []byte("edited"), 0o644))
		must(t, sb.deactivate("g", true))
		if entries, _ := os.ReadDir(elsewhere); len(entries) != 0 {
			t.Errorf("moved through the symlink: %v", entries)
		}
		if got := sb.read("d/y.arcus-foreign"); got != "edited" {
			t.Errorf("aside = %q", got)
		}
	})
}

// A stray file in backups/ (left by a crash) where a backup's directory
// would go: the backup is kept next to the host, and restores from there.
func TestBackupBesideTheHostWhenTheStoreIsBlocked(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		stray := filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "d")
		must(t, os.MkdirAll(filepath.Dir(stray), 0o700))
		must(t, os.WriteFile(stray, []byte("left by a crash"), 0o600))
		sb.hostFile("d/x", "ORIGINAL")
		sb.moduleFile("p", "d/x", "p")
		before := sb.snapshot()

		must(t, sb.activate("p"))
		if got := sb.read("d/x.orig"); got != "ORIGINAL" {
			t.Errorf("backup = %q", got)
		}
		must(t, sb.deactivate("p", false))
		assertSame(t, before, sb.snapshot())
		if got := sb.stored("backups/orig/etc/d"); got != "left by a crash" {
			t.Errorf("stray = %q", got)
		}
	})
}

// A backup already in the store for a makes the next backup of a "a.1",
// the path a host file named a.1 mirrors to. A plan backing up both must
// give them different paths, or the second move overwrites the first
// original.
func TestBackupPathsInOnePlanDoNotCollide(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		stray := filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "a")
		must(t, os.MkdirAll(filepath.Dir(stray), 0o700))
		must(t, os.WriteFile(stray, []byte("left by a crash"), 0o600))
		sb.hostFile("a", "A ORIGINAL")
		sb.hostFile("a.1", "A.1 ORIGINAL")
		sb.moduleFile("p", "a", "p")
		sb.moduleFile("p", "a.1", "p")
		before := sb.snapshot()

		must(t, sb.activate("p"))
		l, err := sb.s.LoadLedger("p")
		must(t, err)
		if l.Entries[0].Backup == l.Entries[1].Backup {
			t.Fatalf("both backups go to %s", l.Entries[0].Backup)
		}
		must(t, sb.deactivate("p", false))
		assertSame(t, before, sb.snapshot())
		if got := sb.stored("backups/orig/etc/a"); got != "left by a crash" {
			t.Errorf("stray = %q", got)
		}
	})
}

// With a backup of a already in the store, a's next backup takes the name
// a.1, the directory a host file a.1/b mirrors into. That backup stays
// beside the host, or activation would fail creating a.1/ over a file.
func TestBackupPathsInOnePlanDoNotNeedAReservedFileAsADirectory(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		stray := filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "a")
		must(t, os.MkdirAll(filepath.Dir(stray), 0o700))
		must(t, os.WriteFile(stray, []byte("left by a crash"), 0o600))
		sb.hostFile("a", "A ORIGINAL")
		sb.hostFile("a.1/b", "B ORIGINAL")
		sb.moduleFile("p", "a", "p")
		sb.moduleFile("p", "a.1/b", "p")
		before := sb.snapshot()

		must(t, sb.activate("p"))
		if got := sb.read("a.1/b.orig"); got != "B ORIGINAL" {
			t.Errorf("a.1/b's backup beside the host = %q", got)
		}
		must(t, sb.deactivate("p", false))
		assertSame(t, before, sb.snapshot())
	})
}

// When a.1/b's backup has to stay beside the host, its name a.1/b.orig may
// be a path the same plan deploys; the backup takes the next free name
// instead, or activation finds a.1/b.orig occupied and aborts.
func TestBackupBesideTheHostDoesNotTakeAPlannedPath(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		stray := filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "a")
		must(t, os.MkdirAll(filepath.Dir(stray), 0o700))
		must(t, os.WriteFile(stray, []byte("left by a crash"), 0o600))
		sb.hostFile("a", "A ORIGINAL")
		sb.hostFile("a.1/b", "B ORIGINAL")
		sb.moduleFile("p", "a", "p")
		sb.moduleFile("p", "a.1/b", "p")
		sb.moduleFile("p", "a.1/b.orig", "p")
		sb.moduleFile("p", "a.1/b.orig.1/c", "p")
		before := sb.snapshot()

		must(t, sb.activate("p"))
		if got := sb.read("a.1/b.orig.2"); got != "B ORIGINAL" {
			t.Errorf("a.1/b's backup beside the host = %q", got)
		}
		must(t, sb.deactivate("p", false))
		assertSame(t, before, sb.snapshot())
	})
}

// A name a plan reserves as a backup's directory is not chosen for a file,
// and a backup below a name chosen for a file is blocked.
func TestBackupNamesSkipDirectoriesAndBlockBelowFiles(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "a"), nil, 0o600))
	reserved := map[string]bool{filepath.Join(dir, "a.1", "b"): true, filepath.Join(dir, "a.1"): true}
	got, err := uniquePath(filepath.Join(dir, "a"), reserved)
	must(t, err)
	if got != filepath.Join(dir, "a.2") {
		t.Errorf("uniquePath = %s, want a.2: a.1 is a directory of the plan", got)
	}
	files := map[string]bool{filepath.Join(dir, "a.2"): true}
	if !dirIsFile(filepath.Join(dir, "a.2", "c"), files) || dirIsFile(filepath.Join(dir, "a.1", "c"), files) {
		t.Error("dirIsFile does not follow the chosen files")
	}
}

// A copy across filesystems that appeared before fsyncing its directory
// failed keeps the ledger's mark, so recovery drops the duplicate instead of
// taking it for the user's edit: activation rolls back, and teardown
// converges when run again.
func TestFailedSyncAfterACopyKeepsTheMark(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		copyMoves(t, true)
		sb.hostFile("f", "ORIGINAL")
		sb.moduleFile("p", "f", "p")
		before := sb.snapshot()
		failOnce := func() {
			syncCopyDir = func(string) error {
				syncCopyDir = syncDir
				return errors.New("injected fsync failure")
			}
		}
		t.Cleanup(func() { syncCopyDir = syncDir })

		failOnce()
		if err := sb.activate("p"); err == nil || !strings.Contains(err.Error(), "injected") || strings.Contains(err.Error(), "rollback incomplete") {
			t.Fatalf("activate = %v", err)
		}
		assertSame(t, before, sb.snapshot())
		sb.assertNoLedgers()

		must(t, sb.activate("p"))
		failOnce()
		if err := sb.deactivate("p", false); err == nil || !strings.Contains(err.Error(), "injected") {
			t.Fatalf("deactivate = %v", err)
		}
		if l, _ := sb.s.LoadLedger("p"); l == nil || !l.Entries[0].Copying {
			t.Fatalf("the mark was cleared: %+v", l)
		}
		must(t, sb.deactivate("p", false))
		assertSame(t, before, sb.snapshot())
		sb.assertNoLedgers()
		if dangling, _ := sb.s.DanglingBackups(); len(dangling) != 0 {
			t.Errorf("dangling after convergence: %v", dangling)
		}
	})
}

// A restore whose directory fsync failed leaves the host's copy published
// but perhaps not durable, so teardown drops the duplicate backup only once
// the host's directory is synced: never if that sync fails too.
func TestDuplicateBackupStaysUntilTheHostIsSynced(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		copyMoves(t, true)
		sb.hostFile("f", "ORIGINAL")
		sb.moduleFile("p", "f", "p")
		before := sb.snapshot()
		var synced []string
		failOnce := func() {
			syncCopyDir = func(path string) error {
				synced = append(synced, path)
				syncCopyDir = syncDir
				return errors.New("injected fsync failure")
			}
		}
		t.Cleanup(func() { syncCopyDir = syncDir })

		must(t, sb.activate("p"))
		l, err := sb.s.LoadLedger("p")
		must(t, err)
		host, backup := l.Entries[0].Host, l.Entries[0].Backup
		failOnce()
		if err := sb.deactivate("p", false); err == nil || !strings.Contains(err.Error(), "injected") {
			t.Fatalf("deactivate = %v", err)
		}
		failOnce()
		if err := sb.deactivate("p", false); err == nil || !strings.Contains(err.Error(), "injected") {
			t.Fatalf("deactivate with the host unsynced = %v", err)
		}
		if want := []string{host, host}; !slices.Equal(synced, want) {
			t.Errorf("synced %v, want %v", synced, want)
		}
		if got, err := os.ReadFile(backup); err != nil || string(got) != "ORIGINAL" {
			t.Fatalf("the backup went before the host was durable: %q, %v", got, err)
		}
		must(t, sb.deactivate("p", false))
		assertSame(t, before, sb.snapshot())
		sb.assertNoLedgers()
		if exists(backup) {
			t.Errorf("the duplicate backup %s stayed", backup)
		}
	})
}

// An original that can't be read can't be copied into a store on another
// filesystem; it is kept beside the host instead of failing the activation.
func TestUnreadableOriginalIsBackedUpBesideTheHost(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any file")
	}
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		copyMoves(t, true)
		must(t, os.Chmod(sb.hostFile("g", "ORIGINAL"), 0))
		sb.moduleFile("p", "g", "p")
		before := sb.snapshot()

		must(t, sb.activate("p"))
		l, err := sb.s.LoadLedger("p")
		must(t, err)
		if want := filepath.Join(sb.host, "g.orig"); l.Entries[0].Backup != want {
			t.Errorf("backup = %q, want %q", l.Entries[0].Backup, want)
		}
		must(t, sb.deactivate("p", false))
		assertSame(t, before, sb.snapshot())
	})
}

// A move never replaces what is at its destination, whether it renames or
// copies.
func TestMoveDurableRefusesAnOccupiedDestination(t *testing.T) {
	for _, exdev := range []bool{false, true} {
		copyMoves(t, exdev)
		dir := t.TempDir()
		must(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
		from, to := filepath.Join(dir, "from"), filepath.Join(dir, "sub", "to")
		must(t, os.WriteFile(from, []byte("from"), 0o644))
		must(t, os.WriteFile(to, []byte("to"), 0o644))
		var marks []bool
		journal := func(copying bool) error { marks = append(marks, copying); return nil }
		if err := moveDurable(from, to, journal); !errors.Is(err, os.ErrExist) {
			t.Errorf("exdev=%v: moveDurable = %v, want ErrExist", exdev, err)
		}
		if got, _ := os.ReadFile(to); string(got) != "to" || !exists(from) {
			t.Errorf("exdev=%v: to = %q, from exists = %v", exdev, got, exists(from))
		}
		if exdev && !slices.Equal(marks, []bool{true, false}) {
			t.Errorf("journal = %v, want the mark set and cleared: no copy of ours appeared", marks)
		}
		if entries, _ := os.ReadDir(filepath.Join(dir, "sub")); len(entries) != 1 {
			t.Errorf("exdev=%v: sub/ holds %v, want only to", exdev, entries)
		}
	}
}

// A copy only ever appears where nothing is: one that turns up while the
// copy is written is kept, and the copy's temp file goes.
func TestCopyDurableNeverReplaces(t *testing.T) {
	dir := t.TempDir()
	from, to := filepath.Join(dir, "from"), filepath.Join(dir, "to")
	must(t, os.WriteFile(from, []byte("from"), 0o644))
	must(t, os.WriteFile(to, []byte("appeared"), 0o644))
	if copied, err := copyDurable(from, to); !errors.Is(err, os.ErrExist) || copied != nil {
		t.Errorf("copyDurable = %v, %v; want ErrExist and no copy", copied, err)
	}
	if got, _ := os.ReadFile(to); string(got) != "appeared" {
		t.Errorf("to = %q", got)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("files = %v, want only from and to", entries)
	}
}

// A retag copies the backup to its new name across filesystems and links it
// on one. An edit of the backup during the copy or while the ledger is
// saved, or a replacement of a link while the ledger is saved (an editor's
// atomic save), stays at the old name, which the ledger keeps naming: a
// retry retags the edit, and teardown then refuses to remove it.
func TestRetagKeepsABackupEditedDuringTheRetag(t *testing.T) {
	for _, during := range []string{"copy", "ledger save", "ledger save, linked"} {
		t.Run(during, func(t *testing.T) {
			sb := newSandbox(t, halves[1])
			sb.moduleFile("a", "f", "A")
			sb.moduleFile("b", "f", "B")
			must(t, sb.activate("a"))
			must(t, sb.activate("b"))
			lb, err := sb.s.LoadLedger("b")
			must(t, err)
			old := lb.Entries[0].Backup
			linked := during == "ledger save, linked"
			copyMoves(t, !linked)
			edit := func() { must(t, os.WriteFile(old, []byte("EDITED"), 0o644)) }
			if linked {
				edit = func() {
					must(t, os.WriteFile(old+".tmp", []byte("EDITED"), 0o644))
					must(t, os.Rename(old+".tmp", old))
				}
			}
			if during == "copy" {
				syncCopyDir = func(path string) error { edit(); return syncDir(path) }
				t.Cleanup(func() { syncCopyDir = syncDir })
			} else {
				sb.s.saveHook = func(module string) error {
					if module == "b" {
						sb.s.saveHook = nil
						edit()
					}
					return nil
				}
			}

			rename := func() error {
				return sb.s.Rename("a", "c", sb.s.Dirs["a"], filepath.Join(sb.profDir, "c"), sb.stack)
			}
			if err := rename(); !errors.Is(err, errChangedDuringMove) {
				t.Fatalf("Rename = %v, want errChangedDuringMove", err)
			}
			syncCopyDir = syncDir
			if data, err := os.ReadFile(old); err != nil || string(data) != "EDITED" {
				t.Errorf("the edited backup: %q, %v", data, err)
			}
			if lb, err = sb.s.LoadLedger("b"); err != nil || lb.Entries[0].Backup != old {
				t.Fatalf("b records %v (%v), want the edited %s", lb.Entries[0].Backup, err, old)
			}
			must(t, rename())
			sb.stack[0] = "c"
			if err := sb.deactivate("c", false); !errors.Is(err, ErrForeign) {
				t.Errorf("deactivate c = %v, want ErrForeign", err)
			}
		})
	}
}

// An edit saved to the source after it was copied, before it is removed,
// fails the move and keeps both: the source with the edit, the copy without.
func TestMoveKeepsASourceEditedDuringTheCopy(t *testing.T) {
	copyMoves(t, true)
	dir := t.TempDir()
	must(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
	from, to := filepath.Join(dir, "from"), filepath.Join(dir, "sub", "to")
	must(t, os.WriteFile(from, []byte("old"), 0o644))
	afterCopy = func() { must(t, os.WriteFile(from, []byte("edited"), 0o644)) }
	t.Cleanup(func() { afterCopy = nil })

	if err := moveDurable(from, to, nil); !errors.Is(err, errChangedDuringMove) {
		t.Fatalf("moveDurable = %v, want errChangedDuringMove", err)
	}
	if got, err := os.ReadFile(from); err != nil || string(got) != "edited" {
		t.Errorf("from = %q, %v; want the edit kept", got, err)
	}
	if got, _ := os.ReadFile(to); string(got) != "old" {
		t.Errorf("to = %q", got)
	}
}

// An original edited while activation copies it across filesystems keeps
// the edit and the copy, even an edit with the deployment's content: the
// rollback leaves both, since nothing was deployed, and finishes, so the
// module can be turned on again.
func TestOriginalEditedDuringActivationIsKept(t *testing.T) {
	for _, edit := range []string{"EDITED", "p"} {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			copyMoves(t, true)
			host := sb.hostFile("f", "ORIGINAL")
			sb.moduleFile("p", "f", "p")
			afterCopy = func() { must(t, os.WriteFile(host, []byte(edit), 0o644)) }
			t.Cleanup(func() { afterCopy = nil })

			if err := sb.activate("p"); !errors.Is(err, errChangedDuringMove) || strings.Contains(err.Error(), "rollback") {
				t.Fatalf("activate = %v, want errChangedDuringMove and a complete rollback", err)
			}
			if got := sb.read("f"); got != edit {
				t.Errorf("f = %q, want the edit %q kept", got, edit)
			}
			if got := sb.stored("backups/orig/etc/f"); got != "ORIGINAL" {
				t.Errorf("backup = %q, want the original kept", got)
			}
			afterCopy = nil
			must(t, sb.activate("p"))
		})
	}
}

// A restore that recreated the directory its backup goes into, and failed
// to make that directory's entry durable, is retried. The directory exists
// by then, and the retry still syncs its entry before the backup goes.
func TestRestoreRetrySyncsTheRecreatedDirectory(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foo/rc", "original")
		sb.moduleFile("p", "foo/rc", "from p")
		must(t, sb.activate("p"))
		backup := filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "foo", "rc")
		foo := filepath.Join(sb.host, "foo")
		must(t, os.RemoveAll(foo))
		t.Cleanup(func() { syncParent = syncDir })
		syncParent = func(path string) error {
			if path == foo {
				return errors.New("injected fsync failure")
			}
			return syncDir(path)
		}
		if err := sb.deactivate("p", false); err == nil || !strings.Contains(err.Error(), "injected") {
			t.Fatalf("deactivate = %v", err)
		}
		if !exists(backup) {
			t.Fatal("the backup went though its directory was never synced")
		}

		syncedFirst := false
		syncParent = func(path string) error {
			if path == foo {
				syncedFirst = exists(backup)
			}
			return syncDir(path)
		}
		must(t, sb.deactivate("p", false))
		if !syncedFirst {
			t.Error("the retry removed the backup without syncing the recreated directory's entry")
		}
		if got := sb.read("foo/rc"); got != "original" {
			t.Errorf("foo/rc = %q", got)
		}
	})
}

// A move into a state directory whose ancestors are new, as
// ~/.local/state on a new system, makes the directory that names the
// topmost new one durable too.
func TestBackupSyncsANewStateDirectoryAncestor(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		newDir := filepath.Join(sb.root, "new-state-home")
		sb.s.StateDir = filepath.Join(newDir, "arcus")
		sb.hostFile("f", "original")
		sb.moduleFile("p", "f", "new")
		synced := false
		syncParent = func(path string) error {
			synced = synced || path == newDir
			return syncDir(path)
		}
		t.Cleanup(func() { syncParent = syncDir })

		must(t, sb.activate("p"))
		if !synced {
			t.Fatalf("the original moved into the store without syncing the directory that names the new %q", newDir)
		}
	})
}

// An original with the deployment's content, interrupted while it is
// copied into the store, is the host file that stays: the rollback drops
// the duplicate copy instead of replacing the original, which would break
// its hard links.
func TestInterruptedCopyOfAnOriginalLikeTheDeploymentKeepsIt(t *testing.T) {
	sb := newSandbox(t, halves[1])
	copyMoves(t, true)
	host := sb.hostFile("f", "SAME")
	link := filepath.Join(sb.host, "f-link")
	must(t, os.Link(host, link))
	sb.moduleFile("p", "f", "SAME")
	before := inode(t, host)
	syncCopyDir = func(string) error {
		syncCopyDir = syncDir
		return errors.New("injected fsync failure")
	}
	t.Cleanup(func() { syncCopyDir = syncDir })

	if err := sb.activate("p"); err == nil || strings.Contains(err.Error(), "rollback incomplete") {
		t.Fatalf("activate = %v", err)
	}
	if got := inode(t, host); got != before || inode(t, link) != before {
		t.Errorf("f is inode %d, f-link %d; want both still %d", got, inode(t, link), before)
	}
	if sb.read("f") != "SAME" {
		t.Errorf("f = %q", sb.read("f"))
	}
	sb.assertNoLedgers()
	if dangling, _ := sb.s.DanglingBackups(); len(dangling) != 0 {
		t.Errorf("dangling = %v", dangling)
	}
}

// Under a bind mount a rename fails with EXDEV though both paths report the
// same device, so a move copies there too. The journalled copy lets a crash
// between the copy and the removal of its source converge, in activation
// (rolled back) and in teardown (re-run).
func TestInterruptedCopyUnderABindMountConverges(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		copyMoves(t, true)
		sb.hostFile("f", "ORIGINAL")
		sb.moduleFile("p", "f", "p")
		before := sb.snapshot()
		crashAfterCopy := func(op func() error) {
			t.Helper()
			afterCopy = func() { panic(crash{}) }
			defer func() {
				afterCopy = nil
				if _, ok := recover().(crash); !ok {
					t.Fatal("the move did not copy")
				}
			}()
			_ = op()
		}

		crashAfterCopy(func() error { return sb.s.Activate(context.Background(), "p", sb.stack) })
		l, err := sb.s.LoadLedger("p")
		must(t, err)
		host, backup := l.Entries[0].Host, l.Entries[0].Backup
		hi, err := os.Stat(host)
		must(t, err)
		bi, err := os.Stat(backup)
		must(t, err)
		if hi.Sys().(*syscall.Stat_t).Dev != bi.Sys().(*syscall.Stat_t).Dev {
			t.Fatal("the sandbox spans two devices")
		}
		must(t, sb.s.Rollback("p"))
		assertSame(t, before, sb.snapshot())
		sb.assertNoLedgers()

		must(t, sb.activate("p"))
		crashAfterCopy(func() error { return sb.deactivate("p", false) })
		must(t, sb.deactivate("p", false))
		assertSame(t, before, sb.snapshot())
		sb.assertNoLedgers()
		if dangling, _ := sb.s.DanglingBackups(); len(dangling) != 0 {
			t.Errorf("dangling after convergence: %v", dangling)
		}
	})
}

// A labelled original can't be copied into a store on another filesystem;
// it is kept beside the host instead of failing the activation.
func TestUncopyableOriginalIsBackedUpBesideTheHost(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		copyMoves(t, true)
		setXattr(t, sb.hostFile("g", "ORIGINAL"))
		sb.moduleFile("p", "g", "p")
		before := sb.snapshot()

		must(t, sb.activate("p"))
		l, err := sb.s.LoadLedger("p")
		must(t, err)
		if want := filepath.Join(sb.host, "g.orig"); l.Entries[0].Backup != want || sb.read("g.orig") != "ORIGINAL" {
			t.Errorf("backup = %q, want %q", l.Entries[0].Backup, want)
		}
		must(t, sb.deactivate("p", false))
		assertSame(t, before, sb.snapshot())
		if n, err := syscall.Listxattr(filepath.Join(sb.host, "g"), nil); err != nil || n == 0 {
			t.Errorf("the restored original lost its attributes: %d, %v", n, err)
		}
	})
}

// A backup that can't be restored (it gained a label, and the store is now
// on another filesystem) is found before the deployment is removed, and the
// removal is refused with nothing changed.
func TestUnrestorableBackupIsRefusedBeforeTeardown(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("g", "ORIGINAL")
		sb.moduleFile("p", "g", "p")
		must(t, sb.activate("p"))
		setXattr(t, filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "g"))
		copyMoves(t, true)
		deployed := sb.snapshot()

		err := sb.deactivate("p", false)
		if err == nil || !strings.Contains(err.Error(), "extended attributes") || !strings.Contains(err.Error(), "nothing was changed") {
			t.Fatalf("deactivate = %v", err)
		}
		assertSame(t, deployed, sb.snapshot())
		if l, _ := sb.s.LoadLedger("p"); l == nil || l.Status != StatusActive || len(l.Entries) != 1 {
			t.Errorf("ledger = %+v", l)
		}
		if sb.stored("backups/orig/etc/g") != "ORIGINAL" {
			t.Error("the backup left the store")
		}
	})
}

// The probe tells mounts apart without moving anything: /proc is always
// another mount.
func TestCrossMount(t *testing.T) {
	dir := t.TempDir()
	must(t, os.Mkdir(filepath.Join(dir, "sub"), 0o755))
	if cross, err := crossMount(dir, filepath.Join(dir, "sub")); err != nil || cross {
		t.Errorf("one mount reported as two (%v)", err)
	}
	if cross, err := crossMount(dir, "/proc"); err != nil || !cross {
		t.Errorf("/proc reported as the same mount (%v)", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("the probe left files: %v", entries)
	}
}

// Mounts are told apart by looking the directories up, which needs no
// access to them: a rename probe out of a directory this process can't
// search fails with EACCES before the kernel compares mounts.
func TestCrossMountOfAnUnsearchableDirectory(t *testing.T) {
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	must(t, os.Mkdir(locked, 0))
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if cross, err := crossMount(locked, "/proc"); err != nil || !cross {
		t.Errorf("crossMount(locked, /proc) = %v, %v; want another mount", cross, err)
	}
	if cross, err := crossMount(locked, dir); err != nil || cross {
		t.Errorf("crossMount(locked, its parent) = %v, %v; want the same mount", cross, err)
	}
}

// A copy keeps setuid, setgid and the sticky bit, so a file that lacks one
// its backup has is not the backup's duplicate.
func TestIdenticalComparesSpecialModeBits(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	must(t, os.WriteFile(a, []byte("same"), 0o755))
	must(t, os.WriteFile(b, []byte("same"), 0o755))
	if same, err := identical(a, b); err != nil || !same {
		t.Fatalf("identical before chmod = %v, %v", same, err)
	}
	must(t, os.Chmod(b, 0o755|os.ModeSetuid))
	if same, err := identical(a, b); err != nil || same {
		t.Errorf("identical with setuid on one side = %v, %v; want different", same, err)
	}
}

// writeOldLedger writes module's ledger as arcus 0.10 with the backup store
// wrote it, and puts each entry's deployment in place: at the host, or at
// the backup the entry above records for it (loc). backups maps a host path
// to the backup its entry records.
func (sb *sandbox) writeOldLedger(module string, srcs, locs, backups map[string]string) {
	sb.t.Helper()
	var entries []string
	for _, host := range slices.Sorted(maps.Keys(srcs)) {
		src, loc := srcs[host], locs[host]
		fields := fmt.Sprintf(`"host": %q, "src": %q`, host, src)
		must(sb.t, os.MkdirAll(filepath.Dir(loc), 0o700))
		if sb.s.Copy {
			data, err := os.ReadFile(src)
			must(sb.t, err)
			fields += fmt.Sprintf(`, "kind": "copy", "sha256": %q, "mode": "0644", "uid": %d, "gid": %d`, hashBytes(data), os.Geteuid(), os.Getegid())
			must(sb.t, os.WriteFile(loc, data, 0o644))
		} else {
			fields += `, "kind": "link"`
			must(sb.t, os.Symlink(src, loc))
		}
		if b := backups[host]; b != "" {
			fields += fmt.Sprintf(`, "backup": %q`, b)
		}
		entries = append(entries, "{"+fields+"}")
	}
	ledger := fmt.Sprintf(`{"version": 1, "module": %q, "status": "active", "entries": [%s]}`, module, strings.Join(entries, ", "))
	must(sb.t, os.MkdirAll(sb.s.ledgerDir(), 0o755))
	must(sb.t, os.WriteFile(sb.s.ledgerPath(module), []byte(ledger), 0o644))
}

// Ledgers written by the fork's 0.10 releases record backups in the store,
// some with a collision suffix no re-derivation would pick, and ledgers
// older still name sidecars beside the host. Both load as they are, and
// each backup is audited, counted as referenced and restored by its exact
// recorded path.
func TestOldStoreLedgersTearDownByTheirRecordedPaths(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		f := sb.hostFile("f", "F ORIGINAL")
		g := sb.hostFile("d/g", "G ORIGINAL")
		before := sb.snapshot()
		aF, aG := sb.moduleFile("a", "f", "a f"), sb.moduleFile("a", "d/g", "a g")
		bF := sb.moduleFile("b", "f", "b f")

		// The host's files leave as backups; a stray sits where a backup
		// of f would be named today.
		store := func(rel string) string { return filepath.Join(sb.s.StateDir, "backups", rel) }
		origF, aBackupF, origG := store("orig/etc/f.1"), store("a/etc/f"), g+".orig"
		must(t, os.MkdirAll(filepath.Dir(origF), 0o700))
		must(t, os.Rename(f, origF))
		must(t, os.Rename(g, origG))
		stray := store("orig/etc/f")
		must(t, os.WriteFile(stray, []byte("left by a crash"), 0o600))

		sb.writeOldLedger("a",
			map[string]string{f: aF, g: aG},
			map[string]string{f: aBackupF, g: g},
			map[string]string{f: origF, g: origG})
		sb.writeOldLedger("b",
			map[string]string{f: bF},
			map[string]string{f: f},
			map[string]string{f: aBackupF})
		sb.stack = []string{"a", "b"}

		for _, m := range sb.stack {
			findings, err := sb.s.Audit(m, sb.stack)
			must(t, err)
			if len(findings) != 0 {
				t.Errorf("audit %s: %v", m, findings)
			}
		}
		if dangling, err := sb.s.DanglingBackups(); err != nil || !slices.Equal(dangling, []string{stray}) {
			t.Errorf("dangling = %v (%v), want only %s", dangling, err, stray)
		}

		must(t, sb.deactivate("a", false))
		lb, err := sb.s.LoadLedger("b")
		must(t, err)
		if lb.Entries[0].Backup != origF {
			t.Errorf("b was spliced onto %s, want %s", lb.Entries[0].Backup, origF)
		}
		must(t, sb.deactivate("b", false))
		assertSame(t, before, sb.snapshot())
		sb.assertNoLedgers()
		if got := sb.stored("backups/orig/etc/f"); got != "left by a crash" {
			t.Errorf("the stray was touched: %q", got)
		}
		if dangling, err := sb.s.DanglingBackups(); err != nil || !slices.Equal(dangling, []string{stray}) {
			t.Errorf("dangling after teardown = %v (%v), want only %s", dangling, err, stray)
		}
	})
}

// The user replaced a directory the deployment was in with a file. The
// backup in the store can't come back there, so teardown refuses, -f or
// not, before changing anything, and keeps the ledger entry that records
// the backup. Once the user moves the file, turning off restores it.
func TestBackupBlockedByAFileRefusesTeardown(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foo/rc", "original")
		sb.moduleFile("p", "foo/rc", "from p")
		must(t, sb.activate("p"))
		must(t, os.RemoveAll(filepath.Join(sb.host, "foo")))
		foo := sb.hostFile("foo", "now a file")
		blocked := sb.snapshot()

		for _, force := range []bool{false, true} {
			err := sb.deactivate("p", force)
			if err == nil || !strings.Contains(err.Error(), foo+" is no longer a directory") || !strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("deactivate(force=%v) = %v", force, err)
			}
		}
		assertSame(t, blocked, sb.snapshot())
		sb.wantEntries("p", 1)
		if got := sb.stored("backups/orig/etc/foo/rc"); got != "original" {
			t.Errorf("backup = %q", got)
		}
		if dangling, err := sb.s.DanglingBackups(); err != nil || len(dangling) != 0 {
			t.Errorf("dangling = %v (%v)", dangling, err)
		}

		must(t, os.Rename(foo, filepath.Join(sb.root, "moved")))
		must(t, sb.deactivate("p", false))
		sb.assertNoLedgers()
		if got := sb.read("foo/rc"); got != "original" {
			t.Errorf("foo/rc = %q, want the original restored", got)
		}
	})
}

// A backup a ledger records stays reserved as a file while it is missing
// from disk: no later backup goes below it, where turning the first layer
// off would restore a directory holding the later backup.
func TestMissingRecordedBackupIsNotTakenAsADirectory(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		stray := filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "foo")
		must(t, os.MkdirAll(filepath.Dir(stray), 0o700))
		must(t, os.WriteFile(stray, []byte("stray"), 0o600))
		sb.hostFile("foo", "A original")
		sb.moduleFile("a", "foo", "from a")
		must(t, sb.activate("a"))
		la, err := sb.s.LoadLedger("a")
		must(t, err)
		recorded := la.Entries[0].Backup
		if recorded != stray+".1" {
			t.Fatalf("a's backup = %s, want %s.1", recorded, stray)
		}
		must(t, os.Remove(recorded))

		sb.hostFile("foo.1/rc", "B original")
		sb.moduleFile("b", "foo.1/rc", "from b")
		must(t, sb.activate("b"))
		lb, err := sb.s.LoadLedger("b")
		must(t, err)
		if isWithin(lb.Entries[0].Backup, recorded) {
			t.Fatalf("b's backup %s lies below a's recorded backup %s", lb.Entries[0].Backup, recorded)
		}

		must(t, sb.deactivate("a", false))
		must(t, sb.deactivate("b", false))
		if got := sb.read("foo.1/rc"); got != "B original" {
			t.Errorf("foo.1/rc = %q", got)
		}
		if info, err := os.Lstat(filepath.Join(sb.host, "foo")); err == nil && info.IsDir() {
			t.Error("a's host path became a directory")
		}
	})
}

// A directory where a ledger records a backup is not one arcus made, and
// teardown refuses to move it, with whatever it holds, to the host.
func TestDirectoryAtABackupPathIsNotRestored(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("foo", "original")
		sb.moduleFile("p", "foo", "from p")
		must(t, sb.activate("p"))
		backup := filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "foo")
		must(t, os.Remove(backup))
		must(t, os.MkdirAll(backup, 0o700))
		must(t, os.WriteFile(filepath.Join(backup, "rc"), []byte("someone's"), 0o600))
		deployed := sb.snapshot()

		err := sb.deactivate("p", false)
		if err == nil || !strings.Contains(err.Error(), "is a directory") || !strings.Contains(err.Error(), "nothing was changed") {
			t.Fatalf("deactivate = %v", err)
		}
		assertSame(t, deployed, sb.snapshot())
		sb.wantEntries("p", 1)
		if err := sb.s.Rollback("p"); err == nil || !strings.Contains(err.Error(), "is a directory") {
			t.Fatalf("rollback = %v", err)
		}
		if got := sb.stored("backups/orig/etc/foo/rc"); got != "someone's" {
			t.Errorf("rc = %q", got)
		}
	})
}

// linkStoreDir replaces the store directory rel (below the state directory)
// with a symlink to a victim directory holding a file named name, and
// returns a snapshot of the victim.
func (sb *sandbox) linkStoreDir(rel, name string) (victim string, before map[string]string) {
	sb.t.Helper()
	victim = filepath.Join(sb.root, "victim")
	must(sb.t, os.MkdirAll(victim, 0o755))
	must(sb.t, os.WriteFile(filepath.Join(victim, name), []byte("victim"), 0o644))
	dir := filepath.Join(sb.s.StateDir, rel)
	must(sb.t, os.Rename(dir, dir+".real"))
	must(sb.t, os.Symlink(victim, dir))
	return victim, sb.snapDir(victim)
}

// A directory in the store that became a symlink is refused like a
// symlinked host directory: teardown, rollback, splicing and renaming
// never read, move or remove a backup through it.
func TestNothingIsDoneThroughASymlinkedStoreDirectory(t *testing.T) {
	t.Run("restore and rollback", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.hostFile("foo", "original")
			sb.moduleFile("p", "foo", "from p")
			must(t, sb.activate("p"))
			victim, before := sb.linkStoreDir("backups/orig/etc", "foo")
			deployed := sb.snapshot()

			wantSymlinkRefusal(t, sb.deactivate("p", true))
			wantSymlinkRefusal(t, sb.s.Rollback("p"))
			assertSame(t, deployed, sb.snapshot())
			assertSame(t, before, sb.snapDir(victim))
			sb.wantEntries("p", 1)
		})
	})
	t.Run("splice", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.hostFile("foo", "original")
			sb.moduleFile("a", "foo", "from a")
			sb.moduleFile("b", "foo", "from b")
			must(t, sb.activate("a"))
			must(t, sb.activate("b"))
			victim, before := sb.linkStoreDir("backups/a/etc", "foo")

			wantSymlinkRefusal(t, sb.deactivate("a", true))
			assertSame(t, before, sb.snapDir(victim))
			sb.wantEntries("a", 1)
		})
	})
	// The upper layer's backup is checked before anything reads it, so
	// nothing looks through the link even where it leads somewhere
	// unreadable, and the refusal names the link.
	t.Run("splice through a link to an unreadable directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory permissions")
		}
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.moduleFile("a", "foo", "from a")
			sb.moduleFile("b", "foo", "from b")
			must(t, sb.activate("a"))
			must(t, sb.activate("b"))
			victim, _ := sb.linkStoreDir("backups/a/etc", "foo")
			must(t, os.Chmod(victim, 0))
			t.Cleanup(func() { _ = os.Chmod(victim, 0o755) })

			wantSymlinkRefusal(t, sb.deactivate("a", false))
			findings, err := sb.s.Audit("a", sb.stack)
			must(t, err)
			if joined := strings.Join(findings, "\n"); !strings.Contains(joined, "is a symlink") {
				t.Errorf("Audit = %s, want the symlinked store directory", joined)
			}
			if !sb.s.Copy {
				wantSymlinkRefusal(t, sb.s.CheckRename("a", "c", sb.stack))
			}
		})
	})
	// A backup only root can look up, here the layer's own, doesn't keep
	// Audit from checking the upper layer's.
	t.Run("splice audited with the layer's own backup root-only", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory permissions")
		}
		sb := newSandbox(t, halves[1])
		sb.hostFile("foo", "original")
		sb.moduleFile("a", "foo", "from a")
		sb.moduleFile("b", "foo", "from b")
		must(t, sb.activate("a"))
		must(t, sb.activate("b"))
		sb.linkStoreDir("backups/a/etc", "foo")
		orig := filepath.Join(sb.s.StateDir, "backups", "orig")
		must(t, os.Chmod(orig, 0))
		t.Cleanup(func() { _ = os.Chmod(orig, 0o700) })

		findings, err := sb.s.Audit("a", sb.stack)
		must(t, err)
		if joined := strings.Join(findings, "\n"); !strings.Contains(joined, "is a symlink") {
			t.Errorf("Audit = %s, want the symlinked store directory", joined)
		}
	})
	t.Run("rename", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.moduleFile("a", "foo", "from a")
			sb.moduleFile("b", "foo", "from b")
			must(t, sb.activate("a"))
			must(t, sb.activate("b"))
			victim, before := sb.linkStoreDir("backups/a/etc", "foo")

			oldDir := sb.s.Dirs["a"]
			wantSymlinkRefusal(t, sb.s.Rename("a", "c", oldDir, filepath.Join(filepath.Dir(oldDir), "c"), sb.stack))
			assertSame(t, before, sb.snapDir(victim))
			if exists(filepath.Join(sb.s.StateDir, "backups", "c")) {
				t.Error("a backup was moved to backups/c")
			}
		})
	})
	t.Run("rename retried after a partial one", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("permission checks are bypassed as root")
		}
		// The first try retags b's backup, holding a's link, to
		// backups/c and fails to remove its old name; the retry relinks
		// a's link at the new name.
		sb := newSandbox(t, halves[0])
		sb.moduleFile("a", "sub/f", "from a")
		sb.moduleFile("b", "sub/f", "from b")
		must(t, sb.activate("a"))
		must(t, sb.activate("b"))
		oldSub := filepath.Join(sb.s.StateDir, "backups", "a", "etc", "sub")
		sb.s.saveHook = func(module string) error {
			if module == "b" {
				sb.s.saveHook = nil
				must(t, os.Chmod(oldSub, 0o500))
			}
			return nil
		}
		t.Cleanup(func() { _ = os.Chmod(oldSub, 0o700) })
		newDir := filepath.Join(sb.profDir, "c")
		if err := sb.s.Rename("a", "c", sb.s.Dirs["a"], newDir, sb.stack); err == nil {
			t.Fatal("setup: the first rename went through")
		}
		must(t, os.Chmod(oldSub, 0o700))
		// Through the link, a's link looks untouched.
		sub, victim := filepath.Join(sb.s.StateDir, "backups", "c", "etc", "sub"), filepath.Join(sb.root, "victim")
		must(t, os.Rename(sub, victim))
		must(t, os.Symlink(victim, sub))
		before := sb.snapDir(victim)

		wantSymlinkRefusal(t, sb.s.Rename("a", "c", sb.s.Dirs["a"], newDir, sb.stack))
		assertSame(t, before, sb.snapDir(victim))
	})
}

// A rename retags another layer's backups one at a time, and each keeps its
// old name until a ledger records the new one. A failed ledger write, on
// the first or a later backup, leaves every ledger naming a backup that
// exists: the layers still turn off and restore everything.
func TestFailedRetagKeepsEveryRecordedBackup(t *testing.T) {
	for failAt := 1; failAt <= 2; failAt++ {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.hostFile("f1", "F1")
			sb.hostFile("sub/f2", "F2")
			for _, m := range []string{"a", "b"} {
				sb.moduleFile(m, "f1", m+"1")
				sb.moduleFile(m, "sub/f2", m+"2")
				must(t, sb.activate(m))
			}
			before := sb.snapshot()
			saves := 0
			sb.s.saveHook = func(module string) error {
				if module == "b" {
					if saves++; saves == failAt {
						return errors.New("injected ledger write failure")
					}
				}
				return nil
			}
			oldDir := sb.s.Dirs["a"]
			if err := sb.s.Rename("a", "c", oldDir, filepath.Join(sb.profDir, "c"), sb.stack); err == nil || !strings.Contains(err.Error(), "injected") {
				t.Fatalf("failAt=%d: rename = %v", failAt, err)
			}
			sb.s.saveHook = nil

			lb, err := sb.s.LoadLedger("b")
			must(t, err)
			for _, e := range lb.Entries {
				if !exists(e.Backup) {
					t.Errorf("failAt=%d: b records %s, which is gone", failAt, e.Backup)
				}
			}
			assertSame(t, before, sb.snapshot())
			must(t, sb.deactivate("b", false))
			must(t, sb.deactivate("a", false))
			if sb.read("f1") != "F1" || sb.read("sub/f2") != "F2" {
				t.Errorf("failAt=%d: f1 = %q, sub/f2 = %q", failAt, sb.read("f1"), sb.read("sub/f2"))
			}
			sb.assertNoLedgers()
		})
	}
}

// CheckRename makes sure each retagged backup can reach its new name: in the
// store, or beside the host when a file in the state directory blocks the
// store. A directory there that can't be written, or a symlinked host
// directory on the way to the sidecar, is refused before anything changes.
func TestRenameChecksEveryRetagDestination(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed as root")
	}
	setup := func(t *testing.T, sb *sandbox) {
		sb.hostFile("f1", "F1")
		sb.hostFile("sub/f2", "F2")
		for _, m := range []string{"a", "b"} {
			sb.moduleFile(m, "f1", m+"1")
			sb.moduleFile(m, "sub/f2", m+"2")
			must(t, sb.activate(m))
		}
	}
	blockStore := func(t *testing.T, sb *sandbox) {
		must(t, os.WriteFile(filepath.Join(sb.s.StateDir, "backups", "c"), []byte("in the way"), 0o600))
	}
	cases := []struct {
		name    string
		prepare func(t *testing.T, sb *sandbox)
		want    string
	}{
		{"store directory not writable", func(t *testing.T, sb *sandbox) {
			sub := filepath.Join(sb.s.StateDir, "backups", "c", "etc", "sub")
			must(t, os.MkdirAll(sub, 0o700))
			must(t, os.Chmod(sub, 0o500))
			t.Cleanup(func() { _ = os.Chmod(sub, 0o700) })
		}, "insufficient privilege"},
		{"sidecar directory not writable", func(t *testing.T, sb *sandbox) {
			blockStore(t, sb)
			sub := filepath.Join(sb.host, "sub")
			must(t, os.Chmod(sub, 0o500))
			t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })
		}, "insufficient privilege"},
		{"sidecar below a symlinked host directory", func(t *testing.T, sb *sandbox) {
			blockStore(t, sb)
			sb.moveAndLink("sub", filepath.Join(sb.root, "outside"))
		}, "is a symlink"},
		{"directory at a backup path", func(t *testing.T, sb *sandbox) {
			lb, err := sb.s.LoadLedger("b")
			must(t, err)
			must(t, os.Remove(lb.Entries[1].Backup))
			must(t, os.Mkdir(lb.Entries[1].Backup, 0o700))
		}, "is a directory"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// The system half: its copies need no relinking, so only the
			// retag destination can refuse.
			sb := newSandbox(t, halves[1])
			setup(t, sb)
			c.prepare(t, sb)
			before := sb.snapDir(sb.root)

			err := sb.s.CheckRename("a", "c", sb.stack)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("CheckRename = %v, want %q", err, c.want)
			}
			oldDir := sb.s.Dirs["a"]
			if err := sb.s.Rename("a", "c", oldDir, filepath.Join(sb.profDir, "c"), sb.stack); err == nil {
				t.Fatal("Rename went ahead")
			}
			assertSame(t, before, sb.snapDir(sb.root))
		})
	}
}

// Splicing out a lower layer whose deployment was edited (it lives at the
// upper layer's backup, in the store) moves the edit to foreign/. When a
// file in foreign/ blocks its way, it is kept beside the host, not as a
// file in the store no ledger names.
func TestSplicedEditBlockedFromForeignIsKeptBesideTheHost(t *testing.T) {
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		blocker := filepath.Join(sb.s.StateDir, "foreign", "etc", "sub")
		must(t, os.MkdirAll(filepath.Dir(blocker), 0o700))
		must(t, os.WriteFile(blocker, []byte("aside earlier"), 0o600))
		sb.hostFile("sub/rc", "original")
		sb.moduleFile("a", "sub/rc", "from a")
		sb.moduleFile("b", "sub/rc", "from b")
		must(t, sb.activate("a"))
		must(t, sb.activate("b"))
		lb, err := sb.s.LoadLedger("b")
		must(t, err)
		must(t, os.Remove(lb.Entries[0].Backup))
		must(t, os.WriteFile(lb.Entries[0].Backup, []byte("edited"), 0o644))

		sb.warns = nil
		must(t, sb.deactivate("a", true))
		if got := sb.read("sub/rc.arcus-foreign"); got != "edited" {
			t.Errorf("sub/rc.arcus-foreign = %q", got)
		}
		if len(sb.warns) != 1 || !strings.Contains(sb.warns[0], "kept beside the host") {
			t.Errorf("warnings = %v", sb.warns)
		}
		if dangling, err := sb.s.DanglingBackups(); err != nil || len(dangling) != 0 {
			t.Errorf("dangling = %v (%v)", dangling, err)
		}
		must(t, sb.deactivate("b", false))
		if got := sb.read("sub/rc"); got != "original" {
			t.Errorf("sub/rc = %q", got)
		}
	})
}

// Doctor audits the system half without root, so it can't read the store.
// A copy interrupted inside the ledger's mark leaves the host file and the
// backup; root's teardown compares them, and the audit says so instead of
// calling the host file an edit that needs -f.
func TestAuditOfAnInterruptedCopyWithAnUnreadableStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed as root")
	}
	sb := newSandbox(t, halves[1])
	copyMoves(t, true)
	sb.hostFile("f", "ORIGINAL")
	sb.moduleFile("p", "f", "p")
	must(t, sb.activate("p"))
	func() {
		afterCopy = func() { panic(crash{}) }
		defer func() {
			afterCopy = nil
			if _, ok := recover().(crash); !ok {
				t.Fatal("the restore did not copy")
			}
		}()
		_ = sb.s.Deactivate(context.Background(), "p", sb.stack, false)
	}()
	must(t, os.Chmod(sb.s.backupsDir(), 0))
	t.Cleanup(func() { _ = os.Chmod(sb.s.backupsDir(), 0o700) })

	findings, err := sb.s.Audit("p", sb.stack)
	must(t, err)
	if len(findings) != 1 || strings.Contains(findings[0], "modified") || !strings.Contains(findings[0], "interrupted move") {
		t.Errorf("findings = %q, want only the interrupted move", findings)
	}
	must(t, os.Chmod(sb.s.backupsDir(), 0o700))
	must(t, sb.deactivate("p", false))
	if got := sb.read("f"); got != "ORIGINAL" {
		t.Errorf("f = %q", got)
	}
}

// Retagging comes before relinking, so a lower layer's link is relinked at
// its backup's new name. CheckRename makes sure the temp name beside it
// fits NAME_MAX there too, where the new tag is longer than the old, even
// in a directory yet to be created, and that the names a rename writes are
// the ones it checked: the next free temp name when one is taken, and the
// new name of a backup that is gone. A retag by hard link uses no temp
// name, and none is checked.
func TestRenameChecksTheRelinkAtTheNewBackupName(t *testing.T) {
	wantTooLong := func(t *testing.T, err error) {
		t.Helper()
		if err == nil || !errors.Is(err, syscall.ENAMETOOLONG) && !strings.Contains(err.Error(), "file name too long") {
			t.Fatalf("CheckRename = %v, want the overlong temp name refused", err)
		}
	}
	// 240 bytes: ".a.arcus-tmp" fits (252), ".abcdefg.arcus-tmp" doesn't (258).
	longName := strings.Repeat("x", 240)
	t.Run("beside the host", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		sb.moduleFile("a", longName, "from a")
		sb.moduleFile("top", longName, "from top")
		must(t, sb.activate("a"))
		must(t, sb.activate("top"))
		sb.legacy("top", "a")
		wantTooLong(t, sb.s.CheckRename("a", "abcdefg", sb.stack))
	})
	t.Run("in a directory yet to be created", func(t *testing.T) {
		sb := newSandbox(t, halves[0])
		sb.moduleFile("a", "sub/"+longName, "from a")
		sb.moduleFile("top", "sub/"+longName, "from top")
		must(t, sb.activate("a"))
		must(t, sb.activate("top"))
		must(t, os.WriteFile(filepath.Join(sb.s.StateDir, "backups", "abcdefg"), []byte("in the way"), 0o600))
		must(t, os.RemoveAll(filepath.Join(sb.host, "sub")))
		wantTooLong(t, sb.s.CheckRename("a", "abcdefg", sb.stack))
	})
	// 243 bytes: ".c.arcus-tmp" fits (255), the next free ".c.arcus-tmp.1" doesn't.
	takenTemp := func(t *testing.T, sb *sandbox, newName string) {
		file := strings.Repeat("x", 253-len(newName)-len(".arcus-tmp"))
		for _, m := range []string{"a", "b"} {
			sb.moduleFile(m, file, m)
			must(t, sb.activate(m))
		}
		must(t, os.WriteFile(filepath.Join(sb.s.StateDir, "backups", newName), []byte("in the way"), 0o600))
		must(t, os.WriteFile(filepath.Join(sb.host, file+"."+newName+".arcus-tmp"), []byte("stray"), 0o600))
		wantTooLong(t, sb.s.CheckRename("a", newName, sb.stack))
	}
	t.Run("relink with its temp name taken", func(t *testing.T) {
		takenTemp(t, newSandbox(t, halves[0]), "c")
	})
	t.Run("copy with its temp name taken", func(t *testing.T) {
		copyMoves(t, true)
		takenTemp(t, newSandbox(t, halves[1]), "longmodulename")
	})
	// A backup that is gone only changes in the ledger, which must still
	// name a path teardown can look up, here beside a host directory the
	// user removed too.
	t.Run("a missing backup", func(t *testing.T) {
		sb := newSandbox(t, halves[1])
		file, newName := strings.Repeat("x", 235), strings.Repeat("c", 21)
		for _, m := range []string{"a", "b"} {
			sb.moduleFile(m, "sub/"+file, m)
			must(t, sb.activate(m))
		}
		lb, err := sb.s.LoadLedger("b")
		must(t, err)
		must(t, os.Remove(lb.Entries[0].Backup))
		must(t, os.RemoveAll(filepath.Join(sb.host, "sub")))
		must(t, os.WriteFile(filepath.Join(sb.s.StateDir, "backups", newName), []byte("in the way"), 0o600))
		wantTooLong(t, sb.s.CheckRename("a", newName, sb.stack))
	})
	t.Run("hard link only", func(t *testing.T) {
		sb := newSandbox(t, halves[1])
		file, newName := strings.Repeat("x", 222), strings.Repeat("c", 25)
		for _, m := range []string{"a", "b"} {
			sb.moduleFile(m, file, m)
			must(t, sb.activate(m))
		}
		must(t, os.WriteFile(filepath.Join(sb.s.StateDir, "backups", newName), []byte("in the way"), 0o600))
		if err := sb.s.CheckRename("a", newName, sb.stack); err != nil {
			t.Fatalf("CheckRename refused a %d-byte name nothing adds to: %v", len(file)+1+len(newName), err)
		}
	})
}

// The system half's store is root-only, and the user previews that half
// without sudo. The preview still plans the backup into the store (root
// picks the free name when it runs) instead of failing on the store's
// permissions or showing a sidecar root won't use.
func TestPreviewWithAnUnreadableStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed as root")
	}
	sb := newSandbox(t, halves[1])
	sb.hostFile("a.conf", "A")
	sb.hostFile("b.conf", "B")
	sb.moduleFile("p", "a.conf", "p")
	sb.moduleFile("q", "b.conf", "q")
	must(t, sb.activate("p"))
	must(t, os.Chmod(sb.s.backupsDir(), 0))
	t.Cleanup(func() { _ = os.Chmod(sb.s.backupsDir(), 0o700) })

	sb.module("q")
	plan, err := sb.s.Preview("q", sb.stack, nil)
	must(t, err)
	if len(plan) != 1 || sb.s.BackupTag(plan[0].Backup) != "orig" {
		t.Fatalf("plan = %+v, want b.conf backed up into the store", plan)
	}
}

// Across filesystems a backup is copied, and root can read a root-only
// original that the user previewing the system half can't. The preview
// plans it into the store, where root puts it, not beside the host.
func TestPreviewPlansAnUnreadableOriginalIntoTheStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed as root")
	}
	copyMoves(t, true)
	sb := newSandbox(t, halves[1])
	sb.hostFile("a.conf", "A")
	sb.moduleFile("p", "a.conf", "p")
	must(t, sb.activate("p"))
	must(t, os.Chmod(sb.s.backupsDir(), 0))
	t.Cleanup(func() { _ = os.Chmod(sb.s.backupsDir(), 0o700) })
	must(t, os.Chmod(sb.hostFile("secret.conf", "S"), 0))
	sb.moduleFile("q", "secret.conf", "q")

	sb.module("q")
	plan, err := sb.s.Preview("q", sb.stack, nil)
	must(t, err)
	if len(plan) != 1 || sb.s.BackupTag(plan[0].Backup) != "orig" {
		t.Fatalf("plan = %+v, want secret.conf backed up into the store", plan)
	}
}

// A directory the user removed from /etc comes back readable by everyone
// when a file kept beside the host needs it, as it does for a restore.
func TestSidecarFallbackRecreatesASystemDirectoryReadable(t *testing.T) {
	setUp := func(t *testing.T) *sandbox {
		sb := newSandbox(t, halves[1])
		sb.moduleFile("a", "sub/rc", "from a")
		sb.moduleFile("b", "sub/rc", "from b")
		must(t, sb.activate("a"))
		must(t, sb.activate("b"))
		return sb
	}
	assertReadable := func(t *testing.T, sb *sandbox) {
		t.Helper()
		info, err := os.Stat(filepath.Join(sb.host, "sub"))
		must(t, err)
		if info.Mode().Perm() != 0o755 {
			t.Fatalf("recreated %s has mode %04o, want 0755", filepath.Join(sb.host, "sub"), info.Mode().Perm())
		}
	}
	t.Run("edit set aside during a splice", func(t *testing.T) {
		sb := setUp(t)
		blocker := filepath.Join(sb.s.StateDir, "foreign", "etc", "sub")
		must(t, os.MkdirAll(filepath.Dir(blocker), 0o700))
		must(t, os.WriteFile(blocker, []byte("aside earlier"), 0o600))
		lb, err := sb.s.LoadLedger("b")
		must(t, err)
		must(t, os.WriteFile(lb.Entries[0].Backup, []byte("edited"), 0o644))
		must(t, os.RemoveAll(filepath.Join(sb.host, "sub")))

		must(t, sb.deactivate("a", true))
		assertReadable(t, sb)
	})
	t.Run("backup retagged beside the host", func(t *testing.T) {
		sb := setUp(t)
		must(t, os.WriteFile(filepath.Join(sb.s.StateDir, "backups", "c"), []byte("blocked"), 0o600))
		must(t, os.RemoveAll(filepath.Join(sb.host, "sub")))

		must(t, sb.s.Rename("a", "c", sb.s.Dirs["a"], filepath.Join(sb.profDir, "c"), sb.stack))
		assertReadable(t, sb)
	})
}

// Audit reports every backup teardown refuses to touch, so doctor and a
// turn-off agree: one below a symlinked store directory, the backup's own
// or, when splicing, the upper layer's, a directory at the backup path, and
// one a restore across filesystems can't copy.
func TestAuditReportsWhatTeardownRefuses(t *testing.T) {
	agree := func(t *testing.T, sb *sandbox, module string) {
		t.Helper()
		if err := sb.deactivate(module, false); err == nil {
			t.Fatal("teardown didn't refuse")
		}
		findings, err := sb.s.Audit(module, sb.stack)
		must(t, err)
		if len(findings) == 0 {
			t.Fatal("teardown refuses, and Audit found nothing")
		}
	}
	original := func(t *testing.T, sb *sandbox) {
		sb.hostFile("foo", "original")
		sb.moduleFile("p", "foo", "from p")
		must(t, sb.activate("p"))
	}
	t.Run("symlinked store directory", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			original(t, sb)
			sb.linkStoreDir("backups/orig/etc", "foo")
			agree(t, sb, "p")
		})
	})
	t.Run("symlinked store directory of the layer above", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			sb.moduleFile("a", "sub/rc", "from a")
			sb.moduleFile("b", "sub/rc", "from b")
			must(t, sb.activate("a"))
			must(t, sb.activate("b"))
			// Through the link, a's deployment looks untouched.
			dir := filepath.Join(sb.s.StateDir, "backups", "a", "etc", "sub")
			must(t, os.Rename(dir, filepath.Join(sb.root, "elsewhere")))
			must(t, os.Symlink(filepath.Join(sb.root, "elsewhere"), dir))
			agree(t, sb, "a")
		})
	})
	t.Run("directory at the backup path", func(t *testing.T) {
		eachHalf(t, func(t *testing.T, sb *sandbox) {
			original(t, sb)
			path := filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "foo")
			must(t, os.Remove(path))
			must(t, os.Mkdir(path, 0o700))
			agree(t, sb, "p")
		})
	})
	t.Run("backup a restore can't copy", func(t *testing.T) {
		sb := newSandbox(t, halves[1])
		original(t, sb)
		setXattr(t, filepath.Join(sb.s.StateDir, "backups", "orig", "etc", "foo"))
		copyMoves(t, true)
		agree(t, sb, "p")
	})
	// Only the system half's store is root's: the user's own store, unreadable,
	// is a problem doctor reports rather than one it leaves to sudo.
	for _, dir := range []string{"backups", "backups/orig/etc"} {
		t.Run("unreadable home store: "+dir, func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root bypasses directory permissions")
			}
			sb := newSandbox(t, halves[0])
			original(t, sb)
			path := filepath.Join(sb.s.StateDir, dir)
			must(t, os.Chmod(path, 0))
			t.Cleanup(func() { _ = os.Chmod(path, 0o700) })
			agree(t, sb, "p")
			if _, err := sb.s.DanglingBackups(); err == nil || errors.Is(err, ErrStoreUnreadable) {
				t.Errorf("DanglingBackups = %v, want a plain error", err)
			}
		})
	}
}

// A rename picks every retagged backup's new path in one pass, avoiding
// the paths ledgers record, on disk or not, and those it picked earlier:
// no two ledgers come to share a backup, none lands on another layer's
// host path, and CheckRename checks the sidecar a path picked earlier
// sends a backup to.
func TestRetagPlansEveryPathOnce(t *testing.T) {
	rename := func(sb *sandbox) error {
		if err := sb.s.CheckRename("a", "c", sb.stack); err != nil {
			return err
		}
		if err := sb.s.Rename("a", "c", sb.s.Dirs["a"], filepath.Join(sb.profDir, "c"), sb.stack); err != nil {
			return err
		}
		sb.stack[slices.Index(sb.stack, "a")] = "c"
		return nil
	}
	block := func(sb *sandbox, rel string) {
		path := filepath.Join(sb.s.StateDir, "backups", rel)
		must(sb.t, os.MkdirAll(filepath.Dir(path), 0o700))
		must(sb.t, os.WriteFile(path, []byte("in the way"), 0o600))
	}
	t.Run("a recorded backup that is missing", func(t *testing.T) {
		sb := newSandbox(t, halves[1])
		sb.moduleFile("a", "f", "A f")
		sb.moduleFile("a", "f.1", "A f.1")
		sb.moduleFile("b", "f", "B f")
		sb.moduleFile("d", "f.1", "D f.1")
		for _, m := range []string{"a", "b", "d"} {
			must(t, sb.activate(m))
		}
		lb, err := sb.s.LoadLedger("b")
		must(t, err)
		must(t, os.Remove(lb.Entries[0].Backup))
		block(sb, "c/etc/f")

		must(t, rename(sb))
		must(t, sb.deactivate("b", false))
		must(t, sb.deactivate("d", false))
		if got := sb.read("f.1"); got != "A f.1" {
			t.Errorf("f.1 = %q, want a's file back", got)
		}
	})
	t.Run("another layer's missing host path", func(t *testing.T) {
		sb := newSandbox(t, halves[1])
		sb.moduleFile("a", "f", "SHARED")
		sb.moduleFile("b", "f", "B")
		sb.moduleFile("d", "f.c", "SHARED")
		for _, m := range []string{"a", "b", "d"} {
			must(t, sb.activate(m))
		}
		must(t, os.Remove(filepath.Join(sb.host, "f.c")))
		block(sb, "c")

		must(t, rename(sb))
		must(t, sb.deactivate("d", false))
		must(t, sb.deactivate("b", false))
		if got := sb.read("f"); got != "SHARED" {
			t.Errorf("f = %q, want a's file back", got)
		}
	})
	t.Run("a sidecar below another layer's missing host file", func(t *testing.T) {
		sb := newSandbox(t, halves[1])
		sb.moduleFile("d", "sub", "D")
		must(t, sb.activate("d"))
		must(t, os.Remove(filepath.Join(sb.host, "sub")))
		for _, m := range []string{"a", "b"} {
			sb.moduleFile(m, "sub/rc", m)
			must(t, sb.activate(m))
		}
		must(t, os.RemoveAll(filepath.Join(sb.host, "sub")))
		block(sb, "c")

		if err := rename(sb); err == nil {
			t.Error("rename kept a backup below d's host file")
		}
		if _, err := os.Lstat(filepath.Join(sb.host, "sub")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("d's host path: %v, want it left missing", err)
		}
	})
	t.Run("a directory a path picked earlier takes", func(t *testing.T) {
		sb := newSandbox(t, halves[1])
		for _, m := range []string{"a", "b"} {
			sb.moduleFile(m, "f", m+" f")
			sb.moduleFile(m, "f.1/rc", m+" rc")
			must(t, sb.activate(m))
		}
		block(sb, "c/etc/f")
		outside := filepath.Join(sb.root, "outside")
		sb.moveAndLink("f.1", outside)
		before := sb.snapDir(outside)

		wantSymlinkRefusal(t, rename(sb))
		assertSame(t, before, sb.snapDir(outside))
	})
}

// No path arcus picks for a file it keeps is another ledger's host path,
// there or not. An activation's backup, or an edit set aside, kept beside
// the host there would be a file with that ledger's deployment content,
// which its teardown removes. Each case keeps the file beside the host:
// the store is blocked, or across filesystems it can't take the file's
// extended attributes.
func TestKeptFilesAvoidRecordedHostPaths(t *testing.T) {
	asideFrom := func(t *testing.T, sb *sandbox, host, store string, crossFS bool) {
		if crossFS {
			copyMoves(t, true)
			setXattr(t, host)
			return
		}
		must(t, os.MkdirAll(filepath.Join(sb.s.StateDir, filepath.Dir(store)), 0o700))
		must(t, os.WriteFile(filepath.Join(sb.s.StateDir, store), []byte("in the way"), 0o600))
	}
	for _, crossFS := range []bool{false, true} {
		how := map[bool]string{false: "store blocked", true: "across filesystems"}[crossFS]
		t.Run("backup, "+how, func(t *testing.T) {
			sb := newSandbox(t, halves[1])
			host := sb.hostFile("f", "PRECIOUS")
			sb.moduleFile("d", "f.orig", "PRECIOUS")
			sb.moduleFile("p", "f", "P")
			must(t, sb.activate("d"))
			must(t, os.Remove(filepath.Join(sb.host, "f.orig")))
			asideFrom(t, sb, host, "backups/orig", crossFS)
			must(t, sb.activate("p"))
			must(t, sb.deactivate("d", false))
			must(t, sb.deactivate("p", false))
			if got := sb.read("f"); got != "PRECIOUS" {
				t.Errorf("f = %q, want the original back", got)
			}
		})
		t.Run("set aside, "+how, func(t *testing.T) {
			sb := newSandbox(t, halves[1])
			sb.moduleFile("d", "f.arcus-foreign", "EDIT")
			sb.moduleFile("p", "f", "P")
			must(t, sb.activate("d"))
			must(t, sb.activate("p"))
			must(t, os.Remove(filepath.Join(sb.host, "f.arcus-foreign")))
			host := sb.hostFile("f", "EDIT")
			asideFrom(t, sb, host, "foreign", crossFS)
			must(t, sb.deactivate("p", true))
			must(t, sb.deactivate("d", false))
			if got := sb.read("f.arcus-foreign.1"); got != "EDIT" {
				t.Errorf("f.arcus-foreign.1 = %q, want the edit", got)
			}
		})
	}
}

// A search-only directory above the target and the state directory, such
// as a 0711 /home, holds nothing arcus created. Moving files into the store
// and back again never opens it to sync it, whether the move is an
// activation, a rename that CheckRename passed, or a forced teardown.
func TestStoreMovesUnderASearchOnlyAncestor(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	eachHalf(t, func(t *testing.T, sb *sandbox) {
		sb.hostFile("f", "original f")
		sb.hostFile("g", "original g")
		sb.moduleFile("p", "f", "from p")
		sb.moduleFile("p", "g", "from p")
		sb.moduleFile("top", "f", "from top")
		above := filepath.Dir(sb.root)
		must(t, os.Chmod(above, 0o111))
		t.Cleanup(func() { _ = os.Chmod(above, 0o755) })

		must(t, sb.activate("p"))
		must(t, sb.activate("top"))
		oldDir, newDir := sb.s.Dirs["p"], filepath.Join(sb.profDir, "r")
		must(t, sb.s.CheckRename("p", "r", sb.stack))
		must(t, os.Rename(oldDir, newDir))
		delete(sb.s.Dirs, "p")
		sb.s.Dirs["r"] = newDir
		must(t, sb.s.Rename("p", "r", oldDir, newDir, sb.stack))
		sb.stack = []string{"r", "top"}
		must(t, sb.deactivate("top", false))
		must(t, os.Remove(filepath.Join(sb.host, "g")))
		must(t, os.WriteFile(filepath.Join(sb.host, "g"), []byte("edited"), 0o644))
		must(t, sb.deactivate("r", true))
		if got := sb.read("f"); got != "original f" {
			t.Errorf("f = %q", got)
		}
		if got := sb.stored("foreign/etc/g"); got != "edited" {
			t.Errorf("foreign/etc/g = %q", got)
		}
	})
}
