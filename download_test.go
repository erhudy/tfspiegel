package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// useTestClients points both the metadata client and the binary download client
// at the test server, which serves TLS under its own certificate.
func useTestClients(t *testing.T, server *httptest.Server) {
	t.Helper()
	origHTTPClient, origDownloadClient := httpClient, downloadHTTPClient
	httpClient = server.Client()
	downloadHTTPClient = server.Client()
	t.Cleanup(func() {
		httpClient = origHTTPClient
		downloadHTTPClient = origDownloadClient
	})
}

func TestHCTFProviderPlatformString(t *testing.T) {
	pp := HCTFProviderPlatform{OS: "linux", Arch: "amd64"}
	expected := "linux_amd64"
	got := pp.String()
	if got != expected {
		t.Errorf("String() = %q, want %q", got, expected)
	}
}

func TestFilterVersionsWithFailedPSIBs(t *testing.T) {
	awsProvider := Provider{Hostname: "registry.terraform.io", Owner: "hashicorp", Name: "aws"}
	gcpProvider := Provider{Hostname: "registry.terraform.io", Owner: "hashicorp", Name: "google"}

	makePSIB := func(p Provider, version, os, arch string) ProviderSpecificInstanceBinary {
		return ProviderSpecificInstanceBinary{
			ProviderSpecificInstance: ProviderSpecificInstance{
				Provider: p, Version: version, OS: os, Arch: arch,
			},
		}
	}
	makePSI := func(p Provider, version, os, arch string) ProviderSpecificInstance {
		return ProviderSpecificInstance{Provider: p, Version: version, OS: os, Arch: arch}
	}

	tests := []struct {
		name      string
		psibs     []ProviderSpecificInstanceBinary
		failed    []ProviderSpecificInstance
		wantCount int
	}{
		{
			"no failures returns all",
			[]ProviderSpecificInstanceBinary{
				makePSIB(awsProvider, "5.0.0", "linux", "amd64"),
				makePSIB(awsProvider, "5.0.0", "darwin", "arm64"),
			},
			nil,
			2,
		},
		{
			"one version fails removes all psibs for that version",
			[]ProviderSpecificInstanceBinary{
				makePSIB(awsProvider, "5.0.0", "linux", "amd64"),
				makePSIB(awsProvider, "5.0.0", "darwin", "arm64"),
				makePSIB(awsProvider, "5.1.0", "linux", "amd64"),
			},
			[]ProviderSpecificInstance{
				makePSI(awsProvider, "5.0.0", "linux", "arm64"),
			},
			1,
		},
		{
			"all fail returns empty",
			[]ProviderSpecificInstanceBinary{
				makePSIB(awsProvider, "5.0.0", "linux", "amd64"),
			},
			[]ProviderSpecificInstance{
				makePSI(awsProvider, "5.0.0", "darwin", "arm64"),
			},
			0,
		},
		{
			"different provider same version only matching provider filtered",
			[]ProviderSpecificInstanceBinary{
				makePSIB(awsProvider, "5.0.0", "linux", "amd64"),
				makePSIB(gcpProvider, "5.0.0", "linux", "amd64"),
			},
			[]ProviderSpecificInstance{
				makePSI(awsProvider, "5.0.0", "linux", "arm64"),
			},
			1,
		},
		{
			"empty inputs",
			nil,
			nil,
			0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := FilterVersionsWithFailedPSIBs(tt.psibs, tt.failed)
			if len(got) != tt.wantCount {
				t.Errorf("got %d psibs, want %d", len(got), tt.wantCount)
			}
		})
	}
}

func TestMirrorProviderInstanceToDest(t *testing.T) {
	origSleep := retrySleep
	retrySleep = func(int) {}
	defer func() { retrySleep = origSleep }()

	testBinary := []byte("fake provider binary data for testing")
	hasher := sha256.New()
	hasher.Write(testBinary)
	testSHA := fmt.Sprintf("%x", hasher.Sum(nil))

	pi := ProviderSpecificInstance{
		Provider: Provider{Hostname: "placeholder", Owner: "hashicorp", Name: "aws"},
		Version:  "5.0.0",
		OS:       "linux",
		Arch:     "amd64",
	}

	t.Run("successful download on first attempt", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/providers/hashicorp/aws/5.0.0/download/linux/amd64":
				resp := HCTFRegistryDownloadResponse{
					DownloadURL: fmt.Sprintf("https://%s/download/aws.zip", r.Host),
					Shasum:      testSHA,
				}
				_ = json.NewEncoder(w).Encode(resp)
			case "/download/aws.zip":
				_, _ = w.Write(testBinary)
			default:
				w.WriteHeader(404)
			}
		}))
		defer server.Close()
		useTestClients(t, server)

		serverHost := server.URL[len("https://"):]
		localPI := pi
		localPI.Hostname = serverHost

		writeCalled := false
		mock := mockProviderStorer{
			writeProviderBinaryDataToStorageFunc: func(data []byte, p ProviderSpecificInstance) (*ProviderSpecificInstanceBinary, error) {
				writeCalled = true
				return &ProviderSpecificInstanceBinary{
					ProviderSpecificInstance: p,
					H1Checksum:               "h1:test",
					FullPath:                 "/tmp/test.zip",
				}, nil
			},
		}

		d := ProviderDownloader{Storage: mock}
		psib, err := d.MirrorProviderInstanceToDest(localPI)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if psib == nil {
			t.Fatal("expected non-nil psib")
		}
		if !writeCalled {
			t.Error("expected WriteProviderBinaryDataToStorage to be called")
		}
	})

	t.Run("registry returns 404 errors after max retries", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(404)
		}))
		defer server.Close()
		useTestClients(t, server)

		serverHost := server.URL[len("https://"):]
		localPI := pi
		localPI.Hostname = serverHost

		mock := mockProviderStorer{
			writeProviderBinaryDataToStorageFunc: func(data []byte, p ProviderSpecificInstance) (*ProviderSpecificInstanceBinary, error) {
				t.Fatal("should not be called")
				return nil, nil
			},
		}

		d := ProviderDownloader{Storage: mock}
		_, err := d.MirrorProviderInstanceToDest(localPI)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	t.Run("binary download returns 404", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/providers/hashicorp/aws/5.0.0/download/linux/amd64" {
				resp := HCTFRegistryDownloadResponse{
					DownloadURL: fmt.Sprintf("https://%s/download/aws.zip", r.Host),
					Shasum:      testSHA,
				}
				_ = json.NewEncoder(w).Encode(resp)
			} else {
				w.WriteHeader(404)
			}
		}))
		defer server.Close()
		useTestClients(t, server)

		serverHost := server.URL[len("https://"):]
		localPI := pi
		localPI.Hostname = serverHost

		mock := mockProviderStorer{
			writeProviderBinaryDataToStorageFunc: func(data []byte, p ProviderSpecificInstance) (*ProviderSpecificInstanceBinary, error) {
				t.Fatal("should not be called")
				return nil, nil
			},
		}

		d := ProviderDownloader{Storage: mock}
		_, err := d.MirrorProviderInstanceToDest(localPI)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	t.Run("SHA256 checksum mismatch", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/providers/hashicorp/aws/5.0.0/download/linux/amd64":
				resp := HCTFRegistryDownloadResponse{
					DownloadURL: fmt.Sprintf("https://%s/download/aws.zip", r.Host),
					Shasum:      "0000000000000000000000000000000000000000000000000000000000000000",
				}
				_ = json.NewEncoder(w).Encode(resp)
			case "/download/aws.zip":
				_, _ = w.Write(testBinary)
			default:
				w.WriteHeader(404)
			}
		}))
		defer server.Close()
		useTestClients(t, server)

		serverHost := server.URL[len("https://"):]
		localPI := pi
		localPI.Hostname = serverHost

		mock := mockProviderStorer{
			writeProviderBinaryDataToStorageFunc: func(data []byte, p ProviderSpecificInstance) (*ProviderSpecificInstanceBinary, error) {
				t.Fatal("should not be called")
				return nil, nil
			},
		}

		d := ProviderDownloader{Storage: mock}
		_, err := d.MirrorProviderInstanceToDest(localPI)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
	})

	// a failed write must not throw away an archive that is already verified
	for _, tt := range []struct {
		name          string
		writeFailures int
		wantWrites    int
		wantErr       bool
	}{
		{"storage write recovers without downloading again", 2, 3, false},
		{"storage write failure gives up without downloading again", maxStorageRetries, maxStorageRetries, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var registryCalls, downloads atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/v1/providers/hashicorp/aws/5.0.0/download/linux/amd64":
					registryCalls.Add(1)
					resp := HCTFRegistryDownloadResponse{
						DownloadURL: fmt.Sprintf("https://%s/download/aws.zip", r.Host),
						Shasum:      testSHA,
					}
					_ = json.NewEncoder(w).Encode(resp)
				case "/download/aws.zip":
					downloads.Add(1)
					_, _ = w.Write(testBinary)
				default:
					w.WriteHeader(404)
				}
			}))
			defer server.Close()
			useTestClients(t, server)

			localPI := pi
			localPI.Hostname = server.URL[len("https://"):]

			errDiskFull := errors.New("disk full")
			writes := 0
			mock := mockProviderStorer{
				writeProviderBinaryDataToStorageFunc: func(data []byte, p ProviderSpecificInstance) (*ProviderSpecificInstanceBinary, error) {
					writes++
					if !bytes.Equal(data, testBinary) {
						t.Errorf("write %d got %q, want the downloaded archive", writes, data)
					}
					if writes <= tt.writeFailures {
						return nil, errDiskFull
					}
					return &ProviderSpecificInstanceBinary{ProviderSpecificInstance: p}, nil
				},
			}

			d := ProviderDownloader{Storage: mock}
			psib, err := d.MirrorProviderInstanceToDest(localPI)
			if tt.wantErr {
				if !errors.Is(err, errDiskFull) {
					t.Errorf("err = %v, want it to wrap %v", err, errDiskFull)
				}
			} else if err != nil || psib == nil {
				t.Errorf("psib = %v, err = %v, want a psib and no error", psib, err)
			}
			if writes != tt.wantWrites {
				t.Errorf("writes = %d, want %d", writes, tt.wantWrites)
			}
			if registryCalls.Load() != 1 || downloads.Load() != 1 {
				t.Errorf("registry calls = %d, downloads = %d, want 1 of each", registryCalls.Load(), downloads.Load())
			}
		})
	}

	t.Run("retry succeeds on second attempt", func(t *testing.T) {
		callCount := 0
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/providers/hashicorp/aws/5.0.0/download/linux/amd64":
				callCount++
				if callCount == 1 {
					w.WriteHeader(500)
					return
				}
				resp := HCTFRegistryDownloadResponse{
					DownloadURL: fmt.Sprintf("https://%s/download/aws.zip", r.Host),
					Shasum:      testSHA,
				}
				_ = json.NewEncoder(w).Encode(resp)
			case "/download/aws.zip":
				_, _ = w.Write(testBinary)
			default:
				w.WriteHeader(404)
			}
		}))
		defer server.Close()
		useTestClients(t, server)

		serverHost := server.URL[len("https://"):]
		localPI := pi
		localPI.Hostname = serverHost

		mock := mockProviderStorer{
			writeProviderBinaryDataToStorageFunc: func(data []byte, p ProviderSpecificInstance) (*ProviderSpecificInstanceBinary, error) {
				return &ProviderSpecificInstanceBinary{
					ProviderSpecificInstance: p,
					H1Checksum:               "h1:test",
					FullPath:                 "/tmp/test.zip",
				}, nil
			},
		}

		d := ProviderDownloader{Storage: mock}
		psib, err := d.MirrorProviderInstanceToDest(localPI)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if psib == nil {
			t.Fatal("expected non-nil psib")
		}
		if callCount < 2 {
			t.Errorf("expected at least 2 calls to registry, got %d", callCount)
		}
	})
}

func TestDownloadProviderArchive(t *testing.T) {
	origStallTimeout := providerDownloadStallTimeout
	providerDownloadStallTimeout = 100 * time.Millisecond
	defer func() { providerDownloadStallTimeout = origStallTimeout }()

	t.Run("slow but steady transfer is not cut off", func(t *testing.T) {
		// ten chunks 30ms apart runs well past the stall timeout in total, which
		// is exactly the case a single whole-request timeout gets wrong
		const chunks = 10
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			for range chunks {
				_, _ = w.Write([]byte("chunk"))
				w.(http.Flusher).Flush()
				time.Sleep(30 * time.Millisecond)
			}
		}))
		defer server.Close()
		useTestClients(t, server)

		binary, err := downloadProviderArchive(server.URL + "/download/aws.zip")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(binary) != chunks*len("chunk") {
			t.Errorf("got %d bytes, want %d", len(binary), chunks*len("chunk"))
		}
	})

	t.Run("stalled transfer is cut off", func(t *testing.T) {
		released := make(chan struct{})
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1024")
			_, _ = w.Write([]byte("partial"))
			w.(http.Flusher).Flush()
			<-released
		}))
		defer func() {
			close(released)
			server.Close()
		}()
		useTestClients(t, server)

		start := time.Now()
		_, err := downloadProviderArchive(server.URL + "/download/aws.zip")
		if err == nil {
			t.Fatal("expected a stalled download to fail")
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Errorf("stalled download took %s to fail, expected the stall timeout to cut it off", elapsed)
		}
	})

	t.Run("HTTP error status is reported", func(t *testing.T) {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		defer server.Close()
		useTestClients(t, server)

		_, err := downloadProviderArchive(server.URL + "/download/aws.zip")
		if err == nil {
			t.Fatal("expected an error for HTTP 403")
		}
	})
}
