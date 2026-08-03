package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/mod/sumdb/dirhash"
)

func (s FSProviderStorageConfiguration) LoadCatalog() ([]ProviderSpecificInstanceBinary, error) {
	manifestFullPath := filepath.Join(s.downloadRoot, s.provider.String(), providerManifestFile)
	manifestContents, err := os.ReadFile(manifestFullPath)
	switch {
	case err == nil:
		manifest, err := unmarshalManifest(manifestContents)
		if err != nil {
			return nil, fmt.Errorf("error loading catalog from %s: %w", manifestFullPath, err)
		}
		return manifest.toPSIBs(s.provider, s.downloadRoot), nil
	case errors.Is(err, fs.ErrNotExist):
		// either a mirror written before manifests existed or a genuinely fresh
		// provider - the published index tells us which
		s.sugar.Debugf("no manifest at %s, falling back to the published index", manifestFullPath)
	default:
		return nil, fmt.Errorf("error reading manifest %s: %w", manifestFullPath, err)
	}

	return s.loadCatalogFromPublishedIndex()
}

// loadCatalogFromPublishedIndex reconstructs the catalog from the Terraform
// mirror documents, for mirrors written before the manifest existed.
func (s FSProviderStorageConfiguration) loadCatalogFromPublishedIndex() ([]ProviderSpecificInstanceBinary, error) {
	indexFullPath := filepath.Join(s.downloadRoot, s.provider.String(), mirrorIndexFile)
	indexContents, err := os.ReadFile(indexFullPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: no index at %s", ErrCatalogNotFound, indexFullPath)
	}
	if err != nil {
		s.sugar.Errorf("unable to read index file %s: %v", indexFullPath, err)
		return nil, fmt.Errorf("error loading catalog: %w", err)
	}
	var index MirrorIndex
	err = json.Unmarshal(indexContents, &index)
	if err != nil {
		return nil, err
	}
	s.sugar.Debugf("unmarshalled index: %v", index)

	var psibs []ProviderSpecificInstanceBinary
	// per Hashicorp docs at https://www.terraform.io/internals/provider-network-mirror-protocol#sample-response
	// the value for each key is currently an empty object
	for versionNumber := range index.Versions {
		s.sugar.Debugf("examining version %s", versionNumber)
		versionJsonFullPath := filepath.Join(s.downloadRoot, s.provider.String(), fmt.Sprintf("%s.json", versionNumber))
		versionJsonContents, err := os.ReadFile(versionJsonFullPath)
		if err != nil {
			s.sugar.Errorf("unable to read version JSON file %s: %v", versionJsonFullPath, err)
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
			psib := ProviderSpecificInstanceBinary{
				FullPath:   filepath.Join(s.downloadRoot, s.provider.String(), hashesAndUrl.URL),
				H1Checksum: hashesAndUrl.Hashes[0], // right now there's only the h1 hash so we just pick the first one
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

func (s FSProviderStorageConfiguration) VerifyCatalogAgainstStorage(
	catalog []ProviderSpecificInstanceBinary,
) (
	validLocalBinaries []ProviderSpecificInstanceBinary,
	invalidLocalBinaries []ProviderSpecificInstanceBinary,
	err error,
) {
	s.sugar.Debugf("verifying catalog data (%d entries)", len(catalog))

	for _, pib := range catalog {
		s.sugar.Debugf("verifying catalog entry %s", pib.FullPath)
		hash, err := dirhash.HashZip(pib.FullPath, dirhash.Hash1)
		if err != nil {
			s.sugar.Debugf("err: %v", err)
			invalidLocalBinaries = append(invalidLocalBinaries, pib)
			continue
		}
		if hash != pib.H1Checksum {
			s.sugar.Errorf("checksum %s did not match expected %s", hash, pib.H1Checksum)
			invalidLocalBinaries = append(invalidLocalBinaries, pib)
			continue
		}

		validLocalBinaries = append(validLocalBinaries, pib)
	}

	s.sugar.Debugf("valid local binaries: %v", validLocalBinaries)
	s.sugar.Debugf("invalid local binaries: %v", invalidLocalBinaries)

	return validLocalBinaries, invalidLocalBinaries, nil
}

func (s FSProviderStorageConfiguration) ReconcileWantedProviderInstances(
	validPSIBs []ProviderSpecificInstanceBinary,
	invalidPSIBs []ProviderSpecificInstanceBinary,
	wantedProviderInstances []ProviderSpecificInstance,
) (reconciledPIs []ProviderSpecificInstance) {
	return commonReconcileWantedProviderInstances(validPSIBs, invalidPSIBs, wantedProviderInstances)
}

func (s FSProviderStorageConfiguration) WriteProviderBinaryDataToStorage(
	binaryData []byte,
	pi ProviderSpecificInstance,
) (psib *ProviderSpecificInstanceBinary, err error) {
	dirPath := filepath.Join(s.downloadRoot, pi.GetDownloadBase())
	err = os.MkdirAll(dirPath, os.FileMode(0755))
	if err != nil {
		return nil, err
	}

	fullPath := filepath.Join(dirPath, pi.GetDownloadedFileName())
	err = os.WriteFile(fullPath, binaryData, os.FileMode(0644))
	if err != nil {
		return nil, err
	}

	hash, err := dirhash.HashZip(fullPath, dirhash.Hash1)
	if err != nil {
		return nil, err
	}

	return &ProviderSpecificInstanceBinary{
		ProviderSpecificInstance: pi,
		H1Checksum:               hash,
		FullPath:                 fullPath,
	}, nil
}

func (s FSProviderStorageConfiguration) StoreCatalog(held []ProviderSpecificInstanceBinary, published []ProviderSpecificInstanceBinary) error {
	providerDir := filepath.Join(s.downloadRoot, s.provider.GetDownloadBase())
	err := os.MkdirAll(providerDir, os.FileMode(0755))
	if err != nil {
		return fmt.Errorf("error creating catalog directory: %w", err)
	}

	artifacts, err := buildMirrorArtifacts(published)
	if err != nil {
		return err
	}

	for version, versionJson := range artifacts.versionFiles {
		versionJsonPath := filepath.Join(providerDir, fmt.Sprintf("%s.json", version))
		err = os.WriteFile(versionJsonPath, versionJson, os.FileMode(0644))
		if err != nil {
			return fmt.Errorf("error writing version JSON: %w", err)
		}
	}

	mirrorIndexJsonPath := filepath.Join(providerDir, mirrorIndexFile)
	err = os.WriteFile(mirrorIndexJsonPath, artifacts.index, os.FileMode(0644))
	if err != nil {
		return fmt.Errorf("error writing index JSON: %w", err)
	}

	manifestJson, err := json.MarshalIndent(manifestFromPSIBs(held), "", "  ")
	if err != nil {
		return fmt.Errorf("error marshalling manifest JSON: %w", err)
	}
	manifestPath := filepath.Join(providerDir, providerManifestFile)
	err = os.WriteFile(manifestPath, manifestJson, os.FileMode(0644))
	if err != nil {
		return fmt.Errorf("error writing manifest JSON: %w", err)
	}

	s.pruneUnpublishedVersionJSON(providerDir, artifacts.versionFiles)

	return nil
}

// pruneUnpublishedVersionJSON deletes version JSON files that index.json no
// longer references, so an unpublished version does not leave stale contents
// behind. Failures here are logged rather than fatal: the mirror is already
// consistent by this point.
func (s FSProviderStorageConfiguration) pruneUnpublishedVersionJSON(providerDir string, publishedVersions map[string][]byte) {
	entries, err := os.ReadDir(providerDir)
	if err != nil {
		s.sugar.Warnf("unable to list %s to prune unpublished version JSON: %v", providerDir, err)
		return
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		version, ok := versionFromVersionJSONName(entry.Name())
		if !ok {
			continue
		}
		if _, published := publishedVersions[version]; published {
			continue
		}
		versionJsonPath := filepath.Join(providerDir, entry.Name())
		s.sugar.Infof("removing unreferenced version JSON %s", versionJsonPath)
		if err := os.Remove(versionJsonPath); err != nil {
			s.sugar.Warnf("unable to remove unreferenced version JSON %s: %v", versionJsonPath, err)
		}
	}
}
