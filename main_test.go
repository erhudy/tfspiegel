package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLoadConfig(t *testing.T) {
	tests := []struct {
		name        string
		yaml        string
		wantErr     bool
		checkConfig func(t *testing.T, c Configuration)
	}{
		{
			name: "valid FS config",
			yaml: `
storage_type: fs
fs_config:
  download_root: /tmp/mirror
providers:
  - reference: aws
    version_range: ">=5.0.0"
    os_archs:
      - os: linux
        arch: amd64
`,
			wantErr: false,
			checkConfig: func(t *testing.T, c Configuration) {
				if c.DownloadDestination.Type != STORAGE_TYPE_FS {
					t.Errorf("expected STORAGE_TYPE_FS, got %v", c.DownloadDestination.Type)
				}
				if c.DownloadDestination.FSConfig.DownloadRoot != "/tmp/mirror" {
					t.Errorf("unexpected download root: %s", c.DownloadDestination.FSConfig.DownloadRoot)
				}
				if len(c.Providers) != 1 {
					t.Fatalf("expected 1 provider, got %d", len(c.Providers))
				}
				if c.Providers[0].Reference != "aws" {
					t.Errorf("unexpected provider reference: %s", c.Providers[0].Reference)
				}
			},
		},
		{
			name: "valid S3 config",
			yaml: `
storage_type: s3
s3_config:
  bucket: my-bucket
  prefix: providers
providers:
  - reference: aws
    version_range: ">=5.0.0"
`,
			wantErr: false,
			checkConfig: func(t *testing.T, c Configuration) {
				if c.DownloadDestination.Type != STORAGE_TYPE_S3 {
					t.Errorf("expected STORAGE_TYPE_S3, got %v", c.DownloadDestination.Type)
				}
				if c.DownloadDestination.S3Config.Bucket != "my-bucket" {
					t.Errorf("unexpected bucket: %s", c.DownloadDestination.S3Config.Bucket)
				}
				if c.DownloadDestination.S3Config.Prefix != "providers" {
					t.Errorf("unexpected prefix: %s", c.DownloadDestination.S3Config.Prefix)
				}
			},
		},
		{
			name: "case insensitive storage type",
			yaml: `
storage_type: FS
providers: []
fs_config:
  download_root: /tmp
`,
			wantErr: false,
			checkConfig: func(t *testing.T, c Configuration) {
				if c.DownloadDestination.Type != STORAGE_TYPE_FS {
					t.Errorf("expected STORAGE_TYPE_FS, got %v", c.DownloadDestination.Type)
				}
			},
		},
		{
			name: "unknown storage type",
			yaml: `
storage_type: gcs
providers: []
`,
			wantErr: true,
		},
		{
			name:    "invalid YAML",
			yaml:    "{{invalid yaml content",
			wantErr: true,
		},
		{
			name: "multiple providers",
			yaml: `
storage_type: fs
fs_config:
  download_root: /tmp
providers:
  - reference: aws
    version_range: ">=5.0.0"
  - reference: gavinbunney/kubectl
    version_range: ">=1.0.0"
  - reference: custom.io/myorg/myprovider
    version_range: ">=2.0.0"
`,
			wantErr: false,
			checkConfig: func(t *testing.T, c Configuration) {
				if len(c.Providers) != 3 {
					t.Fatalf("expected 3 providers, got %d", len(c.Providers))
				}
				if c.Providers[0].Reference != "aws" {
					t.Errorf("provider 0: got %s, want aws", c.Providers[0].Reference)
				}
				if c.Providers[1].Reference != "gavinbunney/kubectl" {
					t.Errorf("provider 1: got %s, want gavinbunney/kubectl", c.Providers[1].Reference)
				}
				if c.Providers[2].Reference != "custom.io/myorg/myprovider" {
					t.Errorf("provider 2: got %s, want custom.io/myorg/myprovider", c.Providers[2].Reference)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			configPath := filepath.Join(dir, "config.yaml")
			err := os.WriteFile(configPath, []byte(tt.yaml), 0644)
			if err != nil {
				t.Fatalf("failed to write config file: %v", err)
			}

			config, err := LoadConfig(configPath)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.checkConfig != nil {
				tt.checkConfig(t, config)
			}
		})
	}
}

func TestLoadConfigMissingFile(t *testing.T) {
	_, err := LoadConfig("/nonexistent/path/config.yaml")
	if err == nil {
		t.Fatal("expected error for missing file, got nil")
	}
}

// testRegistryServer stands in for a Terraform provider registry serving one
// provider. Platforms other than linux/amd64 are served metadata but no
// download, so a partially available version can be exercised.
func testRegistryServer(t *testing.T, versions []HCTFProviderVersion, binary []byte) string {
	t.Helper()

	hasher := sha256.New()
	hasher.Write(binary)
	shasum := fmt.Sprintf("%x", hasher.Sum(nil))

	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/providers/hashicorp/aws/versions":
			_ = json.NewEncoder(w).Encode(struct {
				ID       string                `json:"id"`
				Versions []HCTFProviderVersion `json:"versions"`
			}{ID: "hashicorp/aws", Versions: versions})
		case strings.HasSuffix(r.URL.Path, "/download/linux/amd64"):
			_ = json.NewEncoder(w).Encode(HCTFRegistryDownloadResponse{
				DownloadURL: fmt.Sprintf("https://%s/binary.zip", r.Host),
				Shasum:      shasum,
			})
		case r.URL.Path == "/binary.zip":
			_, _ = w.Write(binary)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	useTestClients(t, server)

	origRetrySleep := retrySleep
	retrySleep = func(int) {}
	t.Cleanup(func() { retrySleep = origRetrySleep })

	return strings.TrimPrefix(server.URL, "https://")
}

func TestMirrorProvider(t *testing.T) {
	zipBytes, zipHash := createTestZip(t, "provider.exe", "binary")

	linuxOnly := []HCTFProviderVersion{
		{Version: "5.0.0", Platforms: []HCTFProviderPlatform{{OS: "linux", Arch: "amd64"}}},
	}
	bothPlatforms := []HCTFProviderVersion{
		{Version: "5.0.0", Platforms: []HCTFProviderPlatform{
			{OS: "linux", Arch: "amd64"},
			{OS: "darwin", Arch: "arm64"},
		}},
	}

	storageReturning := func(storer ProviderStorer) providerStorageFactory {
		return func(Provider, []ProviderSpecificInstance) ProviderStorer { return storer }
	}

	writeSucceeds := func(data []byte, pi ProviderSpecificInstance) (*ProviderSpecificInstanceBinary, error) {
		return &ProviderSpecificInstanceBinary{
			ProviderSpecificInstance: pi,
			H1Checksum:               zipHash,
			FullPath:                 "/mirror/" + pi.GetDownloadedFileName(),
		}, nil
	}

	t.Run("a catalog that cannot be read leaves storage untouched", func(t *testing.T) {
		host := testRegistryServer(t, linuxOnly, zipBytes)
		configProvider := ProviderMirrorConfiguration{
			Reference:    host + "/hashicorp/aws",
			VersionRange: ">=5.0.0",
			OSArchs:      []HCTFProviderPlatform{{OS: "linux", Arch: "amd64"}},
		}

		mock := mockProviderStorer{
			loadCatalogFunc: func() ([]ProviderSpecificInstanceBinary, error) {
				return nil, fmt.Errorf("connection reset by peer")
			},
			verifyCatalogAgainstStorageFunc: func([]ProviderSpecificInstanceBinary) ([]ProviderSpecificInstanceBinary, []ProviderSpecificInstanceBinary, error) {
				t.Error("verification should not run when the catalog could not be read")
				return nil, nil, nil
			},
			storeCatalogFunc: func([]ProviderSpecificInstanceBinary, []ProviderSpecificInstanceBinary) error {
				t.Error("StoreCatalog must not run after a failed load: it would truncate the mirror")
				return nil
			},
		}

		err := mirrorProvider(configProvider, storageReturning(mock))
		if err == nil {
			t.Fatal("expected an error")
		}
	})

	t.Run("a provider that has never been mirrored starts fresh", func(t *testing.T) {
		host := testRegistryServer(t, linuxOnly, zipBytes)
		configProvider := ProviderMirrorConfiguration{
			Reference:    host + "/hashicorp/aws",
			VersionRange: ">=5.0.0",
			OSArchs:      []HCTFProviderPlatform{{OS: "linux", Arch: "amd64"}},
		}

		var storedHeld, storedPublished []ProviderSpecificInstanceBinary
		mock := mockProviderStorer{
			loadCatalogFunc: func() ([]ProviderSpecificInstanceBinary, error) {
				return nil, fmt.Errorf("%w: nothing here yet", ErrCatalogNotFound)
			},
			verifyCatalogAgainstStorageFunc: func(catalog []ProviderSpecificInstanceBinary) ([]ProviderSpecificInstanceBinary, []ProviderSpecificInstanceBinary, error) {
				return nil, nil, nil
			},
			reconcileWantedProviderInstancesFunc: commonReconcileWantedProviderInstances,
			writeProviderBinaryDataToStorageFunc: writeSucceeds,
			storeCatalogFunc: func(held, published []ProviderSpecificInstanceBinary) error {
				storedHeld, storedPublished = held, published
				return nil
			},
		}

		err := mirrorProvider(configProvider, storageReturning(mock))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(storedHeld) != 1 || len(storedPublished) != 1 {
			t.Fatalf("held = %d, published = %d, want 1 and 1", len(storedHeld), len(storedPublished))
		}
	})

	t.Run("a version with a failed platform is held but not published", func(t *testing.T) {
		host := testRegistryServer(t, bothPlatforms, zipBytes)
		configProvider := ProviderMirrorConfiguration{
			Reference:    host + "/hashicorp/aws",
			VersionRange: ">=5.0.0",
			OSArchs: []HCTFProviderPlatform{
				{OS: "linux", Arch: "amd64"},
				{OS: "darwin", Arch: "arm64"},
			},
		}

		var storedHeld, storedPublished []ProviderSpecificInstanceBinary
		mock := mockProviderStorer{
			loadCatalogFunc: func() ([]ProviderSpecificInstanceBinary, error) {
				return nil, fmt.Errorf("%w: nothing here yet", ErrCatalogNotFound)
			},
			verifyCatalogAgainstStorageFunc: func(catalog []ProviderSpecificInstanceBinary) ([]ProviderSpecificInstanceBinary, []ProviderSpecificInstanceBinary, error) {
				return nil, nil, nil
			},
			reconcileWantedProviderInstancesFunc: commonReconcileWantedProviderInstances,
			writeProviderBinaryDataToStorageFunc: writeSucceeds,
			storeCatalogFunc: func(held, published []ProviderSpecificInstanceBinary) error {
				storedHeld, storedPublished = held, published
				return nil
			},
		}

		err := mirrorProvider(configProvider, storageReturning(mock))
		if err == nil {
			t.Fatal("expected the failed platform to be reported to the caller")
		}
		if len(storedHeld) != 1 {
			t.Errorf("held = %d, want the linux binary that did download to be kept", len(storedHeld))
		}
		if len(storedPublished) != 0 {
			t.Errorf("published = %d, want 0: the version has an incomplete platform set", len(storedPublished))
		}
	})

	t.Run("registry metadata failure is reported", func(t *testing.T) {
		host := testRegistryServer(t, linuxOnly, zipBytes)
		configProvider := ProviderMirrorConfiguration{
			Reference:    host + "/hashicorp/nonexistent",
			VersionRange: ">=5.0.0",
			OSArchs:      []HCTFProviderPlatform{{OS: "linux", Arch: "amd64"}},
		}

		mock := mockProviderStorer{
			loadCatalogFunc: func() ([]ProviderSpecificInstanceBinary, error) {
				t.Error("storage should not be touched when the registry cannot be reached")
				return nil, nil
			},
		}

		err := mirrorProvider(configProvider, storageReturning(mock))
		if err == nil {
			t.Fatal("expected an error")
		}
	})
}

func TestMirrorProvidersWithConfigReportsFailures(t *testing.T) {
	zipBytes, _ := createTestZip(t, "provider.exe", "binary")
	host := testRegistryServer(t, nil, zipBytes)

	config := Configuration{
		Providers: []ProviderMirrorConfiguration{
			{Reference: host + "/hashicorp/nonexistent", VersionRange: ">=5.0.0"},
		},
		DownloadDestination: DownloadDestination{
			Type:     STORAGE_TYPE_FS,
			FSConfig: fsConfig{DownloadRoot: t.TempDir()},
		},
	}

	err := MirrorProvidersWithConfig(config)
	if err == nil {
		t.Fatal("a run where every provider failed must not look like a success")
	}
	if !strings.Contains(err.Error(), "1 of 1") {
		t.Errorf("error should say how many providers failed, got: %v", err)
	}
}

func TestNewProviderStorageFactoryUnknownType(t *testing.T) {
	_, err := newProviderStorageFactory(context.Background(), Configuration{
		DownloadDestination: DownloadDestination{Type: ProviderStorageType(99)},
	})
	if err == nil {
		t.Fatal("expected an error for an unknown storage type")
	}
}

// TestMirrorProviderRetainsPartialVersions is the end-to-end version of the
// problem the manifest exists to solve: a version whose platform set cannot be
// completed used to be re-downloaded in full on every subsequent run, because
// dropping it from index.json also dropped it from tfspiegel's own record.
func TestMirrorProviderRetainsPartialVersions(t *testing.T) {
	zipBytes, _ := createTestZip(t, "provider.exe", "binary")

	hasher := sha256.New()
	hasher.Write(zipBytes)
	shasum := fmt.Sprintf("%x", hasher.Sum(nil))

	var linuxDownloads atomic.Int64
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/providers/hashicorp/aws/versions":
			_ = json.NewEncoder(w).Encode(struct {
				ID       string                `json:"id"`
				Versions []HCTFProviderVersion `json:"versions"`
			}{
				ID: "hashicorp/aws",
				Versions: []HCTFProviderVersion{{
					Version: "5.0.0",
					Platforms: []HCTFProviderPlatform{
						{OS: "linux", Arch: "amd64"},
						{OS: "darwin", Arch: "arm64"},
					},
				}},
			})
		case strings.HasSuffix(r.URL.Path, "/download/linux/amd64"):
			linuxDownloads.Add(1)
			_ = json.NewEncoder(w).Encode(HCTFRegistryDownloadResponse{
				DownloadURL: fmt.Sprintf("https://%s/binary.zip", r.Host),
				Shasum:      shasum,
			})
		case r.URL.Path == "/binary.zip":
			_, _ = w.Write(zipBytes)
		default:
			// darwin_arm64 is advertised but never downloadable
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	useTestClients(t, server)

	origRetrySleep := retrySleep
	retrySleep = func(int) {}
	defer func() { retrySleep = origRetrySleep }()

	root := t.TempDir()
	host := strings.TrimPrefix(server.URL, "https://")
	configProvider := ProviderMirrorConfiguration{
		Reference:    host + "/hashicorp/aws",
		VersionRange: ">=5.0.0",
		OSArchs: []HCTFProviderPlatform{
			{OS: "linux", Arch: "amd64"},
			{OS: "darwin", Arch: "arm64"},
		},
	}
	storageFor, err := newProviderStorageFactory(context.Background(), Configuration{
		DownloadDestination: DownloadDestination{
			Type:     STORAGE_TYPE_FS,
			FSConfig: fsConfig{DownloadRoot: root},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// first run: linux downloads, darwin cannot, so 5.0.0 is not published
	if err := mirrorProvider(configProvider, storageFor); err == nil {
		t.Fatal("expected the failed darwin download to be reported")
	}
	if got := linuxDownloads.Load(); got != 1 {
		t.Fatalf("linux downloads = %d after the first run, want 1", got)
	}

	providerDir := filepath.Join(root, host, "hashicorp", "aws")
	zipPath := filepath.Join(providerDir, "terraform-provider-aws_5.0.0_linux_amd64.zip")
	if _, err := os.Stat(zipPath); err != nil {
		t.Fatalf("expected the linux zip to be kept: %v", err)
	}

	indexBytes, err := os.ReadFile(filepath.Join(providerDir, "index.json"))
	if err != nil {
		t.Fatalf("failed to read index.json: %v", err)
	}
	var index MirrorIndex
	if err := json.Unmarshal(indexBytes, &index); err != nil {
		t.Fatalf("failed to unmarshal index: %v", err)
	}
	if _, ok := index.Versions["5.0.0"]; ok {
		t.Error("index.json advertises 5.0.0, whose darwin platform is missing")
	}

	// second run: the linux binary is already held, so only darwin is attempted
	if err := mirrorProvider(configProvider, storageFor); err == nil {
		t.Fatal("expected the failed darwin download to be reported again")
	}
	if got := linuxDownloads.Load(); got != 1 {
		t.Errorf("linux downloads = %d after the second run, want 1: the retained binary was re-downloaded", got)
	}
}
