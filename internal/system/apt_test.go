package system

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPackagesForRelease(t *testing.T) {
	for _, tc := range []struct {
		name, release, want string
	}{
		{"Arch", "NAME=\"Arch Linux\"\nID=arch\n", "pacman"},
		{"Debian 13", "ID=debian\nVERSION_ID=\"13\"\n", "apt"},
		{"Ubuntu 24.04", "ID=ubuntu\nID_LIKE=debian\nVERSION_ID=\"24.04\"\n", "apt"},
		{"Arch derivative", "ID=endeavouros\nID_LIKE=\"arch\"\n", "pacman"},
		{"Debian derivative", "ID=example\nID_LIKE='ubuntu debian'\n", "apt"},
		{"unknown", "ID=fedora\nID_LIKE=\"rhel notdebian\"\n", "pacman"},
		{"mixed", "ID=arch\nID_LIKE=debian\n", "apt"},
		{"missing IDs", "", "pacman"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if backend := packagesForRelease(tc.release); backend.Name() != tc.want {
				t.Fatalf("backend = %s, want %s", backend.Name(), tc.want)
			}
		})
	}
}

func TestParseAptInstalled(t *testing.T) {
	out := "libc6\tamd64\tii \nlibc6\ti386\tii \nforeign-only\tarm64\tii \n" +
		"held\tamd64\thi \ncommon\tall\tii \nremoved\tamd64\trc \nbroken\tamd64\tiF \n"
	want := map[string]bool{"libc6": true, "libc6:i386": true, "foreign-only:arm64": true, "held": true, "common": true}
	if got := parseAptInstalled(out, "amd64"); !maps.Equal(got, want) {
		t.Errorf("installed = %v, want %v", got, want)
	}
}

func TestParseAptManual(t *testing.T) {
	out := "apt\nlibc6:amd64\nlibc6:i386\ncommon:all\n\n"
	want := map[string]bool{"apt": true, "libc6": true, "libc6:i386": true, "common": true}
	if got := parseAptManual(out, "amd64"); !maps.Equal(got, want) {
		t.Errorf("manual = %v, want %v", got, want)
	}
}

func TestDetectPackagesFallback(t *testing.T) {
	root := t.TempDir()
	if backend := DetectPackages(root); backend.Name() != "pacman" {
		t.Fatalf("missing os-release: backend = %s", backend.Name())
	}
	dir := filepath.Join(root, "usr/lib")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "os-release"), []byte("ID=ubuntu\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if backend := DetectPackages(root); backend.Name() != "apt" {
		t.Fatalf("fallback os-release: backend = %s", backend.Name())
	}
}

func TestAptChangeFrontend(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$DEBIAN_FRONTEND\" \"$*\"\n"
	if err := os.WriteFile(filepath.Join(dir, "apt-get"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("DEBIAN_FRONTEND", "readline")
	for _, tc := range []struct {
		yes      bool
		frontend string
	}{{false, "readline"}, {true, "noninteractive"}} {
		var out strings.Builder
		r := &Runner{Stdout: &out, NoConfirm: tc.yes}
		if err := (Apt{}).Install(r, []string{"pkg"}); err != nil {
			t.Fatal(err)
		}
		frontend, args, _ := strings.Cut(out.String(), "\n")
		if frontend != tc.frontend || strings.Contains(args, " -y ") != tc.yes {
			t.Errorf("NoConfirm=%v: frontend=%q args=%q", tc.yes, frontend, args)
		}
	}
}

func TestAptCheckSimulatesInstall(t *testing.T) {
	dir := t.TempDir()
	for name, script := range map[string]string{
		"apt-cache": "printf 'Package: incoming\\n'",
		"dpkg":      "echo amd64",
		"apt-get": `case "$*" in *' remove -- outgoing:native') exit 0 ;; esac
printf '%s\n' "$*" >> "$APT_TEST_LOG"
case "$*" in
  *' --no-remove '*':native') echo 'E: Packages need to be removed but remove is disabled.' >&2; exit 100 ;;
  *' install -- incoming:native outgoing:native-') printf '%s' "$APT_TEST_RESULT" ;;
  *) echo 'unexpected APT transaction' >&2; exit 1 ;;
esac`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	log := filepath.Join(dir, "apt-get.log")
	t.Setenv("APT_TEST_LOG", log)

	a := Apt{}
	install, remove := []string{"incoming"}, []string{"outgoing"}
	if _, err := a.Check(install, nil); err == nil || !strings.Contains(err.Error(), "remove is disabled") {
		t.Errorf("install without planned removal: %v", err)
	}
	t.Setenv("APT_TEST_RESULT", "Remv outgoing:amd64 [1]\nInst incoming (1)\n")
	if kept, err := a.Check(install, remove); err != nil || len(kept) > 0 {
		t.Errorf("install with planned removal: kept %v, error %v", kept, err)
	}
	t.Setenv("APT_TEST_RESULT", "Remv outgoing [1]\nRemv extra:i386 [1]\nInst incoming (1)\n")
	if _, err := a.Check(install, remove); err == nil || !strings.Contains(err.Error(), "would also remove extra:i386") {
		t.Errorf("install with unplanned removal: %v", err)
	}
	out, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(calls) != 3 {
		t.Fatalf("expected one install simulation per check, got %q", calls)
	}
	for _, call := range calls {
		if !strings.HasPrefix(call, "-s -y ") || !strings.Contains(call, "APT::Get::Mark-Auto=false") {
			t.Errorf("unexpected simulation flags: %s", call)
		}
	}
}

func TestAptCheckKeepsIncomingDependencies(t *testing.T) {
	dir := t.TempDir()
	for name, script := range map[string]string{
		"apt-cache": "printf 'Package: incoming\\n'",
		"dpkg":      "echo amd64",
		"apt-mark": `test "$1" = -f && test "$*" = "-f $2 -o APT::Cmd::Pattern-Only=true auto -- library:native other:native protected:native" || exit 1
printf 'temporary marks\n' > "$2"`,
		"apt-get": `case "$*" in
  *' remove -- library:native other:native protected:native'|*' remove -- other:native'|*' remove -- other:native protected:native') ;;
  *' install -- incoming:native library:native- other:native- protected:native-'|*' install -- incoming:native other:native- library:native-')
    printf 'The following packages have unmet dependencies:\n incoming : Depends: library\n'
    exit 100 ;;
  *' --auto-remove '*' install -- incoming:native')
    marks=
    for option; do
      case $option in Dir::State::extended_states=*) marks=${option#*=} ;; esac
    done
    grep -qx 'temporary marks' "$marks" || exit 1
    printf 'Remv other [1]\nInst incoming (1)\n' ;;
  *' install -- incoming:native other:native-')
    printf 'Remv other [1]\nInst incoming (1)\n' ;;
  *' install -- incoming:native other:native- protected:native-')
    printf 'Remv other [1]\nRemv protected [1]\nInst incoming (1)\n%s' "$APT_TEST_EXTRA" ;;
  *) echo 'unexpected APT transaction' >&2; exit 1 ;;
esac`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("APT_TEST_EXTRA", "")

	install, remove := []string{"incoming"}, []string{"library", "other", "protected"}
	a := Apt{}
	if kept, err := a.Check(install, remove); err != nil || !slices.Equal(kept, []string{"library"}) {
		t.Fatalf("install with outgoing dependency: kept %v, error %v", kept, err)
	}
	t.Setenv("APT_TEST_EXTRA", "Remv extra [1]\n")
	if _, err := a.Check(install, remove); err == nil || !strings.Contains(err.Error(), "would also remove extra") {
		t.Fatalf("install retry with unplanned removal: %v", err)
	}
}
