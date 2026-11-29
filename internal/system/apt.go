package system

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
)

// Apt manages repository packages on Debian and Ubuntu.
type Apt struct{}

func (Apt) Name() string { return "apt" }

// aptOutput treats any failed query as an error. APT's simulation and dpkg's
// status formats must be read with a fixed locale.
func aptOutput(name string, args ...string) (string, error) {
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err,
			strings.TrimSpace(stdout.String()+"\n"+stderr.String()))
	}
	return stdout.String(), nil
}

func aptArchitecture() (string, error) {
	out, err := aptOutput("dpkg", "--print-architecture")
	return strings.TrimSpace(out), err
}

// aptName gives native and architecture-independent packages the unqualified
// names manifests use. A foreign instance must never stand in for either.
func aptName(name, arch, native string) string {
	if arch == "" || arch == "all" || arch == native {
		return name
	}
	return name + ":" + arch
}

func parseAptInstalled(out, native string) map[string]bool {
	packages := map[string]bool{}
	for line := range strings.Lines(out) {
		fields := strings.Split(line, "\t")
		// The second status letter is the package's installed state. The
		// first is the desired action, which can also be 'h' for held.
		if len(fields) == 3 && len(fields[2]) >= 2 && fields[2][1] == 'i' {
			packages[aptName(fields[0], fields[1], native)] = true
		}
	}
	return packages
}

func aptQueryName(name, native string) string {
	pkg, arch, _ := strings.Cut(name, ":")
	return aptName(pkg, arch, native)
}

func parseAptManual(out, native string) map[string]bool {
	packages := map[string]bool{}
	for _, name := range strings.Fields(out) {
		packages[aptQueryName(name, native)] = true
	}
	return packages
}

func (Apt) Installed() (map[string]bool, error) {
	native, err := aptArchitecture()
	if err != nil {
		return nil, err
	}
	out, err := aptOutput("dpkg-query", "-W", "-f", `${Package}\t${Architecture}\t${db:Status-Abbrev}\n`)
	if err != nil {
		return nil, err
	}
	return parseAptInstalled(out, native), nil
}

func (Apt) Explicit() (map[string]bool, error) {
	native, err := aptArchitecture()
	if err != nil {
		return nil, err
	}
	out, err := aptOutput("apt-mark", "showmanual")
	if err != nil {
		return nil, err
	}
	return parseAptManual(out, native), nil
}

func (Apt) Unrequired() (map[string]bool, error) {
	return aptAutoremovable()
}

func aptAutoremovable(options ...string) (map[string]bool, error) {
	native, err := aptArchitecture()
	if err != nil {
		return nil, err
	}
	out, err := aptOutput("apt-get", append(options, "-s", "--no-purge", "autoremove")...)
	if err != nil {
		return nil, err
	}
	return aptSimulatedRemovals(out, native), nil
}

func aptSimulatedRemovals(out, native string) map[string]bool {
	packages := map[string]bool{}
	for line := range strings.Lines(out) {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "Remv" {
			packages[aptQueryName(fields[1], native)] = true
		}
	}
	return packages
}

const aptExact = "APT::Cmd::Pattern-Only=true"

func aptNames(names []string) []string {
	out := make([]string, len(names))
	for i, name := range names {
		// The suffix pins unqualified names to the native architecture and
		// keeps apt-get from reading a trailing '+' or '-' as an action.
		out[i] = name
		if !strings.Contains(name, ":") {
			out[i] += ":native"
		}
	}
	return out
}

func (a Apt) Check(install, release []string) ([]string, error) {
	remove, kept, err := a.release(release)
	if err != nil {
		return nil, fmt.Errorf("checking removal of %s: %w", strings.Join(release, " "), err)
	}
	if len(install) == 0 {
		return kept, nil
	}
	if err := a.checkCandidates(install); err != nil {
		return nil, err
	}

	err = a.checkInstall(install, remove)
	if err != nil && len(remove) > 0 && aptBrokenDependencies(err) {
		remove, kept, err = a.keepForInstall(install, remove, kept)
		if err == nil {
			err = a.checkInstall(install, remove)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("checking installation of %s: %w", strings.Join(install, " "), err)
	}
	return kept, nil
}

// keepForInstall rechecks releases with the incoming packages in the simulation.
func (a Apt) keepForInstall(install, remove, kept []string) ([]string, []string, error) {
	unrequired, err := aptReleasedRemovals(remove, install)
	if err != nil {
		return nil, nil, err
	}
	retry, needed, err := aptSplitRelease(remove, unrequired, func(names []string) error {
		return a.checkInstall(install, names)
	})
	if err != nil {
		return nil, nil, err
	}
	kept = append(kept, needed...)
	// The remaining removals must still work before the install runs.
	remove, needed, err = a.release(retry)
	return remove, append(kept, needed...), err
}

func (Apt) checkInstall(install, remove []string) error {
	op := []string{"--no-remove"}
	names := aptNames(install)
	if len(remove) > 0 {
		op = []string{"--no-auto-remove", "--no-purge"}
		for _, name := range aptNames(remove) {
			names = append(names, name+"-")
		}
	}
	out, err := aptSimulate(append(op, aptInstall...), names)
	if err != nil {
		return err
	}
	if len(remove) > 0 {
		native, err := aptArchitecture()
		if err != nil {
			return err
		}
		removed := aptSimulatedRemovals(out, native)
		for _, name := range remove {
			delete(removed, aptQueryName(strings.TrimSuffix(name, ":native"), native))
		}
		if len(removed) > 0 {
			return fmt.Errorf("APT would also remove %s", strings.Join(slices.Sorted(maps.Keys(removed)), " "))
		}
	}
	return nil
}

// checkCandidates requires concrete package names so APT can't substitute a
// provider for a virtual name that arcus would never find in dpkg's state.
func (Apt) checkCandidates(names []string) error {
	args := append([]string{"-o", aptExact, "--no-all-versions", "show", "--"}, aptNames(names)...)
	out, err := aptOutput("apt-cache", args...)
	if err != nil {
		return err
	}
	found := map[string]bool{}
	for line := range strings.Lines(out) {
		if name, ok := strings.CutPrefix(line, "Package: "); ok {
			found[strings.TrimSpace(name)] = true
		}
	}
	var missing []string
	for _, name := range names {
		if !found[name] {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("no APT candidate for %s; list concrete packages", strings.Join(missing, " "))
	}
	return nil
}

var aptInstall = []string{"-o", "APT::Get::Mark-Auto=false", "install"}

func (Apt) Install(r *Runner, names []string) error {
	return aptChange(r, append([]string{"--no-remove"}, aptInstall...), names)
}

// aptRemoval prevents APT from adding reverse dependencies to the removal
// or installing substitutes. It still checks dependencies under its lock.
var aptRemoval = []string{"--no-auto-remove", "--no-purge", "-o", "APT::Get::CallResolver=false", "remove"}

func (Apt) checkRemove(names []string) error {
	_, err := aptSimulate(aptRemoval, aptNames(names))
	return err
}

func (a Apt) CheckRemove(names []string) error {
	if err := a.checkRemove(names); err != nil {
		return fmt.Errorf("checking removal of %s: %w", strings.Join(names, " "), err)
	}
	return nil
}

func aptSimulate(op, names []string) (string, error) {
	args := append([]string{"-s", "-y", "-o", aptExact}, op...)
	return aptOutput("apt-get", append(append(args, "--"), names...)...)
}

func aptBrokenDependencies(err error) bool {
	return strings.Contains(err.Error(), "The following packages have unmet dependencies:\n")
}

// release asks APT which released packages can leave without breaking installed
// dependencies. On a dependency refusal, a temporary set of install marks
// lets autoremove find groups that can leave together, including cycles.
func (a Apt) release(names []string) ([]string, []string, error) {
	if len(names) == 0 {
		return nil, nil, nil
	}
	if err := a.checkRemove(names); err == nil {
		return names, nil, nil
	} else if !aptBrokenDependencies(err) {
		return nil, nil, err
	}
	unrequired, err := aptReleasedRemovals(names, nil)
	if err != nil {
		return nil, nil, err
	}
	return aptSplitRelease(names, unrequired, a.checkRemove)
}

func aptSplitRelease(names []string, unrequired map[string]bool, check func([]string) error) ([]string, []string, error) {
	// Autoremove can retain both providers of a dependency or protect a
	// package based on its priority. Test each retained package with the
	// safe group to distinguish those cases from an actual dependency.
	var remove, kept []string
	for _, name := range names {
		if unrequired[name] {
			remove = append(remove, name)
		}
	}
	if len(remove) > 0 {
		if err := check(remove); err != nil {
			return nil, nil, err
		}
	}
	for _, name := range names {
		if unrequired[name] {
			continue
		}
		candidate := append(remove, name)
		if err := check(candidate); err == nil {
			remove = candidate
		} else if aptBrokenDependencies(err) {
			kept = append(kept, name)
		} else {
			return nil, nil, err
		}
	}
	return remove, kept, nil
}

func aptReleasedRemovals(names, install []string) (map[string]bool, error) {
	f, err := os.CreateTemp("", "arcus-apt-marks-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	if err := f.Close(); err != nil {
		return nil, err
	}
	args := append([]string{"-f", f.Name(), "-o", aptExact, "auto", "--"}, aptNames(names)...)
	if _, err := aptOutput("apt-mark", args...); err != nil {
		return nil, err
	}
	options := []string{"-o", "Dir::State::extended_states=" + f.Name(),
		"-o", "APT::AutoRemove::RecommendsImportant=false", "-o", "APT::AutoRemove::SuggestsImportant=false"}
	if len(install) == 0 {
		return aptAutoremovable(options...)
	}
	native, err := aptArchitecture()
	if err != nil {
		return nil, err
	}
	out, err := aptSimulate(append(append(options, "--auto-remove", "--no-purge"), aptInstall...), aptNames(install))
	if err != nil {
		return nil, err
	}
	return aptSimulatedRemovals(out, native), nil
}

func (Apt) Remove(r *Runner, names []string) error {
	return aptChange(r, aptRemoval, names)
}

func aptChange(r *Runner, op, names []string) error {
	args := []string{"-o", aptExact}
	var env []string
	if r.NoConfirm {
		args = append(args, "-y")
		env = []string{"DEBIAN_FRONTEND=noninteractive"}
	}
	args = append(args, op...)
	args = append(append(args, "--"), aptNames(names)...)
	return r.runIn("", env, "apt-get", args...)
}

func (Apt) Mark(r *Runner, explicit bool, names []string) error {
	reason := "auto"
	if explicit {
		reason = "manual"
	}
	return r.run("apt-mark", append([]string{"-o", aptExact, reason, "--"}, aptNames(names)...)...)
}
