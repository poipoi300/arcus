package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	iofs "io/fs"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/grunclepug/arcus/examples"
	"github.com/grunclepug/arcus/internal/host"
	"github.com/grunclepug/arcus/internal/layer"
	"github.com/grunclepug/arcus/internal/machine"
	"github.com/grunclepug/arcus/internal/plan"
	"github.com/grunclepug/arcus/internal/state"
	"github.com/grunclepug/arcus/internal/system/fake"
)

// userBackups is the user half's backup store below the root prefix.
const userBackups = "home/u/.local/state/arcus/backups"

// env is a sandboxed machine: a root prefix with /etc, a $HOME inside it,
// fake system tools on PATH and an in-process sudo that runs exec-system as
// "root". Nothing outside t.TempDir() is touched.
type env struct {
	t     *testing.T
	sys   *fake.System
	root  string
	home  string
	out   bytes.Buffer
	sudos int
	ctx   context.Context
	// What update sees: the running binary, its version and where the
	// latest release is described (empty: doctor doesn't look).
	exe      string
	version  string
	releases string
	// history turns the state history on: real git, so only the tests of
	// it do.
	history bool
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{t: t, sys: fake.New(t), root: t.TempDir(), ctx: context.Background()}
	e.home = filepath.Join(e.root, "home", "u")
	for _, dir := range []string{
		e.home,
		filepath.Join(e.root, "etc/systemd/system"),
		filepath.Join(e.home, ".config/systemd/user"),
	} {
		must(t, os.MkdirAll(dir, 0o755))
	}
	e.sys.SetUnitDirs(e.root, filepath.Join(e.home, ".config"))
	t.Setenv("HOME", e.home)
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	return e
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (e *env) app(stdin string) *app {
	a := &app{
		ctx: e.ctx, stdin: strings.NewReader(stdin), stdout: &e.out, stderr: &e.out,
		root: e.root, euid: 1000, uid: os.Getuid(), history: e.history, getenv: os.Getenv,
		hostname: func() (string, error) { return "testhost", nil },
		exe:      func() (string, error) { return e.exe, nil },
		version:  e.version, releases: e.releases,
	}
	a.sudo = func(args []string) error {
		e.sudos++
		r := &app{
			ctx: a.ctx, stdin: a.stdin, stdout: a.stdout, stderr: a.stderr, root: e.root, euid: 0,
			getenv: func(k string) string {
				if k == "SUDO_USER" {
					return "u"
				}
				return ""
			},
			hostname: a.hostname, exe: a.exe, version: a.version,
		}
		return r.run(append([]string{"exec-system"}, args...))
	}
	return a
}

func (e *env) run(args ...string) error {
	e.t.Helper()
	e.out.Reset()
	return e.app("").run(args)
}

// module writes a user module: its manifest and files keyed by
// "home/<rel>" or "system/<rel>".
func (e *env) module(name, manifest string, files map[string]string) string {
	e.t.Helper()
	dir := filepath.Join(e.home, ".config", "arcus", "modules", name)
	must(e.t, os.MkdirAll(dir, 0o755))
	must(e.t, os.WriteFile(filepath.Join(dir, "module.toml"), []byte(manifest), 0o644))
	for rel, content := range files {
		p := filepath.Join(dir, rel)
		must(e.t, os.MkdirAll(filepath.Dir(p), 0o755))
		must(e.t, os.WriteFile(p, []byte(content), 0o644))
	}
	return dir
}

// hostPath returns the host file's path, creating its directory.
func (e *env) hostPath() string {
	e.t.Helper()
	path := filepath.Join(e.home, ".local", "state", "arcus", "host.toml")
	must(e.t, os.MkdirAll(filepath.Dir(path), 0o755))
	return path
}

func (e *env) hostModules() []string {
	e.t.Helper()
	f, err := host.Load(e.hostPath())
	if errors.Is(err, iofs.ErrNotExist) {
		return nil
	}
	must(e.t, err)
	return f.Modules
}

func (e *env) state(system bool) *state.State {
	e.t.Helper()
	path := filepath.Join(e.home, ".local", "state", "arcus", "state.json")
	if system {
		path = filepath.Join(e.root, "var", "lib", "arcus", "state.json")
	}
	st, err := state.Load(path)
	must(e.t, err)
	return st
}

// read returns a file below the root prefix, or "<missing>".
func (e *env) read(rel string) string {
	data, err := os.ReadFile(filepath.Join(e.root, rel))
	if err != nil {
		return "<missing>"
	}
	return string(data)
}

// snapshot captures /etc and $HOME, minus arcus's own config and state.
func (e *env) snapshot() map[string]string {
	e.t.Helper()
	snap := map[string]string{}
	skip := []string{filepath.Join(e.home, ".config", "arcus"), filepath.Join(e.home, ".local")}
	for _, top := range []string{filepath.Join(e.root, "etc"), e.home} {
		must(e.t, filepath.WalkDir(top, func(p string, d iofs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			for _, s := range skip {
				if strings.HasPrefix(p, s) {
					if d.IsDir() {
						return filepath.SkipDir
					}
					return nil
				}
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			switch {
			case info.Mode()&os.ModeSymlink != 0:
				target, _ := os.Readlink(p)
				snap[p] = "link:" + target
			case info.IsDir():
				snap[p] = "dir"
			default:
				data, _ := os.ReadFile(p)
				snap[p] = fmt.Sprintf("file:%v:%s", info.Mode().Perm(), data)
			}
			return nil
		}))
	}
	return snap
}

func assertSame(t *testing.T, want, got map[string]string) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: want %q, got %q", k, v, got[k])
		}
	}
	for k, v := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("unexpected leftover %s (%s)", k, v)
		}
	}
}

func contains(t *testing.T, got []string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("%v does not contain %q", got, w)
		}
	}
}

func lacks(t *testing.T, got []string, unwanted ...string) {
	t.Helper()
	for _, u := range unwanted {
		if slices.Contains(got, u) {
			t.Errorf("%v contains %q", got, u)
		}
	}
}

// wlBase sets up a base module and a wl-base module that uses every
// resource kind.
func (e *env) wlBase() {
	e.module("base", "[packages]\npacman = [\"base-tools\"]\n", nil)
	e.module("wl-base", `
requires = ["base"]
groups   = ["video"]

[packages]
pacman = ["foot", "wmenu"]
aur    = ["wlr-randr-git"]

[units]
system = ["seatd.service"]
user   = ["mako.service"]
now    = true
`, map[string]string{
		"home/.config/foot/foot.ini": "font=mono",
		"system/etc/wl-base.conf":    "seat=1",
	})
}

func TestOnOffRoundTrip(t *testing.T) {
	e := newEnv(t)
	e.sys.SetPackages("glibc")
	e.sys.SetGroups("wheel")
	e.wlBase()
	must(t, os.WriteFile(filepath.Join(e.home, ".bashrc"), []byte("mine"), 0o644))
	before := e.snapshot()

	must(t, e.run("on", "-y", "wl-base"))
	if got := e.hostModules(); !slices.Equal(got, []string{"wl-base"}) {
		t.Fatalf("host file = %v", got)
	}
	contains(t, e.sys.Packages(), "base-tools", "foot", "wmenu", "wlr-randr-git")
	contains(t, e.sys.Units(false), "seatd.service")
	contains(t, e.sys.Units(true), "mako.service")
	contains(t, e.sys.Groups(), "video")
	if e.read("etc/wl-base.conf") != "seat=1" {
		t.Errorf("system file = %q", e.read("etc/wl-base.conf"))
	}
	if e.read("home/u/.config/foot/foot.ini") != "font=mono" {
		t.Errorf("home file = %q", e.read("home/u/.config/foot/foot.ini"))
	}
	if info, err := os.Lstat(filepath.Join(e.root, "etc/wl-base.conf")); err != nil || !info.Mode().IsRegular() {
		t.Error("system files must be copies")
	}
	// Root stages: packages, system setup. Nothing else asks for sudo.
	if e.sudos != 2 {
		t.Errorf("sudo ran %d times, want 2", e.sudos)
	}
	if !strings.Contains(strings.Join(e.sys.Log(), "\n"), "systemctl enable --now seatd.service") {
		t.Error("units with now = true must be started")
	}

	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after on:\n%s", e.out.String())
	}

	must(t, e.run("off", "-y", "wl-base"))
	if got := e.hostModules(); len(got) != 0 {
		t.Fatalf("host file = %v", got)
	}
	if got := e.sys.Packages(); !slices.Equal(got, []string{"glibc"}) {
		t.Errorf("packages = %v, want only what was there before", got)
	}
	if got := e.sys.Groups(); !slices.Equal(got, []string{"wheel"}) {
		t.Errorf("groups = %v", got)
	}
	if len(e.sys.Units(false))+len(e.sys.Units(true)) != 0 {
		t.Errorf("units left enabled: %v %v", e.sys.Units(false), e.sys.Units(true))
	}
	assertSame(t, before, e.snapshot())
	for _, system := range []bool{false, true} {
		if st := e.state(system); len(st.Modules) != 0 || len(st.Owned) != 0 {
			t.Errorf("state not empty: %+v", st)
		}
	}
}

// Apply installs packages added to a module that's already on,
// and deploys or removes files added to or removed from it.
func TestApplyPicksUpModuleChanges(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	must(t, e.run("on", "-y", "wl-base"))
	dir := filepath.Join(e.home, ".config", "arcus", "modules", "wl-base")

	manifest, err := os.ReadFile(filepath.Join(dir, "module.toml"))
	must(t, err)
	must(t, os.WriteFile(filepath.Join(dir, "module.toml"),
		[]byte(strings.Replace(string(manifest), `"wmenu"]`, `"wmenu", "mako"]`, 1)), 0o644))
	must(t, os.WriteFile(filepath.Join(dir, "home/.config/new.conf"), []byte("new"), 0o644))
	must(t, os.Remove(filepath.Join(dir, "home/.config/foot/foot.ini")))
	must(t, os.WriteFile(filepath.Join(dir, "system/etc/wl-base.conf"), []byte("seat=2"), 0o644))

	must(t, e.run("plan"))
	out := e.out.String()
	for _, want := range []string{"install packages for wl-base: mako", "+ " + filepath.Join(e.home, ".config/new.conf"),
		"- " + filepath.Join(e.home, ".config/foot/foot.ini"), "~ " + filepath.Join(e.root, "etc/wl-base.conf"), "- seat=1", "+ seat=2"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan lacks %q:\n%s", want, out)
		}
	}

	must(t, e.run("apply", "-y"))
	contains(t, e.sys.Packages(), "mako")
	if e.read("home/u/.config/new.conf") != "new" || e.read("home/u/.config/foot/foot.ini") != "<missing>" || e.read("etc/wl-base.conf") != "seat=2" {
		t.Errorf("files not synced: new=%q foot=%q etc=%q",
			e.read("home/u/.config/new.conf"), e.read("home/u/.config/foot/foot.ini"), e.read("etc/wl-base.conf"))
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after apply:\n%s", e.out.String())
	}

	// Removing a package from the module uninstalls it.
	must(t, os.WriteFile(filepath.Join(dir, "module.toml"), manifest, 0o644))
	must(t, e.run("apply", "-y"))
	lacks(t, e.sys.Packages(), "mako")
}

// AppImages that came to clash in two modules that are on keep neither from
// being turned off; the selection that remains is what must not clash.
func TestOffDespiteAppImagesThatClash(t *testing.T) {
	e := newEnv(t)
	e.module("a", "", nil)
	e.module("b", "", nil)
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "b"))
	app := func(name string) string {
		return fmt.Sprintf("[appimages.%s]\nurl = \"https://x.org/app\"\nsha256 = %q\npath = \"Applications/app.AppImage\"\n", name, strings.Repeat("0", 64))
	}
	e.module("a", app("app"), nil)
	e.module("b", app("other"), nil)

	if err := e.run("apply", "-n"); err == nil || !strings.Contains(err.Error(), "both put an AppImage") {
		t.Fatalf("apply with the clash: %v", err)
	}
	must(t, e.run("off", "-n", "a"))
	must(t, e.run("off", "-n", "b"))
}

// What a module lists and was already there is taken over, so off removes
// it like anything arcus installed; only what another module that's on
// lists, or what is protected, stays.
func TestOffKeepsSharedAndProtected(t *testing.T) {
	e := newEnv(t)
	e.sys.SetPackages("foot")
	e.sys.SetUnits(false, "fstrim.timer")
	e.sys.SetGroups("input")
	e.module("a", `
groups = ["input", "video"]
[packages]
pacman = ["foot", "river", "sudo", "only-a"]
[units]
system = ["fstrim.timer", "seatd.service"]
`, nil)
	e.module("b", `
groups = ["video"]
[packages]
pacman = ["river"]
[units]
system = ["seatd.service"]
`, nil)

	must(t, e.run("plan", "a"))
	for _, want := range []string{"take over packages for a (already there): foot", "take over system units for a (already there): fstrim.timer", "take over groups for a (already there): input"} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, e.out.String())
		}
	}
	must(t, e.run("on", "-y", "a"))
	must(t, e.run("on", "-y", "b"))
	must(t, e.run("off", "-y", "a"))

	pkgs := e.sys.Packages()
	contains(t, pkgs, "river", "sudo") // shared, protected
	lacks(t, pkgs, "foot", "only-a")   // taken over, installed
	if got := e.sys.Units(false); !slices.Equal(got, []string{"seatd.service"}) {
		t.Errorf("units = %v", got)
	}
	if got := e.sys.Groups(); !slices.Equal(got, []string{"video"}) {
		t.Errorf("groups = %v", got)
	}

	must(t, e.run("off", "-y", "b"))
	if pkgs := e.sys.Packages(); !slices.Equal(pkgs, []string{"sudo"}) {
		t.Errorf("packages = %v", pkgs)
	}
	if units, groups := e.sys.Units(false), e.sys.Groups(); len(units)+len(groups) != 0 {
		t.Errorf("units %v, groups %v", units, groups)
	}
}

func TestRequiresConflictsAndCascade(t *testing.T) {
	e := newEnv(t)
	e.module("wl-base", "", map[string]string{"home/.wl": "x"})
	e.module("river-classic", `requires = ["wl-base"]`, map[string]string{"home/.river": "x"})
	e.module("wm", "requires = [\"wl-base\"]\nconflicts = [\"river-classic\"]", nil)

	must(t, e.run("on", "-y", "river-classic"))
	must(t, e.run("on", "-y", "wm")) // swaps river-classic out
	if got := e.hostModules(); !slices.Equal(got, []string{"wm"}) || e.read("home/u/.river") != "<missing>" {
		t.Fatalf("on wm must swap river-classic out: %v", got)
	}
	must(t, e.run("on", "-y", "river-classic"))

	if err := e.run("off", "-y", "wl-base"); err == nil || !strings.Contains(err.Error(), "use -f") {
		t.Fatalf("off of a requirement must be refused without -f: %v", err)
	}
	must(t, e.run("off", "-f", "-y", "wl-base"))
	if got := e.hostModules(); len(got) != 0 {
		t.Fatalf("cascade left %v", got)
	}
	if e.read("home/u/.river") != "<missing>" || e.read("home/u/.wl") != "<missing>" {
		t.Error("cascade left files behind")
	}
	if err := e.run("off", "-y", "wm"); err == nil || !strings.Contains(err.Error(), "not on") {
		t.Fatalf("off of a module that is off: %v", err)
	}
}

func TestHomeOnlyModuleNeedsNoSudo(t *testing.T) {
	e := newEnv(t)
	e.module("shell", "", map[string]string{"home/.bashrc": "alias ll='ls -l'"})
	must(t, e.run("on", "-y", "shell"))
	must(t, e.run("off", "-y", "shell"))
	if e.sudos != 0 {
		t.Errorf("sudo ran %d times for a module with only home files", e.sudos)
	}
}

func TestPlanAndDryRunChangeNothing(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	before := e.snapshot()
	must(t, e.run("plan", "wl-base"))
	if !strings.Contains(e.out.String(), "install packages for base: base-tools") {
		t.Errorf("plan output:\n%s", e.out.String())
	}
	must(t, e.run("on", "-n", "wl-base"))
	assertSame(t, before, e.snapshot())
	if e.hostModules() != nil || len(e.sys.Packages()) != 0 || e.sudos != 0 {
		t.Error("plan or -n changed something")
	}
	if err := e.run("apply", "-y"); err == nil || !strings.Contains(err.Error(), "no host file") {
		t.Fatalf("apply without a host file must refuse, got %v", err)
	}
}

func TestConfirmationCanCancel(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	err := e.app("n\n").run([]string{"on", "wl-base"})
	if err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("got %v", err)
	}
	if e.hostModules() != nil || len(e.sys.Packages()) != 0 {
		t.Error("cancel changed something")
	}
}

// exec-system refuses when not run through sudo and on a plan
// hash mismatch.
func TestExecSystemRefuses(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	a := e.app("")
	if err := a.run([]string{"exec-system", "-stage", strconv.Itoa(int(plan.Packages))}); err == nil || !strings.Contains(err.Error(), "through sudo") {
		t.Fatalf("not root: %v", err)
	}

	a.euid = 0
	if err := a.run([]string{"exec-system", "-stage", strconv.Itoa(int(plan.Packages))}); err == nil || !strings.Contains(err.Error(), "through sudo") {
		t.Fatalf("root without SUDO_USER: %v", err)
	}

	err := a.sudo([]string{"-stage", strconv.Itoa(int(plan.Packages)), "-hash", "0000", "-home", e.home,
		"-config", filepath.Join(e.home, ".config", "arcus"), "--", "base", "wl-base"})
	if err == nil || !strings.Contains(err.Error(), "changed since the plan was shown") {
		t.Fatalf("hash mismatch: %v", err)
	}
	if len(e.sys.Packages()) != 0 {
		t.Error("a refused exec-system installed packages")
	}

	if err := e.app("").run([]string{"exec-system"}); err == nil {
		t.Fatal("exec-system must refuse without sudo")
	}
}

func TestRefusesToRunAsRoot(t *testing.T) {
	e := newEnv(t)
	a := e.app("")
	a.euid = 0
	if err := a.run([]string{"ls"}); err == nil || !strings.Contains(err.Error(), "as root") {
		t.Fatalf("got %v", err)
	}
}

// Ctrl-C during a package transaction lets the package manager finish,
// records what it installed, and stops before the next stage.
func TestInterruptLetsPackageManagerFinish(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	e.sys.Slow("0.3")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.ctx = ctx
	// Interrupt once the transaction is under way, however slow the machine.
	go func() {
		for deadline := time.Now().Add(10 * time.Second); !e.sys.Started() && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		cancel()
	}()

	err := e.run("on", "-y", "wl-base")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if !e.sys.Done() {
		t.Fatal("the package transaction was killed instead of finishing")
	}
	if got := e.state(true).Owned[state.Pacman]["wl-base"]; !slices.Contains(got, "foot") {
		t.Errorf("installed packages not recorded: %v", got)
	}
	if e.read("etc/wl-base.conf") != "<missing>" || e.hostModules() != nil {
		t.Error("stages after the interrupt must not run, and the host file stays unchanged")
	}

	// A later apply of the same change converges.
	e.sys.SetPackages(e.sys.Packages()...)
	must(t, os.Remove(filepath.Join(e.sys.Dir, "slow")))
	e.ctx = context.Background()
	must(t, e.run("on", "-y", "wl-base"))
	must(t, e.run("off", "-y", "wl-base"))
	if got := e.sys.Packages(); len(got) != 0 {
		t.Errorf("packages left after off: %v", got)
	}
}

func TestEditedSystemFileBlocksTeardown(t *testing.T) {
	e := newEnv(t)
	e.module("p", "", map[string]string{"system/etc/p.conf": "AAAA"})
	must(t, e.run("on", "-y", "p"))
	must(t, os.WriteFile(filepath.Join(e.root, "etc/p.conf"), []byte("BBBB"), 0o644))

	if err := e.run("off", "-y", "p"); err == nil || !strings.Contains(err.Error(), "foreign") {
		t.Fatalf("want a foreign-modification error, got %v", err)
	}
	if e.read("etc/p.conf") != "BBBB" || !slices.Equal(e.hostModules(), []string{"p"}) {
		t.Fatal("a refused off must change nothing")
	}
	must(t, e.run("off", "-f", "-y", "p"))
	if e.read("var/lib/arcus/foreign/etc/p.conf") != "BBBB" || e.read("etc/p.conf") != "<missing>" {
		t.Errorf("forced off: conf=%q aside=%q", e.read("etc/p.conf"), e.read("var/lib/arcus/foreign/etc/p.conf"))
	}
}

// plan previews the system half without sudo, while the backup store is
// root-only. A file the plan replaces is still shown going to the store.
func TestPlanWithUnreadableBackupStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed as root")
	}
	e := newEnv(t)
	must(t, os.WriteFile(filepath.Join(e.root, "etc", "locale.conf"), []byte("LANG=C\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(e.root, "etc", "vconsole.conf"), []byte("KEYMAP=us\n"), 0o644))
	e.module("locale", "", map[string]string{"system/etc/locale.conf": "LANG=en_US.UTF-8\n"})
	e.module("console", "", map[string]string{"system/etc/vconsole.conf": "KEYMAP=fr\n"})
	must(t, e.run("on", "-y", "locale"))

	backups := filepath.Join(e.root, "var", "lib", "arcus", "backups")
	must(t, os.Chmod(backups, 0))
	t.Cleanup(func() { _ = os.Chmod(backups, 0o700) })

	e.out.Reset()
	must(t, e.run("plan", "locale", "console"))
	if want := "! " + filepath.Join(e.root, "etc", "vconsole.conf") + " (kept in arcus backups: orig)"; !strings.Contains(e.out.String(), want) {
		t.Fatalf("plan lacks %q:\n%s", want, e.out.String())
	}
}

// doctor checks the system half read-only and asks for sudo only to repair.
// The backup store is root-only, so a normal user cannot read it. Deployed
// files and their backups must not be reported missing, and the permission
// error is one note, not a problem.
func TestDoctorUnreadableBackupStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed as root")
	}
	e := newEnv(t)
	must(t, os.WriteFile(filepath.Join(e.root, "etc", "locale.conf"), []byte("LANG=C\n"), 0o644))
	must(t, os.WriteFile(filepath.Join(e.root, "etc", "locale.gen"), []byte("en_US.UTF-8 UTF-8\n"), 0o644))
	e.module("base-cli", "", map[string]string{
		"system/etc/locale.conf": "LANG=en_US.UTF-8\n",
		"system/etc/locale.gen":  "en_US.UTF-8 UTF-8\n",
	})
	must(t, e.run("on", "-y", "base-cli"))

	backups := filepath.Join(e.root, "var", "lib", "arcus", "backups")
	if _, err := os.Stat(backups); err != nil {
		t.Fatalf("backup store: %v", err)
	}
	must(t, os.Chmod(backups, 0))
	t.Cleanup(func() { _ = os.Chmod(backups, 0o700) })

	err := e.run("doctor")
	out := e.out.String()
	for _, bad := range []string{"deployment is missing", "recorded backup", "permission denied", "✗"} {
		if strings.Contains(out, bad) {
			t.Errorf("doctor output contains %q (%v):\n%s", bad, err, out)
		}
	}
	if err != nil {
		t.Errorf("doctor returned %v:\n%s", err, out)
	}
	if strings.Count(out, "sudo is needed to verify") != 1 || !strings.Contains(out, "No problems found.") {
		t.Fatalf("want one backup-store note and no problems:\n%s", out)
	}
}

// A backup no ledger names, in the root-only store, is the system half's
// only problem. doctor without sudo can't see it and says so once;
// doctor -sudo checks the half as root, read-only, and lists it, and so
// does doctor -fix, which has nothing to repair but couldn't verify the
// store.
func TestDoctorSudoListsARootOnlyDanglingBackup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed as root")
	}
	e := newEnv(t)
	must(t, os.WriteFile(filepath.Join(e.root, "etc", "locale.conf"), []byte("LANG=C\n"), 0o644))
	e.module("base-cli", "", map[string]string{"system/etc/locale.conf": "LANG=en_US.UTF-8\n"})
	must(t, e.run("on", "-y", "base-cli"))
	backups := filepath.Join(e.root, "var", "lib", "arcus", "backups")
	stray := filepath.Join(backups, "orig", "etc", "stray.conf")
	must(t, os.WriteFile(stray, []byte("left by a crash"), 0o600))
	must(t, os.Chmod(backups, 0))
	t.Cleanup(func() { _ = os.Chmod(backups, 0o700) })

	// The in-process sudo runs as this user; root reads the store.
	var stages [][]string
	run := func(args ...string) error {
		e.out.Reset()
		a := e.app("")
		userSudo := a.sudo
		a.sudo = func(args []string) error {
			stages = append(stages, args)
			must(t, os.Chmod(backups, 0o700))
			defer func() { must(t, os.Chmod(backups, 0)) }()
			return userSudo(args)
		}
		return a.run(args)
	}

	if err := run("doctor"); err != nil || strings.Contains(e.out.String(), "dangling") || !strings.Contains(e.out.String(), "arcus doctor -sudo") {
		t.Fatalf("doctor = %v:\n%s", err, e.out.String())
	}
	for _, args := range [][]string{{"doctor", "-sudo"}, {"doctor", "-fix"}} {
		err := run(args...)
		out := e.out.String()
		if err == nil || !strings.Contains(out, "dangling backup "+stray) || !strings.Contains(out, "1 problem(s)") {
			t.Errorf("%v = %v:\n%s", args, err, out)
		}
	}
	if len(stages) != 2 || !slices.Contains(stages[0], "-audit") || !slices.Contains(stages[1], "-audit") {
		t.Errorf("root stages = %q, want two read-only audits", stages)
	}
	must(t, os.Chmod(backups, 0o700))
	if data, err := os.ReadFile(stray); err != nil || string(data) != "left by a crash" {
		t.Errorf("the stray changed: %q, %v", data, err)
	}
}

// doctor -fix -sudo repairs the system half as root, even when nothing
// looked repairable without root: here a root-only ledger directory hides an
// orphan ledger from the unprivileged check.
func TestDoctorFixSudoRepairsWhatOnlyRootSees(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed as root")
	}
	e := newEnv(t)
	must(t, os.MkdirAll(filepath.Dir(e.hostPath()), 0o755))
	must(t, os.WriteFile(e.hostPath(), []byte("modules = []\n"), 0o644))
	dir := e.module("orphan", "", map[string]string{"system/etc/orphan.conf": "x\n"})
	sysState := filepath.Join(e.root, "var", "lib", "arcus")
	must(t, layer.NewSystem(e.root, sysState, map[string]string{"orphan": dir}).Activate(context.Background(), "orphan", nil))
	ledgers := filepath.Join(sysState, "ledger")
	must(t, os.Chmod(ledgers, 0))
	t.Cleanup(func() { _ = os.Chmod(ledgers, 0o755) })

	// The in-process sudo runs as this user; root reads the ledgers.
	e.out.Reset()
	a := e.app("")
	userSudo := a.sudo
	var stages [][]string
	a.sudo = func(args []string) error {
		stages = append(stages, args)
		must(t, os.Chmod(ledgers, 0o755))
		defer func() { must(t, os.Chmod(ledgers, 0)) }()
		return userSudo(args)
	}
	err := a.run([]string{"doctor", "-fix", "-sudo"})
	if out := e.out.String(); err != nil || !strings.Contains(out, "1 problem(s), 1 fixed.") {
		t.Fatalf("doctor -fix -sudo = %v (root stages %q):\n%s", err, stages, out)
	}
	if len(stages) != 1 || slices.Contains(stages[0], "-audit") {
		t.Errorf("root stages = %q, want one repair", stages)
	}
}

// The home half's store is the user's own. Unreadable, it is a problem
// every doctor reports and fails on, as 'off' refuses, never one left to
// sudo.
func TestDoctorReportsAnUnreadableHomeStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed as root")
	}
	e := newEnv(t)
	must(t, os.WriteFile(filepath.Join(e.home, ".bashrc"), []byte("orig\n"), 0o644))
	e.module("shell", "", map[string]string{"home/.bashrc": "managed\n"})
	must(t, e.run("on", "-y", "shell"))
	backups := filepath.Join(e.home, ".local", "state", "arcus", "backups")
	must(t, os.Chmod(backups, 0))
	t.Cleanup(func() { _ = os.Chmod(backups, 0o700) })

	if err := e.run("off", "-y", "shell"); err == nil {
		t.Fatal("off turned the module off with its backups unreadable")
	}
	for _, args := range [][]string{{"doctor"}, {"doctor", "-sudo"}, {"doctor", "-fix"}} {
		e.out.Reset()
		err := e.run(args...)
		if out := e.out.String(); err == nil || strings.Contains(out, "No problems found") || strings.Contains(out, "doctor -sudo") {
			t.Errorf("%v = %v:\n%s", args, err, out)
		}
	}
}

// doctor -sudo only reads: on an untouched system it creates no system
// state directory or lock.
func TestDoctorSudoCreatesNoSystemState(t *testing.T) {
	e := newEnv(t)
	must(t, os.MkdirAll(filepath.Dir(e.hostPath()), 0o755))
	must(t, os.WriteFile(e.hostPath(), []byte("modules = []\n"), 0o644))
	dir := filepath.Join(e.root, "var", "lib", "arcus")
	must(t, e.run("doctor", "-sudo"))
	if _, err := os.Lstat(dir); !errors.Is(err, iofs.ErrNotExist) {
		t.Fatalf("doctor -sudo created %s (%v)", dir, err)
	}
}

// doctor -fix -sudo repairs as root only when there is a repair or the
// check without root couldn't read the half. Otherwise, even with a problem
// it can't repair, root only checks: no system state, nothing recorded.
func TestDoctorFixSudoWithNothingToRepairOnlyChecks(t *testing.T) {
	t.Run("clean", func(t *testing.T) {
		e := histEnv(t)
		e.module("a", "", map[string]string{"home/.a": "a"})
		must(t, e.run("on", "-y", "a"))
		must(t, e.run("doctor", "-fix", "-sudo"))
		dir := filepath.Join(e.root, "var", "lib", "arcus")
		if _, err := os.Lstat(dir); !errors.Is(err, iofs.ErrNotExist) {
			t.Errorf("doctor -fix -sudo created %s (%v)", dir, err)
		}
		e.wantSubjects("on -y a")
	})
	t.Run("an edited system file", func(t *testing.T) {
		e := histEnv(t)
		e.module("p", "", map[string]string{"system/etc/p.conf": "AAAA"})
		must(t, e.run("on", "-y", "p"))
		must(t, os.WriteFile(filepath.Join(e.root, "etc", "p.conf"), []byte("BBBB"), 0o644))
		if err := e.run("doctor", "-fix", "-sudo"); err == nil {
			t.Error("doctor -fix -sudo with an edited file succeeded")
		}
		e.wantSubjects("on -y p")
	})
}

// A root stage that fails fails doctor, even when nothing else is left.
func TestDoctorFailsWhenTheRootStageFails(t *testing.T) {
	refused := func(e *env, flag string) error {
		e.out.Reset()
		a := e.app("")
		a.sudo = func([]string) error { return errors.New("simulated sudo refusal") }
		return a.run([]string{"doctor", flag})
	}
	t.Run("doctor -sudo on a clean system", func(t *testing.T) {
		e := newEnv(t)
		must(t, os.MkdirAll(filepath.Dir(e.hostPath()), 0o755))
		must(t, os.WriteFile(e.hostPath(), []byte("modules = []\n"), 0o644))
		if err := refused(e, "-sudo"); err == nil || strings.Contains(e.out.String(), "No problems found") {
			t.Fatalf("err = %v:\n%s", err, e.out.String())
		}
	})
	t.Run("doctor -fix after repairing the user half", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("permission checks are bypassed as root")
		}
		e := newEnv(t)
		must(t, os.WriteFile(filepath.Join(e.root, "etc", "locale.conf"), []byte("LANG=C\n"), 0o644))
		e.module("base-cli", "", map[string]string{"system/etc/locale.conf": "LANG=en_US.UTF-8\n"})
		must(t, e.run("on", "-y", "base-cli"))
		e.module("orphan", "", map[string]string{"home/.orphan": "x"})
		dirs := map[string]string{"orphan": filepath.Join(e.home, ".config", "arcus", "modules", "orphan")}
		must(t, layer.NewHome(e.home, filepath.Join(e.home, ".local", "state", "arcus"), dirs).Activate(context.Background(), "orphan", nil))
		backups := filepath.Join(e.root, "var", "lib", "arcus", "backups")
		must(t, os.Chmod(backups, 0))
		t.Cleanup(func() { _ = os.Chmod(backups, 0o700) })
		if err := refused(e, "-fix"); err == nil {
			t.Fatalf("doctor -fix exited zero:\n%s", e.out.String())
		}
	})
}

// doctor -fix repairs the system half and checks what is left in one root
// stage, and counts root's findings, store included, in its summary.
func TestDoctorFixCountsTheRootStage(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed as root")
	}
	e := newEnv(t)
	must(t, os.WriteFile(filepath.Join(e.root, "etc", "locale.conf"), []byte("LANG=C\n"), 0o644))
	e.module("base-cli", "", map[string]string{"system/etc/locale.conf": "LANG=en_US.UTF-8\n"})
	must(t, e.run("on", "-y", "base-cli"))
	e.module("orphan", "", map[string]string{"system/etc/orphan.conf": "x\n"})
	dirs := map[string]string{
		"base-cli": filepath.Join(e.home, ".config", "arcus", "modules", "base-cli"),
		"orphan":   filepath.Join(e.home, ".config", "arcus", "modules", "orphan"),
	}
	must(t, layer.NewSystem(e.root, filepath.Join(e.root, "var", "lib", "arcus"), dirs).Activate(context.Background(), "orphan", []string{"base-cli"}))
	backups := filepath.Join(e.root, "var", "lib", "arcus", "backups")
	for _, name := range []string{"stray1.conf", "stray2.conf"} {
		must(t, os.WriteFile(filepath.Join(backups, "orig", "etc", name), []byte(name), 0o600))
	}
	must(t, os.Chmod(backups, 0))
	t.Cleanup(func() { _ = os.Chmod(backups, 0o700) })

	var stages [][]string
	e.out.Reset()
	a := e.app("")
	userSudo := a.sudo
	a.sudo = func(args []string) error {
		stages = append(stages, args)
		must(t, os.Chmod(backups, 0o700))
		defer func() { must(t, os.Chmod(backups, 0)) }()
		return userSudo(args)
	}
	err := a.run([]string{"doctor", "-fix"})
	out := e.out.String()
	if err == nil || !strings.Contains(out, "3 problem(s), 1 fixed.") || !strings.Contains(err.Error(), "2 problem(s) need attention") {
		t.Errorf("doctor -fix = %v:\n%s", err, out)
	}
	if len(stages) != 1 || slices.Contains(stages[0], "-audit") {
		t.Errorf("root stages = %q, want one repair", stages)
	}
}

func TestDoctor(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	must(t, e.run("on", "-y", "wl-base"))
	must(t, e.run("doctor"))
	if !strings.Contains(e.out.String(), "No problems found.") {
		t.Fatalf("doctor on a clean system:\n%s", e.out.String())
	}

	// An interrupted turn-on of the home layer, a package removed by hand,
	// and a host file that no longer matches.
	e.module("orphan", "", map[string]string{"home/.orphan": "x"})
	dirs := map[string]string{"orphan": filepath.Join(e.home, ".config", "arcus", "modules", "orphan")}
	must(t, layer.NewHome(e.home, filepath.Join(e.home, ".local", "state", "arcus"), dirs).Activate(context.Background(), "orphan", nil))
	e.sys.SetPackages(slices.DeleteFunc(e.sys.Packages(), func(p string) bool { return p == "wmenu" })...)

	err := e.run("doctor")
	out := e.out.String()
	if err == nil || !strings.Contains(out, "orphan has a activating ledger") && !strings.Contains(out, "orphan has a active ledger") {
		t.Fatalf("doctor missed the orphan ledger (%v):\n%s", err, out)
	}
	for _, want := range []string{"removed outside arcus): wmenu", "'arcus plan' shows"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor output lacks %q:\n%s", want, out)
		}
	}

	_ = e.run("doctor", "-fix")
	if e.read("home/u/.orphan") != "<missing>" {
		t.Error("doctor -fix did not roll back the orphan layer")
	}
	if got := e.state(true).Owned[state.Pacman]["wl-base"]; slices.Contains(got, "wmenu") {
		t.Errorf("doctor -fix kept the record of a removed package: %v", got)
	}
	must(t, e.run("apply", "-y"))
	must(t, e.run("doctor"))
}

// doctor reports what no module declares and a stale machine module, and
// -fix leaves them alone.
func TestDoctorMachine(t *testing.T) {
	e := newEnv(t)
	e.wlBase()
	must(t, os.WriteFile(filepath.Join(e.home, ".config/arcus/config.toml"), []byte(`aur_helper = "aurlock"`+"\n"), 0o644))
	e.module("net", "[units]\nsystem = [\"nm.service\"]\n", nil)
	e.module("split", "[packages]\naur = [\"split-a\"]\n", nil) // off: approvals count every module
	for path, content := range map[string]string{
		"proc/cpuinfo":                          "vendor_id\t: GenuineIntel\n",
		"proc/self/mounts":                      "/dev/sda2 / ext4 rw 0 0\n/dev/sda1 /boot vfat rw 0 0\n",
		"usr/lib/systemd/system/nm.service":     "[Install]\nWantedBy=multi-user.target\nAlso=nm-dispatcher.service\n",
		"home/u/.config/aurlock/approved":       "# pkgbase  commit  version  maintainer  approved  network\nwlr-randr-git c 1 m d offline\nsplit c 1 m d offline\nstray c 1 m d offline\n",
		"home/u/.local/state/aurlock/installed": "# pkgname  pkgbase  commit  version  installed\nsplit-a split c 1 d\n",
	} {
		must(t, os.MkdirAll(filepath.Join(e.root, filepath.Dir(path)), 0o755))
		must(t, os.WriteFile(filepath.Join(e.root, path), []byte(content), 0o644))
	}
	must(t, os.MkdirAll(filepath.Join(e.root, "sys/firmware/efi"), 0o755))
	e.sys.SetPackages("linux", "linux-firmware", "grub", "efibootmgr")
	must(t, e.run("machine", "-y"))
	must(t, e.run("on", "-y", "wl-base"))
	must(t, e.run("on", "-y", "net"))
	// systemctl enable would do this through Also=.
	e.sys.SetUnits(false, append(e.sys.Units(false), "nm-dispatcher.service")...)
	if err := e.run("doctor"); err == nil || !strings.Contains(e.out.String(), "aurlock approvals no module lists: stray\n") {
		t.Fatalf("doctor with one stray approval (%v):\n%s", err, e.out.String())
	}
	if out := e.out.String(); strings.Count(out, "✗") != 1 {
		t.Errorf("doctor found more than the stray approval:\n%s", out)
	}

	// Global user package links in /etc/systemd/user are ignored; user links
	// in ~/.config/systemd/user are reported. System units are reported
	// regardless of vendor preset, including template instances.
	globalUserWants := filepath.Join(e.root, "etc/systemd/user/sockets.target.wants")
	must(t, os.MkdirAll(globalUserWants, 0o755))
	must(t, os.MkdirAll(filepath.Join(e.root, "usr/lib/systemd/user"), 0o755))
	must(t, os.WriteFile(filepath.Join(e.root, "usr/lib/systemd/user/pipewire.socket"), []byte("[Unit]\n"), 0o644))
	must(t, os.Symlink("/usr/lib/systemd/user/pipewire.socket", filepath.Join(globalUserWants, "pipewire.socket")))

	e.sys.SetUnits(false, append(e.sys.Units(false), "sshd.service", "getty@tty1.service", "wg-quick@wg0.service")...)
	e.sys.SetUnits(true, append(e.sys.Units(true), "syncthing.service")...)
	me, err := user.Current()
	must(t, err)
	e.sys.SetGroups(append(e.sys.Groups(), me.Username, "wheel", "users", "input", "audio")...)
	must(t, os.WriteFile(filepath.Join(e.root, "proc/cpuinfo"), []byte("vendor_id\t: AuthenticAMD\n"), 0o644))
	for _, args := range [][]string{{"doctor"}, {"doctor", "-fix"}} {
		err := e.run(args...)
		out := e.out.String()
		if err == nil {
			t.Errorf("%v found no problems:\n%s", args, out)
		}
		for _, want := range []string{
			"the machine module is out of date: run 'arcus machine'",
			"system units enabled that no module lists: getty@tty1.service sshd.service wg-quick@wg0.service\n",
			"user units enabled that no module lists: syncthing.service\n",
			"groups no module lists: audio input\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("%v lacks %q:\n%s", args, want, out)
			}
		}
		if strings.Contains(out, "pipewire.socket") {
			t.Errorf("%v must ignore global /etc/systemd/user links:\n%s", args, out)
		}
	}
	contains(t, e.sys.Units(false), "sshd.service")
	contains(t, e.sys.Groups(), "input")
	if e.read("etc/arcus/modules/machine/module.toml") == "<missing>" || strings.Contains(e.read("etc/arcus/modules/machine/module.toml"), "amd-ucode") {
		t.Error("doctor -fix rewrote the machine module")
	}
}

// Template instances are adopted, enabled and disabled individually: listing
// one instance never hides a sibling in doctor, turning its module off leaves
// the sibling enabled, and stock getty@tty1.service with autovt@.service stays
// clean. Legacy bare-template state records are dropped without calling
// systemctl disable on the template.
func TestTemplateInstancesAndLegacyRecords(t *testing.T) {
	e := newEnv(t)
	e.unitFile("getty@.service", "[Install]\nAlias=autovt@.service\nWantedBy=getty.target\nDefaultInstance=tty1\n")
	e.unitFile("wg-quick@.service", "[Install]\nWantedBy=multi-user.target\n")
	// Two hand-enabled WireGuard instances, then stock Arch getty layout
	// (getty@tty1.service in getty.target.wants + top-level autovt@.service).
	e.sys.SetUnits(false, "wg-quick@wg0.service", "wg-quick@wg1.service")
	etcSys := filepath.Join(e.root, "etc/systemd/system")
	must(t, os.MkdirAll(filepath.Join(etcSys, "getty.target.wants"), 0o755))
	must(t, os.Symlink("/usr/lib/systemd/system/getty@.service", filepath.Join(etcSys, "getty.target.wants/getty@tty1.service")))
	must(t, os.Symlink("/usr/lib/systemd/system/getty@.service", filepath.Join(etcSys, "autovt@.service")))

	e.module("base", "[units]\nsystem = [\"getty@tty1.service\"]\n", nil)
	e.module("vpn", "[units]\nsystem = [\"wg-quick@wg0.service\"]\n", nil)
	must(t, e.run("on", "-y", "base"))
	must(t, e.run("on", "-y", "vpn"))

	// Plan is empty (adopted cleanly), and doctor reports only the sibling wg1.
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Fatalf("plan after adopt:\n%s", e.out.String())
	}
	err := e.run("doctor")
	if err == nil || !strings.Contains(e.out.String(), "system units enabled that no module lists: wg-quick@wg1.service\n") {
		t.Fatalf("doctor must report sibling wg1 only (%v):\n%s", err, e.out.String())
	}
	if strings.Contains(e.out.String(), "getty@") || strings.Contains(e.out.String(), "wg-quick@wg0") {
		t.Errorf("doctor reported listed units:\n%s", e.out.String())
	}

	// Turning vpn off disables wg0 and leaves wg1 and getty@tty1 intact.
	must(t, e.run("off", "-y", "vpn"))
	contains(t, e.sys.Units(false), "getty@tty1.service", "wg-quick@wg1.service")
	lacks(t, e.sys.Units(false), "wg-quick@wg0.service")

	// Legacy bare-template record in system state reads as absent and is
	// dropped by doctor -fix without ever calling systemctl disable on it.
	st := e.state(true)
	st.Own(state.SystemUnits, "legacy", []string{"wg-quick@.service"})
	must(t, st.Save(filepath.Join(e.root, "var/lib/arcus/state.json")))
	before := len(e.sys.Log())
	_ = e.run("doctor", "-fix")
	for _, call := range e.sys.Log()[before:] {
		if strings.Contains(call, "disable") && strings.Contains(call, "wg-quick@.service") {
			t.Fatalf("doctor -fix disabled legacy bare template: %s", call)
		}
	}
	if got := e.state(true).Owned[state.SystemUnits]["legacy"]; len(got) != 0 {
		t.Errorf("legacy bare template still owned: %v", got)
	}
	contains(t, e.sys.Units(false), "wg-quick@wg1.service")
}

// Upgrading a module that previously adopted a user unit through /etc/systemd/user
// re-enables it once in ~/.config/systemd/user without duplicating ownership,
// and turning the module off removes only the user link while leaving the global
// package link alone.
func TestUserUnitGlobalScopeUpgradeAndHomeDeployedUnit(t *testing.T) {
	e := newEnv(t)
	globalDir := filepath.Join(e.root, "etc/systemd/user/sockets.target.wants")
	must(t, os.MkdirAll(globalDir, 0o755))
	must(t, os.MkdirAll(filepath.Join(e.root, "usr/lib/systemd/user"), 0o755))
	must(t, os.WriteFile(filepath.Join(e.root, "usr/lib/systemd/user/gnome-keyring-daemon.socket"), []byte("[Install]\nWantedBy=sockets.target\n"), 0o644))
	globalLink := filepath.Join(globalDir, "gnome-keyring-daemon.socket")
	must(t, os.Symlink("/usr/lib/systemd/user/gnome-keyring-daemon.socket", globalLink))

	e.module("keyring", "[units]\nuser = [\"gnome-keyring-daemon.socket\"]\nnow = true\n", nil)
	must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"keyring\"]\n"), 0o644))
	// Simulate pre-0.13.0 ownership recorded from the global /etc/systemd/user link.
	st := &state.State{Version: state.Version, Modules: []string{}}
	st.Own(state.UserUnits, "keyring", []string{"gnome-keyring-daemon.socket"})
	must(t, os.MkdirAll(filepath.Join(e.home, ".local/state/arcus"), 0o755))
	must(t, st.Save(filepath.Join(e.home, ".local/state/arcus/state.json")))

	// doctor sees it as absent from ~/.config/systemd/user; apply enables it there.
	if err := e.run("doctor"); err == nil || !strings.Contains(e.out.String(), "user-units recorded as added by arcus are gone") {
		t.Fatalf("doctor before apply (%v):\n%s", err, e.out.String())
	}
	must(t, e.run("apply", "-y"))
	contains(t, e.sys.Units(true), "gnome-keyring-daemon.socket")
	if got := e.state(false).Owned[state.UserUnits]["keyring"]; !slices.Equal(got, []string{"gnome-keyring-daemon.socket"}) {
		t.Errorf("owned = %v, want single entry", got)
	}
	must(t, e.run("doctor"))

	// off removes the user link and leaves the global package link untouched.
	must(t, e.run("off", "-y", "keyring"))
	lacks(t, e.sys.Units(true), "gnome-keyring-daemon.socket")
	if _, err := os.Lstat(globalLink); err != nil {
		t.Fatalf("off removed global /etc/systemd/user link: %v", err)
	}

	// A home/-deployed user unit is not counted as enabled until enabled,
	// survives off intact until its home/ layer is removed, and round-trips cleanly.
	e.module("custom", "[units]\nuser = [\"custom.service\"]\n", map[string]string{
		"home/.config/systemd/user/custom.service": "[Install]\nWantedBy=default.target\n",
	})
	must(t, e.run("on", "-y", "custom"))
	contains(t, e.sys.Units(true), "custom.service")
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Fatalf("plan after home-unit on:\n%s", e.out.String())
	}
	must(t, e.run("doctor"))
	must(t, e.run("off", "-y", "custom"))
	lacks(t, e.sys.Units(true), "custom.service")
	if _, err := os.Lstat(filepath.Join(e.home, ".config/systemd/user/custom.service")); !os.IsNotExist(err) {
		t.Errorf("home-unit link left after off: %v", err)
	}
}

func TestNewMvRm(t *testing.T) {
	e := newEnv(t)
	must(t, e.run("new", "mine"))
	dir := filepath.Join(e.home, ".config", "arcus", "modules", "mine")
	if _, err := os.Stat(filepath.Join(dir, "module.toml")); err != nil {
		t.Fatal(err)
	}
	if err := e.run("new", "mine"); err == nil {
		t.Fatal("new over an existing module must fail")
	}
	must(t, os.MkdirAll(filepath.Join(dir, "home"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "home/.minerc"), []byte("x"), 0o644))
	must(t, os.MkdirAll(filepath.Join(dir, "system/etc"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "system/etc/mine.conf"), []byte("x"), 0o644))
	e.module("user-of-mine", `requires = ["mine"]`, nil)

	must(t, e.run("on", "-y", "mine"))
	if err := e.run("mv", "mine", "ours"); err == nil || !strings.Contains(err.Error(), "user-of-mine") {
		t.Fatalf("mv must refuse while other modules refer to it: %v", err)
	}
	must(t, os.RemoveAll(filepath.Join(e.home, ".config", "arcus", "modules", "user-of-mine")))

	must(t, e.run("mv", "mine", "ours"))
	if got := e.hostModules(); !slices.Equal(got, []string{"ours"}) {
		t.Errorf("host file = %v", got)
	}
	target, err := os.Readlink(filepath.Join(e.home, ".minerc"))
	if err != nil || !strings.Contains(target, "/modules/ours/") {
		t.Errorf("home link not moved: %q, %v", target, err)
	}
	for _, system := range []bool{false, true} {
		if st := e.state(system); !slices.Equal(st.Modules, []string{"ours"}) {
			t.Errorf("state not renamed: %+v", st)
		}
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after mv:\n%s", e.out.String())
	}

	if err := e.run("rm", "-y", "ours"); err == nil || !strings.Contains(err.Error(), "turn it off first") {
		t.Fatalf("rm of a module that is on: %v", err)
	}
	must(t, e.run("off", "-y", "ours"))
	must(t, e.run("rm", "-y", "ours"))
	if _, err := os.Stat(filepath.Join(e.home, ".config", "arcus", "modules", "ours")); !errors.Is(err, iofs.ErrNotExist) {
		t.Error("rm left the module directory")
	}
}

func TestLs(t *testing.T) {
	e := newEnv(t)
	e.module("base", "", nil)
	e.module("wl-base", "category = \"desktop\"\nrequires = [\"base\"]", map[string]string{"home/.x": "x"})
	must(t, e.run("on", "-y", "wl-base"))

	must(t, e.run("ls"))
	lines := strings.Split(strings.TrimSpace(e.out.String()), "\n")
	want := [][]string{
		{"CATEGORY", "MODULE", "STATUS", "RANK", "VIA", "FILES", "REQUIRES"},
		{"desktop", "wl-base", "on", "2", "host", "home", "base"},
		{"-", "base", "on", "1", "requires", "-", "-"},
	}
	if len(lines) != len(want) {
		t.Fatalf("ls:\n%s", e.out.String())
	}
	for i, fields := range want {
		if got := strings.Fields(lines[i]); !slices.Equal(got, fields) {
			t.Errorf("line %d = %v, want %v", i, got, fields)
		}
	}
}

func TestPlanShowsReplacedFilesAndRestoresThem(t *testing.T) {
	e := newEnv(t)
	must(t, os.WriteFile(filepath.Join(e.home, ".bashrc"), []byte("old"), 0o644))
	e.module("shell", "", map[string]string{"home/.bashrc": "new"})

	must(t, e.run("plan", "shell"))
	if want := "! " + filepath.Join(e.home, ".bashrc") + " (kept in arcus backups: orig)"; !strings.Contains(e.out.String(), want) {
		t.Fatalf("plan lacks %q:\n%s", want, e.out.String())
	}
	must(t, e.run("on", "-y", "shell"))
	if e.read("home/u/.bashrc") != "new" || e.read(userBackups+"/orig/.bashrc") != "old" {
		t.Fatal("on did not replace and keep the original")
	}
	must(t, e.run("off", "-y", "shell"))
	if e.read("home/u/.bashrc") != "old" || e.read(userBackups+"/orig/.bashrc") != "<missing>" {
		t.Fatal("off did not restore the original")
	}
}

func (e *env) profileFile(name, content string) {
	e.t.Helper()
	dir := filepath.Join(e.home, ".config", "arcus", "profiles")
	must(e.t, os.MkdirAll(dir, 0o755))
	must(e.t, os.WriteFile(filepath.Join(dir, name+".toml"), []byte(content), 0o644))
}

func (e *env) hostFile() *host.File {
	e.t.Helper()
	f, err := host.Load(e.hostPath())
	must(e.t, err)
	return f
}

// Profiles group modules; the host file lists profiles plus its own modules.
func TestProfiles(t *testing.T) {
	e := newEnv(t)
	e.module("shell", "", map[string]string{"home/.bashrc": "shell"})
	e.module("nvim", "", map[string]string{"home/.config/nvim/init.lua": "nvim"})
	e.module("laptop", "", map[string]string{"home/.local/bin/battery_monitor": "laptop"})
	e.profileFile("main", "# every machine\nmodules = [\"shell\", \"nvim\"]\n")

	must(t, e.run("on", "-y", "main"))
	must(t, e.run("on", "-y", "laptop"))
	if f := e.hostFile(); !slices.Equal(f.Profiles, []string{"main"}) || !slices.Equal(f.Modules, []string{"laptop"}) {
		t.Fatalf("host file = %+v", f)
	}
	for rel, want := range map[string]string{".bashrc": "shell", ".config/nvim/init.lua": "nvim", ".local/bin/battery_monitor": "laptop"} {
		if got := e.read("home/u/" + rel); got != want {
			t.Errorf("%s = %q", rel, got)
		}
	}

	must(t, e.run("ls"))
	for _, want := range []string{"main     on      shell,nvim", "nvim on 2 main", "laptop on 3 host"} {
		if !strings.Contains(strings.Join(strings.Fields(e.out.String()), " "), strings.Join(strings.Fields(want), " ")) {
			t.Errorf("ls lacks %q:\n%s", want, e.out.String())
		}
	}

	if err := e.run("off", "-y", "nvim"); err == nil || !strings.Contains(err.Error(), `comes from profile "main"`) {
		t.Fatalf("off of a module from a profile: %v", err)
	}
	if err := e.run("rm", "-y", "nvim"); err == nil || !strings.Contains(err.Error(), "profile main") {
		t.Fatalf("rm of a module a profile lists: %v", err)
	}

	must(t, e.run("off", "-y", "main"))
	if e.read("home/u/.bashrc") != "<missing>" || e.read("home/u/.local/bin/battery_monitor") != "laptop" {
		t.Error("off main must remove its modules and keep the host's own")
	}
	if f := e.hostFile(); len(f.Profiles) != 0 || !slices.Equal(f.Modules, []string{"laptop"}) {
		t.Fatalf("host file = %+v", f)
	}

	e.profileFile("shell", "modules = []")
	if err := e.run("ls"); err == nil || !strings.Contains(err.Error(), "both a module") {
		t.Fatalf("name clash: %v", err)
	}
}

func (e *env) count(prefix string) int {
	n := 0
	for _, line := range e.sys.Log() {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

// Packages taken over that were installed as dependencies become
// explicitly installed, pacman and AUR alike, so clean has nothing left to
// mark. Released, they still stay as dependencies when something needs them.
func TestAdoptMarksExplicit(t *testing.T) {
	e := newEnv(t)
	e.sys.SetPackages("foot", "wmenu", "applet", "steam")
	e.sys.SetDeps("foot", "applet")
	e.sys.SetRequires("steam foot")
	e.module("m", "[packages]\npacman = [\"foot\", \"wmenu\"]\naur = [\"applet\"]\n", nil)

	must(t, e.run("plan", "m"))
	for _, want := range []string{
		"root  mark the packages to take over as explicitly installed: applet foot\n",
		"root  take over packages for m (already there): foot wmenu",
		"user  take over AUR packages for m (already there): applet",
	} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, e.out.String())
		}
	}

	must(t, e.run("on", "-y", "m"))
	if got := e.sys.Deps(); len(got) != 0 {
		t.Errorf("deps = %v", got)
	}
	if e.count("pacman -D --asexplicit applet foot") != 1 || e.count("pacman -D") != 1 {
		t.Errorf("log:\n%s", strings.Join(e.sys.Log(), "\n"))
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after on:\n%s", e.out.String())
	}
	must(t, e.run("clean", "-n"))
	if strings.Contains(e.out.String(), "mark as") {
		t.Errorf("clean still marks:\n%s", e.out.String())
	}

	must(t, e.run("off", "-y", "m"))
	contains(t, e.sys.Packages(), "foot", "steam")
	lacks(t, e.sys.Packages(), "wmenu", "applet")
	contains(t, e.sys.Deps(), "foot")
}

// When clean would only mark packages a module lists, doctor shows no
// bullet, so it shows no hint either.
func TestDoctorNoHintForMarksOnly(t *testing.T) {
	e := newEnv(t)
	e.sys.SetPackages("foot")
	e.module("m", "[packages]\npacman = [\"foot\"]\n", nil)
	must(t, e.run("on", "-y", "m"))
	e.sys.SetDeps("foot") // marked a dependency again since

	must(t, e.run("clean", "-n"))
	if !strings.Contains(e.out.String(), "mark as explicitly installed (a module lists them or they are protected): foot") {
		t.Fatalf("clean -n:\n%s", e.out.String())
	}
	must(t, e.run("doctor"))
	if out := e.out.String(); strings.Contains(out, "→") || !strings.Contains(out, "No problems found.") {
		t.Errorf("doctor:\n%s", out)
	}
}

// The root process reads the user half's state where the user's arcus
// keeps it, also under XDG_STATE_HOME: otherwise it would take an AUR
// package arcus already records for one being taken over, and refuse the
// confirmed steps.
func TestAdoptReadsTheUserStateDir(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_STATE_HOME", filepath.Join(e.root, "state"))
	e.module("a", "[packages]\naur = [\"applet\"]\n", nil)
	e.module("b", "[packages]\npacman = [\"foot\"]\n", nil)
	must(t, e.run("on", "-y", "a"))
	e.sys.SetPackages(append(e.sys.Packages(), "foot")...)
	e.sys.SetDeps("applet", "foot") // applet: recorded for a, so not taken over

	must(t, e.run("on", "-y", "b"))
	if e.count("pacman -D --asexplicit foot") != 1 {
		t.Errorf("log:\n%s", strings.Join(e.sys.Log(), "\n"))
	}
	contains(t, e.sys.Deps(), "applet")
}

// Own builds come from a recipe in the module, are built as the user,
// installed with pacman -U, and rebuilt only when the recipe changes or a
// rebuild is asked for.
func TestOwnBuilds(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	dir := e.module("wl-base", "[packages]\nlocal = [\"waylock-arcus\"]\n", map[string]string{
		"pkg/waylock-arcus/PKGBUILD":           "pkgname=waylock-arcus\npkgver=1.6.0\npkgrel=1\n",
		"pkg/waylock-arcus/bordercolors.patch": "v1",
	})
	recipe := filepath.Join(dir, "pkg", "waylock-arcus")

	must(t, e.run("plan", "wl-base"))
	for _, want := range []string{"user  build waylock-arcus from wl-base/pkg/waylock-arcus", "root  install own build for wl-base: waylock-arcus"} {
		if !strings.Contains(e.out.String(), want) {
			t.Fatalf("plan lacks %q:\n%s", want, e.out.String())
		}
	}

	must(t, e.run("on", "-y", "wl-base"))
	contains(t, e.sys.Packages(), "waylock-arcus")
	if e.count("makepkg") != 1 || e.count("pacman -U") != 1 {
		t.Fatalf("log:\n%s", strings.Join(e.sys.Log(), "\n"))
	}
	st := e.state(true)
	if st.Built["waylock-arcus"] == "" || !slices.Contains(st.Owned[state.Local]["wl-base"], "waylock-arcus") {
		t.Fatalf("state = %+v", st)
	}
	if entries, _ := os.ReadDir(recipe); len(entries) != 2 {
		t.Errorf("the build wrote into the recipe directory: %v", entries)
	}

	must(t, e.run("apply", "-y"))
	if e.count("makepkg") != 1 {
		t.Error("an unchanged recipe was rebuilt")
	}

	must(t, os.WriteFile(filepath.Join(recipe, "bordercolors.patch"), []byte("v2"), 0o644))
	must(t, e.run("apply", "-y"))
	if e.count("makepkg") != 2 || e.count("pacman -U") != 2 {
		t.Error("a changed recipe was not rebuilt and reinstalled")
	}

	must(t, e.run("rebuild", "-y", "waylock-arcus"))
	if e.count("makepkg") != 3 || e.count("pacman -U") != 3 {
		t.Error("rebuild did not build and reinstall")
	}
	e.sys.SetDeps("waylock-arcus")
	must(t, e.run("rebuild", "-y", "waylock-arcus"))
	lacks(t, e.sys.Deps(), "waylock-arcus") // reinstalled as explicitly installed
	if err := e.run("rebuild", "-y", "dwm-arcus"); err == nil || !strings.Contains(err.Error(), "not an own build") {
		t.Fatalf("rebuild of an unknown build: %v", err)
	}

	must(t, e.run("off", "-y", "wl-base"))
	lacks(t, e.sys.Packages(), "waylock-arcus")
	if st := e.state(true); len(st.Built) != 0 || len(st.Owned) != 0 {
		t.Fatalf("state after off = %+v", st)
	}
}

// Repository packages come before the build, so they stay, recorded; the
// failed build installs nothing and leaves the host file alone.
func TestFailedBuildInstallsNoOwnBuild(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("x11", "[packages]\npacman = [\"libx11\"]\nlocal = [\"dwm-arcus\"]\n", map[string]string{
		"pkg/dwm-arcus/PKGBUILD": "pkgname=dwm-arcus\npkgver=6.8\npkgrel=1\n",
	})
	e.sys.Fail("makepkg")
	if err := e.run("on", "-y", "x11"); err == nil || !strings.Contains(err.Error(), "building dwm-arcus") {
		t.Fatalf("got %v", err)
	}
	if !slices.Equal(e.sys.Packages(), []string{"libx11"}) || e.hostModules() != nil {
		t.Errorf("packages %v: a failed build must install no own build and leave the host file alone", e.sys.Packages())
	}
	if got := e.state(true).Owned[state.Pacman]["x11"]; !slices.Equal(got, []string{"libx11"}) {
		t.Errorf("libx11 not recorded: %v", got)
	}
}

// Installed packages that the packages to install conflict with are shown
// in the plan and removed right before the install that replaces them: the
// repository ones before the build, which then finds its dependencies.
func TestConflictingPackagesAreReplaced(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("stream", "[packages]\npacman = [\"river\"]\nlocal = [\"waylock-arcus\"]\n", map[string]string{
		"pkg/waylock-arcus/PKGBUILD": "pkgname=waylock-arcus\npkgver=1.6.0\npkgrel=1\n",
	})
	e.sys.SetPackages("river-classic", "waylock")
	e.sys.SetMeta("river conflicts river-classic", "waylock-arcus provides waylock", "waylock-arcus conflicts waylock")

	must(t, e.run("plan", "stream"))
	for _, want := range []string{
		"root  remove packages that conflict with what is installed next: river-classic\n        x river-classic: conflicts with river\nroot  install packages for stream: river",
		"root  remove packages that conflict with what is installed next: waylock\n        x waylock: conflicts with waylock-arcus\nroot  install own build for stream: waylock-arcus",
	} {
		if !strings.Contains(e.out.String(), want) {
			t.Fatalf("plan lacks %q:\n%s", want, e.out.String())
		}
	}

	must(t, e.run("on", "-y", "stream"))
	if got := e.sys.Packages(); !slices.Equal(got, []string{"river", "waylock-arcus"}) {
		t.Errorf("packages = %v", got)
	}
	var order []string
	for _, line := range e.sys.Log() {
		for _, call := range []string{"pacman -Rdd", "pacman -S ", "makepkg", "pacman -U"} {
			if strings.HasPrefix(line, call) {
				order = append(order, line)
			}
		}
	}
	if len(order) != 5 || order[0] != "pacman -Rdd --noconfirm river-classic" || !strings.HasPrefix(order[1], "pacman -S ") ||
		!strings.HasPrefix(order[2], "makepkg") || order[3] != "pacman -Rdd --noconfirm waylock" || !strings.HasPrefix(order[4], "pacman -U") {
		t.Errorf("calls:\n%s", strings.Join(order, "\n"))
	}
	st := e.state(true)
	if !slices.Equal(st.Owned[state.Pacman]["stream"], []string{"river"}) || !slices.Equal(st.Owned[state.Local]["stream"], []string{"waylock-arcus"}) {
		t.Errorf("owned = %v", st.Owned)
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("not converged:\n%s", e.out.String())
	}
}

// Regrouping modules moves files between them: a module that is gone and a
// file dropped from a restacked one free their paths before the new module
// deploys there, so neither the plan nor apply keeps a backup. A path whose
// original file comes back when the old module goes off is still replaced.
func TestRegroupMovesFilesWithoutBackups(t *testing.T) {
	e := newEnv(t)
	must(t, os.WriteFile(filepath.Join(e.home, ".inputrc"), []byte("original"), 0o644))
	e.module("shell", "", map[string]string{"home/.bashrc": "bash", "home/.config/tmux/tmux.conf": "tmux"})
	e.module("nvim", "", map[string]string{"home/.config/nvim/init.lua": "nvim", "home/.inputrc": "nvim"})
	must(t, e.run("on", "-y", "shell"))
	must(t, e.run("on", "-y", "nvim"))

	modules := filepath.Join(e.home, ".config", "arcus", "modules")
	must(t, os.RemoveAll(filepath.Join(modules, "nvim")))
	must(t, os.Remove(filepath.Join(modules, "shell", "home/.config/tmux/tmux.conf")))
	e.module("dev", "", map[string]string{"home/.config/nvim/init.lua": "nvim", "home/.config/tmux/tmux.conf": "tmux", "home/.inputrc": "nvim"})
	must(t, os.WriteFile(e.hostPath(),
		[]byte("modules = [\n  \"shell\",\n  \"dev\",\n]\n"), 0o644))

	must(t, e.run("plan"))
	if out := e.out.String(); strings.Count(out, "kept in arcus backups") != 1 || !strings.Contains(out, "kept in arcus backups: orig") {
		t.Errorf("plan must keep a backup of .inputrc only:\n%s", out)
	}
	must(t, e.run("apply", "-y"))
	if e.read(userBackups+"/orig/.inputrc") != "original" {
		t.Error("the original .inputrc was not kept")
	}
	for rel, want := range map[string]string{".config/nvim/init.lua": "dev", ".config/tmux/tmux.conf": "dev", ".bashrc": "shell", ".inputrc": "dev"} {
		target, err := os.Readlink(filepath.Join(e.home, rel))
		if err != nil || !strings.Contains(target, "/modules/"+want+"/") {
			t.Errorf("%s -> %q (%v), want a link into %s", rel, target, err, want)
		}
	}
	for _, rel := range []string{"orig/.config/nvim/init.lua", "nvim/.config/nvim/init.lua", "orig/.config/tmux/tmux.conf", "shell/.config/tmux/tmux.conf"} {
		if got := e.read(userBackups + "/" + rel); got != "<missing>" {
			t.Errorf("backup %s left behind: %q", rel, got)
		}
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after apply:\n%s", e.out.String())
	}
}

// The deployed stack follows the desired order: a module inserted in the
// middle goes in below the ones listed after it, and reordering the host
// file restacks.
func TestStackFollowsDesiredOrder(t *testing.T) {
	e := newEnv(t)
	for _, name := range []string{"a", "b", "c"} {
		e.module(name, "", map[string]string{"home/.rc": name})
	}
	hostFile := e.hostPath()
	order := func(names ...string) {
		t.Helper()
		quoted := make([]string, len(names))
		for i, n := range names {
			quoted[i] = strconv.Quote(n)
		}
		must(t, os.WriteFile(hostFile, []byte("modules = ["+strings.Join(quoted, ", ")+"]\n"), 0o644))
		must(t, e.run("apply", "-y"))
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Fatalf("plan after apply:\n%s", e.out.String())
		}
	}

	order("a", "c")
	order("a", "b", "c")
	if got := e.read("home/u/.rc"); got != "c" {
		t.Errorf("with a b c, .rc = %q, want c", got)
	}
	if st := e.state(false); !slices.Equal(st.Modules, []string{"a", "b", "c"}) {
		t.Errorf("stack = %v", st.Modules)
	}
	order("c", "b", "a")
	if got := e.read("home/u/.rc"); got != "a" {
		t.Errorf("with c b a, .rc = %q, want a", got)
	}
	order()
	if got := e.read("home/u/.rc"); got != "<missing>" {
		t.Errorf("with nothing on, .rc = %q", got)
	}
}

// A restack leaves the directories its layers created in place, so programs
// watching them keep working.
func TestRestackKeepsDirectories(t *testing.T) {
	e := newEnv(t)
	e.module("a", "", map[string]string{"home/.config/shell/plugins/eq/plugin.json": "{}"})
	e.module("b", "", map[string]string{"home/.rc": "b"})
	must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"a\", \"b\"]\n"), 0o644))
	must(t, e.run("apply", "-y"))
	plugins := filepath.Join(e.home, ".config", "shell", "plugins")
	ino := func() uint64 {
		t.Helper()
		info, err := os.Stat(plugins)
		must(t, err)
		return info.Sys().(*syscall.Stat_t).Ino
	}
	before := ino()

	e.module("a", "", map[string]string{"home/.config/shell/plugins/eq/widget.qml": "Item {}"})
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "redeploy the home files from a up") {
		t.Fatalf("plan is not a restack:\n%s", e.out.String())
	}
	must(t, e.run("apply", "-y"))
	if got := ino(); got != before {
		t.Errorf("restack replaced %s", plugins)
	}
	if got := e.read("home/u/.config/shell/plugins/eq/widget.qml"); got != "Item {}" {
		t.Errorf("widget.qml = %q", got)
	}
	must(t, e.run("doctor"))
	if strings.Contains(e.out.String(), "restack") {
		t.Errorf("doctor after apply:\n%s", e.out.String())
	}
}

// A package that moves to another module without being removed is recorded
// under the new module, so turning that one off removes it.
func TestHandOverRecordsTheNewOwner(t *testing.T) {
	e := newEnv(t)
	e.module("old", "[packages]\npacman = [\"foot\"]\n", nil)
	must(t, e.run("on", "-y", "old"))
	modules := filepath.Join(e.home, ".config", "arcus", "modules")
	must(t, os.RemoveAll(filepath.Join(modules, "old")))
	e.module("new", "[packages]\npacman = [\"foot\"]\n", nil)
	must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"new\"]\n"), 0o644))

	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "foot: old → new") {
		t.Fatalf("plan lacks the hand-over:\n%s", e.out.String())
	}
	must(t, e.run("apply", "-y"))
	if got := e.state(true).Owned[state.Pacman]; !slices.Equal(got["new"], []string{"foot"}) || got["old"] != nil {
		t.Fatalf("owned = %v", got)
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Fatalf("plan after apply:\n%s", e.out.String())
	}
	must(t, e.run("off", "-y", "new"))
	lacks(t, e.sys.Packages(), "foot")
}

// A package that a module releases but another installed package still
// needs stays installed, marked as a dependency, instead of failing the
// whole removal; pacman takes it out with the last package that needs it.
func TestOffKeepsPackagesOthersNeed(t *testing.T) {
	e := newEnv(t)
	e.module("x11", "[packages]\npacman = [\"xrandr\", \"picom\"]\naur = [\"applet\", \"helper\"]\n", nil)
	must(t, e.run("on", "-y", "x11"))
	e.sys.SetPackages(append(e.sys.Packages(), "steam", "tray")...)
	e.sys.SetRequires("steam xrandr", "tray helper")

	must(t, e.run("off", "-n", "x11"))
	out := e.out.String()
	for _, want := range []string{
		"remove packages: picom; keep xrandr, which other packages need, as dependencies",
		"= xrandr: needed by steam",
		"remove AUR packages: applet; keep helper, which other packages need, as dependencies",
		"= helper: needed by tray",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("off -n lacks %q:\n%s", want, out)
		}
	}

	must(t, e.run("off", "-y", "x11"))
	contains(t, e.sys.Packages(), "xrandr", "helper", "steam", "tray")
	lacks(t, e.sys.Packages(), "picom", "applet")
	contains(t, e.sys.Deps(), "xrandr", "helper")
	if owned := e.state(true).Owned[state.Pacman]; len(owned["x11"]) != 0 {
		t.Errorf("x11 still owns %v", owned["x11"])
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after off:\n%s", e.out.String())
	}
}

// clean marks what modules list (and protected packages) as explicitly
// installed, marks other needed packages as dependencies and removes the
// rest with the dependencies nothing needs any more.
func TestClean(t *testing.T) {
	e := newEnv(t)
	e.sys.SetPackages("base", "foot", "lib", "tool", "tool-lib", "orphan", "pixman")
	e.sys.SetDeps("foot", "tool-lib", "orphan", "pixman")
	e.sys.SetRequires("foot lib", "foot pixman", "tool tool-lib")
	e.module("m", "[packages]\npacman = [\"foot\", \"go\"]\n", nil)
	must(t, e.run("on", "-y", "m"))
	lacks(t, e.sys.Deps(), "foot") // taken over, so marked explicitly installed
	e.sys.SetDeps("foot", "tool-lib", "orphan", "pixman")
	before := e.sys.Packages()

	must(t, e.run("clean", "-n"))
	out := e.out.String()
	for _, want := range []string{
		"mark as explicitly installed (a module lists them or they are protected): foot",
		"mark as dependencies (no module lists them; other packages need them): lib",
		"remove packages no module lists, with the dependencies nothing else needs: orphan tool",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("clean -n lacks %q:\n%s", want, out)
		}
	}
	if !slices.Equal(e.sys.Packages(), before) {
		t.Fatal("clean -n changed packages")
	}

	must(t, e.run("doctor"))
	if out := e.out.String(); !strings.Contains(out, "nothing needs them: orphan tool") || !strings.Contains(out, "No problems found.") {
		t.Errorf("doctor:\n%s", out)
	}

	must(t, e.run("clean", "-y"))
	if got, want := e.sys.Packages(), []string{"base", "foot", "go", "lib", "pixman"}; !slices.Equal(got, want) {
		t.Errorf("packages = %v, want %v", got, want)
	}
	if got, want := e.sys.Deps(), []string{"lib", "pixman"}; !slices.Equal(got, want) {
		t.Errorf("deps = %v, want %v", got, want)
	}
	must(t, e.run("clean", "-n"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("clean after clean:\n%s", e.out.String())
	}

	// clean waits for apply.
	e.module("m", "[packages]\npacman = [\"foot\", \"go\", \"wmenu\"]\n", nil)
	if err := e.run("clean", "-y"); err == nil || !strings.Contains(err.Error(), "run 'arcus apply' first") {
		t.Fatalf("clean with apply pending: %v", err)
	}
}

// arcus machine writes the machine module from the running system; the
// module then works like any other, taking over what is already installed.
func TestMachine(t *testing.T) {
	e := newEnv(t)
	for path, content := range map[string]string{
		"proc/cpuinfo":     "vendor_id\t: GenuineIntel\n",
		"proc/self/mounts": "/dev/sda2 / ext4 rw 0 0\n/dev/sda1 /boot vfat rw 0 0\n",
	} {
		must(t, os.MkdirAll(filepath.Join(e.root, filepath.Dir(path)), 0o755))
		must(t, os.WriteFile(filepath.Join(e.root, path), []byte(content), 0o644))
	}
	must(t, os.MkdirAll(filepath.Join(e.root, "sys/firmware/efi"), 0o755))
	e.sys.SetPackages("linux", "linux-firmware", "grub", "efibootmgr", "zram-generator")

	e.profileFile("pc", "modules = [\"machine\"]\n")
	if err := e.run("plan", "pc"); err == nil || !strings.Contains(err.Error(), "'arcus machine' writes") {
		t.Errorf("plan before arcus machine: %v", err)
	}
	must(t, e.run("machine", "-n"))
	if out := e.out.String(); !strings.Contains(out, "+ module.toml") || !strings.Contains(out, "+ system/etc/systemd/zram-generator.conf") {
		t.Fatalf("machine -n:\n%s", out)
	}
	must(t, e.run("machine", "-y"))
	if !strings.Contains(e.out.String(), "Turn it on with 'arcus on machine'") {
		t.Errorf("machine -y, nothing selects it:\n%s", e.out.String())
	}
	must(t, os.RemoveAll(filepath.Join(e.root, "etc/arcus/modules/machine")))
	e.module("shell", "", nil)
	must(t, e.run("on", "-y", "shell"))
	must(t, os.WriteFile(e.hostPath(), []byte("profiles = [\"pc\"]\nmodules = [\"shell\"]\n"), 0o644))
	must(t, e.run("machine", "-y"))
	if !strings.Contains(e.out.String(), "Profile pc turns it on") {
		t.Errorf("machine -y, the pc profile selects it:\n%s", e.out.String())
	}
	must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"shell\"]\n"), 0o644))
	if !strings.Contains(e.read("etc/arcus/modules/machine/module.toml"), `"linux", "linux-firmware", "intel-ucode", "grub", "efibootmgr", "dosfstools", "e2fsprogs", "zram-generator"`) {
		t.Fatalf("module.toml:\n%s", e.read("etc/arcus/modules/machine/module.toml"))
	}
	must(t, e.run("machine"))
	if !strings.Contains(e.out.String(), "up to date") {
		t.Errorf("machine again:\n%s", e.out.String())
	}

	must(t, e.run("on", "-y", "machine"))
	contains(t, e.sys.Packages(), "intel-ucode", "dosfstools", "e2fsprogs")
	if e.read("etc/systemd/zram-generator.conf") == "<missing>" {
		t.Error("the zram config was not deployed")
	}
	if got := e.state(true).Owned[state.Pacman]["machine"]; !slices.Contains(got, "grub") || !slices.Contains(got, "intel-ucode") {
		t.Errorf("machine owns %v; grub was taken over, intel-ucode installed", got)
	}
	if err := e.run("rm", "-y", "machine"); err == nil || !strings.Contains(err.Error(), "machine-local") {
		t.Errorf("rm of the machine module: %v", err)
	}
}

// dirs makes sure home directories exist; off removes them only when empty.
func TestHomeDirs(t *testing.T) {
	e := newEnv(t)
	must(t, os.MkdirAll(filepath.Join(e.home, "Documents"), 0o755))
	must(t, os.WriteFile(filepath.Join(e.home, "Documents", "notes.md"), []byte("mine"), 0o644))
	e.module("base", `dirs = ["code", "Documents", "Pictures/Screenshots"]`, nil)

	must(t, e.run("plan", "base"))
	for _, want := range []string{"take over home directories for base (already there): Documents", "create home directories for base: code Pictures/Screenshots"} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, e.out.String())
		}
	}
	must(t, e.run("on", "-y", "base"))
	for _, d := range []string{"code", "Pictures/Screenshots"} {
		if info, err := os.Stat(filepath.Join(e.home, d)); err != nil || !info.IsDir() {
			t.Errorf("%s was not created", d)
		}
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after on:\n%s", e.out.String())
	}

	must(t, e.run("off", "-y", "base"))
	if _, err := os.Stat(filepath.Join(e.home, "code")); !errors.Is(err, iofs.ErrNotExist) {
		t.Error("the empty code directory must go")
	}
	if e.read("home/u/Documents/notes.md") != "mine" {
		t.Error("a directory with files in it must stay")
	}
	if got := e.state(false).Owned[state.HomeDirs]; len(got) != 0 {
		t.Errorf("still recorded: %v", got)
	}
}

// links owns symlinks in $HOME: created on, taken over when already right,
// moved when the target changes, and removed on off only while unchanged.
func TestHomeLinks(t *testing.T) {
	e := newEnv(t)
	e.module("sync", `links = { ".config/app/data" = "Sync/app/data", ".local/share/x" = "Sync/x" }`, nil)
	// One of them is already there and right.
	must(t, os.MkdirAll(filepath.Join(e.home, ".local/share"), 0o755))
	must(t, os.Symlink(filepath.Join(e.home, "Sync/x"), filepath.Join(e.home, ".local/share/x")))

	must(t, e.run("plan", "sync"))
	for _, want := range []string{"take over home links for sync (already there): .local/share/x -> Sync/x", "create home links for sync: .config/app/data -> Sync/app/data"} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, e.out.String())
		}
	}
	must(t, e.run("on", "-y", "sync"))
	link := filepath.Join(e.home, ".config/app/data")
	if got, err := os.Readlink(link); err != nil || got != filepath.Join(e.home, "Sync/app/data") {
		t.Fatalf("link = %q, %v", got, err)
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after on:\n%s", e.out.String())
	}

	// A new target replaces the link.
	e.module("sync", `links = { ".config/app/data" = "Sync/other", ".local/share/x" = "Sync/x" }`, nil)
	must(t, e.run("apply", "-y"))
	if got, _ := os.Readlink(link); got != filepath.Join(e.home, "Sync/other") {
		t.Errorf("after the target changed, link = %q", got)
	}

	// A link the user pointed elsewhere stays on off.
	must(t, os.Remove(filepath.Join(e.home, ".local/share/x")))
	must(t, os.Symlink("/elsewhere", filepath.Join(e.home, ".local/share/x")))
	must(t, e.run("off", "-y", "sync"))
	if _, err := os.Lstat(link); !errors.Is(err, iofs.ErrNotExist) {
		t.Error("the unchanged link must go")
	}
	if got, _ := os.Readlink(filepath.Join(e.home, ".local/share/x")); got != "/elsewhere" {
		t.Errorf("a changed link must stay, got %q", got)
	}
	if got := e.state(false).Owned[state.HomeLinks]; len(got) != 0 {
		t.Errorf("still recorded: %v", got)
	}

	// Something else at the path is never replaced.
	must(t, os.MkdirAll(filepath.Dir(link), 0o755))
	must(t, os.WriteFile(link, []byte("mine"), 0o644))
	if err := e.run("on", "-y", "sync"); err == nil || !strings.Contains(err.Error(), "already exists and isn't a link") {
		t.Errorf("on over a file: %v", err)
	}
	if e.read("home/u/.config/app/data") != "mine" {
		t.Error("the file was replaced")
	}
}

// A link that is already gone when its module stops listing it is
// forgotten by apply, not left for doctor, also when a home file of the
// module takes over its path.
func TestReleasedLinkAlreadyGoneIsForgotten(t *testing.T) {
	e := newEnv(t)
	e.module("lk", `links = { ".config/app/data" = "Sync/app/data" }`, nil)
	must(t, e.run("on", "-y", "lk"))
	must(t, os.Remove(filepath.Join(e.home, ".config/app/data")))
	e.module("lk", "", map[string]string{"home/.config/app/data": "mine"})

	must(t, e.run("plan"))
	for _, want := range []string{"update the record of home links that nothing removes:", ".config/app/data -> Sync/app/data: lk, already gone, forgotten"} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("plan lacks %q:\n%s", want, e.out.String())
		}
	}
	must(t, e.run("apply", "-y"))
	if got := e.state(false).Owned[state.HomeLinks]; len(got) != 0 {
		t.Errorf("still recorded: %v", got)
	}
	if got := e.read("home/u/.config/app/data"); got != "mine" {
		t.Errorf("data = %q", got)
	}
	must(t, e.run("plan"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Errorf("plan after apply:\n%s", e.out.String())
	}
	must(t, e.run("doctor"))
}

// A home file that takes over the path of a link its module dropped
// replaces nothing: the link goes first, so the plan promises no backup.
func TestHomeFileReplacesDroppedLink(t *testing.T) {
	e := newEnv(t)
	e.module("lk", `links = { ".config/app/data" = "Sync/app/data" }`, nil)
	must(t, e.run("on", "-y", "lk"))
	e.module("lk", "", map[string]string{"home/.config/app/data": "mine"})

	must(t, e.run("apply", "-y"))
	out := e.out.String()
	if !strings.Contains(out, "remove home links that still point at their target: .config/app/data -> Sync/app/data") || strings.Contains(out, "kept as") {
		t.Errorf("apply:\n%s", out)
	}
	if got := e.read("home/u/.config/app/data"); got != "mine" {
		t.Errorf("data = %q", got)
	}
	if got := e.state(false).Owned[state.HomeLinks]; len(got) != 0 {
		t.Errorf("still recorded: %v", got)
	}
}

// Turning on a module that conflicts with one the host file lists swaps
// them; one a profile brings in is refused.
func TestOnSwapsConflicts(t *testing.T) {
	e := newEnv(t)
	e.module("nebula", `category = "theme"`+"\n"+`conflicts = ["aurora"]`, map[string]string{"home/.config/theme/colors.sh": "nebula"})
	e.module("aurora", `category = "theme"`+"\n"+`conflicts = ["nebula"]`, map[string]string{"home/.config/theme/colors.sh": "aurora"})
	must(t, e.run("on", "-y", "nebula"))
	must(t, e.run("on", "-y", "aurora"))
	if !strings.Contains(e.out.String(), "Swapping nebula for aurora") {
		t.Errorf("on aurora:\n%s", e.out.String())
	}
	if got := e.read("home/u/.config/theme/colors.sh"); got != "aurora" {
		t.Errorf("colors.sh = %q", got)
	}
	if got := e.hostModules(); !slices.Equal(got, []string{"aurora"}) {
		t.Errorf("host modules = %v", got)
	}

	e.profileFile("look", "modules = [\"aurora\"]\n")
	must(t, os.WriteFile(e.hostPath(), []byte("profiles = [\"look\"]\n"), 0o644))
	if err := e.run("on", "-y", "nebula"); err == nil || !strings.Contains(err.Error(), "profile \"look\"") {
		t.Errorf("on nebula against a profile: %v", err)
	}
}

// A file added to a module that's on, where a file already is, shows in the
// plan as a replacement, and apply keeps the original.
func TestAddedFileReplacesOne(t *testing.T) {
	e := newEnv(t)
	dir := e.module("shell", "", map[string]string{"home/.bashrc": "bash"})
	must(t, e.run("on", "-y", "shell"))
	must(t, os.MkdirAll(filepath.Join(e.home, ".config/fastfetch"), 0o755))
	must(t, os.WriteFile(filepath.Join(e.home, ".config/fastfetch/config.jsonc"), []byte("mine"), 0o644))
	must(t, os.MkdirAll(filepath.Join(dir, "home/.config/fastfetch"), 0o755))
	must(t, os.WriteFile(filepath.Join(dir, "home/.config/fastfetch/config.jsonc"), []byte("module"), 0o644))

	must(t, e.run("plan"))
	if want := "! " + filepath.Join(e.home, ".config/fastfetch/config.jsonc") + " (the file there is kept as a backup)"; !strings.Contains(e.out.String(), want) {
		t.Errorf("plan lacks %q:\n%s", want, e.out.String())
	}
	must(t, e.run("apply", "-y"))
	if e.read("home/u/.config/fastfetch/config.jsonc") != "module" || e.read(userBackups+"/orig/.config/fastfetch/config.jsonc") != "mine" {
		t.Error("apply must deploy the module's file and keep the original")
	}
}

// A host file left in the config directory by arcus before 0.2.0 is
// refused with the move command, so on doesn't start an empty one.
func TestOldHostFileRefused(t *testing.T) {
	e := newEnv(t)
	e.module("shell", "", nil)
	old := filepath.Join(e.home, ".config", "arcus", "hosts", "testhost.toml")
	must(t, os.MkdirAll(filepath.Dir(old), 0o755))
	must(t, os.WriteFile(old, []byte("modules = [\"shell\"]\n"), 0o644))

	for _, args := range [][]string{{"plan"}, {"on", "-y", "shell"}} {
		if err := e.run(args...); err == nil || !strings.Contains(err.Error(), "mv "+old+" ") {
			t.Errorf("%v: %v", args, err)
		}
	}
	if _, err := os.Stat(filepath.Join(e.home, ".local", "state", "arcus", "host.toml")); err == nil {
		t.Error("a new host file was started")
	}
}

func TestUserNameRegex(t *testing.T) {
	for _, ok := range []string{"u", "alice", "Alice", "_svc", "first.last", "a-b_c", "machine$"} {
		if !userNameRegex.MatchString(ok) {
			t.Errorf("%q should be a valid login name", ok)
		}
	}
	for _, bad := range []string{"", "-u", ".u", "1u", "a b", "a/b", "a;b", "../x", "a$b"} {
		if userNameRegex.MatchString(bad) {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

// loadedHalf returns one half of a loaded app, for a test to act on the
// layers directly as an interrupted run would have left them.
func (e *env) loadedHalf(system bool) *half {
	e.t.Helper()
	a := e.app("")
	must(e.t, a.load(&opts{}))
	if system {
		return a.systemHalf()
	}
	return a.userHalf()
}

// A restack interrupted in either half stops plan and apply until doctor
// releases it; after that the layers converge and turn off cleanly.
func TestInterruptedRestackNeedsDoctor(t *testing.T) {
	for _, system := range []bool{false, true} {
		for _, at := range []string{"after an off", "after the last on"} {
			t.Run(fmt.Sprintf("system=%v/%s", system, at), func(t *testing.T) {
				e := newEnv(t)
				e.module("a", "", map[string]string{"home/.config/a/x": "a", "system/etc/a/x": "a"})
				e.module("b", "", map[string]string{"home/.config/b/y": "b", "system/etc/b/y": "b"})
				pristine := e.snapshot()
				must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"a\", \"b\"]\n"), 0o644))
				must(t, e.run("apply", "-y"))

				h := e.loadedHalf(system)
				st, err := h.loadState()
				must(t, err)
				must(t, h.layer.Hold())
				must(t, h.layer.Deactivate(e.ctx, "b", st.Modules, false))
				st.Modules = slices.DeleteFunc(st.Modules, func(m string) bool { return m == "b" })
				if at == "after the last on" {
					must(t, h.layer.Activate(e.ctx, "b", st.Modules))
					st.Modules = append(st.Modules, "b")
				}
				must(t, st.Save(h.statePath()))

				stuck := e.snapshot()
				for _, args := range [][]string{{"plan"}, {"apply", "-y"}} {
					if err := e.run(args...); err == nil || !strings.Contains(err.Error(), "doctor -fix") {
						t.Fatalf("%v = %v, want the doctor hint", args, err)
					}
				}
				assertSame(t, stuck, e.snapshot())

				_ = e.run("doctor", "-fix") // non-zero while the host file still needs apply
				if _, err := os.Stat(h.layer.HoldPath()); !errors.Is(err, iofs.ErrNotExist) {
					t.Fatalf("hold after doctor -fix: %v\n%s", err, e.out.String())
				}
				must(t, e.run("apply", "-y"))
				must(t, e.run("off", "-y", "a"))
				must(t, e.run("off", "-y", "b"))
				assertSame(t, pristine, e.snapshot())
			})
		}
	}
}

// A system hold that appears after apply checked for one, left by another
// run with its own user state, stops the root stage before it plans.
func TestRootStageRechecksTheHold(t *testing.T) {
	e := newEnv(t)
	e.module("a", "", map[string]string{"system/etc/a/x": "a"})
	must(t, os.WriteFile(e.hostPath(), []byte("modules = [\"a\"]\n"), 0o644))
	hold := e.loadedHalf(true).layer.HoldPath()

	a := e.app("")
	sudo := a.sudo
	a.sudo = func(args []string) error {
		must(t, os.MkdirAll(filepath.Dir(hold), 0o755))
		must(t, os.WriteFile(hold, []byte(`{"version":1,"module":"_restack","status":"active"}`), 0o644))
		return sudo(args)
	}
	if err := a.run([]string{"apply", "-y"}); err == nil || !strings.Contains(err.Error(), "doctor -fix") {
		t.Fatalf("apply = %v, want the doctor hint from the root stage", err)
	}
	if got := e.read("etc/a/x"); got != "<missing>" {
		t.Errorf("etc/a/x = %q, deployed despite the hold", got)
	}
}

// doctor releases a hold before it finishes an interrupted turn-off, so a
// directory the turn-off created around a held one isn't stranded, whatever
// the module's name sorts like.
func TestDoctorReleasesTheHoldFirst(t *testing.T) {
	for _, x := range []string{"a", "0a"} {
		t.Run(x, func(t *testing.T) {
			e := newEnv(t)
			e.module("base", "", map[string]string{"home/.config/app/base": "base"})
			e.module(x, "", map[string]string{"home/.config/app/eq/x": "x"})
			e.module("zb", "", map[string]string{"home/.config/app/eq/deep/y": "y"})
			pristine := e.snapshot()
			must(t, os.WriteFile(e.hostPath(), []byte(fmt.Sprintf("modules = [\"base\", %q, \"zb\"]\n", x)), 0o644))
			must(t, e.run("apply", "-y"))

			// A restack from x died while turning x off.
			h := e.loadedHalf(false)
			st, err := h.loadState()
			must(t, err)
			must(t, h.layer.Hold())
			must(t, h.layer.Deactivate(e.ctx, "zb", st.Modules, false))
			st.Modules = slices.DeleteFunc(st.Modules, func(m string) bool { return m == "zb" })
			must(t, st.Save(h.statePath()))
			ledger := filepath.Join(h.layer.StateDir, "ledger", x+".json")
			data, err := os.ReadFile(ledger)
			must(t, err)
			must(t, os.WriteFile(ledger, bytes.Replace(data, []byte(`"status": "active"`), []byte(`"status": "deactivating"`), 1), 0o644))

			_ = e.run("doctor", "-fix")
			must(t, os.WriteFile(e.hostPath(), []byte("modules = []\n"), 0o644))
			must(t, e.run("apply", "-y"))
			assertSame(t, pristine, e.snapshot())
		})
	}
}

// An own build that another pending own build needs to build is installed
// first, in its own batch; unrelated builds share the first batch.
func TestOwnBuildDependencies(t *testing.T) {
	for _, c := range []struct{ name, kind, check string }{
		{"depends", "depends", "check() { :; }\n"},
		{"makedepends", "makedepends", "check() { :; }\n"},
		{"checkdepends", "checkdepends", "check() { :; }\n"},
		// Check dependencies count even without a check function.
		{"checkdepends without check", "checkdepends", ""},
	} {
		kind := c.kind
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			t.Setenv("XDG_CACHE_HOME", "")
			e.module("builds", "[packages]\nlocal = [\"consumer\", \"base\", \"other\"]\n", map[string]string{
				"pkg/consumer/PKGBUILD": "pkgname=consumer\npkgver=1\npkgrel=1\n" + c.check,
				"pkg/base/PKGBUILD":     "pkgname=base\npkgver=1\npkgrel=1\n",
				"pkg/other/PKGBUILD":    "pkgname=other\npkgver=1\npkgrel=1\n",
			})
			e.sys.SetMeta("consumer " + kind + " base>=1")
			must(t, e.run("plan", "builds"))
			if want := `user  build base from builds/pkg/base
user  build other from builds/pkg/other
root  install own build for builds: base
root  install own build for builds: other
user  build consumer from builds/pkg/consumer
root  install own build for builds: consumer
`; !strings.Contains(e.out.String(), want) {
				t.Fatalf("plan lacks\n%s\ngot\n%s", want, e.out.String())
			}
			must(t, e.run("on", "-y", "builds"))
			log := strings.Join(e.sys.Log(), "\n")
			firstInstall := strings.Index(log, "pacman -U")
			consumer := strings.Index(log, "in consumer")
			if firstInstall < 0 || consumer < firstInstall || e.count("pacman -U") != 2 {
				t.Fatal(log)
			}
			contains(t, e.sys.Packages(), "base", "consumer", "other")
			must(t, e.run("apply", "-y"))
			if e.count("pacman -U") != 2 {
				t.Fatal("apply rebuilt unchanged packages")
			}
		})
	}
}

func TestOwnBuildCycle(t *testing.T) {
	e := newEnv(t)
	e.module("cycle", "[packages]\nlocal = [\"a\", \"b\"]\n", map[string]string{
		"pkg/a/PKGBUILD": "pkgname=a\npkgver=1\npkgrel=1\n",
		"pkg/b/PKGBUILD": "pkgname=b\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetMeta("a depends b", "b makedepends a")
	err := e.run("on", "-y", "cycle")
	if err == nil || !strings.Contains(err.Error(), "own builds need each other in a cycle: a → b → a") {
		t.Fatalf("cycle: %v", err)
	}
	if e.count("makepkg") != 0 || e.sudos != 0 {
		t.Fatal("cycle acted before refusing")
	}
}

func TestOwnBuildBatchHashRefusesChangedRecipe(t *testing.T) {
	e := newEnv(t)
	dir := e.module("builds", "[packages]\nlocal = [\"a\"]\n", map[string]string{
		"pkg/a/PKGBUILD": "pkgname=a\npkgver=1\npkgrel=1\n",
	})
	a := e.app("")
	sudo := a.sudo
	a.sudo = func(args []string) error {
		if slices.Contains(args, "-local") {
			must(t, os.WriteFile(filepath.Join(dir, "pkg/a/PKGBUILD"), []byte("pkgname=a\npkgver=2\npkgrel=1\n"), 0o644))
		}
		return sudo(args)
	}
	err := a.run([]string{"on", "-y", "builds"})
	if err == nil || !strings.Contains(err.Error(), "root steps changed") {
		t.Fatalf("changed recipe: %v", err)
	}
	if e.count("pacman -U") != 0 {
		t.Fatal("installed changed recipe")
	}
}

// A build waits for a pending own build that provides what it needs.
func TestOwnBuildDependencyThroughProvides(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("builds", "[packages]\nlocal = [\"consumer\", \"libfoo-git\"]\n", map[string]string{
		"pkg/consumer/PKGBUILD":   "pkgname=consumer\npkgver=1\npkgrel=1\n",
		"pkg/libfoo-git/PKGBUILD": "pkgname=libfoo-git\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetMeta("consumer makedepends libfoo>=1", "libfoo-git provides libfoo=1")
	must(t, e.run("on", "-y", "builds"))
	if e.count("pacman -U") != 2 {
		t.Fatal(strings.Join(e.sys.Log(), "\n"))
	}
	contains(t, e.sys.Packages(), "consumer", "libfoo-git")
}

// A later batch removes a package that an earlier batch's build made
// needed: the root stage still matches the plan, although pacman now lists
// the earlier build as needing it.
func TestOwnBuildBatchReplacesWhatAnEarlierOneNeeds(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("builds", "[packages]\nlocal = [\"replacement\", \"a\"]\n", map[string]string{
		"pkg/a/PKGBUILD":           "pkgname=a\npkgver=1\npkgrel=1\n",
		"pkg/replacement/PKGBUILD": "pkgname=replacement\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetPackages("old")
	e.sys.SetRequires("a old")
	e.sys.SetMeta("replacement makedepends a", "replacement provides old", "replacement conflicts old", "a pkgdepends old")
	must(t, e.run("on", "-y", "builds"))
	if got := e.sys.Packages(); !slices.Equal(got, []string{"a", "replacement"}) {
		t.Fatalf("packages = %v\n%s", got, strings.Join(e.sys.Log(), "\n"))
	}
}

// When a later batch fails to build, the earlier ones stay installed and
// recorded; running the command again builds only what is left.
func TestOwnBuildLaterBatchFails(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("builds", "[packages]\nlocal = [\"consumer\", \"base\"]\n", map[string]string{
		"pkg/consumer/PKGBUILD": "pkgname=consumer\npkgver=1\npkgrel=1\n",
		"pkg/base/PKGBUILD":     "pkgname=base\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetMeta("consumer makedepends base", "consumer makedepends missing")
	if err := e.run("on", "-y", "builds"); err == nil || !strings.Contains(err.Error(), "building consumer") {
		t.Fatalf("got %v", err)
	}
	if got := e.sys.Packages(); !slices.Equal(got, []string{"base"}) || e.hostModules() != nil {
		t.Fatalf("packages = %v, host modules = %v", got, e.hostModules())
	}
	if st := e.state(true); !slices.Equal(st.Owned[state.Local]["builds"], []string{"base"}) || st.Built["base"] == "" {
		t.Fatalf("base not recorded: %+v", st)
	}

	e.sys.SetMeta("consumer makedepends base")
	must(t, e.run("on", "-y", "builds"))
	if e.count("makepkg --syncdeps --rmdeps --force --clean --noconfirm in base") != 1 || e.count("pacman -U") != 2 {
		t.Fatal(strings.Join(e.sys.Log(), "\n"))
	}
	contains(t, e.sys.Packages(), "base", "consumer")
}

// An own build is installed with, or after, the pending own build its
// package depends on, even when that one has to wait for another batch.
func TestOwnBuildInstalledWithWhatItNeeds(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("builds", "[packages]\nlocal = [\"app\", \"lib\", \"tool\"]\n", map[string]string{
		"pkg/app/PKGBUILD":  "pkgname=app\npkgver=1\npkgrel=1\n",
		"pkg/lib/PKGBUILD":  "pkgname=lib\npkgver=1\npkgrel=1\n",
		"pkg/tool/PKGBUILD": "pkgname=tool\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetMeta("app pkgdepends lib", "lib makedepends tool")
	must(t, e.run("on", "-y", "builds"))
	contains(t, e.sys.Packages(), "app", "lib", "tool")
	if e.count("pacman -U") != 2 {
		t.Fatal(strings.Join(e.sys.Log(), "\n"))
	}
}

// A forced rebuild of packages already built still builds them in order.
func TestOwnBuildRebuildKeepsOrder(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("builds", "[packages]\nlocal = [\"consumer\", \"base\"]\n", map[string]string{
		"pkg/consumer/PKGBUILD": "pkgname=consumer\npkgver=1\npkgrel=1\n",
		"pkg/base/PKGBUILD":     "pkgname=base\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetMeta("consumer makedepends base")
	must(t, e.run("on", "-y", "builds"))
	e.sys.SetPackages("consumer")
	must(t, e.run("rebuild", "-y", "consumer", "base"))
	contains(t, e.sys.Packages(), "base", "consumer")
}

// The root stage reads the built packages: when one depends on something
// .SRCINFO didn't list and another member of its batch removes the only
// provider, it refuses before removing anything.
func TestOwnBuildBatchKeepsWhatItsPackagesNeed(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("builds", "[packages]\nlocal = [\"c\", \"r\"]\n", map[string]string{
		"pkg/c/PKGBUILD": "pkgname=c\npkgver=1\npkgrel=1\n",
		"pkg/r/PKGBUILD": "pkgname=r\npkgver=1\npkgrel=1\n",
	})
	e.sys.SetPackages("x")
	meta := []string{"x provides virt", "r conflicts x"}
	e.sys.SetMeta(meta...)

	a := e.app("")
	sudo := a.sudo
	a.sudo = func(args []string) error {
		// The built package depends on virt; the recipe's .SRCINFO didn't say.
		e.sys.SetMeta(append(meta, "c pkgdepends virt")...)
		return sudo(args)
	}
	err := a.run([]string{"on", "-y", "builds"})
	if err == nil || !strings.Contains(err.Error(), "c needs virt, which this batch would remove") {
		t.Fatalf("on = %v", err)
	}
	log := strings.Join(e.sys.Log(), "\n")
	if strings.Contains(log, "-Rdd") || strings.Contains(log, "pacman -U") {
		t.Fatalf("the batch ran:\n%s", log)
	}
	contains(t, e.sys.Packages(), "x")
}

// Adopted packages are marked explicitly installed in SystemTeardown before
// AUR or pacman removals run, so -Rns never orphans a package being taken over.
func TestRemovalCascadeKeepsAdopted(t *testing.T) {
	t.Run("AUR removal cascade to pacman adopt", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\naur = [\"applet\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetPackages(append(e.sys.Packages(), "foot")...)
		e.sys.SetDeps("foot")
		e.sys.SetRequires("applet foot")
		e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foot\"]\n", nil)

		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "foot")
		lacks(t, e.sys.Packages(), "applet")
		lacks(t, e.sys.Deps(), "foot")
		contains(t, e.state(true).Owned[state.Pacman]["b"], "foot")
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Errorf("plan after on:\n%s", e.out.String())
		}
		must(t, e.run("doctor"))
	})

	t.Run("AUR-only adoption cascade with no pacman packages", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\naur = [\"applet\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetPackages(append(e.sys.Packages(), "helper")...)
		e.sys.SetDeps("helper")
		e.sys.SetRequires("applet helper")
		e.module("b", "conflicts = [\"a\"]\n[packages]\naur = [\"helper\"]\n", nil)

		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "helper")
		lacks(t, e.sys.Packages(), "applet")
		lacks(t, e.sys.Deps(), "helper")
		contains(t, e.state(false).Owned[state.AUR]["b"], "helper")
	})

	t.Run("pacman swap cascade to pacman adopt", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\npacman = [\"sway\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetPackages(append(e.sys.Packages(), "foot")...)
		e.sys.SetDeps("foot")
		e.sys.SetRequires("sway foot")
		e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foot\"]\n", nil)

		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "foot")
		lacks(t, e.sys.Packages(), "sway")
		lacks(t, e.sys.Deps(), "foot")
		contains(t, e.state(true).Owned[state.Pacman]["b"], "foot")
	})
}

// AURRemove runs before Packages, so planning projects direct AUR removals out
// of Conflicts and RequiredBy while SystemTeardown skips conflict queries.
func TestAURRemoveProjectedInPackages(t *testing.T) {
	t.Run("conflicts and SystemTeardown skips conflict queries", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\naur = [\"foo-git\", \"applet\", \"kept-aur\"]\n", map[string]string{
			"system/etc/a.conf": "a",
		})
		must(t, e.run("on", "-y", "a"))
		e.sys.SetPackages(append(e.sys.Packages(), "old", "stay")...)
		e.sys.SetRequires("applet old", "stay kept-aur")
		e.sys.SetMeta("foo conflicts foo-git", "foo conflicts old", "bar conflicts kept-aur")
		e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\", \"bar\"]\n", nil)

		must(t, e.run("on", "-n", "b"))
		out := e.out.String()
		if strings.Contains(out, "x foo-git:") {
			t.Errorf("plan should not RemoveConflicting outgoing AUR pkg foo-git:\n%s", out)
		}
		if strings.Contains(out, "needed by applet") {
			t.Errorf("plan should strip outgoing AUR pkg applet from needed by:\n%s", out)
		}
		if !strings.Contains(out, "x kept-aur: conflicts with bar; needed by stay") {
			t.Errorf("plan should still RemoveConflicting kept-aur:\n%s", out)
		}

		// Wrap sudo to observe calls made specifically during SystemTeardown.
		a := e.app("")
		sudo := a.sudo
		var teardownLog []string
		a.sudo = func(args []string) error {
			before := len(e.sys.Log())
			err := sudo(args)
			if i := slices.Index(args, "-stage"); i >= 0 && i+1 < len(args) && args[i+1] == strconv.Itoa(int(plan.SystemTeardown)) {
				teardownLog = append(teardownLog, e.sys.Log()[before:]...)
			}
			return err
		}
		must(t, a.run([]string{"on", "-y", "b"}))
		for _, line := range teardownLog {
			if line == "pacman -Qi" || strings.HasPrefix(line, "pacman -Si ") {
				t.Errorf("SystemTeardown ran conflict query %q", line)
			}
		}
		contains(t, e.sys.Packages(), "foo", "bar", "stay")
		lacks(t, e.sys.Packages(), "foo-git", "applet", "old", "kept-aur")
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Errorf("plan after on:\n%s", e.out.String())
		}
	})

	t.Run("RequiredBy and Kept with sole and shared AUR dependers", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\naur = [\"applet\"]\npacman = [\"bar\", \"shared\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetPackages(append(e.sys.Packages(), "steam")...)
		e.sys.SetRequires("applet bar", "applet shared", "steam shared")

		must(t, e.run("off", "-n", "a"))
		out := e.out.String()
		if !strings.Contains(out, "= shared: needed by steam\n") {
			t.Errorf("plan should omit outgoing applet from shared's needed by:\n%s", out)
		}
		if strings.Contains(out, "= bar:") {
			t.Errorf("plan should remove bar instead of keeping it:\n%s", out)
		}

		must(t, e.run("off", "-y", "a"))
		lacks(t, e.sys.Packages(), "applet", "bar")
		contains(t, e.sys.Packages(), "shared", "steam")
		contains(t, e.sys.Deps(), "shared")
		must(t, e.run("plan"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Errorf("plan after off:\n%s", e.out.String())
		}
	})

	t.Run("package owned in both pacman and AUR released together", func(t *testing.T) {
		e := newEnv(t)
		e.sys.SetPackages("dup")
		e.module("a", "[packages]\naur = [\"dup\"]\npacman = [\"dup\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		contains(t, e.state(true).Owned[state.Pacman]["a"], "dup")
		contains(t, e.state(false).Owned[state.AUR]["a"], "dup")

		must(t, e.run("off", "-y", "a"))
		lacks(t, e.sys.Packages(), "dup")
		if len(e.state(true).Owned) != 0 || len(e.state(false).Owned) != 0 {
			t.Errorf("state left behind: sys=%v usr=%v", e.state(true).Owned, e.state(false).Owned)
		}
	})
}

// Moving a package between pacman and AUR hands ownership over without
// uninstalling or demoting it to --asdeps.
func TestCrossKindPacmanAURHandOver(t *testing.T) {
	t.Run("AUR to pacman with outgoing depender (explicit and dep)", func(t *testing.T) {
		for _, dep := range []bool{false, true} {
			name := "explicit"
			if dep {
				name = "asdeps"
			}
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				e.module("a", "[packages]\naur = [\"foo\"]\npacman = [\"bar\"]\n", nil)
				must(t, e.run("on", "-y", "a"))
				if dep {
					e.sys.SetDeps("foo")
				}
				e.sys.SetRequires("bar foo")
				e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n", nil)

				must(t, e.run("on", "-y", "b"))
				contains(t, e.sys.Packages(), "foo")
				lacks(t, e.sys.Packages(), "bar")
				lacks(t, e.sys.Deps(), "foo")
				contains(t, e.state(true).Owned[state.Pacman]["b"], "foo")
				if len(e.state(false).Owned[state.AUR]) != 0 {
					t.Errorf("AUR state still owns: %v", e.state(false).Owned[state.AUR])
				}
				for _, line := range e.sys.Log() {
					if strings.Contains(line, "--asdeps") && strings.Contains(line, "foo") {
						t.Errorf("foo was demoted: %s", line)
					}
				}
			})
		}
	})

	t.Run("AUR to pacman with staying depender", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\naur = [\"foo\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetPackages(append(e.sys.Packages(), "stay")...)
		e.sys.SetRequires("stay foo")
		e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n", nil)

		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "foo", "stay")
		lacks(t, e.sys.Deps(), "foo")
		contains(t, e.state(true).Owned[state.Pacman]["b"], "foo")
	})

	t.Run("mixed AUR removal and pacman hand-over", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "[packages]\naur = [\"applet\", \"foo\"]\n", nil)
		must(t, e.run("on", "-y", "a"))
		e.sys.SetRequires("applet foo")
		e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n", nil)

		must(t, e.run("on", "-y", "b"))
		contains(t, e.sys.Packages(), "foo")
		lacks(t, e.sys.Packages(), "applet")
		lacks(t, e.sys.Deps(), "foo")
		contains(t, e.state(true).Owned[state.Pacman]["b"], "foo")
		if len(e.state(false).Owned[state.AUR]) != 0 {
			t.Errorf("AUR state still owns: %v", e.state(false).Owned[state.AUR])
		}
		for _, line := range e.sys.Log() {
			if strings.Contains(line, "-Rns") && strings.Contains(line, "foo") {
				t.Errorf("foo was passed to -Rns: %s", line)
			}
		}
	})

	t.Run("pacman to AUR unrequired and with staying depender", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			dep     bool
			staying bool
		}{
			{"explicit unrequired", false, false},
			{"asdeps with staying depender", true, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newEnv(t)
				e.module("a", "[packages]\npacman = [\"foo\"]\n", nil)
				must(t, e.run("on", "-y", "a"))
				if tc.dep {
					e.sys.SetDeps("foo")
				}
				if tc.staying {
					e.sys.SetPackages(append(e.sys.Packages(), "stay")...)
					e.sys.SetRequires("stay foo")
				}
				e.module("b", "conflicts = [\"a\"]\n[packages]\naur = [\"foo\"]\n", nil)

				must(t, e.run("on", "-y", "b"))
				contains(t, e.sys.Packages(), "foo")
				lacks(t, e.sys.Deps(), "foo")
				contains(t, e.state(false).Owned[state.AUR]["b"], "foo")
				if len(e.state(true).Owned[state.Pacman]) != 0 {
					t.Errorf("pacman state still owns: %v", e.state(true).Owned[state.Pacman])
				}
				for _, line := range e.sys.Log() {
					if strings.Contains(line, "--asdeps") && strings.Contains(line, "foo") {
						t.Errorf("foo was demoted: %s", line)
					}
				}
			})
		}
	})
}

// Releasing a local own build while another module lists the same package
// under pacman or AUR refuses before anything runs.
func TestRefusesLocalCrossKindMove(t *testing.T) {
	e := newEnv(t)
	t.Setenv("XDG_CACHE_HOME", "")
	e.module("a", "[packages]\nlocal = [\"foo\"]\naur = [\"applet\"]\n", map[string]string{
		"pkg/foo/PKGBUILD": "pkgname=foo\npkgver=1\npkgrel=1\n",
	})
	must(t, e.run("on", "-y", "a"))
	e.sys.SetRequires("applet foo")
	e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n", nil)

	err := e.run("on", "-y", "b")
	if err == nil || !strings.Contains(err.Error(), "own build foo is being released while module b lists it under pacman") {
		t.Fatalf("err = %v", err)
	}
	contains(t, e.sys.Packages(), "foo", "applet")
	if got := e.hostModules(); !slices.Equal(got, []string{"a"}) {
		t.Errorf("host modules changed on refusal: %v", got)
	}
}

// exec-system never projects unexecuted AUR removals: if AURRemove has not run
// yet, invoking the Packages stage with the projected hash must refuse.
func TestExecSystemPackagesRefusesWithoutAURRemove(t *testing.T) {
	e := newEnv(t)
	e.module("a", "[packages]\naur = [\"foo-git\"]\n", nil)
	must(t, e.run("on", "-y", "a"))
	e.sys.SetMeta("foo conflicts foo-git")
	e.module("b", "conflicts = [\"a\"]\n[packages]\npacman = [\"foo\"]\n", nil)

	a := e.app("")
	must(t, a.load(&opts{}))
	in, err := a.input([]string{"b"})
	must(t, err)
	steps, err := a.plan(in, nil)
	must(t, err)
	pkgSteps := plan.Filter(steps, plan.Packages)
	for _, s := range pkgSteps {
		if s.Op == plan.RemoveConflicting {
			t.Fatalf("preview did not project out foo-git: %+v", pkgSteps)
		}
	}

	err = a.sudo([]string{
		"-stage", strconv.Itoa(int(plan.Packages)),
		"-hash", plan.Hash(pkgSteps),
		"-home", e.home,
		"-config", filepath.Join(e.home, ".config", "arcus"),
		"-state", filepath.Join(e.home, ".local", "state", "arcus"),
		"--", "b",
	})
	if err == nil || !strings.Contains(err.Error(), "changed since the plan was shown") {
		t.Fatalf("exec-system without AURRemove = %v", err)
	}
	lacks(t, e.sys.Packages(), "foo")
	contains(t, e.sys.Packages(), "foo-git")
}

func TestMvRefusesSymlinkedParentWithoutMovingDir(t *testing.T) {
	t.Run("home symlinked parent", func(t *testing.T) {
		e := newEnv(t)
		e.module("old", "", map[string]string{"home/sub/rc": "from old"})
		must(t, e.run("on", "-y", "old"))

		elsewhere := filepath.Join(t.TempDir(), "sub")
		must(t, os.Rename(filepath.Join(e.home, "sub"), elsewhere))
		must(t, os.Symlink(elsewhere, filepath.Join(e.home, "sub")))

		err := e.run("mv", "old", "new")
		if err == nil || !strings.Contains(err.Error(), "is a symlink") {
			t.Fatalf("mv = %v, want symlinked-parent refusal", err)
		}
		oldDir := filepath.Join(e.home, ".config", "arcus", "modules", "old")
		newDir := filepath.Join(e.home, ".config", "arcus", "modules", "new")
		if _, err := os.Stat(oldDir); err != nil {
			t.Fatalf("old module dir was moved despite refusal: %v", err)
		}
		if _, err := os.Lstat(newDir); !errors.Is(err, iofs.ErrNotExist) {
			t.Fatalf("new module dir appeared despite refusal: %v", err)
		}
		if got := e.hostModules(); !slices.Equal(got, []string{"old"}) {
			t.Errorf("host modules changed: %v", got)
		}
	})

	t.Run("system backup symlinked parent", func(t *testing.T) {
		e := newEnv(t)
		e.module("old", "", map[string]string{
			"home/rc":             "home old",
			"system/etc/sub/conf": "sys old",
		})
		e.module("top", "", map[string]string{"system/etc/sub/conf": "sys top"})
		must(t, e.run("on", "-y", "old"))
		must(t, e.run("on", "-y", "top"))
		// Only a sidecar backup older versions left lies below etc/sub; one
		// in the store is out of the link's reach.
		e.legacySystemBackups("top", "old")

		elsewhere := filepath.Join(t.TempDir(), "sub")
		sysSub := filepath.Join(e.root, "etc", "sub")
		must(t, os.Rename(sysSub, elsewhere))
		must(t, os.Symlink(elsewhere, sysSub))

		err := e.run("mv", "old", "new")
		if err == nil || !strings.Contains(err.Error(), "is a symlink") {
			t.Fatalf("mv = %v, want system symlinked-parent refusal", err)
		}
		if strings.Contains(err.Error(), "run 'arcus doctor'") {
			t.Errorf("pre-flight refusal should not tell user to run doctor: %v", err)
		}
		oldDir := filepath.Join(e.home, ".config", "arcus", "modules", "old")
		if _, err := os.Stat(oldDir); err != nil {
			t.Fatalf("old module dir was moved despite system refusal: %v", err)
		}
		if got := e.state(false).Modules; !slices.Equal(got, []string{"old"}) {
			t.Errorf("user state changed despite system refusal: %v", got)
		}
		if got := e.hostModules(); !slices.Equal(got, []string{"old", "top"}) {
			t.Errorf("host modules changed: %v", got)
		}
	})

	t.Run("unwritable modules parent dir caught before system rename", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root bypasses directory mode bits")
		}
		e := newEnv(t)
		e.module("old", "", map[string]string{"system/etc/old.conf": "sys old"})
		must(t, e.run("on", "-y", "old"))

		modsDir := filepath.Join(e.home, ".config", "arcus", "modules")
		must(t, os.Chmod(modsDir, 0o555))
		t.Cleanup(func() { _ = os.Chmod(modsDir, 0o755) })

		if err := e.run("mv", "old", "new"); err == nil {
			t.Fatal("mv succeeded on read-only modules dir")
		}
		if got := e.state(true).Modules; !slices.Equal(got, []string{"old"}) {
			t.Errorf("system state renamed despite read-only modules dir: %v", got)
		}
	})
}

func TestHomeLinkRefusesDeployedFiles(t *testing.T) {
	t.Run("plan refuses link over deployed dir and never says move it away", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "", map[string]string{"home/.config/app/rc": "from a"})
		must(t, e.run("on", "-y", "a"))

		e.module("b", `links = { ".config/app" = "Sync/app" }`, nil)
		err := e.run("on", "-y", "b")
		if err == nil {
			t.Fatal("on b succeeded despite deployed files under .config/app")
		}
		if strings.Contains(err.Error(), "move it away") {
			t.Errorf("error led user into moving deployed dir: %v", err)
		}
		if got := e.hostModules(); !slices.Equal(got, []string{"a"}) {
			t.Errorf("host modules changed on refusal: %v", got)
		}
	})

	t.Run("swap turning off deployed module succeeds", func(t *testing.T) {
		e := newEnv(t)
		e.module("a", "", map[string]string{"home/.config/app/rc": "from a"})
		must(t, e.run("on", "-y", "a"))

		e.module("b", "conflicts = [\"a\"]\nlinks = { \".config/app\" = \"Sync/app\" }\n", nil)
		must(t, e.run("on", "-y", "b"))
		got, err := os.Readlink(filepath.Join(e.home, ".config/app"))
		must(t, err)
		if got != filepath.Join(e.home, "Sync/app") {
			t.Fatalf("link = %q", got)
		}
	})

	t.Run("runtime link guard refuses even when host dir is already gone", func(t *testing.T) {
		e := newEnv(t)
		e.module("alpha", "", map[string]string{"home/.config/app/rc": "from alpha"})
		must(t, e.run("on", "-y", "alpha"))
		must(t, os.RemoveAll(filepath.Join(e.home, ".config/app")))

		a := e.app("")
		must(t, a.load(&opts{}))
		err := a.link(".config/app -> Sync/app")
		if err == nil || !strings.Contains(err.Error(), "alpha") || strings.Contains(err.Error(), "move it away") {
			t.Fatalf("link() = %v, want refusal naming module alpha", err)
		}
		if _, statErr := os.Lstat(filepath.Join(e.home, ".config/app")); !errors.Is(statErr, iofs.ErrNotExist) {
			t.Fatalf("link was created despite ledger entries: %v", statErr)
		}
	})
}

func TestUnitAlsoTeardown(t *testing.T) {
	writeUnit := func(e *env, user bool, name, content string) {
		t.Helper()
		dir := filepath.Join(e.root, "usr/lib/systemd/system")
		if user {
			dir = filepath.Join(e.root, "usr/lib/systemd/user")
		}
		must(t, os.MkdirAll(dir, 0o755))
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644))
	}

	t.Run("one-way Also= re-enables staying unit without --now", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "a.service", "[Install]\nWantedBy=multi-user.target\nAlso=b.service\n")
		writeUnit(e, false, "b.service", "[Install]\nWantedBy=multi-user.target\n")
		e.module("stay", "[units]\nsystem = [\"b.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"a.service\"]\nnow = true\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))

		must(t, e.run("off", "-y", "leave"))
		if got := e.sys.Units(false); !slices.Equal(got, []string{"b.service"}) {
			t.Fatalf("enabled units after off = %v, want [b.service]", got)
		}
		if out := e.out.String(); !strings.Contains(out, "re-enable system units disabled with another unit: b.service") {
			t.Errorf("plan output missing re-enable step:\n%s", out)
		}
		for _, line := range e.sys.Log() {
			if strings.Contains(line, "enable --now b.service") {
				t.Errorf("re-enable must not pass --now: %s", line)
			}
		}
		must(t, e.run("apply", "-n"))
		if !strings.Contains(e.out.String(), "Nothing to do.") {
			t.Errorf("expected no-op apply after off, got:\n%s", e.out.String())
		}
	})

	t.Run("shared Also= keeps staying unit enabled", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "a.service", "[Install]\nWantedBy=multi-user.target\nAlso=shared.socket\n")
		writeUnit(e, false, "m.service", "[Install]\nWantedBy=multi-user.target\nAlso=shared.socket\n")
		writeUnit(e, false, "shared.socket", "[Install]\nWantedBy=sockets.target\n")
		e.module("stay", "[units]\nsystem = [\"m.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"a.service\"]\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))
		e.sys.SetUnits(false, append(e.sys.Units(false), "shared.socket")...)

		must(t, e.run("off", "-y", "leave"))
		if got := e.sys.Units(false); !slices.Equal(got, []string{"m.service", "shared.socket"}) {
			t.Fatalf("enabled units = %v, want [m.service shared.socket]", got)
		}
	})

	t.Run("mutual Also= cycle keeps leaving unit covered by staying module", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "homed.service", "[Install]\nWantedBy=multi-user.target\nAlso=homed-activate.service\n")
		writeUnit(e, false, "homed-activate.service", "[Install]\nWantedBy=multi-user.target\nAlso=homed.service\n")
		e.module("stay", "[units]\nsystem = [\"homed.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"homed-activate.service\"]\nnow = true\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))

		must(t, e.run("off", "-y", "leave"))
		if got := e.sys.Units(false); !slices.Equal(got, []string{"homed-activate.service", "homed.service"}) {
			t.Fatalf("enabled units = %v, want both kept", got)
		}
		out := e.out.String()
		if !strings.Contains(out, "keep system units of leave") || strings.Contains(out, "(and stop them)") {
			t.Errorf("unexpected plan description for kept-only disable:\n%s", out)
		}
		if len(e.state(true).Owned[state.SystemUnits]["leave"]) != 0 {
			t.Errorf("ownership of leave was not dropped: %v", e.state(true).Owned[state.SystemUnits])
		}
	})

	t.Run("bare template Also= restores staying instance and refuses unmanaged sibling", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "parent.service", "[Install]\nWantedBy=multi-user.target\nAlso=worker@.service\n")
		writeUnit(e, false, "worker@.service", "[Install]\nWantedBy=multi-user.target\nDefaultInstance=def\n")
		e.module("stay", "[units]\nsystem = [\"worker@kept.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"parent.service\"]\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))
		e.sys.SetUnits(false, append(e.sys.Units(false), "worker@def.service", "worker@hand.service")...)

		// Unmanaged non-default sibling refuses before mutating host file or units.
		err := e.run("off", "-y", "leave")
		if err == nil || !strings.Contains(err.Error(), "worker@hand.service") || !strings.Contains(err.Error(), "systemctl disable worker@hand.service") {
			t.Fatalf("err = %v, want unmanaged sibling refusal", err)
		}
		if got := e.hostModules(); !slices.Equal(got, []string{"stay", "leave"}) {
			t.Errorf("host modules changed on refusal: %v", got)
		}

		// Once unmanaged sibling is removed, staying instance is restored and default is disabled.
		e.sys.SetUnits(false, "parent.service", "worker@kept.service", "worker@def.service")
		must(t, e.run("off", "-y", "leave"))
		if got := e.sys.Units(false); !slices.Equal(got, []string{"worker@kept.service"}) {
			t.Fatalf("enabled units = %v, want [worker@kept.service]", got)
		}
	})

	t.Run("partial multi-owner disable failure still restores collateral", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "a1.service", "[Install]\nWantedBy=multi-user.target\nAlso=b.service\n")
		writeUnit(e, false, "a2.service", "[Install]\nWantedBy=multi-user.target\n")
		writeUnit(e, false, "b.service", "[Install]\nWantedBy=multi-user.target\n")
		e.module("stay", "[units]\nsystem = [\"b.service\"]\n", nil)
		e.module("m1", "[units]\nsystem = [\"a1.service\"]\n", nil)
		e.module("m2", "requires = [\"m1\"]\n[units]\nsystem = [\"a2.service\"]\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "m1"))
		must(t, e.run("on", "-y", "m2"))

		e.sys.FailDisable("a2.service")
		if err := e.run("off", "-y", "-f", "m1"); err == nil {
			t.Fatal("expected off to fail on a2.service")
		}
		if got := e.sys.Units(false); !slices.Contains(got, "b.service") {
			t.Fatalf("collateral b.service left disabled after partial failure: %v", got)
		}
	})

	t.Run("user scope Also= and module swap", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, true, "old.service", "[Install]\nWantedBy=default.target\nAlso=shared.service\n")
		writeUnit(e, true, "new.service", "[Install]\nWantedBy=default.target\nAlso=shared.service\n")
		writeUnit(e, true, "shared.service", "[Install]\nWantedBy=default.target\n")
		e.module("old", "[units]\nuser = [\"old.service\"]\n", nil)
		e.module("new", "conflicts = [\"old\"]\n[units]\nuser = [\"new.service\"]\n", nil)
		must(t, e.run("on", "-y", "old"))
		e.sys.SetUnits(true, "old.service", "shared.service")

		must(t, e.run("on", "-y", "new"))
		if got := e.sys.Units(true); !slices.Equal(got, []string{"new.service", "shared.service"}) {
			t.Fatalf("user units after swap = %v, want [new.service shared.service]", got)
		}
	})

	t.Run("refuses un-installable collateral before teardown", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "a.service", "[Install]\nWantedBy=multi-user.target\nAlso=static.service\n")
		writeUnit(e, false, "static.service", "[Unit]\nDescription=no install\n")
		e.module("stay", "[units]\nsystem = [\"static.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"a.service\"]\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))

		err := e.run("off", "-y", "leave")
		if err == nil || !strings.Contains(err.Error(), "no [Install] directives") {
			t.Fatalf("static collateral err = %v", err)
		}
		if got := e.hostModules(); !slices.Equal(got, []string{"stay", "leave"}) {
			t.Errorf("host modules changed on refusal: %v", got)
		}
	})

	t.Run("re-enable failure reports recovery command and preserves ownership", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, false, "a.service", "[Install]\nWantedBy=multi-user.target\nAlso=b.service\n")
		writeUnit(e, false, "b.service", "[Install]\nWantedBy=multi-user.target\n")
		e.module("stay", "[units]\nsystem = [\"b.service\"]\n", nil)
		e.module("leave", "[units]\nsystem = [\"a.service\"]\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))

		e.sys.FailEnable("b.service")
		err := e.run("off", "-y", "leave")
		if err == nil || !strings.Contains(err.Error(), "systemctl enable b.service") {
			t.Fatalf("re-enable failure err = %v, want recovery command", err)
		}
		if got := e.state(true).Owned[state.SystemUnits]["leave"]; !slices.Equal(got, []string{"a.service"}) {
			t.Errorf("ownership reconciled despite re-enable failure: %v", got)
		}
	})

	t.Run("user home/-deployed unit reached via Also= is refused", func(t *testing.T) {
		e := newEnv(t)
		writeUnit(e, true, "a.service", "[Install]\nWantedBy=default.target\nAlso=custom.service\n")
		e.module("stay", "", map[string]string{
			"home/.config/systemd/user/custom.service": "[Install]\nWantedBy=default.target\n",
		})
		e.module("leave", "[units]\nuser = [\"a.service\"]\n", nil)
		must(t, e.run("on", "-y", "stay"))
		must(t, e.run("on", "-y", "leave"))

		err := e.run("off", "-y", "leave")
		if err == nil || !strings.Contains(err.Error(), "custom.service") || !strings.Contains(err.Error(), "deployed by stay") {
			t.Fatalf("home/-deployed Also= err = %v", err)
		}
	})
}

func TestStarterConfigExamples(t *testing.T) {
	e := newEnv(t)
	cfgDir := filepath.Join(e.home, ".config/arcus")
	must(t, os.CopyFS(cfgDir, examples.FS))
	facts := machine.Facts{UEFI: true, Kernels: []string{"linux"}, Firmware: true, GRUB: true, Filesystems: []string{"btrfs", "vfat"}, Zram: true}
	must(t, facts.Write(filepath.Join(e.root, machine.Dir, machine.Name)))

	must(t, e.run("ls"))
	if out := e.out.String(); !strings.Contains(out, "desktop") || !strings.Contains(out, "sway") || !strings.Contains(out, "shell") {
		t.Fatalf("ls output missing starter entries:\n%s", out)
	}

	must(t, e.run("plan", "desktop"))
	if out := e.out.String(); !strings.Contains(out, "sway") || !strings.Contains(out, "deploy the home files of shell") || !strings.Contains(out, "deploy the home files of sway") {
		t.Fatalf("plan desktop output missing expected steps:\n%s", out)
	}

	must(t, e.run("on", "-y", "desktop"))
	for rel, modPath := range map[string]string{
		".inputrc":            filepath.Join(cfgDir, "modules/shell/home/.inputrc"),
		".config/sway/config": filepath.Join(cfgDir, "modules/sway/home/.config/sway/config"),
	} {
		got, err := os.Readlink(filepath.Join(e.home, rel))
		must(t, err)
		if got != modPath {
			t.Errorf("~/%s -> %q, want %q", rel, got, modPath)
		}
	}
	must(t, e.run("apply", "-n"))
	if !strings.Contains(e.out.String(), "Nothing to do.") {
		t.Fatalf("expected no-op apply after on desktop:\n%s", e.out.String())
	}
}

// legacySystemBackups moves the backups of module's system ledger out of the
// store to <host>.<tag> beside the host and records them there, as ledgers
// older versions wrote name them.
func (e *env) legacySystemBackups(module, tag string) {
	e.t.Helper()
	stateDir := filepath.Join(e.root, "var", "lib", "arcus")
	l, err := layer.NewSystem(e.root, stateDir, nil).LoadLedger(module)
	if err != nil || l == nil {
		e.t.Fatalf("ledger %s: %v", module, err)
	}
	for i, en := range l.Entries {
		if en.Backup == "" {
			continue
		}
		sidecar := en.Host + "." + tag
		must(e.t, os.Rename(en.Backup, sidecar))
		l.Entries[i].Backup = sidecar
	}
	data, err := json.MarshalIndent(l, "", "  ")
	must(e.t, err)
	must(e.t, os.WriteFile(filepath.Join(stateDir, "ledger", module+".json"), data, 0o644))
}
