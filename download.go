package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"
)

const (
	maxDownloadRetries = 5
	maxStorageRetries  = 5
	// a provider archive is routinely past 100MB, so the ceiling on the whole
	// transfer has to be generous or a slow link fails deterministically on
	// every retry
	providerDownloadTimeout = 30 * time.Minute
)

// what actually catches a hung download: no bytes at all for this long. A var so
// tests can shorten it.
var providerDownloadStallTimeout = 60 * time.Second

// httpClient is used for the small registry metadata calls, where a request
// that has not finished in a minute is not going to.
var httpClient = &http.Client{Timeout: 60 * time.Second}

// downloadHTTPClient is used for provider archives. Its overall timeout only
// exists as a backstop; a download that has stalled is caught by
// providerDownloadStallTimeout, and a server that never answers at all by
// ResponseHeaderTimeout.
var downloadHTTPClient = &http.Client{
	Timeout: providerDownloadTimeout,
	Transport: &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
	},
}

var retrySleep = func(retries int) {
	sleepFor := retries * retries
	sugar.Warnf("sleeping %d seconds", sleepFor)
	time.Sleep(time.Duration(sleepFor) * time.Second)
}

func (pp HCTFProviderPlatform) String() string {
	return fmt.Sprintf("%s_%s", pp.OS, pp.Arch)
}

func (d *ProviderDownloader) MirrorProviderInstanceToDest(pi ProviderSpecificInstance) (psib *ProviderSpecificInstanceBinary, err error) {
	sugar.Infof("mirroring PVI %s", pi)

	providerBinary, err := fetchVerifiedProviderBinary(pi)
	if err != nil {
		return nil, err
	}

	// the archive is known to be good by now, so a storage failure only needs
	// the write repeated, not another download
	for retries := range maxStorageRetries {
		if retries > 0 {
			retrySleep(retries)
		}

		psib, err = d.Storage.WriteProviderBinaryDataToStorage(providerBinary, pi)
		if err == nil {
			return psib, nil
		}
		sugar.Errorf("error writing binary data to storage for PVI %s: %v", pi, err)
	}

	sugar.Errorf("hit max storage retries of %d for PVI %s", maxStorageRetries, pi)
	return nil, fmt.Errorf("error writing binary data to storage: %w", err)
}

// fetchVerifiedProviderBinary downloads a provider archive and checks it
// against the SHA256 published by the registry. Each attempt asks the registry
// for the download URL again, in case the previous one has expired.
func fetchVerifiedProviderBinary(pi ProviderSpecificInstance) ([]byte, error) {
	downloadResponseUrl := fmt.Sprintf("https://%s/v1/providers/%s/%s/%s/download/%s/%s", pi.Hostname, pi.Owner, pi.Name, pi.Version, pi.OS, pi.Arch)

	retries := 0
	var lastErr error

	for retries < maxDownloadRetries {
		sugar.Debugf("starting download for PVI %s", pi)
		if retries > 0 {
			retrySleep(retries)
		}

		req, err := http.NewRequest(http.MethodGet, downloadResponseUrl, nil)
		if err != nil {
			lastErr = err
			sugar.Errorf("error making HTTP request for PVI %s: %v", pi, err)
			retries += 1
			continue
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			lastErr = err
			sugar.Errorf("error getting HTTP response for PVI %s: %v", pi, err)
			retries += 1
			continue
		}
		if resp.StatusCode >= 400 {
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("HTTP %d from registry for PVI %s", resp.StatusCode, pi)
			sugar.Errorf("error getting HTTP response for PVI %s: %v", pi, lastErr)
			retries += 1
			continue
		}

		respBody, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			lastErr = err
			sugar.Errorf("error reading HTTP response body for PVI %s: %v", pi, err)
			retries += 1
			continue
		}

		var registryDownloadResponse HCTFRegistryDownloadResponse
		err = json.Unmarshal(respBody, &registryDownloadResponse)
		if err != nil {
			lastErr = err
			sugar.Errorf("error unmarshalling response body for PVI %s: %v", pi, err)
			retries += 1
			continue
		}

		providerBinary, err := downloadProviderArchive(registryDownloadResponse.DownloadURL)
		if err != nil {
			lastErr = err
			sugar.Errorf("error downloading binary for PVI %s: %v", pi, err)
			retries += 1
			continue
		}

		hasher := sha256.New()
		_, err = hasher.Write(providerBinary)
		if err != nil {
			lastErr = err
			sugar.Errorf("error checksumming provider for PVI %s: %v", pi, err)
			retries += 1
			continue
		}

		checksum := fmt.Sprintf("%x", hasher.Sum(nil))
		if checksum != registryDownloadResponse.Shasum {
			lastErr = fmt.Errorf("got SHA %s, expected %s", checksum, registryDownloadResponse.Shasum)
			sugar.Errorf("checksum mismatch for PVI %s: %v", pi, lastErr)
			retries += 1
			continue
		}

		return providerBinary, nil
	}

	sugar.Errorf("hit max download retries of %d for PVI %s", maxDownloadRetries, pi)
	return nil, lastErr
}

// downloadProviderArchive fetches a provider archive, giving up only if the
// transfer stops making progress rather than on total elapsed time.
func downloadProviderArchive(url string) ([]byte, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("error making HTTP download request: %w", err)
	}

	resp, err := downloadHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d downloading binary", resp.StatusCode)
	}

	// cancelling the request context is what unblocks a stalled Read
	stallTimer := time.AfterFunc(providerDownloadStallTimeout, cancel)
	defer stallTimer.Stop()

	binary, err := io.ReadAll(&stallGuardedReader{
		reader:  resp.Body,
		timer:   stallTimer,
		timeout: providerDownloadStallTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("error reading downloaded binary: %w", err)
	}

	return binary, nil
}

// stallGuardedReader restarts the stall timer before every read, so the timer
// only fires if a single read blocks for longer than the timeout.
type stallGuardedReader struct {
	reader  io.Reader
	timer   *time.Timer
	timeout time.Duration
}

func (s *stallGuardedReader) Read(p []byte) (int, error) {
	s.timer.Reset(s.timeout)
	return s.reader.Read(p)
}

// FilterVersionsWithFailedPSIBs removes every binary belonging to a version that
// did not download in full. Terraform picks a version out of index.json and only
// then asks for that version's platform list, so advertising a version with a
// missing platform breaks init for anyone on it.
//
// This only affects what is published. The binaries that did download stay in
// storage and stay in the manifest, so the next run picks up where this one left
// off instead of re-downloading the whole version.
func FilterVersionsWithFailedPSIBs(psibs []ProviderSpecificInstanceBinary, failedPvis []ProviderSpecificInstance) []ProviderSpecificInstanceBinary {
	filteredPsibs := []ProviderSpecificInstanceBinary{}

	for _, p := range psibs {
		foundInFailed := false
		for _, fp := range failedPvis {
			if p.Name == fp.Name && p.Owner == fp.Owner && p.Version == fp.Version {
				foundInFailed = true
				break
			}
		}
		if foundInFailed {
			sugar.Warnf("filtering %s out due to only having some of the providers for version %s", p.Provider.String(), p.Version)
		} else {
			filteredPsibs = append(filteredPsibs, p)
		}
	}

	return filteredPsibs
}
