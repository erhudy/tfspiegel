package main

import (
	"context"

	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"go.uber.org/zap"
)

type ProviderDownloader struct {
	Storage ProviderStorer
}

type FSProviderStorageConfiguration struct {
	downloadRoot            string
	provider                Provider
	sugar                   *zap.SugaredLogger
	wantedProviderInstances []ProviderSpecificInstance
}

// s3API is the subset of the S3 client that tfspiegel uses, kept as an
// interface so the storage backend can be exercised without talking to S3.
type s3API interface {
	GetObject(ctx context.Context, params *awss3.GetObjectInput, optFns ...func(*awss3.Options)) (*awss3.GetObjectOutput, error)
	PutObject(ctx context.Context, params *awss3.PutObjectInput, optFns ...func(*awss3.Options)) (*awss3.PutObjectOutput, error)
	ListObjectsV2(ctx context.Context, params *awss3.ListObjectsV2Input, optFns ...func(*awss3.Options)) (*awss3.ListObjectsV2Output, error)
	DeleteObject(ctx context.Context, params *awss3.DeleteObjectInput, optFns ...func(*awss3.Options)) (*awss3.DeleteObjectOutput, error)
}

type S3ProviderStorageConfiguration struct {
	bucket                  string
	context                 context.Context
	prefix                  string
	provider                Provider
	s3client                s3API
	sugar                   *zap.SugaredLogger
	wantedProviderInstances []ProviderSpecificInstance
}

// we can't checksum files directly in S3
type S3ObjectChecksum struct {
	ETag       string
	H1Checksum string
}
