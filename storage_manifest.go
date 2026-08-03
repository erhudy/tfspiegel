package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	semver "github.com/blang/semver/v4"
)

// ErrCatalogNotFound signals that a provider has genuinely never been mirrored,
// as opposed to its catalog being temporarily unreadable. Only the former is
// safe to treat as a fresh start: rewriting the catalog after a transient read
// failure would drop every previously mirrored version from index.json.
var ErrCatalogNotFound = errors.New("catalog not found")

const currentManifestVersion = 1

// ProviderManifest is tfspiegel's own record of what it holds in storage. It is
// deliberately separate from index.json: index.json is the mirror protocol
// document published to Terraform, and only advertises versions whose platform
// set is complete, while the manifest tracks every binary actually present. That
// split is what lets a version with one failed platform keep the platforms that
// did download instead of re-fetching all of them on the next run.
type ProviderManifest struct {
	ManifestVersion int                     `json:"manifest_version"`
	Entries         []ProviderManifestEntry `json:"entries"`
}

type ProviderManifestEntry struct {
	Version    string `json:"version"`
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	FileName   string `json:"filename"`
	H1Checksum string `json:"h1_checksum"`
	// ETag is only populated for S3 storage, where object contents cannot be
	// checksummed in place.
	ETag string `json:"etag,omitempty"`
}

func manifestFromPSIBs(psibs []ProviderSpecificInstanceBinary) ProviderManifest {
	manifest := ProviderManifest{
		ManifestVersion: currentManifestVersion,
		Entries:         make([]ProviderManifestEntry, 0, len(psibs)),
	}
	for _, psib := range psibs {
		manifest.Entries = append(manifest.Entries, ProviderManifestEntry{
			Version:    psib.Version,
			OS:         psib.OS,
			Arch:       psib.Arch,
			FileName:   psib.GetDownloadedFileName(),
			H1Checksum: psib.H1Checksum,
			ETag:       psib.S3ObjectChecksum.ETag,
		})
	}
	return manifest
}

// toPSIBs rehydrates the manifest into catalog entries. storageRoot is the
// filesystem download root or the S3 key prefix, depending on the backend.
func (m ProviderManifest) toPSIBs(provider Provider, storageRoot string) []ProviderSpecificInstanceBinary {
	var psibs []ProviderSpecificInstanceBinary
	for _, entry := range m.Entries {
		psibs = append(psibs, ProviderSpecificInstanceBinary{
			FullPath:   filepath.Join(storageRoot, provider.String(), entry.FileName),
			H1Checksum: entry.H1Checksum,
			S3ObjectChecksum: S3ObjectChecksum{
				ETag:       entry.ETag,
				H1Checksum: entry.H1Checksum,
			},
			ProviderSpecificInstance: ProviderSpecificInstance{
				Provider: provider,
				Version:  entry.Version,
				OS:       entry.OS,
				Arch:     entry.Arch,
			},
		})
	}
	return psibs
}

func unmarshalManifest(contents []byte) (ProviderManifest, error) {
	var manifest ProviderManifest
	err := json.Unmarshal(contents, &manifest)
	if err != nil {
		return manifest, fmt.Errorf("error unmarshalling manifest: %w", err)
	}
	if manifest.ManifestVersion > currentManifestVersion {
		return manifest, fmt.Errorf("manifest version %d is newer than supported version %d", manifest.ManifestVersion, currentManifestVersion)
	}
	return manifest, nil
}

// mirrorArtifacts holds the serialized mirror protocol documents published to
// Terraform for one provider.
type mirrorArtifacts struct {
	index        []byte
	versionFiles map[string][]byte // JSON body keyed by version number
}

// buildMirrorArtifacts renders the mirror protocol documents for the set of
// binaries that are safe to publish.
func buildMirrorArtifacts(psibs []ProviderSpecificInstanceBinary) (mirrorArtifacts, error) {
	artifacts := mirrorArtifacts{versionFiles: make(map[string][]byte)}

	archivesByVersion := make(map[string]MirrorArchives)
	mirrorIndex := MirrorIndex{Versions: make(map[string]map[string]any)}

	for _, psib := range psibs {
		archives, ok := archivesByVersion[psib.Version]
		if !ok {
			archives = MirrorArchives{Archives: make(map[string]MirrorProviderPlatformArch)}
			archivesByVersion[psib.Version] = archives
		}
		archives.Archives[fmt.Sprintf("%s_%s", psib.OS, psib.Arch)] = MirrorProviderPlatformArch{
			Hashes: []string{psib.H1Checksum},
			URL:    psib.GetDownloadedFileName(),
		}
		mirrorIndex.Versions[psib.Version] = make(map[string]any)
	}

	for version, archives := range archivesByVersion {
		versionJson, err := json.MarshalIndent(archives, "", "  ")
		if err != nil {
			return artifacts, fmt.Errorf("error marshalling version JSON: %w", err)
		}
		artifacts.versionFiles[version] = versionJson
	}

	indexJson, err := json.MarshalIndent(mirrorIndex, "", "  ")
	if err != nil {
		return artifacts, fmt.Errorf("error marshalling mirror index JSON: %w", err)
	}
	artifacts.index = indexJson

	return artifacts, nil
}

// versionFromVersionJSONName returns the version a `<version>.json` file
// describes. Names that are not a semver followed by .json belong to something
// other than StoreCatalog and are left alone.
func versionFromVersionJSONName(name string) (string, bool) {
	version, found := strings.CutSuffix(name, ".json")
	if !found {
		return "", false
	}
	if _, err := semver.Parse(version); err != nil {
		return "", false
	}
	return version, true
}
