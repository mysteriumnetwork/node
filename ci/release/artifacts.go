/*
 * Copyright (C) 2026 The "MysteriumNetwork/node" Authors.
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU General Public License for more details.
 *
 * You should have received a copy of the GNU General Public License
 * along with this program.  If not, see <http://www.gnu.org/licenses/>.
 */

package release

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// packageDir is where release jobs expect the build artifacts downloaded from the workflow run.
const packageDir = "build/package"

// expectedPackages lists the files every GitHub release must contain. They are produced by the
// Package* targets and the swagger job in .github/workflows/build-packages.yml, keep them in sync.
func expectedPackages(buildVersion string) []string {
	files := []string{
		"myst_linux_amd64.tar.gz",
		"myst_linux_arm.tar.gz",
		"myst_linux_amd64.deb",
		"myst_linux_arm64.deb",
		"myst_linux_armhf.deb",
		"myst_linux_armv6l.deb",
		"myst_darwin_amd64.tar.gz",
		"myst_darwin_arm64.tar.gz",
		"myst_windows_amd64.zip",
		"mystberry.zip",
		"swagger.json",
	}
	files = append(files, androidSDKFiles("mobile-node-"+buildVersion)...)
	files = append(files, androidSDKFiles("provider-mobile-node-"+buildVersion)...)
	return files
}

// androidSDKFiles lists the files gomobile and the Android package targets produce for an SDK.
func androidSDKFiles(baseName string) []string {
	return []string{
		baseName + ".aar",
		baseName + "-sources.jar",
		baseName + ".pom",
	}
}

// ensureFiles fails if any of the named files is missing from dir or is empty, so that a release
// is never published with a partial set of artifacts (e.g. when some workflow artifacts expired).
func ensureFiles(dir string, names []string) error {
	var missing []string
	for _, name := range names {
		info, err := os.Stat(filepath.Join(dir, name))
		switch {
		case err == nil && info.Mode().IsRegular() && info.Size() > 0:
			continue
		case err == nil, errors.Is(err, fs.ErrNotExist):
			missing = append(missing, name)
		default:
			return fmt.Errorf("could not check release artifact %s: %w", name, err)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing or empty release artifacts in %s: %s", dir, strings.Join(missing, ", "))
	}
	return nil
}
