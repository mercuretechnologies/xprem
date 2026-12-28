package aws

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"
	"xprem/config"
	"xprem/internal/secretcache"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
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

// See secretcache for how long a value is served, and what happens while
// Secrets Manager does not answer.
var secretCache = secretcache.New(secretCacheTTL, readSecret, secretReadIsTransient)

const secretCacheTTL = 5 * time.Minute

// A variable so that tests can shorten it.
var secretAccessTimeout = 10 * time.Second

// FetchSecret reads one Secrets Manager secret, memoized for secretCacheTTL:
// signing paths call it per request.
//
// It returns "" when the secret cannot be read: callers must never use that as
// a key.
func FetchSecret(secretName string) string {
	value, _ := ReadSecret(secretName)
	return value
}

// CheckSecret fails when Secrets Manager answers that the secret is not
// readable. An outage is not a failure: a later FetchSecret reads again.
func CheckSecret(secretName string) error {
	_, err := ReadSecretWithoutRecordingFailure(secretName)
	if err != nil && !secretReadIsTransient(err) {
		return fmt.Errorf("secret %s is not readable: %w", secretName, err)
	}
	return nil
}

func ReadSecret(secretName string) (string, error) {
	return secretCache.Get(secretName)
}

func ReadSecretWithoutRecordingFailure(secretName string) (string, error) {
	return secretCache.GetWithoutRecordingFailure(secretName)
}

// FetchFreshSecret leaves the memo alone: a refused read would forget a value
// in use.
func FetchFreshSecret(secretName string) (string, error) {
	value, err := secretCache.Reread(secretName)
	if err != nil {
		log.Printf("Failed to read secret %s: %v", secretName, err)
	}
	return value, err
}

func readSecret(secretName string) (string, error) {
	// No deadline here: it would turn a slow metadata lookup, which the SDK
	// bounds by itself and ignores when it fails, into a failed read.
	cfg, err := awsconfig.LoadDefaultConfig(context.Background())
	if err != nil {
		return "", fmt.Errorf("error loading AWS configuration: %w", err)
	}

	client := secretsmanager.NewFromConfig(cfg)

	// Bounded: every caller of an unknown secret waits on this one read.
	ctx, cancel := context.WithTimeout(context.Background(), secretAccessTimeout)
	defer cancel()

	resp, err := client.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{
		SecretId: awssdk.String(secretName),
	})
	if err != nil {
		return "", err
	}
	if awssdk.ToString(resp.SecretString) == "" {
		return "", errors.New("the secret has no SecretString")
	}
	return *resp.SecretString, nil
}

// secretReadIsTransient reports a failure known to be an outage: a read that
// timed out, or one the SDK itself retries (no connection, a 5xx answer,
// throttling). Access denied or a deleted secret are answers, not outages.
func secretReadIsTransient(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || retry.NewStandard().IsErrorRetryable(err)
}
