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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEnsureFiles(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "present.deb"), []byte("data"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "empty.zip"), nil, 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "dir.tar.gz"), 0o700))

	assert.NoError(t, ensureFiles(dir, []string{"present.deb"}))

	err := ensureFiles(dir, []string{"present.deb", "absent.aar", "empty.zip", "dir.tar.gz"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "absent.aar, empty.zip, dir.tar.gz")
	assert.NotContains(t, err.Error(), "present.deb")
}

func TestExpectedPackagesIncludeVersionedAndroidSDKs(t *testing.T) {
	files := expectedPackages("1.2.3")

	assert.Contains(t, files, "mystberry.zip")
	assert.Contains(t, files, "swagger.json")
	assert.Contains(t, files, "mobile-node-1.2.3.aar")
	assert.Contains(t, files, "mobile-node-1.2.3-sources.jar")
	assert.Contains(t, files, "provider-mobile-node-1.2.3.pom")
}
