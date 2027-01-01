package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	awss3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/xorcare/pointer"
	"golang.org/x/mod/sumdb/dirhash"
)

// isS3NotFound distinguishes "this object has never been written" from every
// other way a GetObject can fail. Only the former is safe to treat as a fresh
// start; a throttle or a network blip must not be allowed to truncate the
// mirror. Non-AWS S3 implementations are inconsistent about which of these
// shapes they return, so all of them are checked.
func isS3NotFound(err error) bool {
	var noSuchKey *awss3types.NoSuchKey
	if errors.As(err, &noSuchKey) {
		return true
	}
	var notFound *awss3types.NotFound
	if errors.As(err, &notFound) {
		return true
	}
	var responseError *awshttp.ResponseError
	if errors.As(err, &responseError) && responseError.HTTPStatusCode() == http.StatusNotFound {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchKey", "NotFound", "404":
			return true
		}
	}
	return false
}

// getObject reads an object in full and closes the body on every path.
func (s S3ProviderStorageConfiguration) getObject(key string) ([]byte, error) {
	objectOutput, err := s.s3client.GetObject(s.context, &awss3.GetObjectInput{
		Bucket: &s.bucket,
		Key:    &key,
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = objectOutput.Body.Close() }()

	contents, err := io.ReadAll(objectOutput.Body)
	if err != nil {
		return nil, fmt.Errorf("error reading %s: %w", key, err)
	}
	return contents, nil
}

func (s S3ProviderStorageConfiguration) putObject(key string, contents []byte, contentType *string) (*awss3.PutObjectOutput, error) {
	return s.s3client.PutObject(s.context, &awss3.PutObjectInput{
		Body:        bytes.NewReader(contents),
		Bucket:      &s.bucket,
		ContentType: contentType,
		Key:         &key,
	})
}

func (s S3ProviderStorageConfiguration) LoadCatalog() ([]ProviderSpecificInstanceBinary, error) {
	manifestFullPath := filepath.Join(s.prefix, s.provider.String(), providerManifestFile)
	manifestContents, err := s.getObject(manifestFullPath)
	switch {
	case err == nil:
		manifest, err := unmarshalManifest(manifestContents)
		if err != nil {
			return nil, fmt.Errorf("error loading catalog from %s: %w", manifestFullPath, err)
		}
		return manifest.toPSIBs(s.provider, s.prefix), nil
	case isS3NotFound(err):
		// either a mirror written before manifests existed or a genuinely fresh
		// provider - the published index tells us which
		s.sugar.Debugf("no manifest at %s, falling back to the published index", manifestFullPath)
	default:
		s.sugar.Errorf("unable to get manifest %s from S3: %v", manifestFullPath, err)
		return nil, fmt.Errorf("error loading catalog: %w", err)
	}

	return s.loadCatalogFromPublishedIndex()
}

// loadCatalogFromPublishedIndex reconstructs the catalog from the Terraform
// mirror documents plus the legacy etag map, for mirrors written before the
// manifest existed.
func (s S3ProviderStorageConfiguration) loadCatalogFromPublishedIndex() ([]ProviderSpecificInstanceBinary, error) {
	indexFullPath := filepath.Join(s.prefix, s.provider.String(), mirrorIndexFile)
	indexContents, err := s.getObject(indexFullPath)
	if err != nil {
		if isS3NotFound(err) {
			return nil, fmt.Errorf("%w: no index at %s", ErrCatalogNotFound, indexFullPath)
		}
		s.sugar.Errorf("unable to get index file %s from S3: %v", indexFullPath, err)
		return nil, fmt.Errorf("error loading catalog: %w", err)
	}
	var index MirrorIndex
	err = json.Unmarshal(indexContents, &index)
	if err != nil {
		return nil, err
	}
	s.sugar.Debugf("unmarshalled index: %v", index)

	// because we cannot get the h1 hash of an object in S3 directly,
	// pre-manifest versions of tfspiegel stored another metadata file in S3 that
	// has a list of object keys with their expected etags and the H1 checksum
	// that we recorded when we downloaded the provider. A missing or unreadable
	// etag map is not fatal: entries without one are simply re-downloaded.
	etagMapFullPath := filepath.Join(s.prefix, s.provider.String(), s3EtagMapFile)
	etagMap := make(map[string]S3ObjectChecksum)
	etagMapContents, err := s.getObject(etagMapFullPath)
	if err != nil {
		s.sugar.Warnf("unable to get etag map file %s from S3, will re-verify every object: %v", etagMapFullPath, err)
	} else if err := json.Unmarshal(etagMapContents, &etagMap); err != nil {
		s.sugar.Warnf("unable to unmarshal etag map file %s, will re-verify every object: %v", etagMapFullPath, err)
	}
	s.sugar.Debugf("unmarshalled etag map: %v", etagMap)

	var psibs []ProviderSpecificInstanceBinary
	// per Hashicorp docs at https://www.terraform.io/internals/provider-network-mirror-protocol#sample-response
	// the value for each key is currently an empty object
	for versionNumber := range index.Versions {
		s.sugar.Debugf("examining version %s", versionNumber)
		versionJsonFullPath := filepath.Join(s.prefix, s.provider.String(), fmt.Sprintf("%s.json", versionNumber))
		versionJsonContents, err := s.getObject(versionJsonFullPath)
		if err != nil {
			s.sugar.Errorf("unable to get version JSON file %s from S3: %v", versionJsonFullPath, err)
			continue
		}
		var archives MirrorArchives
		err = json.Unmarshal(versionJsonContents, &archives)
		if err != nil {
			s.sugar.Errorf("unable to unmarshal version JSON file %s: %v", versionJsonFullPath, err)
			continue
		}

		for osAndArch, hashesAndUrl := range archives.Archives {
			if len(hashesAndUrl.Hashes) != 1 {
				s.sugar.Errorf("provider version %s (%s) has multiple available hashes", versionNumber, osAndArch)
				continue
			}
			osName, arch, found := strings.Cut(osAndArch, "_")
			if !found {
				s.sugar.Errorf("provider version %s (%s) did not have expected split delimiter _", versionNumber, osAndArch)
				continue
			}
			// it's okay if there's no etag entry for this object, we'll just redownload it
			etag, ok := etagMap[hashesAndUrl.URL]
			if !ok {
				s.sugar.Debugf("no etag map entry for provider version %s (%s), will redownload", versionNumber, osAndArch)
			}

			psib := ProviderSpecificInstanceBinary{
				FullPath:         filepath.Join(s.prefix, s.provider.String(), hashesAndUrl.URL),
				H1Checksum:       hashesAndUrl.Hashes[0], // right now there's only the h1 hash so we just pick the first one
				S3ObjectChecksum: etag,
				ProviderSpecificInstance: ProviderSpecificInstance{
					Provider: s.provider,
					Version:  versionNumber,
					OS:       osName,
					Arch:     arch,
				},
			}
			s.sugar.Debugf("generated PSIB %#v", psib)
			psibs = append(psibs, psib)
		}
	}

	return psibs, nil
}

// listProviderObjects returns every object under this provider's prefix, keyed
// by object key.
func (s S3ProviderStorageConfiguration) listProviderObjects() (map[string]awss3types.Object, error) {
	storagePath := filepath.Join(s.prefix, s.provider.String())
	var continuationToken *string
	doneListing := false
	objects := make(map[string]awss3types.Object)
	for !doneListing {
		input := awss3.ListObjectsV2Input{
			Bucket:            &s.bucket,
			ContinuationToken: continuationToken,
			Prefix:            &storagePath,
		}
		objectListOutput, err := s.s3client.ListObjectsV2(s.context, &input)
		if err != nil {
			s.sugar.Errorf("error listing objects from S3: %v", err)
			return nil, fmt.Errorf("unable to list objects from S3: %w", err)
		}
		for _, object := range objectListOutput.Contents {
			objects[aws.ToString(object.Key)] = object
		}
		doneListing = !aws.ToBool(objectListOutput.IsTruncated)
		continuationToken = objectListOutput.NextContinuationToken
	}
	return objects, nil
}

func (s S3ProviderStorageConfiguration) VerifyCatalogAgainstStorage(
	catalog []ProviderSpecificInstanceBinary,
) (
	validLocalBinaries []ProviderSpecificInstanceBinary,
	invalidLocalBinaries []ProviderSpecificInstanceBinary,
	err error,
) {
	s.sugar.Debugf("verifying catalog data: %v", catalog)

	objects, err := s.listProviderObjects()
	if err != nil {
		return nil, nil, err
	}

	s.sugar.Debugf("got objects from S3: %#v\n", objects)

	for _, pib := range catalog {
		s.sugar.Debugf("looking for %s in S3 object map", pib.FullPath)
		matchingObject, ok := objects[pib.FullPath]
		if !ok {
			s.sugar.Debugf("not found")
			invalidLocalBinaries = append(invalidLocalBinaries, pib)
			continue
		}

		// The ETag is the only check against what is actually in S3. The H1 term
		// compares two recorded values: for legacy catalogs it catches
		// .etag-map.json disagreeing with <version>.json, but for
		// manifest-loaded catalogs both come from the same manifest entry, so
		// it is always true.
		remoteETag := aws.ToString(matchingObject.ETag)
		s.sugar.Debugf("%s: comparing etags local '%s' : remote '%s'", pib.FullPath, pib.S3ObjectChecksum.ETag, remoteETag)
		s.sugar.Debugf("%s: comparing recorded H1s, object checksum '%s' : catalog '%s'", pib.FullPath, pib.S3ObjectChecksum.H1Checksum, pib.H1Checksum)
		if pib.S3ObjectChecksum.ETag == remoteETag && pib.S3ObjectChecksum.H1Checksum == pib.H1Checksum {
			validLocalBinaries = append(validLocalBinaries, pib)
		} else {
			invalidLocalBinaries = append(invalidLocalBinaries, pib)
		}
	}

	return validLocalBinaries, invalidLocalBinaries, nil
}

func (s S3ProviderStorageConfiguration) ReconcileWantedProviderInstances(
	validPSIBs []ProviderSpecificInstanceBinary,
	invalidPSIBs []ProviderSpecificInstanceBinary,
	wantedProviderInstances []ProviderSpecificInstance,
) (reconciledPIs []ProviderSpecificInstance) {
	return commonReconcileWantedProviderInstances(validPSIBs, invalidPSIBs, wantedProviderInstances)
}

func (s S3ProviderStorageConfiguration) WriteProviderBinaryDataToStorage(
	binaryData []byte,
	pi ProviderSpecificInstance,
) (psib *ProviderSpecificInstanceBinary, err error) {
	// in order to compute the H1 we will need to write the binary data to temporary local storage first
	file, err := os.CreateTemp("", "tfspiegel-*.zip")
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	defer func() { _ = os.Remove(file.Name()) }()

	_, err = file.Write(binaryData)
	if err != nil {
		return nil, err
	}

	hash, err := dirhash.HashZip(file.Name(), dirhash.Hash1)
	if err != nil {
		return nil, err
	}

	// now upload to S3
	key := filepath.Join(s.prefix, pi.GetDownloadBase(), pi.GetDownloadedFileName())
	// TODO also calculate SHA256 b64 encoded and provide it here
	putObjectOutput, err := s.putObject(key, binaryData, nil)
	if err != nil {
		return nil, err
	}
	// the etag is how we verify this object on later runs, and S3-compatible
	// implementations do not all return one
	if putObjectOutput.ETag == nil {
		return nil, fmt.Errorf("no ETag returned when uploading %s", key)
	}
	s.sugar.Debugf("Uploaded %s to S3", key)
	psib = &ProviderSpecificInstanceBinary{
		ProviderSpecificInstance: pi,
		H1Checksum:               hash,
		S3ObjectChecksum: S3ObjectChecksum{
			ETag:       aws.ToString(putObjectOutput.ETag),
			H1Checksum: hash,
		},
		FullPath: key,
	}
	return psib, nil
}

func (s S3ProviderStorageConfiguration) StoreCatalog(held []ProviderSpecificInstanceBinary, published []ProviderSpecificInstanceBinary) error {
	providerPrefix := filepath.Join(s.prefix, s.provider.GetDownloadBase())

	artifacts, err := buildMirrorArtifacts(published)
	if err != nil {
		return err
	}

	for version, versionJson := range artifacts.versionFiles {
		versionJsonPath := filepath.Join(providerPrefix, fmt.Sprintf("%s.json", version))
		_, err = s.putObject(versionJsonPath, versionJson, pointer.String("application/json"))
		if err != nil {
			return fmt.Errorf("error writing version JSON: %w", err)
		}
	}

	mirrorIndexJsonPath := filepath.Join(providerPrefix, mirrorIndexFile)
	_, err = s.putObject(mirrorIndexJsonPath, artifacts.index, pointer.String("application/json"))
	if err != nil {
		return fmt.Errorf("error writing index JSON: %w", err)
	}

	manifestJson, err := json.MarshalIndent(manifestFromPSIBs(held), "", "  ")
	if err != nil {
		return fmt.Errorf("error marshalling manifest JSON: %w", err)
	}
	manifestPath := filepath.Join(providerPrefix, providerManifestFile)
	_, err = s.putObject(manifestPath, manifestJson, pointer.String("application/json"))
	if err != nil {
		return fmt.Errorf("error writing manifest JSON: %w", err)
	}

	s.pruneUnpublishedVersionJSON(providerPrefix, artifacts.versionFiles)

	return nil
}

// pruneUnpublishedVersionJSON deletes version JSON objects that index.json no
// longer references, so an unpublished version does not leave stale contents
// behind. Failures here are logged rather than fatal: the mirror is already
// consistent by this point, and deleting is the one operation a mirror-only IAM
// policy may not allow.
func (s S3ProviderStorageConfiguration) pruneUnpublishedVersionJSON(providerPrefix string, publishedVersions map[string][]byte) {
	objects, err := s.listProviderObjects()
	if err != nil {
		s.sugar.Warnf("unable to list objects to prune unpublished version JSON: %v", err)
		return
	}

	for key := range objects {
		if filepath.Dir(key) != providerPrefix {
			continue
		}
		version, ok := versionFromVersionJSONName(filepath.Base(key))
		if !ok {
			continue
		}
		if _, published := publishedVersions[version]; published {
			continue
		}
		s.sugar.Infof("removing unreferenced version JSON %s", key)
		_, err := s.s3client.DeleteObject(s.context, &awss3.DeleteObjectInput{
			Bucket: &s.bucket,
			Key:    aws.String(key),
		})
		if err != nil {
			s.sugar.Warnf("unable to remove unreferenced version JSON %s: %v", key, err)
		}
	}
}
