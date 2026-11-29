// Package layer deploys the files of modules onto a target tree as
// reversible layers, journaled in a write-ahead ledger, with a separate home
// and system half.
package layer

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	iofs "io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/grunclepug/arcus/internal/atomicfile"
)

// Stacker manages the layers of one half: the home/ trees of the modules
// deployed into $HOME as symlinks, or their system/ trees deployed under the
// root prefix as copies.
//
// Model: for a given host path P, the active modules that deploy P form a
// chain in stack order. The topmost deployment lives at P itself; every
// lower one lives at the Backup path recorded by the entry directly above
// it; the bottom entry's Backup holds the host's original (if any).
// Removing any link of the chain splices it out, so layers can be torn down
// in any order without stranding or deleting the original.
type Stacker struct {
	// Subdir is the module subdirectory this half deploys ("home" or "system").
	Subdir string
	// Target is the directory Subdir maps onto: $HOME, or the root prefix
	// ("/" outside tests).
	Target string
	// Copy deploys copies verified by SHA-256 instead of symlinks.
	Copy bool
	// Allowed limits deployments to these directories below Target. Empty
	// means anywhere below Target.
	Allowed []string
	// StateDir is the half's state directory. Ledgers live in its ledger/
	// subdirectory, and no module may deploy anything into it.
	StateDir string
	// Dirs maps every known module name to its directory.
	Dirs map[string]string

	// Warn receives non-fatal diagnostics. Defaults to slog.
	Warn func(format string, args ...any)

	// holding is set between Hold and Release. A hold an interrupted
	// restack left on disk is released by doctor, never by a turn-off.
	holding bool

	// crashHook, when set, runs between the individual changes of an
	// operation. Tests panic from it to simulate a crash at that point.
	crashHook func()
	// saveHook, when set, runs before a ledger is saved. Tests fail a save
	// through it.
	saveHook func(module string) error
}

// NewHome returns the stacker for the user half: home/ trees are symlinked
// into home.
func NewHome(home, stateDir string, dirs map[string]string) *Stacker {
	return &Stacker{Subdir: "home", Target: home, StateDir: stateDir, Dirs: dirs, Warn: warn}
}

// NewSystem returns the stacker for the system half: system/ trees are
// copied below root, only into /etc and /usr/local. Copies are owned by the
// running process, which is root outside tests.
func NewSystem(root, stateDir string, dirs map[string]string) *Stacker {
	return &Stacker{
		Subdir: "system", Target: root, Copy: true, Allowed: []string{"etc", "usr/local"},
		StateDir: stateDir, Dirs: dirs, Warn: warn,
	}
}

func warn(format string, args ...any) {
	slog.Warn(fmt.Sprintf(format, args...))
}

func (s *Stacker) crashPoint() {
	if s.crashHook != nil {
		s.crashHook()
	}
}

// tree returns the directory of module that this half deploys, or "" if the
// module is unknown.
func (s *Stacker) tree(module string) string {
	dir, ok := s.Dirs[module]
	if !ok {
		return ""
	}
	return filepath.Join(dir, s.Subdir)
}

// HasTree reports whether module has anything for this half to deploy.
func (s *Stacker) HasTree(module string) bool {
	tree := s.tree(module)
	if tree == "" {
		return false
	}
	info, err := os.Stat(tree)
	return err == nil && info.IsDir()
}

// hostPathFor maps a file inside a module tree onto the target.
func (s *Stacker) hostPathFor(tree, src string) (string, error) {
	rel, err := filepath.Rel(tree, src)
	if err != nil {
		return "", fmt.Errorf("relating %q to %q: %w", src, tree, err)
	}
	return filepath.Join(s.Target, rel), nil
}

// OwnData reports whether host lies inside arcus's own data: the state
// directory or a module directory. Both spellings count, the configured one
// and the one with symlinks resolved, since ~/.config/arcus is usually a
// link into a checkout that $HOME also reaches directly.
func (s *Stacker) OwnData(host string) bool {
	// The parent only: a deployed file is itself a link into a module.
	real := filepath.Join(resolved(filepath.Dir(host)), filepath.Base(host))
	for _, dir := range append([]string{s.StateDir}, slices.Collect(maps.Values(s.Dirs))...) {
		if isWithin(host, dir) || isWithin(real, resolved(dir)) {
			return true
		}
	}
	return false
}

// resolved returns path with the symlinks in its longest existing prefix
// resolved, and the rest appended as it is.
func resolved(path string) string {
	for dir, rest := path, ""; ; dir, rest = filepath.Dir(dir), filepath.Join(filepath.Base(dir), rest) {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, rest)
		}
		if dir == filepath.Dir(dir) {
			return path
		}
	}
}

func (s *Stacker) allowed(host string) bool {
	if len(s.Allowed) == 0 {
		return true
	}
	for _, a := range s.Allowed {
		root := filepath.Join(s.Target, a)
		if host != root && isWithin(host, root) {
			return true
		}
	}
	return false
}

// ErrForeign is returned when a host path no longer holds what arcus deployed.
var ErrForeign = errors.New("foreign modification")

// Activate layers module on top of activeStack (which must not contain it).
// On any error, including ctx cancellation, every mutation made by this call
// is rolled back and the ledger is removed.
func (s *Stacker) Activate(ctx context.Context, module string, activeStack []string) (err error) {
	if l, err := s.LoadLedger(module); err != nil {
		return err
	} else if l != nil {
		return fmt.Errorf("module %q already has a ledger (status %q); run 'arcus doctor -fix'", module, l.Status)
	}

	below, err := s.loadStack(activeStack)
	if err != nil {
		return err
	}
	if err := s.yieldHeldDirs(module); err != nil {
		return err
	}

	// Phase 1: plan and pre-flight every path before touching anything.
	plan, err := s.planActivation(module, below, true, nil)
	if err != nil {
		return err
	}

	// Phase 2: apply, journaling each step before performing it.
	l := &Ledger{Module: module, Status: StatusActivating}
	if err := s.saveLedger(l); err != nil {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		if rbErr := s.Rollback(module); rbErr != nil {
			err = fmt.Errorf("%w; rollback incomplete: %v (run 'arcus doctor -fix')", err, rbErr)
		}
	}()

	for _, e := range plan {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("activation of %q interrupted: %w", module, err)
		}

		// Re-check right before mutating: the host may have changed since planning.
		if err := s.symlinkProblem(e.Host, e.Backup); err != nil {
			return err
		}
		hostExists, err := statExists(e.Host)
		if err != nil {
			return fmt.Errorf("checking %q: %w", e.Host, err)
		}
		if hostExists != (e.Backup != "") {
			return fmt.Errorf("host path %q changed during activation", e.Host)
		}
		if e.Backup != "" {
			backupExists, err := statExists(e.Backup)
			if err != nil {
				return fmt.Errorf("checking backup %q: %w", e.Backup, err)
			}
			if backupExists {
				return fmt.Errorf("backup path %q appeared during activation", e.Backup)
			}
		}

		created, err := missingDirs(filepath.Dir(e.Host))
		if err != nil {
			return err
		}
		l.CreatedDirs = append(l.CreatedDirs, created...)
		e.BackingUp = e.Backup != ""
		l.Entries = append(l.Entries, e)
		if err := s.saveLedger(l); err != nil {
			return err
		}
		s.crashPoint()

		if len(created) > 0 {
			if err := os.MkdirAll(filepath.Dir(e.Host), 0o755); err != nil {
				return fmt.Errorf("creating parent directories for %q: %w", e.Host, err)
			}
		}
		if i := len(l.Entries) - 1; e.Backup != "" {
			if err := s.moveIn(e.Host, e.Backup, s.journalCopy(l, i)); err != nil {
				return fmt.Errorf("backing up %q to %q: %w", e.Host, e.Backup, err)
			}
			s.crashPoint()
			l.Entries[i].BackingUp = false
			if err := s.saveLedger(l); err != nil {
				return err
			}
			s.crashPoint()
		}
		if err := deploy(e); err != nil {
			return fmt.Errorf("deploying %q: %w", e.Host, err)
		}
		s.crashPoint()
	}

	l.Status = StatusActive
	return s.saveLedger(l)
}

// journalCopy returns the journal of a move between the Host and Backup of
// l's entry i, which marks the entry while the move copies.
func (s *Stacker) journalCopy(l *Ledger, i int) func(copying bool) error {
	return func(copying bool) error {
		l.Entries[i].Copying = copying
		return s.saveLedger(l)
	}
}

func deploy(e Entry) error {
	if e.Kind == KindLink {
		return symlinkReplace(e.Src, e.Host)
	}
	data, err := readRegular(e.Src)
	if err != nil {
		return err
	}
	if hashBytes(data) != e.SHA256 {
		return fmt.Errorf("%s changed during activation", e.Src)
	}
	mode, err := parseMode(e.Mode)
	if err != nil {
		return err
	}
	if err := atomicfile.Write(e.Host, data, mode); err != nil {
		return err
	}
	return os.Chown(e.Host, e.UID, e.GID)
}

// Preview returns what activating module on top of activeStack would do,
// running the same pre-flight checks except the write-permission one, so the
// user can preview the root half. Entries with a Backup replace an existing
// file. Paths in freed count as empty: steps that run first remove them.
func (s *Stacker) Preview(module string, activeStack []string, freed map[string]bool) ([]Entry, error) {
	below, err := s.loadStack(activeStack)
	if err != nil {
		return nil, err
	}
	return s.planActivation(module, below, false, freed)
}

// Frees adds to freed the paths that taking module's entries for hosts off
// leaves empty (all of its entries when hosts is nil): those that didn't
// replace a file, since a replaced file comes back.
func (s *Stacker) Frees(module string, hosts []string, freed map[string]bool) error {
	l, err := s.LoadLedger(module)
	if err != nil || l == nil {
		return err
	}
	for _, e := range l.Entries {
		if e.Backup == "" && (hosts == nil || slices.Contains(hosts, e.Host)) {
			freed[e.Host] = true
		}
	}
	return nil
}

const (
	activateSymlinkAdvice = "remove it first"
	teardownSymlinkAdvice = "make it a real directory again, with everything that was in it back in place if you moved it"
)

type symlinkHit struct {
	dir  string
	host string
}

// parentLink returns the first existing directory between host's root and
// host that is a symlink, or "" if none is. The root is the state directory
// for a path in it, such as a backup in the store, and Target for any other.
// Only ErrNotExist and ENOTDIR count as absent; any other Lstat error is
// returned so unreadable paths aren't treated as missing.
func (s *Stacker) parentLink(host string) (string, error) {
	root := s.Target
	if isWithin(host, s.StateDir) {
		root = s.StateDir
	}
	var dirs []string
	for dir := filepath.Dir(host); dir != root && isWithin(dir, root); dir = filepath.Dir(dir) {
		dirs = append([]string{dir}, dirs...)
	}
	for _, dir := range dirs {
		info, err := os.Lstat(dir)
		if err != nil {
			if isAbsent(err) {
				return "", nil
			}
			return "", fmt.Errorf("inspecting %s: %w", dir, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return dir, nil
		}
	}
	return "", nil
}

// symlinkedParent returns the first existing directory between Target and
// host that is a symlink, or "". Deploying through one would write wherever
// it points: into a dotfiles repository, or, for the system half, anywhere.
func (s *Stacker) symlinkedParent(host string) string {
	dir, _ := s.parentLink(host)
	return dir
}

// formatSymlinkGroups groups affected paths by their symlinked parent so a
// moved directory with many files prints one header and advice per directory.
func formatSymlinkGroups(hits []symlinkHit, advice string) []string {
	if len(hits) == 0 {
		return nil
	}
	byDir := map[string][]string{}
	for _, h := range hits {
		byDir[h.dir] = append(byDir[h.dir], h.host)
	}
	dirs := slices.Sorted(maps.Keys(byDir))
	out := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		hosts := byDir[dir]
		slices.Sort(hosts)
		hosts = slices.Compact(hosts)
		target, err := os.Readlink(dir)
		if err != nil {
			target = "(unreadable)"
		}
		out = append(out, fmt.Sprintf("parent %s is a symlink (to %s); %s:\n    %s", dir, target, advice, strings.Join(hosts, "\n    ")))
	}
	return out
}

func dedupeStrings(in []string) []string {
	if len(in) < 2 {
		return in
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// linkedParent returns the first of paths (empty ones skipped) that lies
// below a symlinked directory, with that directory, or a lookup error.
func (s *Stacker) linkedParent(paths ...string) (symlinkHit, error) {
	for _, path := range paths {
		if path == "" {
			continue
		}
		if dir, err := s.parentLink(path); dir != "" || err != nil {
			return symlinkHit{dir, path}, err
		}
	}
	return symlinkHit{}, nil
}

// symlinkProblem refuses to change an entry whose host path or backup lies
// below a directory that has become a symlink since activation (or cannot
// be looked up). Everything arcus would look at or change there comes
// through the link, so nothing about the entry can be trusted. A backup in
// the store is checked from the state directory down, as the host is from
// Target down.
func (s *Stacker) symlinkProblem(paths ...string) error {
	hit, err := s.linkedParent(paths...)
	if err != nil || hit.dir == "" {
		return err
	}
	return errors.New(formatSymlinkGroups([]symlinkHit{hit}, teardownSymlinkAdvice)[0])
}

// SymlinkedParent is symlinkedParent for files arcus puts below Target
// outside a layer, such as AppImages.
func (s *Stacker) SymlinkedParent(host string) string { return s.symlinkedParent(host) }

// followSymlinks resolves symlinks along path component-by-component, even
// when a symlink's target does not exist yet (unlike filepath.EvalSymlinks).
// Raw target components are queued before resolving "..", matching kernel
// symlink resolution. Symlink loops stop after 40 expansions.
func followSymlinks(path string) string {
	if !filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	out := "/"
	hops := 0
	for len(parts) > 0 {
		comp := parts[0]
		parts = parts[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			out = filepath.Dir(out)
			continue
		}
		next := filepath.Join(out, comp)
		if info, err := os.Lstat(next); err == nil && info.Mode()&os.ModeSymlink != 0 && hops < 40 {
			if target, rerr := os.Readlink(next); rerr == nil {
				hops++
				if filepath.IsAbs(target) {
					out = "/"
					target = strings.TrimPrefix(target, "/")
				}
				parts = append(strings.Split(target, "/"), parts...)
				continue
			}
		}
		out = next
	}
	return out
}

// hostAliases returns host plus its parent-resolved spelling (both raw and
// mapped back under s.Target when Target itself resolves through a symlink),
// so symlinked parents like ~/alias -> ~/real (even when dangling) still match
// deployments under ~/real. The final component stays unresolved.
func (s *Stacker) hostAliases(host string) []string {
	out := []string{host}
	real := filepath.Join(followSymlinks(filepath.Dir(host)), filepath.Base(host))
	if real != host {
		out = append(out, real)
		realTarget := followSymlinks(s.Target)
		if realTarget != s.Target && isWithin(real, realTarget) {
			if rel, err := filepath.Rel(realTarget, real); err == nil {
				if norm := filepath.Join(s.Target, rel); norm != host && norm != real {
					out = append(out, norm)
				}
			}
		}
	}
	return out
}

func collidesAny(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if isWithin(x, y) || isWithin(y, x) {
				return true
			}
		}
	}
	return false
}

// TreeCollisions reports whether module's tree has any deployable file at,
// below, or above host (skipping empty directories, __pycache__, and a non-dir
// tree root itself).
func (s *Stacker) TreeCollisions(module, host string) (bool, error) {
	tree := s.tree(module)
	if tree == "" {
		return false, nil
	}
	hosts := s.hostAliases(host)
	found := false
	err := walkTree(tree, func(src string, d iofs.DirEntry, err error) error {
		if err != nil || src == tree || d.IsDir() {
			return err
		}
		p, err := s.hostPathFor(tree, src)
		if err != nil {
			return err
		}
		if collidesAny(s.hostAliases(p), hosts) {
			found = true
			return iofs.SkipAll
		}
		return nil
	})
	if err != nil && !errors.Is(err, iofs.ErrNotExist) {
		return false, fmt.Errorf("scanning %s of %q: %w", s.Subdir, module, err)
	}
	return found, nil
}

// LedgerCollisions returns the sorted names of modules whose ledgers (excluding
// HoldLedger and modules in exclude) record any Host or Backup path at, below,
// or above host.
func (s *Stacker) LedgerCollisions(host string, exclude map[string]bool) ([]string, error) {
	names, err := s.ListLedgers()
	if err != nil {
		return nil, err
	}
	hosts := s.hostAliases(host)
	var hits []string
	for _, name := range names {
		if name == HoldLedger || exclude[name] {
			continue
		}
		l, err := s.LoadLedger(name)
		if err != nil {
			return nil, err
		}
		if l == nil {
			continue
		}
		for _, e := range l.Entries {
			if collidesAny(s.hostAliases(e.Host), hosts) || (e.Backup != "" && collidesAny(s.hostAliases(e.Backup), hosts)) {
				hits = append(hits, name)
				break
			}
		}
	}
	slices.Sort(hits)
	return hits, nil
}

func (s *Stacker) planActivation(module string, below []*Ledger, checkAccess bool, freed map[string]bool) ([]Entry, error) {
	tree := s.tree(module)
	if tree == "" {
		return nil, fmt.Errorf("module %q does not exist", module)
	}
	if _, err := os.Stat(tree); errors.Is(err, iofs.ErrNotExist) {
		return nil, nil // nothing to deploy in this half
	}

	// Non-root previews of the system half cannot inspect root-only
	// directories such as /etc/sudoers.d; root checks strictly in exec-system.
	unprivSystemPreview := !checkAccess && s.unprivSystem()

	type candidate struct {
		entry      Entry
		needBackup bool
	}
	var candidates []candidate
	var symlinkHits []symlinkHit
	var lookupErrs []string
	var problems []string
	reserved := map[string]bool{}

	err := walkTree(tree, func(src string, d iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		host, err := s.hostPathFor(tree, src)
		if err != nil {
			return err
		}

		if s.OwnData(host) {
			problems = append(problems, fmt.Sprintf("%s: refusing to layer over arcus's own data", host))
			return nil
		}
		if !s.allowed(host) {
			problems = append(problems, fmt.Sprintf("%s: outside the allowed directories (%s)", host, strings.Join(s.Allowed, ", ")))
			return nil
		}
		if dir, perr := s.parentLink(host); dir != "" {
			symlinkHits = append(symlinkHits, symlinkHit{dir, host})
			return nil
		} else if perr != nil && !(unprivSystemPreview && errors.Is(perr, iofs.ErrPermission)) {
			lookupErrs = append(lookupErrs, perr.Error())
			return nil
		}
		if checkAccess {
			if err := VerifyWritePrivilege(host); err != nil {
				problems = append(problems, err.Error())
				return nil
			}
		}

		e := Entry{Host: host, Src: src, Kind: KindLink}
		if s.Copy {
			if !d.Type().IsRegular() {
				problems = append(problems, fmt.Sprintf("%s: not a regular file (system files are copied, never linked)", src))
				return nil
			}
			data, err := readRegular(src)
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			e.Kind, e.SHA256, e.Mode = KindCopy, hashBytes(data), copyMode(info.Mode())
			e.UID, e.GID = os.Geteuid(), os.Getegid()
		}

		needBackup := false
		if info, lerr := os.Lstat(host); lerr == nil && !freed[host] {
			if info.IsDir() {
				problems = append(problems, fmt.Sprintf("%s: module provides a file but the host has a directory", host))
				return nil
			}
			needBackup = true
		} else if lerr != nil && !isAbsent(lerr) && !(unprivSystemPreview && errors.Is(lerr, iofs.ErrPermission)) {
			lookupErrs = append(lookupErrs, fmt.Sprintf("inspecting %s: %v", host, lerr))
			return nil
		}

		// Reserve this host path and every ancestor below Target so no backup
		// picked in pass 2 can occupy a path this activation deploys at or under.
		reserved[host] = true
		for dir := filepath.Dir(host); dir != s.Target && isWithin(dir, s.Target); dir = filepath.Dir(dir) {
			reserved[dir] = true
		}
		candidates = append(candidates, candidate{entry: e, needBackup: needBackup})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scanning %s of %q: %w", s.Subdir, module, err)
	}
	if len(symlinkHits) > 0 || len(lookupErrs) > 0 || len(problems) > 0 {
		all := slices.Concat(formatSymlinkGroups(symlinkHits, activateSymlinkAdvice), dedupeStrings(lookupErrs), problems)
		return nil, fmt.Errorf("pre-flight failed for %q, nothing was changed:\n  %s", module, strings.Join(all, "\n  "))
	}

	// Pass 2: assign backup names avoiding planned hosts/ancestors, backups
	// already referenced by ledgers on disk, and backups chosen earlier in this
	// pass.
	t := taken{paths: reserved, files: map[string]bool{}}
	if slices.ContainsFunc(candidates, func(c candidate) bool { return c.needBackup }) {
		if err := s.takeRecorded(t, false); err != nil {
			return nil, err
		}
	}

	// A backup goes to the store unless storeOr keeps it beside the host,
	// a reserved backup is a file where it needs a directory, or the store
	// is on another filesystem and a copy would strip the file or can't
	// read it.
	plan := make([]Entry, len(candidates))
	for i, c := range candidates {
		e := c.entry
		if c.needBackup {
			tag := ownerTag(e.Host, below)
			sidecar := e.Host + "." + tag
			base := s.storeOr(s.backupPath(e.Host, tag), sidecar)
			merr := movable(e.Host, existingDir(filepath.Dir(base)), filepath.Dir(e.Host))
			if unprivSystemPreview && errors.Is(merr, iofs.ErrPermission) {
				merr = nil // root can read what this preview can't
			}
			if base != sidecar && (dirIsFile(base, t.files) || merr != nil) {
				base = sidecar
			}
			backup, err := uniquePath(base, reserved)
			if unprivSystemPreview && errors.Is(err, iofs.ErrPermission) {
				// The store is root-only; root picks the free name when it
				// runs, and the preview shows only where the backup goes.
				backup, err = base, nil
			}
			if err != nil {
				return nil, err
			}
			e.Backup = backup
			t.file(backup)
		}
		plan[i] = e
	}
	return plan, nil
}

// taken holds the paths a pass that picks backup names avoids: every one in
// paths, and the files among them also in files. A backup is reserved as a
// file, which no later backup may need as a directory, and its directories
// as directories, which no later backup may take as its name: a backup
// missing from disk would otherwise come back as a directory holding
// another's.
type taken struct{ paths, files map[string]bool }

func (t taken) file(path string) {
	t.files[path] = true
	t.paths[path] = true
	for dir := filepath.Dir(path); !t.paths[dir] && dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
		t.paths[dir] = true
	}
}

// takeRecorded reserves in t the backup every ledger on disk records, on
// disk or not, and with hosts set its host too.
func (s *Stacker) takeRecorded(t taken, hosts bool) error {
	names, err := s.ListLedgers()
	if err != nil {
		return err
	}
	for _, name := range names {
		if name == HoldLedger {
			continue
		}
		l, err := s.LoadLedger(name)
		if err != nil {
			return err
		}
		if l == nil {
			continue
		}
		for _, e := range l.Entries {
			if e.Backup != "" {
				t.file(e.Backup)
			}
			if hosts {
				t.file(e.Host)
			}
		}
	}
	return nil
}

// dirIsFile reports whether a directory path needs is one of files.
func dirIsFile(path string, files map[string]bool) bool {
	for dir := filepath.Dir(path); ; dir = filepath.Dir(dir) {
		if files[dir] {
			return true
		}
		if dir == filepath.Dir(dir) {
			return false
		}
	}
}

// ownerTag names a backup after the layer whose file it holds: the topmost
// active module already deploying host, or "orig" for the host's own file.
func ownerTag(host string, below []*Ledger) string {
	for i := len(below) - 1; i >= 0; i-- {
		if below[i] != nil && below[i].find(host) >= 0 {
			return below[i].Module
		}
	}
	return "orig"
}

// step is one planned teardown action for an entry.
type step struct {
	idx      int     // index into the ledger's entries
	next     *Ledger // lowest module above that deploys the same host path, or nil
	nextIdx  int
	loc      string // where this entry's deployment currently lives ("" = nowhere)
	remove   bool   // loc holds our deployment and must be removed
	foreign  bool   // loc holds something we did not put there
	cache    bool   // loc holds a home-half bytecode cache Python rewrote; teardown removes it
	finished bool   // a previous interrupted run already completed this step
	// duplicate: an interrupted move across filesystems left the backup
	// next to an identical host file
	duplicate bool
}

// planStep classifies one entry. It is written so that re-running teardown
// after a crash at any point converges instead of misreporting state. Only
// ErrNotExist and ENOTDIR count as absent; any other lookup or read error is
// returned so teardown stops and keeps the entry.
func (s *Stacker) planStep(l *Ledger, idx int, above []*Ledger) (step, error) {
	return s.classify(l, idx, above, statExists)
}

// auditStep is planStep for a reader that may lack the rights to the backup
// store, as doctor on the system half's root-only store: a path in it that
// can't be looked up counts as absent, and Audit makes up for what that
// hides. Everywhere else it is planStep.
func (s *Stacker) auditStep(l *Ledger, idx int, above []*Ledger) (step, error) {
	return s.classify(l, idx, above, func(path string) (bool, error) {
		ok, err := statExists(path)
		if s.hiddenInStore(path, err) {
			return false, nil
		}
		return ok, err
	})
}

// hiddenInStore reports whether err, from looking up path, only means that
// this process can't read the system half's root-only backup store, which
// Audit makes up for. The home half's store is the user's own: a permission
// error there is a problem like any other.
func (s *Stacker) hiddenInStore(path string, err error) bool {
	return s.unprivSystem() && s.BackupTag(path) != "" && errors.Is(err, iofs.ErrPermission)
}

// unreadableInStore is hiddenInStore for a path not looked up yet.
func (s *Stacker) unreadableInStore(path string) bool {
	_, err := os.Lstat(path)
	return s.hiddenInStore(path, err)
}

// unprivSystem reports whether this process is a non-root reader of the
// system half, which root-only paths may be hidden from.
func (s *Stacker) unprivSystem() bool { return s.Copy && os.Geteuid() != 0 }

func (s *Stacker) classify(l *Ledger, idx int, above []*Ledger, statExists func(string) (bool, error)) (step, error) {
	e := l.Entries[idx]
	st := step{idx: idx}
	for _, a := range above {
		if a == nil {
			continue
		}
		if j := a.find(e.Host); j >= 0 {
			st.next, st.nextIdx = a, j
			break
		}
	}

	if st.next == nil {
		st.loc = e.Host
	} else {
		st.loc = st.next.Entries[st.nextIdx].Backup
		if e.Backup != "" && st.loc == e.Backup {
			st.finished = true // already spliced out
			return st, nil
		}
	}

	if st.loc == "" {
		return st, nil
	}
	locExists, err := statExists(st.loc)
	if err != nil {
		return st, fmt.Errorf("inspecting %s: %w", st.loc, err)
	}
	if !locExists {
		// Nothing deployed here any more.
		return st, nil
	}

	// What the ledger records about the move between the host and the
	// backup decides whether the host file can be the deployment, never
	// its content alone.
	moving := st.next == nil && e.Backup != "" && (e.Copying || e.BackingUp)
	if moving && e.Copying {
		// A move across filesystems copies before it removes the source,
		// so a crash or a failed step can leave both; the ledger marks
		// that window. Activation was copying the host's file into the
		// backup: the host still holds it, and nothing was deployed.
		// Teardown was copying the backup back: the host already holds the
		// restored original. Either way an identical host file is the real
		// one and the backup a duplicate to drop, even when the deployment
		// has the same content, so this comes before owns: removing the host
		// file instead would drop the original's inode, hard links and all.
		// Outside the window an identical host file is the user's, perhaps
		// with an ACL the backup lacks, and the backup must stay.
		backupExists, err := statExists(e.Backup)
		if err != nil {
			return st, fmt.Errorf("inspecting backup %s: %w", e.Backup, err)
		}
		if backupExists {
			same, err := identical(st.loc, e.Backup)
			if err != nil {
				return st, fmt.Errorf("comparing %s with its backup %s: %w", st.loc, e.Backup, err)
			}
			if same {
				st.duplicate = true
				return st, nil
			}
		}
	}
	if moving && e.BackingUp {
		// The host's file never left, or something new took its place:
		// either way it stays, and so does whatever is at the backup path,
		// which may not be the original. (One that did leave the host is
		// at the backup path and comes back like any backup: loc is gone.)
		st.finished = true
		return st, nil
	}

	owned := false
	if !moving {
		// While a copy runs, the deployment is gone or not there yet.
		owned, err = owns(e, st.loc)
		if err != nil {
			return st, fmt.Errorf("inspecting %s: %w", st.loc, err)
		}
	}
	if owned {
		// A copy whose recorded backup never got created is
		// indistinguishable from an untouched original with identical
		// content; leave it rather than risk deleting the original.
		if st.next == nil && e.Kind == KindCopy && e.Backup != "" {
			backupExists, err := statExists(e.Backup)
			if err != nil {
				return st, fmt.Errorf("inspecting backup %s: %w", e.Backup, err)
			}
			if !backupExists {
				return st, nil
			}
		}
		st.remove = true
		return st, nil
	}

	if st.next == nil && e.Backup != "" {
		backupExists, err := statExists(e.Backup)
		if err != nil {
			return st, fmt.Errorf("inspecting backup %s: %w", e.Backup, err)
		}
		if !backupExists {
			st.finished = true // original already restored by an interrupted run
			return st, nil
		}
	}

	if st.next == nil && cacheEntry(e) && isWithin(st.loc, s.Target) {
		dir, err := s.parentLink(st.loc)
		if err != nil {
			return st, err
		}
		if dir == "" {
			pyc, err := isPyc(st.loc)
			if err != nil {
				return st, fmt.Errorf("inspecting %s: %w", st.loc, err)
			}
			if pyc {
				// Ledgers written before 0.8.2 hold cache links, and Python replaces a
				// cache by renaming a new file over it. This comes after finished and
				// duplicate, so an original a re-run already put back is kept.
				st.cache = true
				return st, nil
			}
		}
	}

	st.foreign = true
	return st, nil
}

// Deactivate removes module's layer. activeStack is the full current stack
// (containing module). In force mode, files that were modified after
// activation are moved aside to <StateDir>/foreign/<path>[.N] instead of
// blocking; arcus never deletes data it did not create, except a home-half
// bytecode cache Python rewrote over one arcus deployed.
func (s *Stacker) Deactivate(ctx context.Context, module string, activeStack []string, force bool) error {
	pos := slices.Index(activeStack, module)
	if pos < 0 {
		return fmt.Errorf("module %q is not in the active stack", module)
	}

	stack, err := s.loadStack(activeStack)
	if err != nil {
		return err
	}
	l, above := stack[pos], stack[pos+1:]
	if l == nil {
		return fmt.Errorf("module %q is on but has no ledger; run 'arcus doctor'", module)
	}

	// Pre-flight: refuse before mutating anything if a path lies below a
	// symlinked parent, cannot be looked up, or has a backup that can't come
	// back (none is overridden by -f), or if unforced and foreign.
	var symlinkHits []symlinkHit
	var lookupErrs, foreign []string
	for i, e := range l.Entries {
		if hit, perr := s.linkedParent(e.Host, e.Backup); hit.dir != "" {
			symlinkHits = append(symlinkHits, hit)
			continue
		} else if perr != nil {
			lookupErrs = append(lookupErrs, perr.Error())
			continue
		}
		st, perr := s.planStep(l, i, above)
		if perr != nil {
			lookupErrs = append(lookupErrs, perr.Error())
			continue
		}
		if st.next != nil {
			// Splicing removes or moves aside the upper layer's backup.
			if hit, perr := s.linkedParent(st.loc); hit.dir != "" {
				symlinkHits = append(symlinkHits, hit)
				continue
			} else if perr != nil {
				lookupErrs = append(lookupErrs, perr.Error())
				continue
			}
		}
		if st.next == nil && e.Backup != "" {
			if _, berr := statExists(e.Backup); berr != nil {
				lookupErrs = append(lookupErrs, fmt.Sprintf("inspecting backup %s: %v", e.Backup, berr))
				continue
			}
		}
		if err := s.restoreProblem(e, st); err != nil {
			lookupErrs = append(lookupErrs, err.Error())
			continue
		}
		if st.foreign {
			foreign = append(foreign, st.loc)
		}
	}
	if len(symlinkHits) > 0 || len(lookupErrs) > 0 {
		all := append(formatSymlinkGroups(symlinkHits, teardownSymlinkAdvice), dedupeStrings(lookupErrs)...)
		return fmt.Errorf("cannot turn off %q, nothing was changed in its %s files:\n  %s", module, s.Subdir, strings.Join(all, "\n  "))
	}
	if len(foreign) > 0 && !force {
		return fmt.Errorf("%w: these paths changed since %q was turned on, nothing was changed (use -f to move them aside):\n  %s",
			ErrForeign, module, strings.Join(foreign, "\n  "))
	}

	l.Status = StatusDeactivating
	if err := s.saveLedger(l); err != nil {
		return err
	}

	for i := len(l.Entries) - 1; i >= 0; i-- {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("deactivation of %q interrupted, re-run it or 'arcus doctor -fix' to finish: %w", module, err)
		}
		s.crashPoint()
		if err := s.teardownEntry(l, i, above, force); err != nil {
			return err
		}
		s.crashPoint()
		l.Entries = l.Entries[:i]
		if err := s.saveLedger(l); err != nil {
			return err
		}
	}

	if err := s.dropCreatedDirs(l, stack); err != nil {
		return err
	}
	s.crashPoint()
	return s.removeLedger(module)
}

// restoreProblem returns why the backup step st restores to e's host can't
// be restored there, or nil if it can or nothing is restored. It is checked
// before teardown removes or moves aside anything at the host, so the
// backup and the ledger entry that records it stay together until the
// restore can happen:
//   - a backup is always a file; a directory there is not one, and moving
//     it would carry whatever is in it to the host;
//   - the user replaced a directory on the way to the host with a file;
//     once they move it, a retry restores the backup;
//   - across filesystems the restore copies, and some files can't be copied.
//
// A symlinked parent is refused before, by symlinkProblem.
func (s *Stacker) restoreProblem(e Entry, st step) error {
	if st.finished || st.duplicate || st.next != nil || e.Backup == "" {
		return nil
	}
	info, err := os.Lstat(e.Backup)
	if isAbsent(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("cannot restore %q to %q: it is a directory, and arcus only ever backs up files", e.Backup, e.Host)
	}
	if file, err := s.fileAsParent(e.Host); err != nil {
		return err
	} else if file != "" {
		return fmt.Errorf("cannot restore %q to %q: %s is no longer a directory; move it away, then try again", e.Backup, e.Host, file)
	}
	if err := movable(e.Backup, filepath.Dir(e.Backup), existingDir(filepath.Dir(e.Host))); err != nil {
		return fmt.Errorf("cannot restore %q to %q: %w", e.Backup, e.Host, err)
	}
	return nil
}

func (s *Stacker) teardownEntry(l *Ledger, idx int, above []*Ledger, force bool) error {
	e := l.Entries[idx]
	if err := s.symlinkProblem(e.Host, e.Backup); err != nil {
		return err
	}
	st, err := s.planStep(l, idx, above)
	if err != nil {
		return err
	}
	if st.finished {
		return nil
	}
	if st.next != nil {
		if err := s.symlinkProblem(st.loc); err != nil {
			return err
		}
	}
	if st.foreign && !force {
		return fmt.Errorf("%w: %s changed during teardown", ErrForeign, st.loc)
	}
	if err := s.restoreProblem(e, st); err != nil {
		return err
	}

	if st.duplicate {
		// A restore whose directory fsync failed leaves the host's copy
		// published but not durable; the backup goes only once it is. (The
		// copy's content was fsynced before it was renamed into place.)
		if err := syncCopyDir(e.Host); err != nil {
			return fmt.Errorf("syncing the directory of %q before removing the duplicate backup %q: %w", e.Host, e.Backup, err)
		}
		if err := removeDurable(e.Backup); err != nil {
			return fmt.Errorf("removing the duplicate backup %q: %w", e.Backup, err)
		}
		s.pruneStore(e.Backup)
		return nil
	}

	switch {
	case st.remove || st.cache:
		if err := removeDurable(st.loc); err != nil {
			return fmt.Errorf("removing %q: %w", st.loc, err)
		}
		s.pruneStore(st.loc)
		s.crashPoint()
	case st.foreign:
		aside, note, err := s.setAside(e.Host, st.loc)
		if err != nil {
			return fmt.Errorf("moving modified %q aside: %w", st.loc, err)
		}
		s.pruneStore(st.loc)
		s.Warn("%s was modified after activation; preserved as %s%s", st.loc, aside, note)
		s.crashPoint()
	}

	if st.next != nil {
		// Splice: the layer above now displaces whatever we displaced.
		st.next.Entries[st.nextIdx].Backup = e.Backup
		return s.saveLedger(st.next)
	}

	if e.Backup != "" {
		backupExists, err := statExists(e.Backup)
		if err != nil {
			return fmt.Errorf("checking backup %q: %w", e.Backup, err)
		}
		if backupExists {
			hostExists, err := statExists(e.Host)
			if err != nil {
				return fmt.Errorf("checking %q: %w", e.Host, err)
			}
			if hostExists {
				return fmt.Errorf("cannot restore %q: %q is occupied", e.Backup, e.Host)
			}
			// The directory may be gone, removed by the user along with our
			// deployment; without it the restore fails and stops the whole
			// removal.
			if err := s.mkdirAllDurable(filepath.Dir(e.Host)); err != nil {
				return fmt.Errorf("recreating the directory of %q: %w", e.Host, err)
			}
			if err := moveDurable(e.Backup, e.Host, s.journalCopy(l, idx)); err != nil {
				return fmt.Errorf("restoring %q to %q: %w", e.Backup, e.Host, err)
			}
			s.pruneStore(e.Backup)
		}
	}
	return nil
}

// fileAsParent returns the first existing path between Target and host that
// is not a directory, or "". symlinkProblem has refused symlinks before. A
// backup beside the host went with the directory such a file replaced; one
// in the store can't come back until the file moves.
func (s *Stacker) fileAsParent(host string) (string, error) {
	var dirs []string
	for dir := filepath.Dir(host); dir != s.Target && isWithin(dir, s.Target); dir = filepath.Dir(dir) {
		dirs = append([]string{dir}, dirs...)
	}
	for _, dir := range dirs {
		info, err := os.Lstat(dir)
		if isAbsent(err) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("inspecting %s: %w", dir, err)
		}
		if !info.IsDir() {
			return dir, nil
		}
	}
	return "", nil
}

// setAside moves loc, an edit of host's deployment, to the store's foreign/
// and returns where it went, with a note when it is kept as
// <path>.arcus-foreign instead: when a file in the store blocks the way
// (storeOr), or when it can't be copied to the state directory's filesystem
// (a directory, a special file, or a file with extended attributes). That
// path is beside loc, or beside the host when loc is an upper layer's backup
// in the store: a file left there would be one no ledger names.
func (s *Stacker) setAside(host, loc string) (aside, note string, err error) {
	beside, where := loc, "so it stays here"
	if s.BackupTag(loc) != "" {
		beside, where = host, "so it is kept beside the host"
	}
	if aside = s.storeOr(s.storePath(s.foreignDir(), host), ""); aside == "" {
		note = " (the store holds a file where its directory would go, " + where + ")"
	} else {
		if aside, err = uniquePath(aside, nil); err != nil {
			return "", "", err
		}
		err = s.moveIn(loc, aside, nil)
		if !errors.Is(err, errCannotCopy) {
			return aside, "", err
		}
		s.pruneStore(aside)
		note = " (it can't be copied to another filesystem, " + where + ")"
	}
	if aside, err = uniquePath(beside+".arcus-foreign", nil); err != nil {
		return "", "", err
	}
	return aside, note, s.moveIn(loc, aside, nil)
}

// HoldLedger is the ledger that keeps the directories of the layers a
// restack turns off until the layers are on again. Module names start with a
// letter or digit, so no module can have it. Doctor releases a hold that an
// interrupted restack left.
const HoldLedger = "_restack"

// Hold makes the deactivations that follow keep the directories their layers
// created, for Release to sort out once the layers are on again. A restack
// would otherwise replace every directory its layers created with a new one,
// and programs watching the old one (a shell's plugin folder, an app's
// preset folder) lose track of it or crash. A hold an interrupted restack
// left must be released by doctor first.
func (s *Stacker) Hold() error {
	if err := s.CheckHold(); err != nil {
		return err
	}
	if err := s.saveLedger(&Ledger{Module: HoldLedger, Status: StatusActive}); err != nil {
		return err
	}
	s.holding = true
	return nil
}

// HoldPath is the hold ledger's file, for a message that tells the user how
// to give a hold up by hand.
func (s *Stacker) HoldPath() string { return s.ledgerPath(HoldLedger) }

// CheckHold reports a hold an interrupted restack left. Turning layers on or
// off before doctor releases it would lose track of the held directories.
func (s *Stacker) CheckHold() error {
	l, err := s.LoadLedger(HoldLedger)
	if err != nil {
		return fmt.Errorf("%w; run 'arcus doctor -fix'", err)
	}
	if l != nil {
		return fmt.Errorf("a restack of the %s files was interrupted; run 'arcus doctor -fix' first", s.Subdir)
	}
	return nil
}

// Release ends a hold. Each held directory that still holds files passes to
// a ledger with files or directories in it, whether that layer is on or was
// interrupted, and the empty ones are removed, as the deactivations would
// have done. If a directory can be neither handed over nor removed, the hold
// stays for the next 'arcus doctor -fix'.
func (s *Stacker) Release() error {
	s.holding = false
	hold, err := s.LoadLedger(HoldLedger)
	if err != nil || hold == nil {
		return err
	}
	names, err := s.ListLedgers()
	if err != nil {
		return err
	}
	others, err := s.loadStack(slices.DeleteFunc(names, func(n string) bool { return n == HoldLedger }))
	if err != nil {
		return err
	}
	if err := s.removeCreatedDirs(hold, others); err != nil {
		return err
	}
	s.crashPoint()
	return s.removeLedger(HoldLedger)
}

// dropCreatedDirs gives up the directories a layer being turned off created:
// to the hold during a restack, otherwise by removing them.
func (s *Stacker) dropCreatedDirs(l *Ledger, stack []*Ledger) error {
	if !s.holding {
		if err := s.removeCreatedDirs(l, stack); err != nil {
			s.Warn("%v", err)
		}
		return nil
	}
	hold, err := s.LoadLedger(HoldLedger)
	if err != nil {
		return err
	}
	if hold == nil {
		return fmt.Errorf("the %s ledger is gone during a restack", HoldLedger)
	}
	for _, dir := range l.CreatedDirs {
		if !slices.Contains(hold.CreatedDirs, dir) {
			hold.CreatedDirs = append(hold.CreatedDirs, dir)
		}
	}
	return s.saveLedger(hold)
}

// yieldHeldDirs removes the empty held directories where the module now
// deploys a file, so a module that turned a directory into a file restacks
// as it would without the hold. It runs before Activate's pre-flight, which
// is safe only because it removes nothing but empty directories (rmdir) and
// never below a symlinked parent.
func (s *Stacker) yieldHeldDirs(module string) error {
	if !s.holding {
		return nil
	}
	hold, err := s.LoadLedger(HoldLedger)
	if err != nil || hold == nil || len(hold.CreatedDirs) == 0 {
		return err
	}
	tree := s.tree(module)
	if tree == "" {
		return nil
	}
	treeExists, err := statExists(tree)
	if err != nil || !treeExists {
		return err
	}
	var yielded []string
	err = walkTree(tree, func(src string, d iofs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		host, err := s.hostPathFor(tree, src)
		if err != nil {
			return err
		}
		dirs := slices.DeleteFunc(slices.Clone(hold.CreatedDirs), func(dir string) bool { return !isWithin(dir, host) })
		slices.SortFunc(dirs, func(a, b string) int { return len(b) - len(a) })
		for _, dir := range dirs {
			if link, perr := s.parentLink(dir); link == "" && perr == nil && syscall.Rmdir(dir) == nil {
				yielded = append(yielded, dir)
			}
		}
		return nil
	})
	if err != nil || len(yielded) == 0 {
		return err
	}
	hold.CreatedDirs = slices.DeleteFunc(hold.CreatedDirs, func(dir string) bool { return slices.Contains(yielded, dir) })
	return s.saveLedger(hold)
}

// removeCreatedDirs deletes directories this layer created, deepest first,
// if they are empty. It removes only directories (rmdir), so a file or a
// symlink that took a directory's place stays, and nothing below a symlinked
// parent. A directory still holding other layers' files or directories is
// handed to each of their ledgers, so it is cleaned up when the last of them
// goes; handing it to one alone would lose it if that one were rolled back.
// The error lists the hand-overs that failed to save and the empty
// directories no ledger took that could not be removed; a non-empty
// directory no ledger took (other programs' files) is left, as before.
func (s *Stacker) removeCreatedDirs(l *Ledger, stack []*Ledger) error {
	dirs := slices.Clone(l.CreatedDirs)
	slices.SortFunc(dirs, func(a, b string) int { return len(b) - len(a) })

	var errs []error
	for _, dir := range dirs {
		if link, perr := s.parentLink(dir); link != "" {
			continue
		} else if perr != nil {
			errs = append(errs, perr)
			continue
		}
		err := syscall.Rmdir(dir)
		if err == nil || errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ENOTDIR) {
			continue
		}
		taken := false
		for _, other := range stack {
			if other == nil || other == l {
				continue
			}
			if slices.Contains(other.CreatedDirs, dir) {
				taken = true
				continue
			}
			if !slices.ContainsFunc(other.Entries, func(e Entry) bool { return isWithin(e.Host, dir) }) &&
				!slices.ContainsFunc(other.CreatedDirs, func(d string) bool { return isWithin(d, dir) }) {
				continue
			}
			other.CreatedDirs = append(other.CreatedDirs, dir)
			if serr := s.saveLedger(other); serr != nil {
				errs = append(errs, fmt.Errorf("could not transfer ownership of %s: %w", dir, serr))
				continue
			}
			taken = true
		}
		if taken || errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) {
			continue
		}
		if entries, rerr := os.ReadDir(dir); rerr == nil && len(entries) > 0 {
			s.Warn("leaving %s: %v", dir, err)
			continue
		}
		errs = append(errs, fmt.Errorf("removing %s: %w", dir, err))
	}
	return errors.Join(errs...)
}

// Rollback undoes a module's layer as if it were the top of the stack. It is
// used for failed or interrupted activations and orphaned ledgers. It never
// touches foreign files; those are reported and left in place.
func (s *Stacker) Rollback(module string) error {
	l, err := s.LoadLedger(module)
	if err != nil || l == nil {
		return err
	}

	var symlinkHits []symlinkHit
	var problems []string
	for i := len(l.Entries) - 1; i >= 0; i-- {
		// Before planStep, whose view through the link can't be trusted.
		if hit, perr := s.linkedParent(l.Entries[i].Host, l.Entries[i].Backup); hit.dir != "" {
			symlinkHits = append(symlinkHits, hit)
			continue
		} else if perr != nil {
			problems = append(problems, perr.Error())
			continue
		}
		st, err := s.planStep(l, i, nil)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if st.foreign {
			problems = append(problems, fmt.Sprintf("%s was modified; left in place", st.loc))
			continue
		}
		if err := s.teardownEntry(l, i, nil, false); err != nil {
			problems = append(problems, err.Error())
			continue
		}
		l.Entries = append(l.Entries[:i], l.Entries[i+1:]...)
		if err := s.saveLedger(l); err != nil {
			return err
		}
	}
	if len(symlinkHits) > 0 || len(problems) > 0 {
		all := append(formatSymlinkGroups(symlinkHits, teardownSymlinkAdvice), dedupeStrings(problems)...)
		return errors.New(strings.Join(all, "\n  "))
	}

	if err := s.removeCreatedDirs(l, nil); err != nil {
		s.Warn("%v", err)
	}
	return s.removeLedger(module)
}

// verifyRenameDir checks that path's parent directory, or the nearest one
// that exists if path is yet to be created, allows modifying entries and can
// be opened for fsync (as renameDurable requires).
func verifyRenameDir(path string) error {
	if err := VerifyWritePrivilege(path); err != nil {
		return err
	}
	dir := existingDir(filepath.Dir(path))
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("opening %q for fsync: %w", dir, err)
	}
	return d.Close()
}

// CheckRename verifies that renaming oldName to newName in this half won't
// follow a symlinked parent, hit a lookup error or fail midway when
// relinking home links or retagging other ledgers' backups. Mirrors Rename's
// early return when oldName has no active layer in this half.
func (s *Stacker) CheckRename(oldName, newName string, activeStack []string) error {
	_, err := s.checkRename(oldName, newName, activeStack)
	return err
}

// renamePlan is what renaming the layer l changes in one half: the backups
// retagged, then the links of l's deployments.
type renamePlan struct {
	stack  []*Ledger
	l      *Ledger
	above  []*Ledger
	retags []retag
}

// retag gives entry i of other, whose backup is named after the old
// module, the new path fresh.
type retag struct {
	other *Ledger
	i     int
	fresh string
}

// checkRename plans the rename and checks every path the plan writes. The
// plan is nil when oldName has no layer in this half.
func (s *Stacker) checkRename(oldName, newName string, activeStack []string) (*renamePlan, error) {
	stack, err := s.loadStack(activeStack)
	if err != nil {
		return nil, err
	}
	pos := slices.Index(activeStack, oldName)
	if pos < 0 || stack[pos] == nil {
		return nil, nil
	}
	p := &renamePlan{stack: stack, l: stack[pos], above: stack[pos+1:]}
	if err := s.planRetags(p, oldName, newName); err != nil {
		return nil, err
	}

	var symlinkHits []symlinkHit
	var lookupErrs []string
	check := func(err error) bool {
		if err != nil {
			lookupErrs = append(lookupErrs, err.Error())
		}
		return err != nil
	}
	linked := func(path string) bool {
		hit, err := s.linkedParent(path)
		if hit.dir != "" {
			symlinkHits = append(symlinkHits, hit)
		}
		return hit.dir != "" || check(err)
	}
	tempFits := func(dest string) error {
		_, err := tempPath(dest)
		return err
	}
	fresh := map[string]string{}
	for _, r := range p.retags {
		e := r.other.Entries[r.i]
		fresh[e.Backup] = r.fresh
		if linked(e.Backup) || check(nameFits(r.fresh)) {
			continue
		}
		info, err := os.Lstat(e.Backup)
		if isAbsent(err) {
			continue // only the ledger changes
		}
		if check(err) {
			continue
		}
		if info.IsDir() {
			check(fmt.Errorf("cannot rename %q: it is a directory, and arcus only ever backs up files", e.Backup))
			continue
		}
		// The backup gains its new name in fresh's directory, which may
		// be beside the host when the store can't take it, before it
		// leaves its own. Across mounts it is copied, through a temp name.
		if linked(r.fresh) || check(verifyRenameDir(e.Backup)) || check(verifyRenameDir(r.fresh)) {
			continue
		}
		if cross, err := crossMount(filepath.Dir(e.Backup), existingDir(filepath.Dir(r.fresh))); !check(err) && cross {
			check(tempFits(r.fresh))
			if err := copyable(e.Backup, info); err != nil {
				check(fmt.Errorf("cannot move %s to %s: %w", e.Backup, r.fresh, err))
			}
		}
	}
	for i, e := range p.l.Entries {
		if e.Kind != KindLink || linked(e.Host) {
			continue
		}
		st, err := s.planStep(p.l, i, p.above)
		if check(err) || st.loc == "" || !st.remove {
			continue
		}
		// The link is replaced through a temp name beside it, where its
		// backup is retagged to if it is one.
		loc := cmp.Or(fresh[st.loc], st.loc)
		if !linked(loc) && !check(verifyRenameDir(loc)) {
			check(tempFits(loc))
		}
	}
	if len(symlinkHits) > 0 || len(lookupErrs) > 0 {
		all := append(formatSymlinkGroups(symlinkHits, teardownSymlinkAdvice), dedupeStrings(lookupErrs)...)
		return nil, fmt.Errorf("cannot rename %q, nothing was changed in its %s files:\n  %s", oldName, s.Subdir, strings.Join(all, "\n  "))
	}
	return p, nil
}

// planRetags picks the new path of every backup in the stack named after
// oldName (taggedBy), in the same form: in the store for newName, unless
// storeOr keeps it beside the host or a path picked before it is a file
// where it needs a directory, or beside the host. It avoids every Host and
// Backup a ledger records, on disk or not, and the paths picked before it.
func (s *Stacker) planRetags(p *renamePlan, oldName, newName string) error {
	t := taken{paths: map[string]bool{}, files: map[string]bool{}}
	if err := s.takeRecorded(t, true); err != nil {
		return err
	}
	for _, other := range p.stack {
		if other == nil || other == p.l {
			continue
		}
		for i, e := range other.Entries {
			if !s.taggedBy(e, oldName) {
				continue
			}
			base := e.Host + "." + newName
			if s.BackupTag(e.Backup) != "" {
				if store := s.storeOr(s.backupPath(e.Host, newName), base); !dirIsFile(store, t.files) {
					base = store
				}
			}
			fresh, err := uniquePath(base, t.paths)
			if err != nil {
				return err
			}
			t.file(fresh)
			p.retags = append(p.retags, retag{other, i, fresh})
		}
	}
	return nil
}

// taggedBy reports whether e's backup is named after module: backups/<module>/
// in the store, or the sidecar form older versions left next to the host,
// ".<module>" or ".<module>.<N>".
func (s *Stacker) taggedBy(e Entry, module string) bool {
	if s.BackupTag(e.Backup) == module {
		return true
	}
	tag, ok := strings.CutPrefix(e.Backup, e.Host+".")
	return ok && backupTag(tag) == module
}

// Rename moves a layer's ledger and live symlinks from oldName to newName
// with module directory moving from oldDir to newDir. activeStack uses the old
// name.
func (s *Stacker) Rename(oldName, newName, oldDir, newDir string, activeStack []string) error {
	p, err := s.checkRename(oldName, newName, activeStack)
	if err != nil || p == nil {
		return err
	}
	l, above := p.l, p.above

	// Backups named after the old module are renamed so on-disk tags stay
	// truthful. Each gains its new name, the ledger records it, and only then
	// does the old name go, so a failure or crash at any point leaves every
	// ledger naming a backup that exists (and at worst an extra name doctor
	// lists). This comes first, so a failure leaves the layer's own ledger
	// and links as they were; relinking below finds the new names through
	// the same ledgers.
	for _, r := range p.retags {
		e := &r.other.Entries[r.i]
		backupExists, err := statExists(e.Backup)
		if err != nil {
			return fmt.Errorf("checking backup %q: %w", e.Backup, err)
		}
		var copied os.FileInfo
		if backupExists {
			if copied, err = s.linkIn(e.Backup, r.fresh); err != nil {
				return fmt.Errorf("renaming backup %q: %w", e.Backup, err)
			}
		}
		// A copy stands for the backup only while the old name is as it was
		// copied. An edit before the old name goes keeps the ledger on it
		// and leaves the copy unreferenced, which doctor lists.
		old := e.Backup
		edited := func() error {
			if copied == nil {
				return nil
			}
			return unchanged(old, r.fresh, copied)
		}
		if err := edited(); err != nil {
			return err
		}
		e.Backup = r.fresh
		if err := s.saveLedger(r.other); err != nil {
			return err
		}
		if backupExists {
			if err := edited(); err != nil {
				e.Backup = old
				return errors.Join(err, s.saveLedger(r.other))
			}
			if err := removeDurable(old); err != nil {
				return fmt.Errorf("removing the old name %q of backup %q: %w", old, r.fresh, err)
			}
			s.pruneStore(old)
		}
	}

	oldRoot, newRoot := filepath.Join(oldDir, s.Subdir), filepath.Join(newDir, s.Subdir)
	for i := range l.Entries {
		e := &l.Entries[i]
		newSrc := newRoot + strings.TrimPrefix(e.Src, oldRoot)
		if e.Kind == KindLink {
			st, err := s.planStep(l, i, above)
			if err != nil {
				return err
			}
			if st.loc != "" && st.remove {
				if err := symlinkReplace(newSrc, st.loc); err != nil {
					return fmt.Errorf("relinking %q: %w", st.loc, err)
				}
			}
		}
		e.Src = newSrc
	}

	// Whatever backups/<old>/ held has moved; drop the directory if it is empty.
	if syscall.Rmdir(filepath.Join(s.backupsDir(), oldName)) == nil {
		_ = atomicfile.SyncDir(s.backupsDir())
	}

	l.Module = newName
	if err := s.saveLedger(l); err != nil {
		return err
	}
	return s.removeLedger(oldName)
}
