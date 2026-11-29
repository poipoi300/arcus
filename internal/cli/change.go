package cli

import (
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/grunclepug/arcus/internal/appimage"
	"github.com/grunclepug/arcus/internal/host"
	"github.com/grunclepug/arcus/internal/machine"
	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/profile"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system"
)

func (a *app) cmdOn(args []string) error {
	var o opts
	fs := a.flags("on", &o, true, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: arcus on [-y] [-n] <module|profile>")
	}
	name := fs.Arg(0)
	return a.change(&o, true, func(f *host.File) error {
		if err := a.swap(f, name); err != nil {
			return err
		}
		added, err := a.pick(f, name)
		if err == nil && !added {
			fmt.Fprintf(a.stdout, "%s is already in the host file; applying it.\n", name)
		}
		return err
	})
}

// swap takes out of the host file the modules that conflict with module
// name, such as another theme, so turning name on replaces them; the plan
// shows it and asks as usual. A conflicting module that a profile brings
// in can't be swapped out: the profile has to change.
func (a *app) swap(f *host.File, name string) error {
	m := a.modules[name]
	if m == nil {
		return nil
	}
	selected, via, err := a.profiles.Expand(f.Profiles, f.Modules)
	if err != nil {
		return err
	}
	for _, other := range selected {
		o := a.modules[other]
		if other == name || o == nil || !slices.Contains(m.Conflicts, other) && !slices.Contains(o.Conflicts, name) {
			continue
		}
		if from := via[other]; from != profile.Host {
			return fmt.Errorf("%q conflicts with %q, which profile %q brings in; change the profile", name, other, from)
		}
		f.RemoveModule(other)
		fmt.Fprintf(a.stdout, "Swapping %s for %s (they conflict).\n", other, name)
	}
	return nil
}

// pick puts a module or a profile into the host file.
func (a *app) pick(f *host.File, name string) (bool, error) {
	switch {
	case a.profiles[name] != nil:
		return f.AddProfile(name), nil
	case a.modules[name] != nil:
		return f.AddModule(name), nil
	}
	return false, fmt.Errorf("no module or profile named %q", name)
}

func (a *app) cmdOff(args []string) error {
	var o opts
	fs := a.flags("off", &o, true, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: arcus off [-f] [-y] [-n] <module|profile>")
	}
	name := fs.Arg(0)
	return a.change(&o, false, func(f *host.File) error {
		if a.profiles[name] != nil {
			if !f.RemoveProfile(name) {
				return fmt.Errorf("profile %q is not in the host file", name)
			}
			return nil
		}
		return a.offModule(f, name, o.force)
	})
}

// offModule takes a module out of the host file. A module that a profile
// brings in can't be turned off on its own: edit the profile, or turn the
// profile off.
func (a *app) offModule(f *host.File, name string, force bool) error {
	selected, via, err := a.profiles.Expand(f.Profiles, f.Modules)
	if err != nil {
		return err
	}
	desired, err := a.modules.Resolve(selected)
	if err != nil {
		return err
	}
	if !slices.Contains(desired, name) {
		return fmt.Errorf("module %q is not on", name)
	}
	dependents := a.modules.Dependents(name, selected)
	if len(dependents) > 0 && !force {
		return fmt.Errorf("%s require %q; turn them off first, or use -f to turn them off too", strings.Join(dependents, ", "), name)
	}
	for _, m := range append([]string{name}, dependents...) {
		if !slices.Contains(selected, m) {
			continue // only pulled in by requires
		}
		if from := via[m]; from != profile.Host {
			return fmt.Errorf("%q comes from profile %q; remove it from %s, or turn the profile off", m, from, a.profiles[from].Path)
		}
		f.RemoveModule(m)
	}
	if in, err := a.selection(f); err == nil && slices.Contains(in.Desired, name) {
		return fmt.Errorf("module %q is still required by the host file", name)
	}
	return nil
}

func (a *app) cmdApply(args []string) error {
	var o opts
	fs := a.flags("apply", &o, true, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: arcus apply [-f] [-y] [-n]")
	}
	return a.change(&o, false, nil)
}

// cmdPlan shows what apply would do, or on for the given modules or profiles.
func (a *app) cmdPlan(args []string) error {
	var o opts
	fs := a.flags("plan", &o, false, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	o.dry = true
	names := fs.Args()
	return a.change(&o, len(names) > 0, func(f *host.File) error {
		for _, name := range names {
			if _, err := a.pick(f, name); err != nil {
				return err
			}
		}
		return nil
	})
}

// change is the shared flow of on, off, apply, plan, rebuild and rollback:
// edit the desired set, plan, show, confirm, run, and record the host file
// on success. A missing host file is created only when create is set (on,
// rollback); for apply it would mean turning everything off. Past the
// confirmation, the command gets an entry in the state history.
func (a *app) change(o *opts, create bool, edit func(*host.File) error) (err error) {
	if err := a.load(o); err != nil {
		return err
	}
	lock, err := a.lockUser(!o.dry)
	if err != nil {
		return err
	}
	defer lock.Release()
	defer func() { a.record(err != nil) }()

	path, err := a.hostPath()
	if err != nil {
		return err
	}
	f, err := host.Load(path)
	switch {
	case errors.Is(err, iofs.ErrNotExist) && create:
		f = host.New(path)
	case errors.Is(err, iofs.ErrNotExist):
		return fmt.Errorf("no host file at %s ('arcus on <module>' creates it)", path)
	case err != nil:
		return err
	}

	// A restack interrupted in either half must be released by doctor before
	// any layer changes; checked before planning, so plan and -n say so too.
	for _, h := range []*half{a.systemHalf(), a.userHalf()} {
		if err := h.layer.CheckHold(); err != nil {
			return err
		}
	}

	beforeProfiles, beforeModules := slices.Clone(f.Profiles), slices.Clone(f.Modules)
	if edit != nil {
		if err := edit(f); err != nil {
			return err
		}
	}
	in, err := a.selection(f)
	if err != nil {
		return err
	}
	var notes []string
	steps, err := a.plan(in, func(n string) { notes = append(notes, n) })
	if err != nil {
		return err
	}
	a.printPlan(steps)
	for _, n := range notes {
		fmt.Fprintf(a.stdout, "  = %s\n", n)
	}
	if o.dry {
		return nil
	}

	hostChanged := !slices.Equal(beforeProfiles, f.Profiles) || !slices.Equal(beforeModules, f.Modules) || a.recreateHost
	if len(steps) > 0 || a.confirmHost && hostChanged {
		if !o.yes && !a.confirm("Proceed?") {
			return errors.New("cancelled, nothing was changed")
		}
	}
	if len(steps) > 0 || hostChanged {
		if err := a.begin(); err != nil {
			return err
		}
	}
	if len(steps) > 0 {
		if err := a.execute(steps, in, o); err != nil {
			return err
		}
		fmt.Fprintln(a.stdout, "Done.")
	}
	if hostChanged {
		if err := f.Save(); err != nil {
			return err
		}
		fmt.Fprintf(a.stdout, "Updated %s.\n", path)
	}
	return nil
}

// hostSelection loads this machine's host file and resolves what it selects.
func (a *app) hostSelection(o *opts) (plan.Input, error) {
	path, err := a.hostPath()
	if err != nil {
		return plan.Input{}, err
	}
	f, err := host.Load(path)
	if errors.Is(err, iofs.ErrNotExist) {
		return plan.Input{}, fmt.Errorf("no host file at %s ('arcus on <module>' creates it)", path)
	}
	if err != nil {
		return plan.Input{}, err
	}
	in, err := a.selection(f)
	if err != nil {
		return plan.Input{}, fmt.Errorf("%s: %w", path, err)
	}
	return in, nil
}

// selection expands the host file's profiles and modules and resolves
// their requirements.
func (a *app) selection(f *host.File) (plan.Input, error) {
	selected, _, err := a.profiles.Expand(f.Profiles, f.Modules)
	if err != nil {
		return plan.Input{}, err
	}
	return a.input(selected)
}

// input resolves the requirements of selected modules.
func (a *app) input(selected []string) (plan.Input, error) {
	desired, err := a.modules.Resolve(selected)
	if err != nil {
		if slices.Contains(selected, machine.Name) && a.modules[machine.Name] == nil {
			return plan.Input{}, fmt.Errorf("%w; 'arcus machine' writes the machine module", err)
		}
		return plan.Input{}, err
	}
	return plan.Input{Desired: desired, Modules: a.modules, Protected: a.cfg.Protected, Repository: a.packages.Name(), Rebuild: a.rebuild}, nil
}

// needs reports whether kind has to be queried: something declares or owns it.
func needs(in plan.Input, st *state.State, kind string) bool {
	if !in.Supports(kind) {
		return false
	}
	if len(st.Owned[kind]) > 0 {
		return true
	}
	for _, names := range in.Declares(kind) {
		if len(names) > 0 {
			return true
		}
	}
	return false
}

// present queries what of kind is on the system right now.
func (a *app) present(kind string) (map[string]bool, error) {
	switch kind {
	case state.Pacman, state.Apt, state.AUR, state.Local:
		return a.packages.Installed()
	case state.SystemUnits:
		return system.EnabledUnits(a.root, a.unitDirs(false))
	case state.UserUnits:
		return system.EnabledUnits(a.root, a.unitDirs(true))
	case state.Groups:
		return system.Groups(a.user)
	case state.HomeDirs:
		return a.homeDirs()
	case state.HomeLinks:
		return a.homeLinks()
	case state.HomeAppImages:
		// Every recorded AppImage counts as present, so one that changed is
		// handed over rather than dropped; the plan sorts out which go.
		return nil, nil
	}
	return nil, fmt.Errorf("unknown kind %q", kind)
}

// homeDirs reports which of the home directories that a module lists or
// the user half records exist.
func (a *app) homeDirs() (map[string]bool, error) {
	st, err := a.userHalf().loadState()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, m := range a.modules {
		names = append(names, m.Dirs...)
	}
	for _, owned := range st.Owned[state.HomeDirs] {
		names = append(names, owned...)
	}
	present := map[string]bool{}
	for _, n := range names {
		if info, err := os.Stat(filepath.Join(a.paths.Home, n)); err == nil && info.IsDir() {
			present[n] = true
		}
	}
	return present, nil
}

// homeLinks reports which of the home links that a module lists or the
// user half records exist and point at their target.
func (a *app) homeLinks() (map[string]bool, error) {
	st, err := a.userHalf().loadState()
	if err != nil {
		return nil, err
	}
	var names []string
	for _, m := range a.modules {
		names = append(names, m.LinkNames()...)
	}
	for _, owned := range st.Owned[state.HomeLinks] {
		names = append(names, owned...)
	}
	present := map[string]bool{}
	for _, n := range names {
		p, target, ok := module.SplitLink(n)
		if !ok {
			continue
		}
		if got, err := os.Readlink(filepath.Join(a.paths.Home, p)); err == nil && got == filepath.Join(a.paths.Home, target) {
			present[n] = true
		}
	}
	return present, nil
}

// situation loads a half's state and queries what its plan depends on. When
// aurRemoved is set (system half during planning before AURRemove runs), those
// direct AUR removals are projected out of Installed and RequiredBy so the
// planned Packages steps match what root sees after AURRemove.
func (a *app) situation(in plan.Input, h *half, aurRemoved map[string]bool) (plan.Half, error) {
	st, err := h.loadState()
	if err != nil {
		return plan.Half{}, err
	}
	s := plan.Half{State: st, Layer: h.layer}
	// Each query runs only if one of its kinds is declared or owned.
	// System includes AUR so adoptInfo sees installed AUR packages even
	// when no pacman or own-build packages are declared or owned.
	type query struct {
		kinds []string
		into  *map[string]bool
	}
	queries := []query{{[]string{state.AUR}, &s.Installed}, {[]string{state.UserUnits}, &s.Units},
		{[]string{state.HomeDirs}, &s.Dirs}, {[]string{state.HomeLinks}, &s.Links}}
	leavingKinds := []string{state.AUR}
	if h.name == "system" {
		leavingKinds = []string{state.Pacman, state.Local}
		queries = []query{{[]string{in.RepositoryKind(), state.Local, state.AUR}, &s.Installed},
			{[]string{state.SystemUnits}, &s.Units}, {[]string{state.Groups}, &s.Groups}}
	}
	for _, q := range queries {
		if !slices.ContainsFunc(q.kinds, func(k string) bool { return needs(in, st, k) }) {
			continue
		}
		m, err := a.present(q.kinds[0])
		if err != nil {
			return plan.Half{}, err
		}
		*q.into = m
	}
	for n := range aurRemoved {
		delete(s.Installed, n)
	}
	// What depends on the packages this plan would remove, so those that
	// other packages still need can stay.
	var leaving []string
	for _, k := range leavingKinds {
		leaving = append(leaving, in.Removals(st, k, s.Installed)...)
	}
	if len(leaving) > 0 {
		if s.RequiredBy, err = system.RequiredBy(leaving); err != nil {
			return plan.Half{}, err
		}
		if len(aurRemoved) > 0 {
			for pkg, by := range s.RequiredBy {
				s.RequiredBy[pkg] = slices.DeleteFunc(by, func(n string) bool { return aurRemoved[n] })
			}
		}
	}
	if h.name == "system" {
		if err := a.adoptInfo(in, &s); err != nil {
			return plan.Half{}, err
		}
	}
	unitKind, user := state.UserUnits, true
	if h.name == "system" {
		unitKind, user = state.SystemUnits, false
	}
	if leavingUnits := in.Removals(st, unitKind, s.Units); len(leavingUnits) > 0 {
		if err := a.unitTeardownInfo(in, &s, a.unitDirs(user), unitKind, leavingUnits); err != nil {
			return plan.Half{}, err
		}
	}
	return s, nil
}

// unitTeardownInfo fills the Also= and installability metadata plan.unitRemovals
// needs when a half is releasing units. It over-approximates over leavingUnits
// rather than duplicating S so only package plan defines staying coverage.
func (a *app) unitTeardownInfo(in plan.Input, s *plan.Half, dirs []string, kind string, leaving []string) error {
	if len(dirs) > 0 {
		s.UnitDir = dirs[0]
	}
	s.UnitAlso = map[string][]string{}
	s.UnitDisable = map[string]system.DisableImpact{}
	s.UnitInstallable = map[string]bool{}
	s.UnitLinked = map[string]bool{}

	declares := in.Declares(kind)
	for _, mod := range in.Desired {
		for _, u := range declares[mod] {
			if _, ok := s.UnitAlso[u]; ok {
				continue
			}
			all, err := system.WithAlso(a.root, dirs, []string{u})
			if err != nil {
				return err
			}
			if len(all) > 1 {
				s.UnitAlso[u] = all[1:]
			} else {
				s.UnitAlso[u] = nil
			}
		}
	}
	for _, u := range leaving {
		imp, err := system.DisableClosure(a.root, dirs, s.Units, u)
		if err != nil {
			return err
		}
		s.UnitDisable[u] = imp
	}
	// On permission errors in non-root planning, treat collateral as
	// installable so user-side planning doesn't falsely block while root
	// exec-system re-checks with full sight.
	for _, u := range leaving {
		for tpl := range s.UnitDisable[u].Templates {
			if _, ok := s.UnitLinked[tpl]; !ok {
				linked, err := system.IsLinkedUnit(a.root, dirs, tpl)
				if err != nil {
					return err
				}
				s.UnitLinked[tpl] = linked
			}
		}
		for _, cand := range s.UnitDisable[u].Units {
			if !s.Units[cand] {
				continue
			}
			if _, ok := s.UnitInstallable[cand]; !ok {
				inst, err := system.Installable(a.root, dirs, cand)
				if errors.Is(err, iofs.ErrPermission) {
					inst = true
				} else if err != nil {
					return err
				}
				s.UnitInstallable[cand] = inst
			}
			if _, ok := s.UnitLinked[cand]; !ok {
				linked, err := system.IsLinkedUnit(a.root, dirs, cand)
				if err != nil {
					return err
				}
				s.UnitLinked[cand] = linked
			}
		}
	}
	return nil
}

// adoptInfo reads what marking the packages to take over needs: the user
// half's state, when a module lists an AUR package that is installed, then
// which packages are explicitly installed, when anything is taken over.
func (a *app) adoptInfo(in plan.Input, s *plan.Half) error {
	for _, names := range in.Declares(state.AUR) {
		if slices.ContainsFunc(names, func(n string) bool { return s.Installed[n] }) {
			st, err := a.userHalf().loadState()
			if err != nil {
				return err
			}
			s.User = st
			break
		}
	}
	if len(plan.Adopted(in, *s)) == 0 {
		return nil
	}
	var err error
	s.Explicit, err = a.packages.Explicit()
	return err
}

// systemPlan plans the system half, including the removal of installed
// packages that the packages it installs conflict with. When stage is
// SystemTeardown or SystemSetup, conflict queries are skipped because those
// stages never emit RemoveConflicting. When batch isn't nil, it installs only
// the own builds it names: the root stage of one batch (see plan.Local).
func (a *app) systemPlan(in plan.Input, h *half, stage plan.Stage, batch []string, aurRemoved map[string]bool) (plan.Half, []plan.Step, error) {
	sit, err := a.situation(in, h, aurRemoved)
	if err != nil {
		return sit, nil, err
	}
	steps, err := plan.System(in, sit)
	if err != nil {
		return sit, nil, err
	}
	if stage == plan.SystemTeardown || stage == plan.SystemSetup {
		return sit, steps, nil
	}
	if batch != nil {
		steps = slices.DeleteFunc(steps, func(s plan.Step) bool {
			return s.Op == plan.InstallLocal && !slices.Contains(batch, s.Names[0])
		})
	}
	var repo, release []string
	var removal *plan.Step
	var local []plan.Step
	for i := range steps {
		s := &steps[i]
		switch s.Op {
		case plan.Install:
			repo = append(repo, s.Names...)
		case plan.Remove:
			removal, release = s, s.Names
		case plan.InstallLocal:
			local = append(local, *s)
		}
	}
	kept, err := a.packages.Check(repo, release)
	if err != nil {
		return sit, nil, err
	}
	if removal != nil && len(kept) > 0 {
		removal.Kept = append(removal.Kept, kept...)
		removal.Names = slices.DeleteFunc(removal.Names, func(n string) bool { return slices.Contains(kept, n) })
	}
	if !in.Supports(state.Pacman) {
		return sit, steps, nil
	}
	if len(repo) == 0 && len(local) == 0 {
		return sit, steps, nil
	}
	if sit.Packages, err = system.Info("-Qi"); err != nil {
		return sit, nil, err
	}
	if len(aurRemoved) > 0 {
		for n := range aurRemoved {
			delete(sit.Packages, n)
		}
		for q, p := range sit.Packages {
			if len(p.RequiredBy) > 0 {
				p.RequiredBy = slices.DeleteFunc(p.RequiredBy, func(n string) bool { return aurRemoved[n] })
				sit.Packages[q] = p
			}
		}
	}
	sit.Incoming = map[string]system.Package{}
	if len(repo) > 0 {
		if sit.Incoming, err = system.Info("-Si", repo...); err != nil {
			return sit, nil, err
		}
	}
	for _, s := range local {
		pkg := s.Names[0]
		info, ok, err := a.localInfo(s)
		if err != nil {
			return sit, nil, err
		}
		if ok {
			sit.Incoming[pkg] = info
		}
	}
	steps, err = plan.Conflicts(in, sit, steps)
	return sit, steps, err
}

// localInfo returns what an own build will provide, conflict with and
// need: from its package when it is already built from this recipe and
// won't be rebuilt, otherwise from its PKGBUILD, with what building it
// needs. The root process doesn't run a PKGBUILD, so before the build it
// reports nothing; only the stage after the build installs it, from the
// package.
func (a *app) localInfo(s plan.Step) (system.Package, bool, error) {
	pkg := s.Names[0]
	rebuilt := a.euid != 0 && slices.Contains(a.rebuild, pkg)
	if file, err := a.packageFile(pkg, s.Recipe); err == nil && !rebuilt {
		info, err := system.Info("-Qip", file)
		if err != nil {
			return system.Package{}, false, err
		}
		p, ok := info[pkg]
		return p, ok, nil
	}
	if a.euid == 0 {
		return system.Package{}, false, nil
	}
	m := a.modules[s.Module]
	if m == nil {
		return system.Package{}, false, fmt.Errorf("module %q does not exist", s.Module)
	}
	p, err := system.SrcInfo(m.RecipeDir(pkg), pkg)
	return p, err == nil, err
}

// plan computes the steps of both halves. The system half is read under a
// shared lock, which is released again before any root step runs. note, if
// not nil, receives what the user plan leaves alone that is worth saying,
// as plan.Half.Note describes.
func (a *app) plan(in plan.Input, note func(string)) ([]plan.Step, error) {
	sh := a.systemHalf()
	lock, err := sh.lock(false)
	if err != nil {
		return nil, err
	}
	defer lock.Release()

	us, err := a.situation(in, a.userHalf(), nil)
	if err != nil {
		return nil, err
	}
	us.Note = note
	usr, err := plan.User(in, us)
	if err != nil {
		return nil, err
	}
	sit, sys, err := a.systemPlan(in, sh, 0, nil, aurRemovedFrom(usr))
	if err != nil {
		return nil, err
	}
	steps := plan.Merge(sys, usr)
	if note != nil {
		for _, name := range in.Desired {
			for _, skipped := range skippedPackages(in.Modules[name], in.RepositoryKind()) {
				note(name + ": " + skipped)
			}
		}
	}
	return plan.Local(in, sit, steps)
}

// aurRemovedFrom returns the AUR packages the user plan will uninstall
// (excluding Kept), so systemPlan sees the system as AURRemove leaves it.
func aurRemovedFrom(steps []plan.Step) map[string]bool {
	var removed map[string]bool
	for _, s := range steps {
		if s.Stage == plan.AURRemove && s.Op == plan.Remove && len(s.Names) > 0 {
			if removed == nil {
				removed = make(map[string]bool, len(s.Names))
			}
			for _, n := range s.Names {
				removed[n] = true
			}
		}
	}
	return removed
}

func (a *app) printPlan(steps []plan.Step) {
	if len(steps) == 0 {
		fmt.Fprintln(a.stdout, "Nothing to do.")
		return
	}
	for _, s := range steps {
		who := "user"
		if s.Stage.Root() {
			who = "root"
		}
		fmt.Fprintf(a.stdout, "%s  %s\n", who, describe(s))
		for _, c := range s.Changes {
			fmt.Fprintf(a.stdout, "        %s\n", c)
			if s.Stage.Root() && c[0] == '~' {
				a.printDiff(c[2:])
			}
		}
	}
}

var kindNames = map[string]string{
	state.Pacman: "packages", state.Apt: "apt packages", state.AUR: "AUR packages", state.Local: "own builds",
	state.SystemUnits: "system units", state.UserUnits: "user units", state.Groups: "groups", state.HomeDirs: "home directories", state.HomeLinks: "home links",
	state.HomeAppImages: "AppImages",
}

func describe(s plan.Step) string {
	files, units := "home files", "user units"
	if s.Stage.Root() {
		files, units = "system files", "system units"
	}
	pkgs := "AUR packages"
	if name := kindNames[s.Kind()]; name != "" {
		pkgs = name
	}
	names := strings.Join(s.Names, " ")
	now := ""
	switch {
	case s.Now && s.Op == plan.Enable:
		now = " (and start them)"
	case s.Now && s.Op == plan.Disable:
		now = " (and stop them)"
	}

	switch s.Op {
	case plan.LayerOff:
		return fmt.Sprintf("remove the %s of %s", files, s.Module)
	case plan.LayerOn:
		return fmt.Sprintf("deploy the %s of %s", files, s.Module)
	case plan.Restack:
		return fmt.Sprintf("redeploy the %s from %s up, in order: %s", files, s.Module, names)
	case plan.Remove, plan.RemoveLocal:
		what := pkgs
		if s.Op == plan.RemoveLocal {
			what = "own builds"
		}
		if len(s.Names) == 0 {
			return fmt.Sprintf("keep %s that other packages need, marked as dependencies: %s", what, strings.Join(s.Kept, " "))
		}
		desc := fmt.Sprintf("remove %s: %s", what, names)
		if len(s.Kept) > 0 {
			desc += fmt.Sprintf("; keep %s, which other packages need, as dependencies", strings.Join(s.Kept, " "))
		}
		return desc
	case plan.Install:
		return fmt.Sprintf("install %s for %s: %s", pkgs, s.Module, names)
	case plan.Disable:
		if len(s.Names) == 0 {
			return fmt.Sprintf("keep %s of %s that another module's units enable: %s", units, s.Module, strings.Join(s.Kept, " "))
		}
		desc := fmt.Sprintf("disable %s of %s: %s%s", units, s.Module, names, now)
		if len(s.Kept) > 0 {
			desc += fmt.Sprintf("; keep %s, which another module's units enable", strings.Join(s.Kept, " "))
		}
		return desc
	case plan.ReEnable:
		return fmt.Sprintf("re-enable %s disabled with another unit: %s", units, names)
	case plan.Enable:
		return fmt.Sprintf("enable %s for %s: %s%s", units, s.Module, names, now)
	case plan.Leave:
		return fmt.Sprintf("remove you from groups: %s", names)
	case plan.Join:
		return fmt.Sprintf("add you to groups for %s: %s", s.Module, names)
	case plan.Mkdir:
		return fmt.Sprintf("create home directories for %s: %s", s.Module, names)
	case plan.Rmdir:
		return fmt.Sprintf("remove home directories that are empty: %s", names)
	case plan.Link:
		return fmt.Sprintf("create home links for %s: %s", s.Module, strings.Join(s.Names, ", "))
	case plan.Unlink:
		return fmt.Sprintf("remove home links that still point at their target: %s", strings.Join(s.Names, ", "))
	case plan.InstallAppImage:
		return fmt.Sprintf("download the pinned AppImage for %s: %s", s.Module, names)
	case plan.RemoveAppImage:
		if len(s.Names) == 0 {
			return "update the records of AppImages:"
		}
		return fmt.Sprintf("remove AppImages that arcus installed: %s", names)
	case plan.BuildLocal:
		return fmt.Sprintf("build %s from %s/pkg/%s", names, s.Module, names)
	case plan.InstallLocal:
		return fmt.Sprintf("install own build for %s: %s", s.Module, names)
	case plan.RemoveConflicting:
		return fmt.Sprintf("remove packages that conflict with what is installed next: %s", names)
	case plan.HandOver:
		return fmt.Sprintf("update the record of %s that nothing removes:", kindNames[s.Of])
	case plan.Adopt:
		return fmt.Sprintf("take over %s for %s (already there): %s", kindNames[s.Of], s.Module, names)
	case plan.MarkAdopted:
		return fmt.Sprintf("mark the packages to take over as explicitly installed: %s", names)
	case plan.MarkExplicit:
		return fmt.Sprintf("mark as explicitly installed (a module lists them or they are protected): %s", names)
	case plan.MarkDeps:
		return fmt.Sprintf("mark as dependencies (no module lists them; other packages need them): %s", names)
	case plan.RemoveUnlisted:
		if s.Kind() == state.Apt {
			return fmt.Sprintf("remove autoremovable packages no module lists: %s", names)
		}
		return fmt.Sprintf("remove packages no module lists, with the dependencies nothing else needs: %s", names)
	}
	return s.Op
}

// execute runs the steps stage by stage: user stages in this process, root
// stages through one sudo call each.
func (a *app) execute(steps []plan.Step, in plan.Input, o *opts) error {
	uh := a.userHalf()
	for _, group := range plan.ByStage(steps) {
		if err := a.ctx.Err(); err != nil {
			return fmt.Errorf("interrupted before %s steps: %w", group[0].Stage.Name(), err)
		}
		stage := group[0].Stage
		if stage.Root() {
			args := []string{
				"-stage", strconv.Itoa(int(stage)), "-hash", plan.Hash(group),
				"-home", a.paths.Home, "-config", a.paths.Config, "-cache", a.paths.Cache,
				"-state", a.paths.UserState,
			}
			if stage == plan.LocalPackages {
				var names []string
				for _, s := range group {
					if s.Op == plan.InstallLocal {
						names = append(names, s.Names...)
					}
				}
				args = append(args, "-local", strings.Join(names, ","))
			}
			if len(a.rebuild) > 0 {
				args = append(args, "-rebuild", strings.Join(a.rebuild, ","))
			}
			if o.force {
				args = append(args, "-f")
			}
			args = append(append(args, "--"), in.Desired...)
			if err := a.sudo(args); err != nil {
				return fmt.Errorf("%s steps failed: %w", stage.Name(), err)
			}
			continue
		}

		st, err := uh.loadState()
		if err != nil {
			return err
		}
		r := &system.Runner{Stdin: a.stdin, Stdout: a.stdout, Stderr: a.stderr, NoConfirm: o.yes}
		if err := a.runSteps(uh, st, group, in, r, o.force); err != nil {
			return fmt.Errorf("%s steps failed: %w", stage.Name(), err)
		}
	}
	return nil
}

// runSteps carries out the steps of one stage in one half, saving the state
// after every change.
func (a *app) runSteps(h *half, st *state.State, steps []plan.Step, in plan.Input, r *system.Runner, force bool) error {
	save := func() error { return st.Save(h.statePath()) }
	off := func(name string) error {
		if err := h.layer.Deactivate(a.ctx, name, st.Modules, force); err != nil {
			return err
		}
		st.Modules = slices.DeleteFunc(st.Modules, func(p string) bool { return p == name })
		return save()
	}
	on := func(name string) error {
		if err := h.layer.Activate(a.ctx, name, st.Modules); err != nil {
			return err
		}
		st.Modules = append(st.Modules, name)
		return save()
	}

	for i := 0; i < len(steps); i++ {
		if err := a.ctx.Err(); err != nil {
			return err
		}
		s := steps[i]
		// Consecutive steps of one operation run together.
		j := i + 1
		for j < len(steps) && steps[j].Op == s.Op {
			j++
		}

		switch s.Op {
		case plan.LayerOff:
			if err := off(s.Module); err != nil {
				return err
			}
		case plan.LayerOn:
			if err := on(s.Module); err != nil {
				return err
			}
		case plan.Restack:
			pos := slices.Index(st.Modules, s.Module)
			if pos < 0 {
				return fmt.Errorf("module %q has no %s layer to redeploy", s.Module, h.name)
			}
			upper := slices.Clone(st.Modules[pos:])
			if err := h.layer.Hold(); err != nil {
				return err
			}
			err := func() error {
				for k := len(upper) - 1; k >= 0; k-- {
					if err := off(upper[k]); err != nil {
						return err
					}
				}
				for _, name := range s.Names {
					if err := on(name); err != nil {
						return err
					}
				}
				return nil
			}()
			// Released on failure too, so the directories of the layers that
			// stayed off go as they would have without the hold. Those of an
			// activation whose rollback was incomplete pass to its ledger.
			if err := errors.Join(err, h.layer.Release()); err != nil {
				return err
			}
		case plan.BuildLocal:
			if err := a.build(s, r); err != nil {
				return err
			}
		case plan.InstallLocal:
			if err := a.installLocal(st, steps[i:j], r, save); err != nil {
				return err
			}
			i = j - 1
		case plan.RemoveConflicting:
			// Recorded for no module; the root process planned them again
			// from the system as it is and matched the confirmed hash.
			if err := r.PacmanRemoveConflicting(s.Names); err != nil {
				return err
			}
		case plan.Install, plan.Enable, plan.Join, plan.Mkdir, plan.Link:
			if err := a.add(st, steps[i:j], r, save); err != nil {
				return err
			}
			i = j - 1
		case plan.InstallAppImage:
			if err := a.appImage(h, st, s, in, save); err != nil {
				return err
			}
		case plan.Disable:
			var reEnable []string
			if j < len(steps) && steps[j].Op == plan.ReEnable {
				reEnable = steps[j].Names
			}
			if err := a.disableUnits(st, steps[i:j], reEnable, in, r, save); err != nil {
				return err
			}
			if len(reEnable) > 0 {
				i = j
			} else {
				i = j - 1
			}
		case plan.Remove, plan.RemoveLocal, plan.Leave, plan.Rmdir, plan.Unlink, plan.RemoveAppImage:
			if err := a.remove(st, steps[i:j], in, r, save); err != nil {
				return err
			}
			i = j - 1
		case plan.Adopt:
			if s.Of == state.HomeAppImages {
				if err := a.appImage(h, st, s, in, save); err != nil {
					return err
				}
				continue
			}
			present, err := a.present(s.Kind())
			if err != nil {
				return err
			}
			st.Own(s.Kind(), s.Module, slices.DeleteFunc(slices.Clone(s.Names), func(n string) bool { return !present[n] }))
			if err := save(); err != nil {
				return err
			}
		case plan.MarkAdopted:
			if err := a.packages.Mark(r, true, s.Names); err != nil {
				return err
			}
		case plan.HandOver:
			present, err := a.present(s.Kind())
			if err != nil {
				return err
			}
			if got := in.Removals(st, s.Kind(), present); len(got) > 0 {
				return fmt.Errorf("the %s to remove changed since the plan was shown (now %v); run the command again", s.Kind(), got)
			}
			in.Reconcile(st, s.Kind(), present)
			if err := save(); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unknown step %q", s.Op)
		}
	}
	return nil
}

// add installs, enables or joins, then records what was actually added
// (absent before, present after) for each step's module. Packages go in
// one transaction. What was added is recorded even if the command failed
// halfway, so nothing arcus added is ever lost track of.
func (a *app) add(st *state.State, steps []plan.Step, r *system.Runner, save func() error) error {
	kind := steps[0].Kind()
	before, err := a.present(kind)
	if err != nil {
		return err
	}

	var all []string
	for _, s := range steps {
		all = append(all, s.Names...)
	}
	var runErr error
	switch steps[0].Op {
	case plan.Install:
		if kind == state.AUR {
			runErr = r.AURInstall(a.cfg.AURHelper, all)
		} else {
			runErr = a.packages.Install(r, all)
		}
	case plan.Enable:
		for _, s := range steps {
			if runErr = r.Enable(kind == state.UserUnits, s.Names, s.Now); runErr != nil {
				break
			}
		}
	case plan.Join:
		for _, g := range all {
			if runErr = r.JoinGroup(a.user, g); runErr != nil {
				break
			}
		}
	case plan.Mkdir:
		for _, d := range all {
			if runErr = os.MkdirAll(filepath.Join(a.paths.Home, d), 0o755); runErr != nil {
				break
			}
		}
	case plan.Link:
		for _, n := range all {
			if runErr = a.link(n); runErr != nil {
				break
			}
		}
	}

	after, err := a.present(kind)
	if err != nil {
		return errors.Join(runErr, err)
	}
	for _, s := range steps {
		st.Own(kind, s.Module, state.Added(s.Names, before, after))
	}
	return errors.Join(runErr, save())
}

// remove uninstalls, disables or leaves what reconciling ownership releases.
// It refuses if that is no longer exactly what the plan showed.
func (a *app) remove(st *state.State, steps []plan.Step, in plan.Input, r *system.Runner, save func() error) error {
	kind := steps[0].Kind()
	present, err := a.present(kind)
	if err != nil {
		return err
	}
	var want, remove, kept []string
	for _, s := range steps {
		remove = append(remove, s.Names...)
		kept = append(kept, s.Kept...)
	}
	want = slices.Concat(remove, kept)
	got := in.Removals(st, kind, present)
	if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(want))) {
		return fmt.Errorf("the %s to remove changed since the plan was shown (now %v); run the command again", kind, got)
	}

	switch steps[0].Op {
	case plan.Remove, plan.RemoveLocal:
		repo := kind != state.AUR
		if len(kept) > 0 {
			if repo {
				err = a.packages.Mark(r, false, kept)
			} else {
				err = r.AURMarkDeps(a.cfg.AURHelper, kept)
			}
		}
		if err == nil && len(remove) > 0 {
			if repo {
				err = a.packages.Remove(r, remove)
			} else {
				err = r.AURRemove(a.cfg.AURHelper, remove)
			}
		}
	case plan.Leave:
		for _, g := range want {
			if err = r.LeaveGroup(a.user, g); err != nil {
				break
			}
		}
	case plan.Unlink:
		// Only links that still point at their target go; anything else
		// there now is the user's.
		for _, n := range want {
			p, target, _ := module.SplitLink(n)
			host := filepath.Join(a.paths.Home, p)
			if got, rerr := os.Readlink(host); rerr == nil && got == filepath.Join(a.paths.Home, target) {
				if err = os.Remove(host); err != nil {
					break
				}
			}
		}
	case plan.RemoveAppImage:
		// Only the names the plan removes, each once more as arcus
		// recorded it; anything else stays. Turning off never stops here:
		// the records go either way.
		h := a.userHalf()
		for _, p := range steps[0].Names {
			path := filepath.Join(a.paths.Home, p)
			if h.layer.SymlinkedParent(path) != "" || !appimage.Removable(path, st.AppImages[p]) {
				if _, err := os.Lstat(path); err == nil {
					fmt.Fprintf(a.stderr, "warning: ~/%s changed since the plan was shown; it stays\n", p)
				}
				continue
			}
			if err := os.Remove(path); err != nil {
				fmt.Fprintf(a.stderr, "warning: removing ~/%s: %v; it stays\n", p, err)
			}
		}
	case plan.Rmdir:
		// Only empty ones go; a directory with files in it is left alone.
		for _, d := range want {
			if rmErr := os.Remove(filepath.Join(a.paths.Home, d)); rmErr != nil && !errors.Is(rmErr, syscall.ENOTEMPTY) && !errors.Is(rmErr, syscall.EEXIST) {
				err = rmErr
				break
			}
		}
	}
	if err != nil {
		// The record stays; the next run sees what is gone and converges.
		return err
	}
	in.Reconcile(st, kind, present)
	if kind == state.Local {
		for _, n := range want {
			delete(st.Built, n)
		}
	}
	return save()
}

// disableUnits disables released units and unconditionally restores any
// collateral staying units in reEnable once any disable has been attempted,
// even if a later disable fails or context cancellation arrives. Ownership is
// reconciled and saved only after both disable and restoration succeed.
func (a *app) disableUnits(st *state.State, steps []plan.Step, reEnable []string, in plan.Input, r *system.Runner, save func() error) error {
	kind := steps[0].Kind()
	user := kind == state.UserUnits
	present, err := a.present(kind)
	if err != nil {
		return err
	}
	var want []string
	for _, s := range steps {
		want = append(want, s.Names...)
		want = append(want, s.Kept...)
	}
	want = slices.Compact(slices.Sorted(slices.Values(want)))
	got := slices.Compact(slices.Sorted(slices.Values(in.Removals(st, kind, present))))
	if !slices.Equal(got, want) {
		return fmt.Errorf("the %s to remove changed since the plan was shown (now %v); run the command again", kind, got)
	}

	var ran bool
	var disableErr error
	for _, s := range steps {
		if len(s.Names) == 0 {
			continue
		}
		ran = true
		if disableErr = r.Disable(user, s.Names, s.Now); disableErr != nil {
			break
		}
	}
	var reEnableErr error
	if ran && len(reEnable) > 0 {
		reEnableErr = a.reEnableUnits(kind, reEnable, r)
	}
	if disableErr != nil || reEnableErr != nil {
		return errors.Join(disableErr, reEnableErr)
	}
	in.Reconcile(st, kind, present)
	return save()
}

// reEnableUnits runs systemctl enable (never --now) on names and verifies each
// unit is enabled afterwards, naming any still-disabled units with the exact
// recovery command.
func (a *app) reEnableUnits(kind string, names []string, r *system.Runner) error {
	user := kind == state.UserUnits
	enableErr := r.Enable(user, names, false)
	after, presentErr := a.present(kind)
	if presentErr != nil {
		return errors.Join(enableErr, presentErr)
	}
	var missing []string
	for _, u := range names {
		if !after[u] {
			missing = append(missing, u)
		}
	}
	if len(missing) > 0 {
		cmd := "systemctl enable " + strings.Join(missing, " ")
		if user {
			cmd = "systemctl --user enable " + strings.Join(missing, " ")
		}
		return errors.Join(enableErr, fmt.Errorf("units still disabled after re-enable: %s; run '%s'", strings.Join(missing, " "), cmd))
	}
	return enableErr
}

// link creates a home link, and its parent directories. It refuses to
// replace anything already at the path, and refuses if any ledger records
// deployed files at, below, or above the path.
func (a *app) link(name string) error {
	p, target, ok := module.SplitLink(name)
	if !ok {
		return fmt.Errorf("bad link %q", name)
	}
	host := filepath.Join(a.paths.Home, p)
	mods, err := a.userHalf().layer.LedgerCollisions(host, nil)
	if err != nil {
		return err
	}
	if len(mods) > 0 {
		pronoun := mods[0]
		if len(mods) > 1 {
			pronoun = "them"
		}
		return fmt.Errorf("~/%s has files deployed by %s; turn %s off or drop the link instead of moving it away", p, strings.Join(mods, ", "), pronoun)
	}
	if _, err := os.Lstat(host); err == nil {
		return fmt.Errorf("~/%s already exists and isn't a link to ~/%s: move it away, then apply again", p, target)
	} else if !errors.Is(err, iofs.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(host), 0o755); err != nil {
		return err
	}
	return os.Symlink(filepath.Join(a.paths.Home, target), host)
}
