package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	awss3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

const testBucket = "test-bucket"

// fakeS3 is an in-memory stand-in for the parts of S3 that tfspiegel uses.
type fakeS3 struct {
	objects map[string][]byte

	// failure injection
	getErrs   map[string]error // returned instead of the object
	readErrs  map[string]error // returned partway through reading the body
	putErrs   map[string]error
	listErr   error
	deleteErr error

	// PutObject responses without an ETag, as some S3-compatible
	// implementations do
	suppressPutETag bool

	// listMutator rewrites listing entries on their way out, for exercising
	// responses with fields missing
	listMutator func([]awss3types.Object) []awss3types.Object

	// pageSize > 0 forces ListObjectsV2 to paginate
	pageSize int

	deletedKeys []string
	openBodies  int
}

func newFakeS3() *fakeS3 {
	return &fakeS3{
		objects:  make(map[string][]byte),
		getErrs:  make(map[string]error),
		readErrs: make(map[string]error),
		putErrs:  make(map[string]error),
	}
}

func fakeETag(contents []byte) string {
	return fmt.Sprintf("\"%x\"", md5.Sum(contents))
}

// trackedBody notes whether the caller closed the response body, which is how
// the tests pin down that no S3 body is abandoned.
type trackedBody struct {
	reader   io.Reader
	readErr  error
	fake     *fakeS3
	isClosed bool
}

func (t *trackedBody) Read(p []byte) (int, error) {
	if t.readErr != nil {
		return 0, t.readErr
	}
	return t.reader.Read(p)
}

func (t *trackedBody) Close() error {
	if !t.isClosed {
		t.isClosed = true
		t.fake.openBodies--
	}
	return nil
}

func (f *fakeS3) GetObject(ctx context.Context, params *awss3.GetObjectInput, optFns ...func(*awss3.Options)) (*awss3.GetObjectOutput, error) {
	key := aws.ToString(params.Key)
	if err, ok := f.getErrs[key]; ok {
		return nil, err
	}
	contents, ok := f.objects[key]
	if !ok {
		return nil, &awss3types.NoSuchKey{Message: aws.String(key)}
	}

	f.openBodies++
	return &awss3.GetObjectOutput{
		Body: &trackedBody{
			reader:  bytes.NewReader(contents),
			readErr: f.readErrs[key],
			fake:    f,
		},
		ETag: aws.String(fakeETag(contents)),
	}, nil
}

func (f *fakeS3) PutObject(ctx context.Context, params *awss3.PutObjectInput, optFns ...func(*awss3.Options)) (*awss3.PutObjectOutput, error) {
	key := aws.ToString(params.Key)
	if err, ok := f.putErrs[key]; ok {
		return nil, err
	}
	contents, err := io.ReadAll(params.Body)
	if err != nil {
		return nil, err
	}
	f.objects[key] = contents

	output := &awss3.PutObjectOutput{}
	if !f.suppressPutETag {
		output.ETag = aws.String(fakeETag(contents))
	}
	return output, nil
}

func (f *fakeS3) ListObjectsV2(ctx context.Context, params *awss3.ListObjectsV2Input, optFns ...func(*awss3.Options)) (*awss3.ListObjectsV2Output, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}

	prefix := aws.ToString(params.Prefix)
	keys := make([]string, 0, len(f.objects))
	for key := range f.objects {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)

	if after := aws.ToString(params.ContinuationToken); after != "" {
		index, _ := slices.BinarySearch(keys, after)
		keys = keys[index:]
	}

	truncated := false
	if f.pageSize > 0 && len(keys) > f.pageSize {
		keys, truncated = keys[:f.pageSize], true
	}

	objects := make([]awss3types.Object, 0, len(keys))
	for _, key := range keys {
		objects = append(objects, awss3types.Object{
			Key:  aws.String(key),
			ETag: aws.String(fakeETag(f.objects[key])),
		})
	}
	if f.listMutator != nil {
		objects = f.listMutator(objects)
	}

	output := &awss3.ListObjectsV2Output{
		Contents:    objects,
		IsTruncated: aws.Bool(truncated),
	}
	if truncated {
		// the next page starts after the last key returned
		output.NextContinuationToken = aws.String(keys[len(keys)-1] + "\x00")
	}
	return output, nil
}

func (f *fakeS3) DeleteObject(ctx context.Context, params *awss3.DeleteObjectInput, optFns ...func(*awss3.Options)) (*awss3.DeleteObjectOutput, error) {
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	key := aws.ToString(params.Key)
	delete(f.objects, key)
	f.deletedKeys = append(f.deletedKeys, key)
	return &awss3.DeleteObjectOutput{}, nil
}

func newTestS3Storage(client s3API, prefix string) S3ProviderStorageConfiguration {
	return S3ProviderStorageConfiguration{
		bucket:   testBucket,
		context:  context.Background(),
		prefix:   prefix,
		provider: testProvider(),
		s3client: client,
		sugar:    testSugar(),
	}
}

// writeLegacyCatalog populates the mirror documents a pre-manifest tfspiegel
// would have written.
func writeLegacyCatalog(t *testing.T, fake *fakeS3, prefix string, versions map[string]map[string]MirrorProviderPlatformArch, etagMap map[string]S3ObjectChecksum) {
	t.Helper()
	providerPrefix := filepath.Join(prefix, testProvider().String())

	index := MirrorIndex{Versions: make(map[string]map[string]any)}
	for version, archives := range versions {
		index.Versions[version] = make(map[string]any)
		versionJson, err := json.Marshal(MirrorArchives{Archives: archives})
		if err != nil {
			t.Fatalf("failed to marshal version JSON: %v", err)
		}
		fake.objects[filepath.Join(providerPrefix, version+".json")] = versionJson
	}

	indexJson, err := json.Marshal(index)
	if err != nil {
		t.Fatalf("failed to marshal index: %v", err)
	}
	fake.objects[filepath.Join(providerPrefix, mirrorIndexFile)] = indexJson

	if etagMap != nil {
		etagMapJson, err := json.Marshal(etagMap)
		if err != nil {
			t.Fatalf("failed to marshal etag map: %v", err)
		}
		fake.objects[filepath.Join(providerPrefix, s3EtagMapFile)] = etagMapJson
	}
}

func TestS3LoadCatalog(t *testing.T) {
	provider := testProvider()
	const prefix = "providers"
	providerPrefix := filepath.Join(prefix, provider.String())

	t.Run("manifest round trips", func(t *testing.T) {
		fake := newFakeS3()
		s := newTestS3Storage(fake, prefix)

		manifest := ProviderManifest{
			ManifestVersion: currentManifestVersion,
			Entries: []ProviderManifestEntry{
				{Version: "5.0.0", OS: "linux", Arch: "amd64", FileName: "terraform-provider-aws_5.0.0_linux_amd64.zip", H1Checksum: "h1:abc", ETag: "\"etag-abc\""},
			},
		}
		manifestJson, _ := json.Marshal(manifest)
		fake.objects[filepath.Join(providerPrefix, providerManifestFile)] = manifestJson

		psibs, err := s.LoadCatalog()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(psibs) != 1 {
			t.Fatalf("expected 1 psib, got %d", len(psibs))
		}
		if psibs[0].FullPath != filepath.Join(providerPrefix, "terraform-provider-aws_5.0.0_linux_amd64.zip") {
			t.Errorf("unexpected full path %s", psibs[0].FullPath)
		}
		if psibs[0].S3ObjectChecksum.ETag != "\"etag-abc\"" {
			t.Errorf("etag = %s, want \"etag-abc\"", psibs[0].S3ObjectChecksum.ETag)
		}
		if fake.openBodies != 0 {
			t.Errorf("%d response bodies left unclosed", fake.openBodies)
		}
	})

	t.Run("no manifest and no index reports the catalog as not found", func(t *testing.T) {
		fake := newFakeS3()
		s := newTestS3Storage(fake, prefix)

		_, err := s.LoadCatalog()
		if !errors.Is(err, ErrCatalogNotFound) {
			t.Fatalf("err = %v, want ErrCatalogNotFound", err)
		}
	})

	t.Run("transient manifest failure is not reported as not found", func(t *testing.T) {
		fake := newFakeS3()
		fake.getErrs[filepath.Join(providerPrefix, providerManifestFile)] = errors.New("connection reset by peer")
		s := newTestS3Storage(fake, prefix)

		_, err := s.LoadCatalog()
		if err == nil {
			t.Fatal("expected an error")
		}
		if errors.Is(err, ErrCatalogNotFound) {
			t.Fatal("a transient failure must not be treated as a fresh provider, or the mirror gets truncated")
		}
	})

	t.Run("transient index failure is not reported as not found", func(t *testing.T) {
		fake := newFakeS3()
		fake.getErrs[filepath.Join(providerPrefix, mirrorIndexFile)] = errors.New("throttled")
		s := newTestS3Storage(fake, prefix)

		_, err := s.LoadCatalog()
		if err == nil {
			t.Fatal("expected an error")
		}
		if errors.Is(err, ErrCatalogNotFound) {
			t.Fatal("a transient failure must not be treated as a fresh provider, or the mirror gets truncated")
		}
	})

	t.Run("body read failure closes the body", func(t *testing.T) {
		fake := newFakeS3()
		manifestKey := filepath.Join(providerPrefix, providerManifestFile)
		fake.objects[manifestKey] = []byte("{}")
		fake.readErrs[manifestKey] = errors.New("unexpected EOF")
		s := newTestS3Storage(fake, prefix)

		_, err := s.LoadCatalog()
		if err == nil {
			t.Fatal("expected an error")
		}
		if fake.openBodies != 0 {
			t.Errorf("%d response bodies left unclosed on the error path", fake.openBodies)
		}
	})

	t.Run("falls back to the published index and etag map", func(t *testing.T) {
		fake := newFakeS3()
		zipName := "terraform-provider-aws_5.0.0_linux_amd64.zip"
		writeLegacyCatalog(t, fake, prefix,
			map[string]map[string]MirrorProviderPlatformArch{
				"5.0.0": {"linux_amd64": {Hashes: []string{"h1:abc"}, URL: zipName}},
			},
			map[string]S3ObjectChecksum{
				zipName: {ETag: "\"etag-abc\"", H1Checksum: "h1:abc"},
			},
		)
		s := newTestS3Storage(fake, prefix)

		psibs, err := s.LoadCatalog()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(psibs) != 1 {
			t.Fatalf("expected 1 psib, got %d", len(psibs))
		}
		if psibs[0].S3ObjectChecksum.ETag != "\"etag-abc\"" {
			t.Errorf("etag = %s, want \"etag-abc\"", psibs[0].S3ObjectChecksum.ETag)
		}
		if fake.openBodies != 0 {
			t.Errorf("%d response bodies left unclosed", fake.openBodies)
		}
	})

	t.Run("missing etag map is not fatal", func(t *testing.T) {
		fake := newFakeS3()
		writeLegacyCatalog(t, fake, prefix,
			map[string]map[string]MirrorProviderPlatformArch{
				"5.0.0": {"linux_amd64": {Hashes: []string{"h1:abc"}, URL: "terraform-provider-aws_5.0.0_linux_amd64.zip"}},
			},
			nil,
		)
		s := newTestS3Storage(fake, prefix)

		psibs, err := s.LoadCatalog()
		if err != nil {
			t.Fatalf("a missing etag map must not fail the load: %v", err)
		}
		if len(psibs) != 1 {
			t.Fatalf("expected 1 psib, got %d", len(psibs))
		}
		if psibs[0].S3ObjectChecksum.ETag != "" {
			t.Errorf("expected an empty etag so the object is re-verified, got %s", psibs[0].S3ObjectChecksum.ETag)
		}
	})

	t.Run("corrupt etag map is not fatal", func(t *testing.T) {
		fake := newFakeS3()
		writeLegacyCatalog(t, fake, prefix,
			map[string]map[string]MirrorProviderPlatformArch{
				"5.0.0": {"linux_amd64": {Hashes: []string{"h1:abc"}, URL: "terraform-provider-aws_5.0.0_linux_amd64.zip"}},
			},
			nil,
		)
		fake.objects[filepath.Join(providerPrefix, s3EtagMapFile)] = []byte("{not json")
		s := newTestS3Storage(fake, prefix)

		psibs, err := s.LoadCatalog()
		if err != nil {
			t.Fatalf("a corrupt etag map must not fail the load: %v", err)
		}
		if len(psibs) != 1 {
			t.Fatalf("expected 1 psib, got %d", len(psibs))
		}
	})

	t.Run("unparseable version JSON is skipped", func(t *testing.T) {
		fake := newFakeS3()
		writeLegacyCatalog(t, fake, prefix,
			map[string]map[string]MirrorProviderPlatformArch{
				"5.0.0": {"linux_amd64": {Hashes: []string{"h1:abc"}, URL: "terraform-provider-aws_5.0.0_linux_amd64.zip"}},
				"5.1.0": {"linux_amd64": {Hashes: []string{"h1:def"}, URL: "terraform-provider-aws_5.1.0_linux_amd64.zip"}},
			},
			nil,
		)
		fake.objects[filepath.Join(providerPrefix, "5.0.0.json")] = []byte("{not json")
		s := newTestS3Storage(fake, prefix)

		psibs, err := s.LoadCatalog()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(psibs) != 1 {
			t.Fatalf("expected 1 psib, got %d", len(psibs))
		}
		if psibs[0].Version != "5.1.0" {
			t.Errorf("version = %s, want 5.1.0", psibs[0].Version)
		}
	})

	t.Run("missing version JSON is skipped", func(t *testing.T) {
		fake := newFakeS3()
		writeLegacyCatalog(t, fake, prefix,
			map[string]map[string]MirrorProviderPlatformArch{
				"5.0.0": {"linux_amd64": {Hashes: []string{"h1:abc"}, URL: "terraform-provider-aws_5.0.0_linux_amd64.zip"}},
			},
			nil,
		)
		delete(fake.objects, filepath.Join(providerPrefix, "5.0.0.json"))
		s := newTestS3Storage(fake, prefix)

		psibs, err := s.LoadCatalog()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(psibs) != 0 {
			t.Fatalf("expected 0 psibs, got %d", len(psibs))
		}
	})
}

func TestS3VerifyCatalogAgainstStorage(t *testing.T) {
	provider := testProvider()
	const prefix = "providers"
	providerPrefix := filepath.Join(prefix, provider.String())
	zipKey := filepath.Join(providerPrefix, "terraform-provider-aws_5.0.0_linux_amd64.zip")
	zipContents := []byte("zip contents")

	catalogFor := func(etag string) []ProviderSpecificInstanceBinary {
		return []ProviderSpecificInstanceBinary{
			{
				FullPath:   zipKey,
				H1Checksum: "h1:abc",
				S3ObjectChecksum: S3ObjectChecksum{
					ETag:       etag,
					H1Checksum: "h1:abc",
				},
				ProviderSpecificInstance: ProviderSpecificInstance{
					Provider: provider, Version: "5.0.0", OS: "linux", Arch: "amd64",
				},
			},
		}
	}

	t.Run("matching etag is valid", func(t *testing.T) {
		fake := newFakeS3()
		fake.objects[zipKey] = zipContents
		s := newTestS3Storage(fake, prefix)

		valid, invalid, err := s.VerifyCatalogAgainstStorage(catalogFor(fakeETag(zipContents)))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(valid) != 1 || len(invalid) != 0 {
			t.Errorf("valid = %d, invalid = %d, want 1 and 0", len(valid), len(invalid))
		}
	})

	t.Run("etag mismatch is invalid", func(t *testing.T) {
		fake := newFakeS3()
		fake.objects[zipKey] = zipContents
		s := newTestS3Storage(fake, prefix)

		valid, invalid, err := s.VerifyCatalogAgainstStorage(catalogFor("\"stale-etag\""))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(valid) != 0 || len(invalid) != 1 {
			t.Errorf("valid = %d, invalid = %d, want 0 and 1", len(valid), len(invalid))
		}
	})

	t.Run("legacy H1 mismatch is invalid even when etag matches", func(t *testing.T) {
		fake := newFakeS3()
		zipName := "terraform-provider-aws_5.0.0_linux_amd64.zip"
		fake.objects[zipKey] = zipContents
		writeLegacyCatalog(t, fake, prefix,
			map[string]map[string]MirrorProviderPlatformArch{
				"5.0.0": {"linux_amd64": {Hashes: []string{"h1:from-version-json"}, URL: zipName}},
			},
			map[string]S3ObjectChecksum{
				zipName: {ETag: fakeETag(zipContents), H1Checksum: "h1:from-etag-map"},
			},
		)
		s := newTestS3Storage(fake, prefix)

		catalog, err := s.LoadCatalog()
		if err != nil {
			t.Fatalf("unexpected error loading legacy catalog: %v", err)
		}
		valid, invalid, err := s.VerifyCatalogAgainstStorage(catalog)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(valid) != 0 || len(invalid) != 1 {
			t.Errorf("valid = %d, invalid = %d, want 0 and 1", len(valid), len(invalid))
		}
	})

	t.Run("H1 debug log does not label either value as remote", func(t *testing.T) {
		fake := newFakeS3()
		fake.objects[zipKey] = zipContents
		core, logs := observer.New(zap.DebugLevel)
		s := newTestS3Storage(fake, prefix)
		s.sugar = zap.New(core).Sugar()

		catalog := catalogFor(fakeETag(zipContents))
		catalog[0].S3ObjectChecksum.H1Checksum = "h1:recorded"
		catalog[0].H1Checksum = "h1:catalog"

		if _, _, err := s.VerifyCatalogAgainstStorage(catalog); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		found := false
		for _, entry := range logs.All() {
			if strings.Contains(entry.Message, "comparing recorded H1") {
				found = true
				if strings.Contains(entry.Message, "remote") {
					t.Errorf("H1 debug log mislabels a local value as remote: %q", entry.Message)
				}
				if !strings.Contains(entry.Message, "h1:recorded") || !strings.Contains(entry.Message, "h1:catalog") {
					t.Errorf("H1 debug log missing expected checksums: %q", entry.Message)
				}
			}
		}
		if !found {
			t.Error("expected H1 comparison debug log entry")
		}
	})

	t.Run("object missing from the listing is invalid", func(t *testing.T) {
		fake := newFakeS3()
		s := newTestS3Storage(fake, prefix)

		valid, invalid, err := s.VerifyCatalogAgainstStorage(catalogFor(fakeETag(zipContents)))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(valid) != 0 || len(invalid) != 1 {
			t.Errorf("valid = %d, invalid = %d, want 0 and 1", len(valid), len(invalid))
		}
	})

	t.Run("listing failure is an error", func(t *testing.T) {
		fake := newFakeS3()
		fake.listErr = errors.New("throttled")
		s := newTestS3Storage(fake, prefix)

		_, _, err := s.VerifyCatalogAgainstStorage(catalogFor(fakeETag(zipContents)))
		if err == nil {
			t.Fatal("expected an error")
		}
	})

	t.Run("listing paginates", func(t *testing.T) {
		fake := newFakeS3()
		fake.pageSize = 1
		var catalog []ProviderSpecificInstanceBinary
		for _, version := range []string{"5.0.0", "5.1.0", "5.2.0"} {
			key := filepath.Join(providerPrefix, fmt.Sprintf("terraform-provider-aws_%s_linux_amd64.zip", version))
			contents := []byte("zip " + version)
			fake.objects[key] = contents
			catalog = append(catalog, ProviderSpecificInstanceBinary{
				FullPath:   key,
				H1Checksum: "h1:abc",
				S3ObjectChecksum: S3ObjectChecksum{
					ETag:       fakeETag(contents),
					H1Checksum: "h1:abc",
				},
				ProviderSpecificInstance: ProviderSpecificInstance{
					Provider: provider, Version: version, OS: "linux", Arch: "amd64",
				},
			})
		}
		s := newTestS3Storage(fake, prefix)

		valid, invalid, err := s.VerifyCatalogAgainstStorage(catalog)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(valid) != 3 || len(invalid) != 0 {
			t.Errorf("valid = %d, invalid = %d, want 3 and 0", len(valid), len(invalid))
		}
	})

	t.Run("nil Key and ETag in the listing do not panic", func(t *testing.T) {
		fake := newFakeS3()
		fake.objects[zipKey] = zipContents
		fake.listMutator = func(objects []awss3types.Object) []awss3types.Object {
			// S3-compatible implementations do not all populate these
			mutated := make([]awss3types.Object, 0, len(objects)+1)
			mutated = append(mutated, awss3types.Object{Key: nil, ETag: nil})
			for _, object := range objects {
				object.ETag = nil
				mutated = append(mutated, object)
			}
			return mutated
		}
		s := newTestS3Storage(fake, prefix)

		valid, invalid, err := s.VerifyCatalogAgainstStorage(catalogFor(fakeETag(zipContents)))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(valid) != 0 || len(invalid) != 1 {
			t.Errorf("valid = %d, invalid = %d, want 0 and 1", len(valid), len(invalid))
		}
	})
}

func TestS3WriteProviderBinaryDataToStorage(t *testing.T) {
	provider := testProvider()
	const prefix = "providers"
	pi := ProviderSpecificInstance{Provider: provider, Version: "5.0.0", OS: "linux", Arch: "amd64"}

	t.Run("uploads the zip and records its hashes", func(t *testing.T) {
		fake := newFakeS3()
		s := newTestS3Storage(fake, prefix)
		zipBytes, expectedHash := createTestZip(t, "provider.exe", "binary content")

		psib, err := s.WriteProviderBinaryDataToStorage(zipBytes, pi)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if psib.H1Checksum != expectedHash {
			t.Errorf("h1 = %s, want %s", psib.H1Checksum, expectedHash)
		}
		if psib.S3ObjectChecksum.ETag != fakeETag(zipBytes) {
			t.Errorf("etag = %s, want %s", psib.S3ObjectChecksum.ETag, fakeETag(zipBytes))
		}

		wantKey := filepath.Join(prefix, pi.GetDownloadBase(), pi.GetDownloadedFileName())
		if psib.FullPath != wantKey {
			t.Errorf("full path = %s, want %s", psib.FullPath, wantKey)
		}
		if !bytes.Equal(fake.objects[wantKey], zipBytes) {
			t.Error("uploaded object does not match the binary we handed over")
		}
	})

	t.Run("missing ETag on the upload response is an error", func(t *testing.T) {
		fake := newFakeS3()
		fake.suppressPutETag = true
		s := newTestS3Storage(fake, prefix)
		zipBytes, _ := createTestZip(t, "provider.exe", "binary content")

		_, err := s.WriteProviderBinaryDataToStorage(zipBytes, pi)
		if err == nil {
			t.Fatal("expected an error rather than a panic or an unverifiable object")
		}
	})

	t.Run("upload failure is returned", func(t *testing.T) {
		fake := newFakeS3()
		fake.putErrs[filepath.Join(prefix, pi.GetDownloadBase(), pi.GetDownloadedFileName())] = errors.New("access denied")
		s := newTestS3Storage(fake, prefix)
		zipBytes, _ := createTestZip(t, "provider.exe", "binary content")

		_, err := s.WriteProviderBinaryDataToStorage(zipBytes, pi)
		if err == nil {
			t.Fatal("expected an error")
		}
	})
}

func TestS3StoreCatalog(t *testing.T) {
	provider := testProvider()
	const prefix = "providers"
	providerPrefix := filepath.Join(prefix, provider.String())

	makePSIB := func(version, os, arch, hash string) ProviderSpecificInstanceBinary {
		return ProviderSpecificInstanceBinary{
			ProviderSpecificInstance: ProviderSpecificInstance{
				Provider: provider, Version: version, OS: os, Arch: arch,
			},
			H1Checksum:       hash,
			S3ObjectChecksum: S3ObjectChecksum{ETag: "\"etag-" + version + "\"", H1Checksum: hash},
		}
	}

	t.Run("catalog round trips through LoadCatalog", func(t *testing.T) {
		fake := newFakeS3()
		s := newTestS3Storage(fake, prefix)

		psibs := []ProviderSpecificInstanceBinary{
			makePSIB("5.0.0", "linux", "amd64", "h1:abc"),
			makePSIB("5.0.0", "darwin", "arm64", "h1:def"),
		}
		if err := s.StoreCatalog(psibs, psibs); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		for _, key := range []string{mirrorIndexFile, providerManifestFile, "5.0.0.json"} {
			if _, ok := fake.objects[filepath.Join(providerPrefix, key)]; !ok {
				t.Errorf("expected %s to be written", key)
			}
		}

		reloaded, err := s.LoadCatalog()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(reloaded) != 2 {
			t.Fatalf("expected 2 entries, got %d", len(reloaded))
		}
		for _, psib := range reloaded {
			if psib.S3ObjectChecksum.ETag != "\"etag-5.0.0\"" {
				t.Errorf("etag = %s, want \"etag-5.0.0\"", psib.S3ObjectChecksum.ETag)
			}
		}
	})

	t.Run("held but unpublished binaries stay in the manifest", func(t *testing.T) {
		fake := newFakeS3()
		s := newTestS3Storage(fake, prefix)

		held := []ProviderSpecificInstanceBinary{
			makePSIB("5.0.0", "linux", "amd64", "h1:abc"),
			makePSIB("5.1.0", "linux", "amd64", "h1:def"),
		}
		published := []ProviderSpecificInstanceBinary{makePSIB("5.1.0", "linux", "amd64", "h1:def")}

		if err := s.StoreCatalog(held, published); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		var index MirrorIndex
		if err := json.Unmarshal(fake.objects[filepath.Join(providerPrefix, mirrorIndexFile)], &index); err != nil {
			t.Fatalf("failed to unmarshal index: %v", err)
		}
		if _, ok := index.Versions["5.0.0"]; ok {
			t.Error("index.json advertises 5.0.0, which has an incomplete platform set")
		}

		reloaded, err := s.LoadCatalog()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(reloaded) != 2 {
			t.Errorf("expected the unpublished binary to stay in the catalog, got %d entries", len(reloaded))
		}
	})

	t.Run("unreferenced version JSON is deleted", func(t *testing.T) {
		fake := newFakeS3()
		s := newTestS3Storage(fake, prefix)

		psibs := []ProviderSpecificInstanceBinary{makePSIB("5.0.0", "linux", "amd64", "h1:abc")}
		if err := s.StoreCatalog(psibs, psibs); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if err := s.StoreCatalog(psibs, nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if !slices.Contains(fake.deletedKeys, filepath.Join(providerPrefix, "5.0.0.json")) {
			t.Errorf("expected 5.0.0.json to be deleted, deletions were %v", fake.deletedKeys)
		}
		if _, ok := fake.objects[filepath.Join(providerPrefix, providerManifestFile)]; !ok {
			t.Error("the manifest must not be deleted")
		}
		if _, ok := fake.objects[filepath.Join(providerPrefix, mirrorIndexFile)]; !ok {
			t.Error("index.json must not be deleted")
		}
	})

	t.Run("failure to delete is not fatal", func(t *testing.T) {
		fake := newFakeS3()
		s := newTestS3Storage(fake, prefix)

		psibs := []ProviderSpecificInstanceBinary{makePSIB("5.0.0", "linux", "amd64", "h1:abc")}
		if err := s.StoreCatalog(psibs, psibs); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		// a mirror-only IAM policy may not allow deletes; that must not fail the run
		fake.deleteErr = errors.New("access denied")
		if err := s.StoreCatalog(psibs, nil); err != nil {
			t.Fatalf("a failed prune must not fail StoreCatalog: %v", err)
		}
	})

	t.Run("upload failure is returned", func(t *testing.T) {
		fake := newFakeS3()
		fake.putErrs[filepath.Join(providerPrefix, mirrorIndexFile)] = errors.New("access denied")
		s := newTestS3Storage(fake, prefix)

		psibs := []ProviderSpecificInstanceBinary{makePSIB("5.0.0", "linux", "amd64", "h1:abc")}
		if err := s.StoreCatalog(psibs, psibs); err == nil {
			t.Fatal("expected an error")
		}
	})
}

func TestS3ReconcileWantedProviderInstances(t *testing.T) {
	provider := testProvider()
	psi := ProviderSpecificInstance{Provider: provider, Version: "5.0.0", OS: "linux", Arch: "amd64"}
	psib := ProviderSpecificInstanceBinary{ProviderSpecificInstance: psi, H1Checksum: "h1:abc"}

	s := newTestS3Storage(newFakeS3(), "providers")
	got := s.ReconcileWantedProviderInstances(
		[]ProviderSpecificInstanceBinary{psib},
		nil,
		[]ProviderSpecificInstance{psi},
	)
	if len(got) != 0 {
		t.Errorf("expected 0 (already valid), got %d", len(got))
	}
}
