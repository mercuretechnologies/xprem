package aws

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
	"xprem/config"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"golang.org/x/sync/singleflight"
)

var (
	s3Client     *s3.Client
	s3ClientErr  error
	initS3Client sync.Once
)

func GetS3Client() (*s3.Client, error) {
	initS3Client.Do(func() {
		var cfg awssdk.Config
		opts := []func(*awsconfig.LoadOptions) error{
			awsconfig.WithRegion(config.GetEnv("AWS_REGION")),
		}
		accessKey := config.GetEnv("AWS_ACCESS_KEY_ID")
		secretKey := config.GetEnv("AWS_SECRET_ACCESS_KEY")
		if accessKey != "" && secretKey != "" {
			opts = append(opts, awsconfig.WithCredentialsProvider(
				awssdk.CredentialsProviderFunc(func(ctx context.Context) (awssdk.Credentials, error) {
					return awssdk.Credentials{
						AccessKeyID:     accessKey,
						SecretAccessKey: secretKey,
					}, nil
				}),
			))
		}

		cfg, s3ClientErr = awsconfig.LoadDefaultConfig(context.TODO(), opts...)
		if s3ClientErr != nil {
			s3ClientErr = fmt.Errorf("error loading AWS configuration: %w", s3ClientErr)
			return
		}

		s3Client = s3.NewFromConfig(cfg, applyS3ClientOptions)
	})

	return s3Client, s3ClientErr
}

func applyS3ClientOptions(o *s3.Options) {
	baseEndpoint := config.GetEnv("AWS_BASE_ENDPOINT")
	if baseEndpoint != "" {
		o.BaseEndpoint = awssdk.String(baseEndpoint)
	}

	o.UsePathStyle = config.GetEnv("AWS_S3_FORCE_PATH_STYLE") == "true"
}

// Process-local only: secret values must never reach the shared cache. The
// TTL bounds how long a rotated secret keeps being served, except while its
// reads time out.
var (
	secretCache  sync.Map
	secretFlight singleflight.Group
)

const secretCacheTTL = 5 * time.Minute

// A variable so that tests can shorten it.
var secretAccessTimeout = 10 * time.Second

type cachedSecret struct {
	value     string
	fetchedAt time.Time
}

// FetchSecret reads one Secrets Manager secret, memoized for secretCacheTTL:
// signing paths call it per request.
func FetchSecret(secretName string) string {
	if value, ok := cachedSecretValue(secretName); ok {
		return value
	}
	// One read per secret; other secrets are not held up.
	value, _, _ := secretFlight.Do(secretName, func() (any, error) {
		return readSecret(secretName), nil
	})
	return value.(string)
}

func cachedSecretValue(secretName string) (string, bool) {
	entry, ok := secretCache.Load(secretName)
	if !ok {
		return "", false
	}
	cached := entry.(cachedSecret)
	return cached.value, time.Since(cached.fetchedAt) < secretCacheTTL
}

func readSecret(secretName string) string {
	if value, ok := cachedSecretValue(secretName); ok {
		return value
	}

	// No deadline here: it would turn a slow metadata lookup, which the SDK
	// bounds by itself and ignores when it fails, into a fatal error.
	cfg, err := awsconfig.LoadDefaultConfig(context.Background())
	if err != nil {
		log.Fatalf("Failed to load AWS configuration: %v", err)
	}

	client := secretsmanager.NewFromConfig(cfg)

	// Bounded: every caller of this secret waits on this one read.
	ctx, cancel := context.WithTimeout(context.Background(), secretAccessTimeout)
	defer cancel()

	resp, err := client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{
		SecretId: awssdk.String(secretName),
	})
	if errors.Is(err, context.DeadlineExceeded) {
		// A slow read is not worth exiting for. The last value read keeps being
		// served, "" when there is none, and the next call reads again.
		lastValue, _ := cachedSecretValue(secretName)
		log.Printf("Timed out after %s reading secret %s", secretAccessTimeout, secretName)
		return lastValue
	}
	if err != nil {
		log.Fatalf("Failed to retrieve secret %s: %v", secretName, err)
	}

	if resp.SecretString == nil {
		log.Fatalf("Secret %s has no SecretString", secretName)
	}

	secretCache.Store(secretName, cachedSecret{value: *resp.SecretString, fetchedAt: time.Now()})
	return *resp.SecretString
}
