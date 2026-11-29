package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/grunclepug/arcus/internal/module"
	"github.com/grunclepug/arcus/internal/state"
)

func useApt(e *env) {
	e.t.Helper()
	must(e.t, os.WriteFile(filepath.Join(e.root, "etc/os-release"), []byte("ID=debian\n"), 0o644))
}

func TestAptOwnership(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.sys.SetPackages("apt", "adopted", "unrelated")
	e.sys.SetDeps("adopted")
	e.module("first", "[packages]\napt = ['adopted', 'shared', 'single']\n", nil)
	e.module("second", "[packages]\napt = ['shared']\n", nil)

	must(t, e.run("plan", "first"))
	for _, line := range []string{
		"mark the packages to take over as explicitly installed: adopted",
		"take over apt packages for first (already there): adopted",
		"install apt packages for first: shared single",
	} {
		if !strings.Contains(e.out.String(), line) {
			t.Fatalf("missing %q in:\n%s", line, e.out.String())
		}
	}
	must(t, e.run("on", "-y", "first"))
	must(t, e.run("on", "-y", "second"))
	if deps := e.sys.Deps(); len(deps) != 0 {
		t.Fatalf("adopted package is still automatic: %v", deps)
	}
	must(t, e.run("off", "-y", "first"))
	got := e.sys.Packages()
	if want := []string{"apt", "shared", "unrelated"}; !slices.Equal(got, want) {
		t.Fatalf("installed = %v, want %v", got, want)
	}
	st, err := state.Load(filepath.Join(e.root, "var/lib/arcus/state.json"))
	must(t, err)
	if want := []string{"shared"}; !slices.Equal(st.Owned[state.Apt]["second"], want) || len(st.Owned[state.Pacman]) != 0 {
		t.Fatalf("ownership = %v, want shared package owned by second under apt", st.Owned)
	}
	must(t, e.run("off", "-y", "second"))
	if got, want := e.sys.Packages(), []string{"apt", "unrelated"}; !slices.Equal(got, want) {
		t.Fatalf("installed = %v, want %v", got, want)
	}
}

func TestMixedPackages(t *testing.T) {
	for _, apt := range []bool{false, true} {
		label := "pacman"
		if apt {
			label = "apt"
		}
		t.Run(label, func(t *testing.T) {
			e := newEnv(t)
			if apt {
				useApt(e)
			}
			files := map[string]string{
				"home/.test":              "contents",
				"pkg/local-tool/PKGBUILD": "pkgname=local-tool\npkgver=1\npkgrel=1\n",
			}
			e.module("mixed", "[packages]\npacman = ['arch-tool']\naur = ['aur-tool']\nlocal = ['local-tool']\napt = ['deb-tool']\n", files)
			ignored, want := []string{"apt"}, []string{"arch-tool", "aur-tool", "local-tool"}
			if apt {
				ignored, want = []string{"pacman", "aur", "local"}, []string{"deb-tool"}
			}
			for _, args := range [][]string{{"plan", "mixed"}, {"ls"}} {
				must(t, e.run(args...))
				for _, field := range ignored {
					if !strings.Contains(e.out.String(), "mixed: skipped packages."+field+" (") {
						t.Fatalf("%s did not show skipped %s:\n%s", args[0], field, e.out.String())
					}
				}
			}
			must(t, e.run("on", "-y", "mixed"))
			if got := e.sys.Packages(); !slices.Equal(got, want) {
				t.Fatalf("installed = %v, want %v", got, want)
			}
			data, err := os.ReadFile(filepath.Join(e.home, ".test"))
			must(t, err)
			if string(data) != "contents" {
				t.Fatalf("home file = %q", data)
			}
		})
	}
}

func TestAptModuleWithOnlyArchPackages(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.module("files", "[packages]\nlocal = ['arch-only']\n", map[string]string{
		"home/.test":             "contents",
		"pkg/arch-only/PKGBUILD": "pkgname=arch-only\npkgver=1\npkgrel=1\n",
	})
	must(t, e.run("on", "-y", "files"))
	if e.sudos != 0 || len(e.sys.Log()) != 0 {
		t.Fatalf("file-only module ran system commands: %v", e.sys.Log())
	}
	if _, err := os.Stat(filepath.Join(e.home, ".test")); err != nil {
		t.Fatal(err)
	}
}

func TestAptRemovalKeepsNeededPackages(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.module("first", "[packages]\napt = ['library', 'indirect', 'removable']\n",
		map[string]string{"home/.test": "contents"})
	must(t, e.run("on", "-y", "first"))
	e.sys.SetPackages("consumer", "library", "indirect", "removable")
	e.sys.SetRequires("consumer library", "library indirect")

	must(t, e.run("off", "-y", "first"))
	if got, want := e.sys.Packages(), []string{"consumer", "indirect", "library"}; !slices.Equal(got, want) {
		t.Fatalf("installed = %v, want %v", got, want)
	}
	if got, want := e.sys.Deps(), []string{"indirect", "library"}; !slices.Equal(got, want) {
		t.Fatalf("automatic = %v, want %v", got, want)
	}
	if _, err := os.Lstat(filepath.Join(e.home, ".test")); !os.IsNotExist(err) {
		t.Fatalf("home file should be gone: %v", err)
	}
	if got := e.state(true).Owned[state.Apt]; len(got) != 0 {
		t.Fatalf("released ownership = %v", got)
	}
}

func TestAptUnlistedAndClean(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.sys.SetPackages("apt", "commented", "extra", "foreign:i386", "orphan")
	e.sys.SetDeps("orphan")
	e.module("keep", "[packages]\napt = ['commented']\npacman = ['extra']\n", nil)
	must(t, e.run("on", "-y", "keep"))
	must(t, e.run("doctor"))
	if out := e.out.String(); !strings.Contains(out, "no module lists these and nothing needs them: orphan") ||
		strings.Contains(out, "manually installed packages no module lists") {
		t.Fatalf("expected an orphan package note:\n%s", out)
	}
	must(t, e.run("new", "-unlisted", "capture"))
	if !strings.Contains(e.out.String(), "Left out") || !strings.Contains(e.out.String(), "foreign:i386") {
		t.Fatalf("missing foreign architecture note:\n%s", e.out.String())
	}
	m, err := module.Load(filepath.Join(e.home, ".config", "arcus", "modules", "capture"))
	must(t, err)
	if !slices.Equal(m.Packages.Apt, []string{"extra"}) || len(m.Packages.Pacman)+len(m.Packages.AUR) != 0 {
		t.Fatalf("captured packages = %+v", m.Packages)
	}
	must(t, e.run("clean", "-y"))
	if got, want := e.sys.Packages(), []string{"apt", "commented", "extra", "foreign:i386"}; !slices.Equal(got, want) {
		t.Fatalf("installed = %v, want %v", got, want)
	}
	if log := strings.Join(e.sys.Log(), "\n"); strings.Contains(log, "pacman ") {
		t.Fatalf("apt host ran pacman:\n%s", log)
	}
}

func TestAptArchOnlyCommands(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.module("local", "[packages]\nlocal = ['tool']\n", map[string]string{
		"pkg/tool/PKGBUILD": "pkgname=tool\npkgver=1\npkgrel=1\n",
	})
	must(t, e.run("on", "-y", "local"))
	if err := e.run("rebuild", "tool"); err == nil || !strings.Contains(err.Error(), "is not an own build of a module that is on") {
		t.Fatalf("rebuild: %v", err)
	}
	if err := e.run("machine"); err == nil || !strings.Contains(err.Error(), "only available on Arch") {
		t.Fatalf("machine: %v", err)
	}
}

func TestAptHeldRemovalRefusesBeforeTeardown(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.module("held", "[packages]\napt = ['held-tool']\n", map[string]string{"home/.test": "contents"})
	must(t, e.run("on", "-y", "held"))
	must(t, os.WriteFile(filepath.Join(e.sys.Dir, "held"), []byte("held-tool\n"), 0o644))

	sudos := e.sudos
	err := e.run("off", "-y", "held")
	if err == nil || !strings.Contains(err.Error(), "Held packages were changed") {
		t.Fatalf("off: %v", err)
	}
	if e.sudos != sudos {
		t.Fatal("off reached sudo")
	}
	if _, err := os.Stat(filepath.Join(e.home, ".test")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(e.hostModules(), []string{"held"}) {
		t.Fatalf("host modules = %v", e.hostModules())
	}
}

func TestAptUsesSharedModuleValidation(t *testing.T) {
	e := newEnv(t)
	useApt(e)
	e.module("broken", "[packages]\nlocal = ['missing-recipe']\n", nil)
	if err := e.run("ls"); err == nil || !strings.Contains(err.Error(), "has no recipe") {
		t.Fatalf("ls: %v", err)
	}
}
