package system

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// DetectPackages reads os-release below root, which is "/" on a live host.
func DetectPackages(root string) Packages {
	data, err := os.ReadFile(filepath.Join(root, "etc/os-release"))
	if errors.Is(err, fs.ErrNotExist) {
		data, _ = os.ReadFile(filepath.Join(root, "usr/lib/os-release"))
	}
	return packagesForRelease(string(data))
}

func packagesForRelease(data string) Packages {
	var id, like string
	for line := range strings.Lines(data) {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		value = strings.Trim(value, `"'`)
		switch key {
		case "ID":
			id = value
		case "ID_LIKE":
			like = value
		}
	}
	for _, name := range append(strings.Fields(id), strings.Fields(like)...) {
		if name == "debian" || name == "ubuntu" {
			return Apt{}
		}
	}
	return Pacman{}
}
