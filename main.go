package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"go.uber.org/zap"
	"gopkg.in/yaml.v3"
)

var sugar *zap.SugaredLogger

func main() {
	var configPath string
	var loggerType string
	var loop bool
	var waitBetweenLoops time.Duration

	flag.StringVar(&configPath, "config-path", "config.yaml", "Path to configuration file")
	flag.StringVar(&loggerType, "logger-type", "development", "Logger type (development or production)")
	flag.BoolVar(&loop, "loop", false, "Loop on mirroring providers after a wait period")
	flag.DurationVar(&waitBetweenLoops, "wait-between-loops", 6*time.Hour, "How long to wait between mirroring attempts when looping")
	flag.Parse()

	if !StringInSlice(loggerType, []string{"development", "production"}) {
		fmt.Fprintf(os.Stderr, "%s is not a valid logger type\n", loggerType)
		os.Exit(1)
	}

	config, err := LoadConfig(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error loading config: %v\n", err)
		os.Exit(1)
	}

	var logger *zap.Logger
	switch loggerType {
	case "development":
		logger, err = zap.NewDevelopment()
		if err != nil {
			fmt.Fprintf(os.Stderr, "error initializing development logger: %v\n", err)
			os.Exit(1)
		}
	case "production":
		logger, err = zap.NewProduction()
		if err != nil {
			fmt.Fprintf(os.Stderr, "error initializing production logger: %v\n", err)
			os.Exit(1)
		}
	}
	defer func() { _ = logger.Sync() }()

	sugar = logger.Sugar()

	if loop {
		for {
			err = MirrorProvidersWithConfig(config)
			if err != nil {
				sugar.Errorf("error mirroring providers: %v", err)
			}
			sugar.Infof("sleeping %s until next loop", waitBetweenLoops)
			time.Sleep(waitBetweenLoops)
		}
	} else {
		err = MirrorProvidersWithConfig(config)
		if err != nil {
			fmt.Fprintf(os.Stderr, "error mirroring providers: %v\n", err)
			os.Exit(1)
		}
	}
}

func LoadConfig(configPath string) (config Configuration, err error) {
	var configRaw configRaw
	configData, err := os.ReadFile(configPath)
	if err != nil {
		return config, err
	}
	err = yaml.Unmarshal(configData, &configRaw)
	if err != nil {
		return config, err
	}

	var storageType ProviderStorageType
	switch x := strings.ToLower(configRaw.StorageType); x {
	case "s3":
		storageType = STORAGE_TYPE_S3
	case "fs":
		storageType = STORAGE_TYPE_FS
	default:
		return config, fmt.Errorf("%s is not a known storage type", x)
	}

	config = Configuration{
		Providers: configRaw.Providers,
		DownloadDestination: DownloadDestination{
			Type:     storageType,
			FSConfig: configRaw.FSConfig,
			S3Config: configRaw.S3Config,
		},
	}

	return config, nil
}

// providerStorageFactory hands out a storage backend bound to one provider,
// reusing whatever clients were built at startup.
type providerStorageFactory func(provider Provider, wantedProviderInstances []ProviderSpecificInstance) ProviderStorer

func MirrorProvidersWithConfig(config Configuration) error {
	storageFor, err := newProviderStorageFactory(context.Background(), config)
	if err != nil {
		return err
	}

	// loop through all requested provider mirror stanzas in the config and mirror each provider set one at a time
	var failures []error
	for _, configProvider := range config.Providers {
		err := mirrorProvider(configProvider, storageFor)
		if err != nil {
			sugar.Errorf("error mirroring provider %s: %v", configProvider.Reference, err)
			failures = append(failures, fmt.Errorf("%s: %w", configProvider.Reference, err))
		}
	}

	if len(failures) > 0 {
		return fmt.Errorf(
			"%d of %d configured providers failed to mirror: %w",
			len(failures), len(config.Providers), errors.Join(failures...),
		)
	}

	return nil
}

// newProviderStorageFactory sets up the configured storage backend once. Doing
// this up front means a credential or endpoint problem is a startup failure
// instead of something that aborts the run partway through the provider list.
func newProviderStorageFactory(ctx context.Context, config Configuration) (providerStorageFactory, error) {
	switch config.DownloadDestination.Type {
	case STORAGE_TYPE_FS:
		return func(provider Provider, wantedProviderInstances []ProviderSpecificInstance) ProviderStorer {
			return FSProviderStorageConfiguration{
				downloadRoot:            config.DownloadDestination.FSConfig.DownloadRoot,
				provider:                provider,
				sugar:                   sugar,
				wantedProviderInstances: wantedProviderInstances,
			}
		}, nil
	case STORAGE_TYPE_S3:
		awscfg, err := awsconfig.LoadDefaultConfig(ctx)
		if err != nil {
			return nil, fmt.Errorf("error loading AWS configuration: %w", err)
		}

		var s3opts []func(*awss3.Options)
		if config.DownloadDestination.S3Config.Endpoint != "" {
			const defaultRegion = "us-east-1"
			awscfg.Region = defaultRegion
			endpoint := config.DownloadDestination.S3Config.Endpoint
			s3opts = append(s3opts, func(o *awss3.Options) {
				o.BaseEndpoint = aws.String(endpoint)
				o.UsePathStyle = true
			})
		}
		s3client := awss3.NewFromConfig(awscfg, s3opts...)

		return func(provider Provider, wantedProviderInstances []ProviderSpecificInstance) ProviderStorer {
			return S3ProviderStorageConfiguration{
				bucket:                  config.DownloadDestination.S3Config.Bucket,
				context:                 ctx,
				prefix:                  config.DownloadDestination.S3Config.Prefix,
				provider:                provider,
				s3client:                s3client,
				sugar:                   sugar,
				wantedProviderInstances: wantedProviderInstances,
			}
		}, nil
	default:
		return nil, fmt.Errorf("unknown storage type %d", config.DownloadDestination.Type)
	}
}

func mirrorProvider(configProvider ProviderMirrorConfiguration, storageFor providerStorageFactory) error {
	provider, err := NewProviderFromConfigProvider(configProvider.Reference)
	if err != nil {
		return fmt.Errorf("error creating provider for %#v: %w", configProvider, err)
	}
	providerMetadata, err := provider.GetProviderMetadataFromRegistry()
	if err != nil {
		return fmt.Errorf("error getting metadata from remote registry: %w", err)
	}

	osarchs := configProvider.OSArchs
	if len(osarchs) < 1 {
		osarchs = []HCTFProviderPlatform{{OS: runtime.GOOS, Arch: runtime.GOARCH}}
		sugar.Warnf("provider %s does not have OS/archs set, using current platform (%s/%s) as defaults", provider, runtime.GOOS, runtime.GOARCH)
	}

	wantedProviderVersionedInstances, err := provider.FilterToWantedPVIs(providerMetadata, configProvider, osarchs)
	if err != nil {
		return fmt.Errorf("error fetching wanted provider version instances: %w", err)
	}

	d := ProviderDownloader{Storage: storageFor(provider, wantedProviderVersionedInstances)}

	catalogContents, err := d.Storage.LoadCatalog()
	if err != nil {
		if !errors.Is(err, ErrCatalogNotFound) {
			// storage still holds a catalog we could not read. Carrying on would
			// republish an index built from this run alone, dropping every
			// version we already mirrored, so leave it untouched until the next
			// run.
			return fmt.Errorf("error loading catalog: %w", err)
		}
		sugar.Infof("no catalog found for provider %s, initializing as fresh", provider)
	}

	valid, invalid, err := d.Storage.VerifyCatalogAgainstStorage(catalogContents)
	if err != nil {
		return fmt.Errorf("error verifying catalog against storage: %w", err)
	}
	logDroppedInvalidBinaries(invalid, wantedProviderVersionedInstances)

	pvisToDownload := d.Storage.ReconcileWantedProviderInstances(valid, invalid, wantedProviderVersionedInstances)

	if len(pvisToDownload) > 0 {
		marshalled, err := json.MarshalIndent(pvisToDownload, "", "  ")
		if err != nil {
			return fmt.Errorf("error marshalling provider instances to download: %w", err)
		}
		sugar.Debugf("%s\n", marshalled)
	}

	// everything we hold after this run: what was already valid in storage, plus
	// whatever downloads succeed below
	heldPsibs := append([]ProviderSpecificInstanceBinary{}, valid...)

	// we need to record failed downloads as well so that we can exclude that entire version from the catalog,
	// in instances where some particular OS+arch combo of a provider fails to download for some reason
	failedPvis := []ProviderSpecificInstance{}
	var downloadErrors []error

	for _, pvi := range pvisToDownload {
		psib, err := d.MirrorProviderInstanceToDest(pvi)
		if err != nil {
			sugar.Errorf("error mirroring provider instance %s: %v", pvi, err)
			failedPvis = append(failedPvis, pvi)
			downloadErrors = append(downloadErrors, fmt.Errorf("%s: %w", pvi, err))
			continue
		}
		heldPsibs = append(heldPsibs, *psib)
	}

	publishedPsibs := FilterVersionsWithFailedPSIBs(heldPsibs, failedPvis)

	err = d.Storage.StoreCatalog(heldPsibs, publishedPsibs)
	if err != nil {
		return fmt.Errorf("error writing catalog: %w", err)
	}

	if len(downloadErrors) > 0 {
		return fmt.Errorf("%d provider instances failed to mirror: %w", len(downloadErrors), errors.Join(downloadErrors...))
	}

	return nil
}

// logDroppedInvalidBinaries reports catalog entries that are broken in storage
// and no longer wanted. They are neither re-downloaded nor kept, so say so.
func logDroppedInvalidBinaries(invalid []ProviderSpecificInstanceBinary, wanted []ProviderSpecificInstance) {
	if len(invalid) == 0 {
		return
	}

	wantedSet := make(map[ProviderSpecificInstance]struct{}, len(wanted))
	for _, pvi := range wanted {
		wantedSet[pvi] = struct{}{}
	}

	for _, psib := range invalid {
		if _, ok := wantedSet[psib.ProviderSpecificInstance]; ok {
			continue
		}
		sugar.Warnf("dropping %s from the catalog: its stored copy is invalid and it is no longer wanted", psib.ProviderSpecificInstance)
	}
}
