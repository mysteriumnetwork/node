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

package storage

import (
	"context"
	"os"
	"path"
	"path/filepath"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/s3/manager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/pkg/errors"
	"github.com/rs/zerolog/log"
)

// Storage wraps AWS S3 client, configures for s3.mysterium.network
// and provides read-only convenience methods.
// Build artifacts are passed between CI jobs via GitHub Actions artifacts, not S3.
type Storage struct {
	*s3.Client
}

var cacheDir string

const cacheDirPermissions = 0o700

func init() {
	var err error
	home, err := os.UserHomeDir()
	if err != nil {
		log.Err(err).Msg("Failed to determine home directory")
		os.Exit(1)
	}
	cacheDir := path.Join(home, ".myst-build-cache")
	err = os.Mkdir(cacheDir, cacheDirPermissions)
	if err != nil && !os.IsExist(err) {
		log.Err(err).Msg("Failed to create storage cache directory")
		os.Exit(1)
	}
}

// NewClient returns *s3.Client, configured to work with s3 storage
func NewClient() (*Storage, error) {
	customResolver := aws.EndpointResolverFunc(func(service, region string) (aws.Endpoint, error) {
		return aws.Endpoint{
			URL:           "https://hel1.your-objectstorage.com",
			SigningRegion: region,
		}, nil
	})

	cfg, err := config.LoadDefaultConfig(
		context.TODO(),
		config.WithEndpointResolver(customResolver),
	)
	if err != nil {
		return nil, err
	}

	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = true
	})
	return &Storage{client}, nil
}

// ListObjects lists objects in storage bucket
func (s *Storage) ListObjects(bucket string) ([]types.Object, error) {
	req, err := s.ListObjectsV2(context.TODO(), &s3.ListObjectsV2Input{
		Bucket: aws.String(bucket),
	})
	if err != nil {
		return nil, err
	}

	return req.Contents, nil
}

// FindObject finds an object in storage bucket satisfying given predicate
func (s *Storage) FindObject(bucket string, predicate func(types.Object) bool) (*types.Object, error) {
	objects, err := s.ListObjects(bucket)
	if err != nil {
		return nil, err
	}
	for _, obj := range objects {
		if predicate(obj) {
			return &obj, nil
		}
	}
	return nil, nil
}

// GetCacheableFile finds a file in a storage bucket satisfying given predicate. If a local copy with the same size
// does not exist, downloads the file. Otherwise, returns a cached copy.
func (s *Storage) GetCacheableFile(bucket string, predicate func(types.Object) bool) (string, error) {
	object, err := s.FindObject(bucket, predicate)
	if err != nil {
		return "", errors.Wrap(err, "could not find file in bucket")
	}
	remoteFilename := aws.ToString(object.Key)
	remoteFileSize := object.Size

	localFilename := filepath.Join(cacheDir, remoteFilename)
	localFileInfo, err := os.Stat(localFilename)

	var download bool
	switch {
	case err == nil && localFileInfo.Size() != remoteFileSize:
		log.Info().Msgf(
			"Cached copy found: %s, but size mismatched, expected: %d, found: %d",
			localFilename, remoteFileSize, localFileInfo.Size(),
		)
		download = true
	case err != nil && os.IsNotExist(err):
		log.Info().Msgf("Cached copy not found: %s", localFilename)
		download = true
	case err != nil:
		return "", errors.Wrap(err, "error looking up cached copy")
	}

	if download {
		log.Info().Msg("downloading file from the bucket")
		file, err := os.OpenFile(localFilename, os.O_RDWR|os.O_CREATE|os.O_TRUNC, cacheDirPermissions)
		if err != nil {
			return "", err
		}
		defer file.Close()

		downloader := manager.NewDownloader(s)

		numBytes, err := downloader.Download(context.TODO(), file, &s3.GetObjectInput{
			Bucket: aws.String(bucket),
			Key:    aws.String(remoteFilename),
		})
		if err != nil {
			return "", err
		}
		log.Info().Msgf("Downloaded file: %s (%dMB)", localFilename, numBytes/1024/1024)
	} else {
		log.Info().Msg("Returning cached copy")
	}

	return localFilename, nil
}
