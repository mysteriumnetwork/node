/*
 * Copyright (C) 2019 The "MysteriumNetwork/node" Authors.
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
	"fmt"
	"os"
	"path"
	"time"

	"github.com/mysteriumnetwork/go-ci/job"
	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"

	gogithub "github.com/google/go-github/v28/github"
	"github.com/mysteriumnetwork/go-ci/env"
	"github.com/mysteriumnetwork/go-ci/github"
	"github.com/mysteriumnetwork/node/logconfig"
)

type releaseGithubOpts struct {
	owner      string
	repository string
	version    string
	token      string
	createTag  bool
}

// releaseGithub releases build/package files to github.
// The files are expected to be downloaded from the workflow run artifacts beforehand.
func releaseGithub(opts *releaseGithubOpts) error {
	// Check before tagging, so a partial artifact set fails the job instead of publishing an incomplete release.
	if err := ensureFiles(packageDir, expectedPackages(env.Str(env.BuildVersion))); err != nil {
		return err
	}

	release, err := tagReleaseGithub(opts)
	if err != nil {
		return err
	}

	artifactFilenames, err := os.ReadDir(packageDir)
	if err != nil {
		return err
	}

	for _, f := range artifactFilenames {
		p := path.Join(packageDir, f.Name())
		err := release.UploadAsset(p)
		var githubErr *gogithub.ErrorResponse
		if errors.As(err, &githubErr) && len(githubErr.Errors) == 1 && githubErr.Errors[0].Code == "already_exists" {
			log.Info().Msg("Release artifact already exists: " + f.Name())
			continue
		}
		if err != nil {
			return errors.Wrap(err, "could not upload artifact "+p)
		}
	}

	log.Info().Msg("Artifacts uploaded successfully")
	return nil
}

func tagReleaseGithub(opts *releaseGithubOpts) (*github.Release, error) {
	releaser, err := github.NewReleaser(opts.owner, opts.repository, opts.token)
	if err != nil {
		return nil, err
	}

	if opts.createTag {
		return releaser.Create(opts.version)
	}

	return releaser.Find(opts.version)
}

// ReleaseGithubSnapshot releases snapshot to github
func ReleaseGithubSnapshot() error {
	logconfig.Bootstrap()

	if err := env.EnsureEnvVars(
		env.SnapshotBuild,
		env.GithubOwner,
		env.GithubSnapshotRepository,
		env.BuildVersion,
		env.GithubAPIToken,
	); err != nil {
		return err
	}
	job.Precondition(func() bool {
		return env.Bool(env.SnapshotBuild)
	})

	return releaseGithub(&releaseGithubOpts{
		owner:      env.Str(env.GithubOwner),
		repository: env.Str(env.GithubSnapshotRepository),
		version:    env.Str(env.BuildVersion),
		token:      env.Str(env.GithubAPIToken),
		createTag:  true,
	})
}

// ReleaseGithubNightly releases nightly artifacts to github
func ReleaseGithubNightly() error {
	logconfig.Bootstrap()

	if err := env.EnsureEnvVars(
		env.GithubOwner,
		env.BuildVersion,
		env.GithubAPIToken,
	); err != nil {
		return err
	}
	job.Precondition(func() bool {
		return env.Bool("NIGHTLY_BUILD")
	})

	return releaseGithub(&releaseGithubOpts{
		owner:      env.Str(env.GithubOwner),
		repository: "nightly",
		version:    fmt.Sprintf("nightly-%s", time.Now().Format("20060102")),
		token:      env.Str(env.GithubAPIToken),
		createTag:  true,
	})
}

// ReleaseGithubTag releases tag to github
func ReleaseGithubTag() error {
	logconfig.Bootstrap()

	if err := env.EnsureEnvVars(
		env.SnapshotBuild,
		env.GithubOwner,
		env.GithubRepository,
		env.BuildVersion,
		env.GithubAPIToken,
	); err != nil {
		return err
	}
	job.Precondition(func() bool {
		return env.Bool(env.TagBuild)
	})

	err := releaseGithub(&releaseGithubOpts{
		owner:      env.Str(env.GithubOwner),
		repository: env.Str(env.GithubRepository),
		version:    env.Str(env.BuildVersion),
		token:      env.Str(env.GithubAPIToken),
		createTag:  false, // Tag is already created manually - which is release process trigger
	})
	if err != nil {
		return err
	}

	_, err = tagReleaseGithub(&releaseGithubOpts{
		owner:      env.Str(env.GithubOwner),
		repository: "mysterium-client-npm-package",
		version:    env.Str(env.BuildVersion),
		token:      env.Str(env.GithubAPIToken),
		createTag:  true, // Tag the related project to release artifacts in another repo
	})
	return err
}
