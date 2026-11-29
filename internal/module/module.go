// Package module loads module manifests and resolves requires and conflicts.
package module

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	iofs "io/fs"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// ManifestFile is the file that makes a directory a module.
const ManifestFile = "module.toml"

var (
	moduleNameRegex = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	aptNameRegex    = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+$`)
	// Arch package names: no leading hyphen or dot, so a name can never be
	// read as an option by pacman or the AUR helper.
	packageNameRegex = regexp.MustCompile(`^[a-zA-Z0-9@_+][a-zA-Z0-9@._+-]*$`)
	// Units need their type suffix so ownership compares exact names.
	unitNameRegex  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9:_.@\\-]*\.(service|socket|timer|path|target|mount|automount|swap)$`)
	groupNameRegex = regexp.MustCompile(`^[a-z_][a-z0-9_-]*$`)
	// AppImage names make the default file name, Applications/<name>.AppImage.
	appImageNameRegex = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	sha256Regex       = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// namePatterns are what the names in each of a manifest's lists must match.
var namePatterns = map[string]*regexp.Regexp{
	"requires":        moduleNameRegex,
	"conflicts":       moduleNameRegex,
	"groups":          groupNameRegex,
	"packages.pacman": packageNameRegex,
	"packages.apt":    aptNameRegex,
	"packages.aur":    packageNameRegex,
	"packages.local":  packageNameRegex,
	"units.system":    unitNameRegex,
	"units.user":      unitNameRegex,
}

// isUnitTemplate reports whether name is a bare systemd template unit (such as
// "getty@.service"), not a concrete instance ("getty@tty1.service").
func isUnitTemplate(name string) bool {
	at, dot := strings.Index(name, "@"), strings.LastIndex(name, ".")
	return at > 0 && dot == at+1 && dot < len(name)-1
}

// ValidNames splits names into those the manifest list field (such as
// "units.system") accepts and those it refuses, keeping their order. A
// field without names refuses everything.
func ValidNames(field string, names []string) (ok, bad []string) {
	re := namePatterns[field]
	unitField := field == "units.system" || field == "units.user"
	for _, n := range names {
		if re != nil && re.MatchString(n) && !(unitField && isUnitTemplate(n)) {
			ok = append(ok, n)
		} else {
			bad = append(bad, n)
		}
	}
	return ok, bad
}

// reservedNames cannot be module names: "orig" is the backup tag for host
// originals (a module of that name would share backups/orig), and the others are
// suffixes arcus puts or used to put next to host files.
var reservedNames = map[string]bool{"orig": true, "arcus-foreign": true, "arcus-tmp": true}

// ValidateName rejects names that are unsafe as a directory name or
// ambiguous as a backup suffix.
func ValidateName(name string) error {
	if !moduleNameRegex.MatchString(name) {
		return fmt.Errorf("invalid name %q (use lowercase letters, digits, '-' and '_', starting with a letter or digit)", name)
	}
	if reservedNames[name] {
		return fmt.Errorf("name %q is reserved", name)
	}
	return nil
}

// Manifest is the content of module.toml. Every field is optional.
type Manifest struct {
	Description string   `toml:"description"`
	Category    string   `toml:"category"` // groups modules in ls and the installer
	Requires    []string `toml:"requires"`
	Conflicts   []string `toml:"conflicts"`
	Groups      []string `toml:"groups"`
	Dirs        []string `toml:"dirs"` // directories in $HOME that must exist
	// Links are symlinks in $HOME to other places in $HOME, both relative:
	// {".config/aurlock/approved" = "Sync/aurlock/approved"}.
	Links map[string]string `toml:"links"`

	Packages struct {
		Pacman []string `toml:"pacman"`
		Apt    []string `toml:"apt"`
		AUR    []string `toml:"aur"`
		Local  []string `toml:"local"` // own builds, from pkg/<name>/
	} `toml:"packages"`

	Units struct {
		System []string `toml:"system"`
		User   []string `toml:"user"`
		Now    bool     `toml:"now"`
	} `toml:"units"`

	// AppImages are vendor AppImages downloaded into $HOME, keyed by name.
	AppImages map[string]AppImage `toml:"appimages"`
}

// AppImage is one [appimages.<name>] table: a file downloaded from URL that
// must have SHA256 before it is put at Path.
type AppImage struct {
	URL    string `toml:"url"`
	SHA256 string `toml:"sha256"`
	// Path is relative to $HOME; Load fills in Applications/<name>.AppImage.
	Path string `toml:"path"`
}

// TempSuffix names the file a download is written to beside its AppImage,
// <path>.arcus-tmp. No AppImage path may use it.
const TempSuffix = ".arcus-tmp"

// Module is a loaded module directory. Its name is the directory name.
type Module struct {
	Name string
	Dir  string
	Manifest
}

// Load reads the module in dir.
func Load(dir string) (*Module, error) {
	name := filepath.Base(dir)
	if err := ValidateName(name); err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}

	path := filepath.Join(dir, ManifestFile)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("loading module %q: %w", name, err)
	}
	return parse(name, dir, path, string(data))
}

// Parse reads manifest as the module.toml of the module called name in dir,
// with the same checks as Load, so a manifest can be checked before it is
// written. Own builds' recipes are looked for in dir.
func Parse(name, dir, manifest string) (*Module, error) {
	if err := ValidateName(name); err != nil {
		return nil, err
	}
	return parse(name, dir, filepath.Join(dir, ManifestFile), manifest)
}

func parse(name, dir, path, manifest string) (*Module, error) {
	m := &Module{Name: name, Dir: dir}
	md, err := toml.Decode(manifest, &m.Manifest)
	if err != nil {
		return nil, fmt.Errorf("loading module %q: %w", name, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("%s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	if err := m.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return m, nil
}

func (m *Module) validate() error {
	lists := []struct {
		field string
		names []string
	}{
		{"requires", m.Requires},
		{"conflicts", m.Conflicts},
		{"groups", m.Groups},
		{"packages.pacman", m.Packages.Pacman},
		{"packages.apt", m.Packages.Apt},
		{"packages.aur", m.Packages.AUR},
		{"packages.local", m.Packages.Local},
		{"units.system", m.Units.System},
		{"units.user", m.Units.User},
	}
	for i, d := range m.Dirs {
		if !homeRelative(d) {
			return fmt.Errorf("dirs: %q must be a relative path inside $HOME", d)
		}
		if slices.Contains(m.Dirs[:i], d) {
			return fmt.Errorf("dirs: %q is listed twice", d)
		}
	}
	for p, target := range m.Links {
		for _, s := range []string{p, target} {
			if !homeRelative(s) {
				return fmt.Errorf("links: %q must be a relative path inside $HOME", s)
			}
		}
		if p == target {
			return fmt.Errorf("links: %q points at itself", p)
		}
	}
	if err := m.validateAppImages(); err != nil {
		return err
	}
	if m.Category != "" && !moduleNameRegex.MatchString(m.Category) {
		return fmt.Errorf("category: invalid name %q (lowercase letters, digits, '-' and '_')", m.Category)
	}
	for _, l := range lists {
		unitField := l.field == "units.system" || l.field == "units.user"
		for i, n := range l.names {
			if !namePatterns[l.field].MatchString(n) {
				return fmt.Errorf("%s: invalid name %q", l.field, n)
			}
			if unitField && isUnitTemplate(n) {
				at := strings.Index(n, "@")
				example := n[:at+1] + "instance" + n[at+1:]
				return fmt.Errorf("%s: %q is a template unit; list a concrete instance instead (such as %q)", l.field, n, example)
			}
			if slices.Contains(l.names[:i], n) {
				return fmt.Errorf("%s: %q is listed twice", l.field, n)
			}
		}
	}

	for _, n := range m.Requires {
		if n == m.Name {
			return fmt.Errorf("requires: module cannot require itself")
		}
		if slices.Contains(m.Conflicts, n) {
			return fmt.Errorf("%q is in both requires and conflicts", n)
		}
	}
	if slices.Contains(m.Conflicts, m.Name) {
		return fmt.Errorf("conflicts: module cannot conflict with itself")
	}
	for _, n := range m.Packages.Local {
		if info, err := os.Stat(filepath.Join(m.RecipeDir(n), "PKGBUILD")); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("packages.local: %q has no recipe at pkg/%s/PKGBUILD", n, n)
		}
	}
	return nil
}

// validateAppImages checks the [appimages] tables and fills in their
// default paths. Digests are compared in lowercase.
func (m *Module) validateAppImages() error {
	var paths []string
	for _, name := range slices.Sorted(maps.Keys(m.AppImages)) {
		ai := m.AppImages[name]
		if !appImageNameRegex.MatchString(name) {
			return fmt.Errorf("appimages: invalid name %q (letters, digits, '.', '-' and '_')", name)
		}
		if u, err := url.Parse(ai.URL); err != nil || u.Scheme != "https" || u.Host == "" {
			return fmt.Errorf("appimages.%s: url %q must be an https URL", name, ai.URL)
		}
		ai.SHA256 = strings.ToLower(ai.SHA256)
		if !sha256Regex.MatchString(ai.SHA256) {
			return fmt.Errorf("appimages.%s: sha256 must be 64 hex digits", name)
		}
		if ai.Path == "" {
			ai.Path = path.Join("Applications", name+".AppImage")
		}
		if !homeRelative(ai.Path) {
			return fmt.Errorf("appimages.%s: path %q must be a relative path inside $HOME", name, ai.Path)
		}
		// Not even as a directory: A.arcus-tmp/x would take the place of A's
		// temp file.
		if slices.ContainsFunc(strings.Split(ai.Path, "/"), func(c string) bool { return strings.HasSuffix(c, TempSuffix) }) {
			return fmt.Errorf("appimages.%s: path %q can't end in %s, the suffix of a download's temp file", name, ai.Path, TempSuffix)
		}
		if slices.ContainsFunc(paths, func(p string) bool { return Nested(p, ai.Path) }) {
			return fmt.Errorf("appimages.%s: path %q is used twice, or inside another AppImage's", name, ai.Path)
		}
		paths = append(paths, ai.Path)
		m.AppImages[name] = ai
	}
	return nil
}

// Nested reports whether two paths below $HOME are the same or one is
// inside the other.
func Nested(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// Deploys reports whether the module's home/ tree has anything at p, below
// $HOME, or a file where one of p's directories would go, so an AppImage
// there would collide with the module's own layer.
func (m *Module) Deploys(p string) bool {
	if m.Dir == "" {
		return false
	}
	for a := p; a != "."; a = path.Dir(a) {
		info, err := os.Lstat(filepath.Join(m.Dir, "home", filepath.FromSlash(a)))
		if err == nil && (a == p || !info.IsDir()) {
			return true
		}
	}
	return false
}

// AppImagePaths are the paths of the module's AppImages, sorted. Ownership
// is by path: renaming an AppImage keeps its file, moving it doesn't.
func (m *Manifest) AppImagePaths() []string {
	var paths []string
	for _, ai := range m.AppImages {
		paths = append(paths, ai.Path)
	}
	slices.Sort(paths)
	return paths
}

// AppImageAt returns the declaration of the module's AppImage at p.
func (m *Manifest) AppImageAt(p string) (AppImage, bool) {
	for _, ai := range m.AppImages {
		if ai.Path == p {
			return ai, true
		}
	}
	return AppImage{}, false
}

// RecipeDir returns the directory of the recipe for the own build pkg.
func (m *Module) RecipeDir(pkg string) string {
	return filepath.Join(m.Dir, "pkg", pkg)
}

// RecipeHash identifies the content of a recipe directory: every file's
// path, executable bit and content, or a symlink's target. Build output that
// makepkg leaves when run in place (src/, pkg/, *.pkg.tar.*) is ignored.
func RecipeHash(dir string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(dir, func(path string, d iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if rel == "src" || rel == "pkg" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.Contains(d.Name(), ".pkg.tar.") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "%s\x00link\x00%s\x00", rel, target)
		case info.Mode().IsRegular():
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			fmt.Fprintf(h, "%s\x00%t\x00%d\x00", rel, info.Mode()&0o111 != 0, len(data))
			h.Write(data)
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("hashing recipe %s: %w", dir, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Set is every available module, keyed by name.
type Set map[string]*Module

// Scan loads the modules in dirs. The same name in two directories is an
// error. Missing directories and subdirectories without a module.toml are
// skipped.
func Scan(dirs ...string) (Set, error) {
	set := Set{}
	for _, dir := range dirs {
		if err := set.scan(dir); err != nil {
			return nil, err
		}
	}
	return set, nil
}

func (s Set) scan(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, iofs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("listing modules: %w", err)
	}

	for _, e := range entries {
		mdir := filepath.Join(dir, e.Name())
		// Stat follows symlinks: module directories are often links into a
		// dotfiles repository.
		if info, err := os.Stat(mdir); err != nil || !info.IsDir() {
			continue
		}
		if _, err := os.Stat(filepath.Join(mdir, ManifestFile)); errors.Is(err, iofs.ErrNotExist) {
			continue
		}

		m, err := Load(mdir)
		if err != nil {
			return err
		}
		if prev, ok := s[m.Name]; ok {
			return fmt.Errorf("module %q is defined twice: %s and %s", m.Name, prev.Dir, m.Dir)
		}
		s[m.Name] = m
	}
	return nil
}

// CompareCategories orders categories for display: system, then hardware
// (the starter config's core categories), then the rest by name,
// uncategorized ("") last.
func CompareCategories(a, b string) int {
	rank := func(c string) int {
		switch c {
		case "system":
			return 0
		case "hardware":
			return 1
		case "":
			return 3
		}
		return 2
	}
	return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a, b))
}

func homeRelative(p string) bool {
	return p != "" && !path.IsAbs(p) && path.Clean(p) == p && p != "." && !strings.HasPrefix(p, "..")
}

// LinkNames are the module's links as resource names, "path -> target", in
// order. The name holds both, so changing a link's target releases the old
// link and adds the new one.
func (m *Manifest) LinkNames() []string {
	var names []string
	for _, p := range slices.Sorted(maps.Keys(m.Links)) {
		names = append(names, p+linkArrow+m.Links[p])
	}
	return names
}

const linkArrow = " -> "

// SplitLink returns the path and target of a link name.
func SplitLink(name string) (p, target string, ok bool) {
	return strings.Cut(name, linkArrow)
}
